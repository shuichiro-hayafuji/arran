// Package deletionledger implements a deletion log in a dedicated DynamoDB table.
// Sessions are single-user, with no TTL or automatic takeover. A lost lock
// requires offline reconciliation after all possible writers have stopped.
package deletionledger

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

var errUnconfirmed = errors.New("deletion ledger unavailable or inconsistent")
var validID = regexp.MustCompile("^[0-9a-f]{32}$")

type item = map[string]types.AttributeValue

func str(s string) types.AttributeValue { return &types.AttributeValueMemberS{Value: s} }
func num(n int) types.AttributeValue    { return &types.AttributeValueMemberN{Value: strconv.Itoa(n)} }
func field(i item, k string) string {
	a, ok := i[k].(*types.AttributeValueMemberS)
	if !ok || a == nil {
		return ""
	}
	return a.Value
}
func key(pk, sk string) item   { return item{"pk": str(pk), "sk": str(sk)} }
func entryKey(n int) string    { return fmt.Sprintf("entry#%020d", n) }
func hash(s string) string     { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func initial(id string) string { return hash("arran-deletions-v1:" + id) }
func next(prev string, n int, owner string) string {
	return hash(fmt.Sprintf("%s:%d:%s", prev, n, owner))
}

type Journal struct {
	client           *dynamodb.Client
	table, id, token string
	owners           []string
	digest           string
	failed           bool
}

func (j *Journal) Owners() []string { return slices.Clone(j.owners) }

// HasPrefix verifies a previously checkpointed position before accepting
// an independently reviewed extension after an interrupted database commit.
func (j *Journal) HasPrefix(n int, digest string) bool {
	if n < 0 || n > len(j.owners) {
		return false
	}
	d := initial(j.id)
	for i, o := range j.owners[:n] {
		d = next(d, i+1, o)
	}
	return d == digest
}
func (j *Journal) Digest() string { return j.digest }
func (j *Journal) pk() string     { return "records#" + j.id }
func (j *Journal) lockKey() item  { return key("lock#"+j.id, "lock") }
func (j *Journal) head(n int, d string) item {
	i := key(j.pk(), "head")
	i["position"], i["digest"] = num(n), str(d)
	return i
}

func acquire(ctx context.Context, c *dynamodb.Client, table, id string) (*Journal, error) {
	if c == nil || table == "" || !validID.MatchString(id) {
		return nil, errUnconfirmed
	}
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, errUnconfirmed
	}
	j := &Journal{client: c, table: table, id: id, token: hex.EncodeToString(b[:])}
	lock := j.lockKey()
	lock["token"] = str(j.token)
	out, err := c.PutItem(ctx, &dynamodb.PutItemInput{TableName: &j.table, Item: lock, ConditionExpression: aws.String("attribute_not_exists(pk)")})
	if err != nil || out == nil {
		return nil, errUnconfirmed
	}
	return j, nil
}

// Close must be checked even when the application transaction committed.
func (j *Journal) Close() error {
	if j == nil || j.token == "" {
		return errUnconfirmed
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := j.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &j.table, Key: j.lockKey(),
		ConditionExpression: aws.String("#token = :token"), ExpressionAttributeNames: map[string]string{"#token": "token"}, ExpressionAttributeValues: item{":token": str(j.token)}})
	j.token = ""
	if err != nil || out == nil {
		return errUnconfirmed
	}
	return nil
}
func (j *Journal) locked(ctx context.Context) bool {
	if j == nil || j.token == "" || j.failed {
		return false
	}
	out, err := j.client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &j.table, Key: j.lockKey(), ConsistentRead: aws.Bool(true)})
	return err == nil && out != nil && len(out.Item) == 3 && field(out.Item, "pk") == "lock#"+j.id && field(out.Item, "sk") == "lock" && field(out.Item, "token") == j.token
}
func (j *Journal) query(ctx context.Context, start item) (*dynamodb.QueryOutput, error) {
	return j.client.Query(ctx, &dynamodb.QueryInput{TableName: &j.table, KeyConditionExpression: aws.String("pk = :pk"),
		ExpressionAttributeValues: item{":pk": str(j.pk())}, ConsistentRead: aws.Bool(true), ScanIndexForward: aws.Bool(true), ExclusiveStartKey: start})
}

// Initialize is explicit and never repairs a missing head above old entries.
func Initialize(ctx context.Context, c *dynamodb.Client, table, id string) (err error) {
	j, err := acquire(ctx, c, table, id)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, j.Close()) }()
	out, err := j.query(ctx, nil)
	if err != nil || out == nil || len(out.Items) != 0 || out.Count != 0 || len(out.LastEvaluatedKey) != 0 || !j.locked(ctx) {
		return errUnconfirmed
	}
	j.digest = initial(id)
	result, err := c.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{ConditionCheck: j.lockCheck()},
		{Put: &types.Put{TableName: &j.table, Item: j.head(0, j.digest), ConditionExpression: aws.String("attribute_not_exists(pk)")}},
	}})
	if err != nil || result == nil {
		return errUnconfirmed
	}
	return j.Valid(ctx)
}

func Open(ctx context.Context, c *dynamodb.Client, table, id string) (*Journal, error) {
	j, err := acquire(ctx, c, table, id)
	if err != nil {
		return nil, err
	}
	j.owners, j.digest, err = j.read(ctx)
	if err != nil {
		return nil, errors.Join(err, j.Close())
	}
	return j, nil
}

// The sort key orders every entry before head. Never accept a missing tail,
// duplicate owner, unknown field or non-contiguous page as an empty history.
type history struct {
	pk, digest string
	owners     []string
	seen       map[string]bool
	sealed     bool
}

func (h *history) consume(i item) error {
	if h.sealed || len(i) != 4 || field(i, "pk") != h.pk {
		return errUnconfirmed
	}
	sk := field(i, "sk")
	if sk == "head" {
		n, ok := i["position"].(*types.AttributeValueMemberN)
		if !ok || n == nil || n.Value != strconv.Itoa(len(h.owners)) || field(i, "digest") != h.digest {
			return errUnconfirmed
		}
		h.sealed = true
		return nil
	}
	owner := field(i, "owner_id")
	n := len(h.owners) + 1
	if sk != entryKey(n) || !validID.MatchString(owner) || h.seen[owner] {
		return errUnconfirmed
	}
	d := next(h.digest, n, owner)
	if field(i, "digest") != d {
		return errUnconfirmed
	}
	h.digest = d
	h.owners = append(h.owners, owner)
	h.seen[owner] = true
	return nil
}
func (j *Journal) read(ctx context.Context) ([]string, string, error) {
	if !j.locked(ctx) {
		return nil, "", errUnconfirmed
	}
	h := history{pk: j.pk(), digest: initial(j.id), seen: map[string]bool{}}
	var start item
	for {
		page, err := j.query(ctx, start)
		if err != nil || page == nil || len(page.Items) != int(page.Count) {
			return nil, "", errUnconfirmed
		}
		for _, i := range page.Items {
			if err = h.consume(i); err != nil {
				return nil, "", err
			}
		}
		start = page.LastEvaluatedKey
		if len(start) == 0 {
			break
		}
		if len(page.Items) == 0 || len(start) != 2 || field(start, "pk") != h.pk || field(start, "sk") != field(page.Items[len(page.Items)-1], "sk") {
			return nil, "", errUnconfirmed
		}
	}
	if !h.sealed || !j.locked(ctx) {
		return nil, "", errUnconfirmed
	}
	return h.owners, h.digest, nil
}
func (j *Journal) Valid(ctx context.Context) error {
	owners, d, err := j.read(ctx)
	if err != nil || d != j.digest || !slices.Equal(owners, j.owners) {
		if j != nil {
			j.failed = true
		}
		return errUnconfirmed
	}
	return nil
}

// Append validates the whole input first. A committed prefix after a crash
// is authoritative, and retries must use a freshly opened journal.
func (j *Journal) Append(ctx context.Context, owners []string) error {
	if err := j.Valid(ctx); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range j.owners {
		seen[id] = true
	}
	var fresh []string
	for _, id := range owners {
		if !validID.MatchString(id) {
			return errUnconfirmed
		}
		if !seen[id] {
			fresh = append(fresh, id)
			seen[id] = true
		}
	}
	for len(fresh) > 0 {
		count := min(98, len(fresh))
		if err := j.write(ctx, fresh[:count]); err != nil {
			j.failed = true
			return err
		}
		fresh = fresh[count:]
	}
	return j.Valid(ctx)
}
func (j *Journal) lockCheck() *types.ConditionCheck {
	return &types.ConditionCheck{
		TableName: &j.table, Key: j.lockKey(), ConditionExpression: aws.String("#token = :token"),
		ExpressionAttributeNames: map[string]string{"#token": "token"}, ExpressionAttributeValues: item{":token": str(j.token)},
	}
}
func (j *Journal) write(ctx context.Context, batch []string) error {
	writes := []types.TransactWriteItem{{ConditionCheck: j.lockCheck()}}
	n, d := len(j.owners), j.digest
	for _, id := range batch {
		n++
		d = next(d, n, id)
		i := key(j.pk(), entryKey(n))
		i["owner_id"], i["digest"] = str(id), str(d)
		writes = append(writes, types.TransactWriteItem{Put: &types.Put{TableName: &j.table, Item: i, ConditionExpression: aws.String("attribute_not_exists(pk)")}})
	}
	writes = append(writes, types.TransactWriteItem{Put: &types.Put{TableName: &j.table, Item: j.head(n, d),
		ConditionExpression: aws.String("#n = :n AND #d = :d"), ExpressionAttributeNames: map[string]string{"#n": "position", "#d": "digest"},
		ExpressionAttributeValues: item{":n": num(len(j.owners)), ":d": str(j.digest)}}})
	out, err := j.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	if err != nil || out == nil {
		return errUnconfirmed
	}
	j.owners = append(j.owners, batch...)
	j.digest = d
	return nil
}
