package postgres

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidencebridge"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

type bridgeIdentity struct{}

func (bridgeIdentity) GetCallerIdentity(context.Context, *sts.GetCallerIdentityInput, ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	account := "123456789012"
	arn := "arn:aws:iam::123456789012:user/fixture"
	return &sts.GetCallerIdentityOutput{Account: &account, Arn: &arn}, nil
}

type bridgeDB struct {
	mu         sync.Mutex
	rows       map[string]map[string]types.AttributeValue
	loseAppend bool
	writes     int
}

func (*bridgeDB) DescribeTable(context.Context, *dynamodb.DescribeTableInput, ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	arn := "arn:aws:dynamodb:ap-northeast-1:123456789012:table/evidence"
	id := "fixture-id"
	return &dynamodb.DescribeTableOutput{Table: &types.TableDescription{TableArn: &arn, TableId: &id, TableStatus: types.TableStatusActive}}, nil
}
func (d *bridgeDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if in.ConsistentRead == nil || !*in.ConsistentRead {
		return nil, errors.New("weak read")
	}
	k := in.Key["pk"].(*types.AttributeValueMemberS).Value
	return &dynamodb.GetItemOutput{Item: d.rows[k]}, nil
}
func sattr(v types.AttributeValue) string {
	if v == nil {
		return ""
	}
	return v.(*types.AttributeValueMemberS).Value
}
func (d *bridgeDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Simulate the specific transaction conditions used by these candidates.
	for _, it := range in.TransactItems {
		if it.Put != nil {
			k := sattr(it.Put.Item["pk"])
			if d.rows[k] != nil {
				return nil, errors.New("duplicate")
			}
		}
		if it.Update != nil {
			k := sattr(it.Update.Key["pk"])
			row := d.rows[k]
			v := it.Update.ExpressionAttributeValues
			if strings.HasPrefix(k, "STATE#") {
				if row == nil || *it.Update.ConditionExpression != "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #pending = :zero" || *it.Update.UpdateExpression != "SET #consent = :policy" || row["initialized"].(*types.AttributeValueMemberN).Value != "1" || row["withdrawal"].(*types.AttributeValueMemberN).Value != "0" || row["pending"].(*types.AttributeValueMemberN).Value != "0" {
					return nil, errors.New("owner state unavailable")
				}
				if _, ok := row["consent_version"].(*types.AttributeValueMemberS); !ok {
					return nil, errors.New("invalid consent state")
				}
				continue
			}
			if row == nil || row["generation"].(*types.AttributeValueMemberN).Value != v[":old"].(*types.AttributeValueMemberN).Value || sattr(row["digest"]) != sattr(v[":previous"]) {
				return nil, errors.New("head changed")
			}
		}
		if it.ConditionCheck != nil {
			k := sattr(it.ConditionCheck.Key["pk"])
			row := d.rows[k]
			if row == nil || sattr(row["token"]) != sattr(it.ConditionCheck.ExpressionAttributeValues[":token"]) {
				return nil, errors.New("lost lease")
			}
		}
		if it.Delete != nil {
			k := sattr(it.Delete.Key["pk"])
			if sattr(d.rows[k]["token"]) != sattr(it.Delete.ExpressionAttributeValues[":token"]) {
				return nil, errors.New("bad release")
			}
		}
	}
	appended := false
	for _, it := range in.TransactItems {
		if it.Put != nil {
			k := sattr(it.Put.Item["pk"])
			d.rows[k] = it.Put.Item
			if strings.HasPrefix(k, "EVENT#") {
				appended = true
				d.writes++
			}
		}
		if it.Update != nil {
			k := sattr(it.Update.Key["pk"])
			v := it.Update.ExpressionAttributeValues
			if strings.HasPrefix(k, "STATE#") {
				d.rows[k]["consent_version"] = v[":policy"]
				continue
			}
			d.rows[k]["generation"] = v[":next"]
			d.rows[k]["digest"] = v[":digest"]
		}
		if it.Delete != nil {
			delete(d.rows, sattr(it.Delete.Key["pk"]))
		}
	}
	if appended && d.loseAppend {
		d.loseAppend = false
		return nil, errors.New("response lost")
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}
func TestEvidenceJournalBridgeEndToEndFake(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := identity.WithUser(context.Background(), 701)
	r := openReconciliationRepository(t)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger := "0123456789abcdef0123456789abcdef"
	in := evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "consent_granted", PolicyVersion: "v1"}
	if _, err = r.prepareEvidenceIntent(ctx, in); err != nil {
		t.Fatal(err)
	}
	table := "evidence"
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{"HEAD#" + ledger: {"pk": &types.AttributeValueMemberS{Value: "HEAD#" + ledger}, "generation": &types.AttributeValueMemberN{Value: strconv.Itoa(0)}, "digest": &types.AttributeValueMemberS{Value: ""}}}, loseAppend: true}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: table, TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	authority, err := evidenceauthority.Open(ctx, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := evidencebridge.New(authority, table, ledger)
	if err != nil {
		t.Fatal(err)
	}
	j := evidenceJournal{repo: r}
	if err = evidenceflow.Resume(ctx, j, bridge, owner, in.OperationID); err == nil || db.writes != 0 {
		t.Fatal("missing owner state accepted")
	}
	db.rows["STATE#"+ledger+"#"+owner] = map[string]types.AttributeValue{"initialized": &types.AttributeValueMemberN{Value: "1"}, "withdrawal": &types.AttributeValueMemberN{Value: "0"}, "pending": &types.AttributeValueMemberN{Value: "0"}, "consent_version": &types.AttributeValueMemberS{Value: ""}}
	if err = evidenceflow.Resume(ctx, j, bridge, owner, in.OperationID); err == nil || db.writes != 1 {
		t.Fatal("ambiguous append accepted")
	}
	// A new journal object emulates process restart; Dynamo remains the authority.
	j = evidenceJournal{repo: r}
	if err = evidenceflow.Resume(ctx, j, bridge, owner, in.OperationID); err != nil || db.writes != 1 {
		t.Fatalf("readback retry %v writes=%d", err, db.writes)
	}
	state, err := j.Load(ctx, owner, in.OperationID)
	if err != nil || !state.Witnessed || state.Attempt == nil {
		t.Fatalf("not witnessed: %+v %v", state, err)
	}
	// A legacy writer committed an event but lost its response. Having an owner
	// state now does not establish that the old write updated that state.
	legacy := evidenceIntent{OwnerID: owner, LedgerID: ledger, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "consent_granted", PolicyVersion: "v1"}
	if _, err := r.prepareEvidenceIntent(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	old := restoreevidence.Entry{LedgerID: ledger, OwnerID: owner, OperationID: legacy.OperationID, Kind: legacy.Kind, PolicyVersion: legacy.PolicyVersion, Generation: 2, Previous: state.Digest}
	old.Digest = restoreevidence.Digest(old)
	if err := j.BindAttempt(ctx, evidenceflow.Intent{Expected: old}, old); err != nil {
		t.Fatal(err)
	}
	sv := func(s string) types.AttributeValue { return &types.AttributeValueMemberS{Value: s} }
	opKey := "OP#" + ledger + "#" + old.OperationID
	eventKey := "EVENT#" + ledger + "#00000000000000000002"
	db.rows[opKey] = map[string]types.AttributeValue{"pk": sv(opKey), "owner_id": sv(owner), "kind": sv(old.Kind), "policy_version": sv(old.PolicyVersion), "generation": &types.AttributeValueMemberN{Value: "2"}, "digest": sv(old.Digest)}
	db.rows[eventKey] = map[string]types.AttributeValue{"pk": sv(eventKey), "ledger_id": sv(ledger), "owner_id": sv(owner), "operation_id": sv(old.OperationID), "related_operation_id": sv(""), "policy_version": sv(old.PolicyVersion), "kind": sv(old.Kind), "generation": &types.AttributeValueMemberN{Value: "2"}, "previous": sv(old.Previous), "digest": sv(old.Digest)}
	db.rows["HEAD#"+ledger]["generation"] = &types.AttributeValueMemberN{Value: "2"}
	db.rows["HEAD#"+ledger]["digest"] = sv(old.Digest)
	ownerKey := "STATE#" + ledger + "#" + owner
	ownerState := db.rows[ownerKey]
	for _, present := range []bool{true, false} {
		if !present {
			delete(db.rows, ownerKey)
		}
		if err := evidenceflow.Resume(ctx, j, bridge, owner, legacy.OperationID); err == nil || db.writes != 1 {
			t.Fatal("legacy receipt accepted")
		}
		got, err := j.Load(ctx, owner, legacy.OperationID)
		if err != nil || got.Witnessed {
			t.Fatal("legacy receipt witnessed")
		}
	}
	db.rows[ownerKey] = ownerState
}
