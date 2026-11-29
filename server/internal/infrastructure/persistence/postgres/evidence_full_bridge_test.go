//go:build evidence_test

package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
	mu                  sync.Mutex
	rows                map[string]map[string]types.AttributeValue
	loseAppend          bool
	failState           bool
	dropLeaseAfterState bool
	writes              int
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
	if d.failState && strings.HasPrefix(k, "STATE#") {
		return nil, errors.New("state read unavailable")
	}
	if d.dropLeaseAfterState && strings.HasPrefix(k, "STATE#") {
		parts := strings.Split(k, "#")
		delete(d.rows, "LEASE#"+parts[1])
	}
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
				condition := *it.Update.ConditionExpression
				validRequest := condition == "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #pending = :zero" && row != nil && row["withdrawal"].(*types.AttributeValueMemberN).Value == "0"
				validCompletion := condition == "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)" && row != nil && row["withdrawal"].(*types.AttributeValueMemberN).Value == "1"
				validRevoke := condition == "#init = :one AND (#withdrawal = :zero OR #withdrawal = :one) AND #pending >= :zero AND attribute_type(#consent, :stringType)" && row != nil && (row["withdrawal"].(*types.AttributeValueMemberN).Value == "0" || row["withdrawal"].(*types.AttributeValueMemberN).Value == "1")
				pending := -1
				if row != nil {
					pending, _ = strconv.Atoi(row["pending"].(*types.AttributeValueMemberN).Value)
				}
				validStart := condition == "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #consent = :policy" && row != nil && row["withdrawal"].(*types.AttributeValueMemberN).Value == "0" && pending >= 0 && sattr(row["consent_version"]) == sattr(v[":policy"])
				validFinish := condition == "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #pending >= :one" && row != nil && row["withdrawal"].(*types.AttributeValueMemberN).Value == "0" && pending >= 1
				if (!validRequest && !validCompletion && !validRevoke && !validStart && !validFinish) || (*it.Update.UpdateExpression != "SET #consent = :policy" && *it.Update.UpdateExpression != "SET #consent = :empty" && *it.Update.UpdateExpression != "SET #withdrawal = :one" && *it.Update.UpdateExpression != "SET #pending = #pending + :one" && *it.Update.UpdateExpression != "SET #pending = #pending - :one") || row["initialized"].(*types.AttributeValueMemberN).Value != "1" || (!validRevoke && !validStart && !validFinish && pending != 0) {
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
			if it.ConditionCheck.ConditionExpression == nil {
				return nil, errors.New("missing condition row")
			}
			v := it.ConditionCheck.ExpressionAttributeValues
			switch *it.ConditionCheck.ConditionExpression {
			case "attribute_not_exists(pk)":
				if row != nil {
					return nil, errors.New("unexpected row")
				}
			case "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)":
				if row == nil || row["initialized"].(*types.AttributeValueMemberN).Value != "1" || row["withdrawal"].(*types.AttributeValueMemberN).Value != "1" || row["pending"].(*types.AttributeValueMemberN).Value != "0" {
					return nil, errors.New("owner state mismatch")
				}
				if _, ok := row["consent_version"].(*types.AttributeValueMemberS); !ok {
					return nil, errors.New("consent type")
				}
			case "operation_id = :operation AND requested_at = :requested":
				if row == nil || sattr(row["operation_id"]) != sattr(v[":operation"]) || sattr(row["requested_at"]) != sattr(v[":requested"]) {
					return nil, errors.New("request marker mismatch")
				}
			case "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version AND requested_at = :requested AND request_operation_id = :empty", "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version AND ledger_id = :ledger AND operation_id = :operation AND requested_at = :requested AND request_operation_id = :empty AND #previous = :previous":
				if row == nil || sattr(row["owner_id"]) != sattr(v[":owner"]) || sattr(row["kind"]) != sattr(v[":kind"]) || row["generation"].(*types.AttributeValueMemberN).Value != v[":generation"].(*types.AttributeValueMemberN).Value || sattr(row["digest"]) != sattr(v[":digest"]) || row["format_version"].(*types.AttributeValueMemberN).Value != v[":version"].(*types.AttributeValueMemberN).Value || sattr(row["requested_at"]) != sattr(v[":requested"]) || sattr(row["request_operation_id"]) != sattr(v[":empty"]) {
					return nil, errors.New("parent mismatch")
				}
				if v[":ledger"] != nil && (sattr(row["ledger_id"]) != sattr(v[":ledger"]) || sattr(row["operation_id"]) != sattr(v[":operation"]) || sattr(row["previous"]) != sattr(v[":previous"])) {
					return nil, errors.New("parent event mismatch")
				}
			case "#token = :token":
				if row == nil || sattr(row["token"]) != sattr(v[":token"]) {
					return nil, errors.New("lost lease")
				}
			case "operation_id = :request AND requested_at = :requested":
				if row == nil || sattr(row["operation_id"]) != sattr(v[":request"]) || sattr(row["requested_at"]) != sattr(v[":requested"]) {
					return nil, errors.New("request mismatch")
				}
			case "format_version = :version AND #kind = :kind AND owner_id = :owner AND requested_at = :requested AND request_operation_id = :empty AND generation >= :one AND generation < :generation AND generation = :parentGeneration AND digest = :parentDigest":
				if row == nil {
					return nil, errors.New("parent missing")
				}
				gen, ge := strconv.ParseUint(row["generation"].(*types.AttributeValueMemberN).Value, 10, 64)
				current, ce := strconv.ParseUint(v[":generation"].(*types.AttributeValueMemberN).Value, 10, 64)
				if ge != nil || ce != nil || gen < 1 || gen >= current || v[":one"].(*types.AttributeValueMemberN).Value != "1" || it.ConditionCheck.ExpressionAttributeNames["#kind"] != "kind" || row["format_version"].(*types.AttributeValueMemberN).Value != v[":version"].(*types.AttributeValueMemberN).Value || sattr(row["kind"]) != sattr(v[":kind"]) || sattr(row["owner_id"]) != sattr(v[":owner"]) || sattr(row["requested_at"]) != sattr(v[":requested"]) || sattr(row["request_operation_id"]) != sattr(v[":empty"]) || row["generation"].(*types.AttributeValueMemberN).Value != v[":parentGeneration"].(*types.AttributeValueMemberN).Value || sattr(row["digest"]) != sattr(v[":parentDigest"]) {
					return nil, errors.New("parent operation mismatch")
				}
			case "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version":
				if row == nil {
					return nil, errors.New("fence missing")
				}
				if it.ConditionCheck.ExpressionAttributeNames["#kind"] != "kind" || it.ConditionCheck.ExpressionAttributeNames["#generation"] != "generation" || sattr(row["owner_id"]) != sattr(v[":owner"]) || sattr(row["kind"]) != sattr(v[":kind"]) || row["generation"].(*types.AttributeValueMemberN).Value != v[":generation"].(*types.AttributeValueMemberN).Value || sattr(row["digest"]) != sattr(v[":digest"]) || row["format_version"].(*types.AttributeValueMemberN).Value != v[":version"].(*types.AttributeValueMemberN).Value {
					return nil, errors.New("parent fence mismatch")
				}
			case "owner_id = :owner AND #kind = :started AND policy_version = :policy AND #generation = :generation AND digest = :digest":
				if row == nil || sattr(row["owner_id"]) != sattr(v[":owner"]) || sattr(row["kind"]) != sattr(v[":started"]) || sattr(row["policy_version"]) != sattr(v[":policy"]) || row["generation"].(*types.AttributeValueMemberN).Value != v[":generation"].(*types.AttributeValueMemberN).Value || sattr(row["digest"]) != sattr(v[":digest"]) {
					return nil, errors.New("send parent mismatch")
				}
			default:
				if !strings.HasPrefix(*it.ConditionCheck.ConditionExpression, "#n0 = :v0") || row == nil {
					return nil, errors.New("unknown condition")
				}
				for key, field := range it.ConditionCheck.ExpressionAttributeNames {
					value := strings.Replace(key, "#n", ":v", 1)
					if !reflect.DeepEqual(row[field], v[value]) {
						return nil, errors.New("exact condition mismatch")
					}
				}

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
				if *it.Update.UpdateExpression == "SET #withdrawal = :one" {
					d.rows[k]["withdrawal"] = v[":one"]
				} else if *it.Update.UpdateExpression == "SET #consent = :empty" {
					d.rows[k]["consent_version"] = v[":empty"]
				} else if *it.Update.UpdateExpression == "SET #pending = #pending + :one" || *it.Update.UpdateExpression == "SET #pending = #pending - :one" {
					pending, _ := strconv.Atoi(d.rows[k]["pending"].(*types.AttributeValueMemberN).Value)
					if *it.Update.UpdateExpression == "SET #pending = #pending + :one" {
						pending++
					} else {
						pending--
					}
					d.rows[k]["pending"] = &types.AttributeValueMemberN{Value: strconv.Itoa(pending)}
				} else {
					d.rows[k]["consent_version"] = v[":policy"]
				}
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

func TestWithdrawalV2JournalBridgeFake(t *testing.T) {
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
	p := withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "withdrawal_requested", RequestedAt: "2026-11-24T15:00:00Z"}
	if err = r.prepareWithdrawalV2(ctx, p); err != nil {
		t.Fatal(err)
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{
		"HEAD#" + ledger:                {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")},
		"STATE#" + ledger + "#" + owner: {"initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("")},
	}, loseAppend: true}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	a, err := evidenceauthority.OpenForTest(ctx, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := evidencebridge.New(a, "evidence", ledger)
	if err != nil {
		t.Fatal(err)
	}
	s, err := b.AcquireWithdrawal(ctx, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err = evidenceflow.ReconcileWithdrawal(ctx, r.WithdrawalJournal(), s, owner, p.OperationID); err == nil || db.writes != 1 {
		t.Fatal("unknown response accepted")
	}
	r.db.DB.SetMaxIdleConns(0)
	if err = evidenceflow.ReconcileWithdrawal(ctx, r.WithdrawalJournal(), s, owner, p.OperationID); err != nil || db.writes != 1 {
		t.Fatalf("retry %v writes=%d", err, db.writes)
	}
	var status string
	if err = r.db.DB.QueryRowContext(ctx, `SELECT state FROM evidence_intents WHERE user_id=701 AND operation_id=$1`, p.OperationID).Scan(&status); err != nil || status != "prepared" {
		t.Fatalf("status %s: %v", status, err)
	}
	end := withdrawalV2Payload{OwnerID: owner, LedgerID: ledger, OperationID: "cccccccccccccccccccccccccccccccc", RequestOperationID: p.OperationID, Kind: "withdrawal_completed", RequestedAt: p.RequestedAt}
	if err = r.prepareWithdrawalV2(ctx, end); err != nil {
		t.Fatal(err)
	}
	journal := r.WithdrawalJournal()
	parent, err := journal.LoadWithdrawal(ctx, owner, p.OperationID)
	if err != nil || parent.Attempt == nil {
		t.Fatal("request attempt unavailable")
	}
	// Two valid events by another owner place the completion at generation 4.
	// Thus the incorrect DB parent at generation 2 is older than the completion
	// but differs from the actual external request at generation 1. Rejecting
	// solely by generation ordering must not make this regression pass.
	previous := parent.Attempt.Digest
	for _, item := range []struct{ owner, operation string }{
		{"11111111111111111111111111111111", "dddddddddddddddddddddddddddddddd"},
		{"22222222222222222222222222222222", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
	} {
		generation := uint64(2)
		if previous != parent.Attempt.Digest {
			generation = 3
		}
		e := restoreevidence.Entry{LedgerID: ledger, OwnerID: item.owner, OperationID: item.operation, Kind: "consent_granted", PolicyVersion: "v1", Generation: generation, Previous: previous}
		e.Digest = restoreevidence.Digest(e)
		eventKey := fmt.Sprintf("EVENT#%s#%020d", ledger, generation)
		opKey := "OP#" + ledger + "#" + e.OperationID
		fenceKey := "FENCED#" + ledger + "#" + e.OperationID
		db.rows[eventKey] = map[string]types.AttributeValue{"pk": sv(eventKey), "ledger_id": sv(ledger), "owner_id": sv(e.OwnerID), "operation_id": sv(e.OperationID), "related_operation_id": sv(""), "policy_version": sv(e.PolicyVersion), "kind": sv(e.Kind), "generation": nv(strconv.FormatUint(generation, 10)), "previous": sv(e.Previous), "digest": sv(e.Digest)}
		db.rows[opKey] = map[string]types.AttributeValue{"pk": sv(opKey), "owner_id": sv(e.OwnerID), "kind": sv(e.Kind), "policy_version": sv(e.PolicyVersion), "generation": nv(strconv.FormatUint(generation, 10)), "digest": sv(e.Digest)}
		db.rows[fenceKey] = map[string]types.AttributeValue{"pk": sv(fenceKey), "owner_id": sv(e.OwnerID), "kind": sv(e.Kind), "generation": nv(strconv.FormatUint(generation, 10)), "digest": sv(e.Digest), "format_version": nv("1")}
		previous = e.Digest
	}
	db.rows["HEAD#"+ledger]["generation"] = nv("3")
	db.rows["HEAD#"+ledger]["digest"] = sv(previous)
	wrongParent := *parent.Attempt
	wrongParent.Generation, wrongParent.Previous = 2, parent.Attempt.Digest
	wrongParent.Digest = restoreevidence.WithdrawalV2Digest(wrongParent)
	updateParent := func(e restoreevidence.WithdrawalV2) {
		t.Helper()
		if _, updateErr := r.db.DB.ExecContext(ctx, `UPDATE evidence_intents SET attempt_generation=$1,attempt_previous=$2,attempt_digest=$3 WHERE user_id=701 AND operation_id=$4`, int64(e.Generation), e.Previous, e.Digest, p.OperationID); updateErr != nil {
			t.Fatal(updateErr)
		}
	}
	updateParent(wrongParent)
	if err = evidenceflow.ReconcileWithdrawal(ctx, journal, s, owner, end.OperationID); err == nil || db.writes != 1 {
		t.Fatal("different DB parent allowed completion append")
	}
	updateParent(*parent.Attempt)
	if err = evidenceflow.ReconcileWithdrawal(ctx, journal, s, owner, end.OperationID); err != nil || db.writes != 2 {
		t.Fatalf("matching parent completion: %v writes=%d", err, db.writes)
	}
	updateParent(wrongParent)
	if err = evidenceflow.ReconcileWithdrawal(ctx, journal, s, owner, end.OperationID); err == nil || db.writes != 2 {
		t.Fatal("different DB parent allowed found completion")
	}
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
	authority, err := evidenceauthority.OpenForTest(ctx, db, bridgeIdentity{}, cfg)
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

func TestAdmissionV3JournalBridgeFake(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := identity.WithUser(context.Background(), 701)
	r := openReconciliationRepository(t)
	owner, err := r.activeEvidenceOwner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ledger, request, confirmation := "0123456789abcdef0123456789abcdef", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if err = r.RefreshWithdrawalBatchHealth(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := r.prepareWithdrawalV2Admission(ctx, 701, ledger, request)
	if err != nil {
		t.Fatal(err)
	}
	var prior time.Time
	if err = r.db.DB.QueryRowContext(ctx, `SELECT date_trunc('day', clock_timestamp() AT TIME ZONE 'Asia/Tokyo') AT TIME ZONE 'Asia/Tokyo' - interval '2 minutes'`).Scan(&prior); err != nil {
		t.Fatal(err)
	}
	p.RequestedAt = prior.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE evidence_intents SET request_time_utc=$1 WHERE user_id=701 AND operation_id=$2`, p.RequestedAt, request); err != nil {
		t.Fatal(err)
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	db := &bridgeDB{rows: map[string]map[string]types.AttributeValue{"HEAD#" + ledger: {"pk": sv("HEAD#" + ledger), "generation": nv("0"), "digest": sv("")}, "STATE#" + ledger + "#" + owner: {"initialized": nv("1"), "withdrawal": nv("0"), "pending": nv("0"), "consent_version": sv("")}}}
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: ledger, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	a, err := evidenceauthority.OpenForTest(ctx, db, bridgeIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := evidencebridge.New(a, "evidence", ledger)
	if err != nil {
		t.Fatal(err)
	}
	s, err := b.AcquireWithdrawal(ctx, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err = evidenceflow.ReconcileWithdrawal(ctx, r.WithdrawalJournal(), s, owner, request); err != nil {
		t.Fatal(err)
	}
	loaded, err := r.WithdrawalJournal().LoadWithdrawal(ctx, owner, request)
	if err != nil || loaded.Attempt == nil {
		t.Fatal("missing request")
	}
	if _, err = r.reserveWithdrawalAdmissionCandidate(ctx, p, *loaded.Attempt, confirmation, s); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_admission_candidates DISABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_admission_candidates SET logical_at=$1 WHERE user_id=701`, prior); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_admission_candidates ENABLE TRIGGER withdrawal_admission_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	acquisitions := 0
	writer := evidenceWriterCandidate{repo: r, acquire: func(_ context.Context, got string) (evidenceWriterSession, error) {
		acquisitions++
		if got != ledger {
			t.Fatal("wrong ledger")
		}
		return s, nil
	}}
	if writer.reconcile(identity.WithUser(context.Background(), 702), "withdrawal_admission", request) == nil || acquisitions != 0 {
		t.Fatal("another owner reached admission authority")
	}
	db.loseAppend = true
	if err = writer.reconcile(ctx, "withdrawal_admission", request); err == nil || db.writes != 2 {
		t.Fatalf("lost response should remain unknown %v %d", err, db.writes)
	}
	r.db.DB.SetMaxIdleConns(0)
	if err = writer.reconcile(ctx, "withdrawal_admission", request); err != nil || db.writes != 2 {
		t.Fatalf("retry failed/duplicated %v %d", err, db.writes)
	}
	var count int
	if err = r.db.DB.QueryRowContext(ctx, `SELECT count(*) FROM withdrawal_requests WHERE user_id=701`).Scan(&count); err != nil || count != 0 {
		t.Fatal("candidate became accepted")
	}
	if _, err = r.recordAdmissionConfirmationCandidate(ctx, owner, request, s); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_admission_confirmations DISABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_admission_confirmations SET confirmed_at=$1,eligible_at=$2 WHERE user_id=701`, prior.Add(time.Minute), admissionNextCutoff(prior)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_admission_confirmations ENABLE TRIGGER withdrawal_admission_confirmations_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.materializeWithdrawalCandidate(ctx, owner, request, s); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_materialization_candidates DISABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `UPDATE withdrawal_materialization_candidates SET materialized_at=$1,eligible_at=$2 WHERE user_id=701`, prior.Add(90*time.Second), admissionNextCutoff(prior)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.db.DB.ExecContext(ctx, `ALTER TABLE withdrawal_materialization_candidates ENABLE TRIGGER withdrawal_materialization_candidates_immutable`); err != nil {
		t.Fatal(err)
	}
	if err = r.completeWithdrawalV3Candidate(ctx, 701, admissionNextCutoff(prior)); err != nil {
		t.Fatal(err)
	}
	priorAcquisitions := acquisitions
	if writer.reconcile(identity.WithUser(context.Background(), 702), "withdrawal_completion", request) == nil || acquisitions != priorAcquisitions {
		t.Fatal("another owner reached completion authority")
	}
	db.loseAppend = true
	if err = writer.reconcile(ctx, "withdrawal_completion", request); err == nil || db.writes != 3 {
		t.Fatalf("lost completion %v writes=%d", err, db.writes)
	}
	if err = writer.reconcile(ctx, "withdrawal_completion", request); err != nil || db.writes != 3 {
		t.Fatalf("completion retry %v writes=%d", err, db.writes)
	}
}
