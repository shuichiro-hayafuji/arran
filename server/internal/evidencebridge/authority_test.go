//go:build evidence_test

package evidencebridge

import (
	"context"
	"errors"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceflow"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
	"strings"
	"testing"
)

type stubIdentity struct{}

func (stubIdentity) GetCallerIdentity(context.Context, *sts.GetCallerIdentityInput, ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	a := "123456789012"
	arn := "arn:aws:iam::123456789012:user/fixture"
	return &sts.GetCallerIdentityOutput{Account: &a, Arn: &arn}, nil
}

type stubDB struct {
	token          string
	rows           map[string]map[string]types.AttributeValue
	fail           bool
	advanceOnState bool
}

func (*stubDB) DescribeTable(context.Context, *dynamodb.DescribeTableInput, ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	arn := "arn:aws:dynamodb:ap-northeast-1:123456789012:table/evidence"
	id := "fixture-id"
	return &dynamodb.DescribeTableOutput{Table: &types.TableDescription{TableArn: &arn, TableId: &id, TableStatus: types.TableStatusActive}}, nil
}
func (d *stubDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if d.fail {
		return nil, errors.New("read failed")
	}
	pk := in.Key["pk"].(*types.AttributeValueMemberS).Value
	if d.advanceOnState && strings.HasPrefix(pk, "STATE#") {
		d.rows["HEAD#0123456789abcdef0123456789abcdef"]["generation"] = &types.AttributeValueMemberN{Value: "2"}
		d.rows["HEAD#0123456789abcdef0123456789abcdef"]["digest"] = &types.AttributeValueMemberS{Value: strings.Repeat("f", 64)}
	}
	if pk == "LEASE#0123456789abcdef0123456789abcdef" {
		return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"token": &types.AttributeValueMemberS{Value: d.token}}}, nil
	}
	return &dynamodb.GetItemOutput{Item: d.rows[pk]}, nil
}
func (d *stubDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if in.TransactItems[0].Put != nil {
		d.token = in.TransactItems[0].Put.Item["token"].(*types.AttributeValueMemberS).Value
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}
	if len(in.TransactItems) != 7 || in.TransactItems[3].ConditionCheck == nil || in.TransactItems[4].Put == nil || in.TransactItems[5].Update == nil || in.TransactItems[6].ConditionCheck == nil {
		return nil, errors.New("missing state or lease")
	}
	guard := in.TransactItems[3].ConditionCheck
	if *guard.ConditionExpression != "attribute_not_exists(pk)" || d.rows[guard.Key["pk"].(*types.AttributeValueMemberS).Value] != nil {
		return nil, errors.New("revoked")
	}
	u := in.TransactItems[5].Update
	k := u.Key["pk"].(*types.AttributeValueMemberS).Value
	if d.rows[k] == nil {
		return nil, errors.New("unknown owner state")
	}
	if *u.ConditionExpression != "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #pending = :zero" || *u.UpdateExpression != "SET #consent = :policy" {
		return nil, errors.New("incorrect owner condition")
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}
func TestBridgeBindsTableLedgerAndSession(t *testing.T) {
	ctx := context.Background()
	id := "0123456789abcdef0123456789abcdef"
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: id, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	db := &stubDB{}
	authority, err := evidenceauthority.OpenForTest(ctx, db, stubIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(authority, "other", id); err == nil {
		t.Fatal("other table accepted")
	}
	b, err := New(authority, "evidence", id)
	if err != nil {
		t.Fatal(err)
	}
	expected := restoreevidence.Entry{LedgerID: id, OwnerID: "fedcba9876543210fedcba9876543210", OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "consent_granted", PolicyVersion: "v1"}
	wrong := expected
	wrong.LedgerID = "11111111111111111111111111111111"
	if _, err := b.Acquire(ctx, wrong); err == nil {
		t.Fatal("other ledger accepted")
	}
	lease, err := b.Acquire(ctx, expected)
	if err != nil {
		t.Fatal(err)
	}
	if state, _, err := b.Lookup(ctx, lease, expected); err != nil || state != evidenceflow.Absent {
		t.Fatalf("empty operation lookup: %v %v", state, err)
	}
	db.fail = true
	if state, _, err := b.Lookup(ctx, lease, expected); err == nil || state != evidenceflow.Unknown {
		t.Fatal("read failure not unknown")
	}
	db.fail = false
	stored := expected
	stored.Generation = 1
	stored.Digest = restoreevidence.Digest(stored)
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	db.rows = map[string]map[string]types.AttributeValue{
		"OP#" + id + "#" + stored.OperationID:   {"pk": sv("OP#" + id + "#" + stored.OperationID), "owner_id": sv(stored.OwnerID), "kind": sv(stored.Kind), "policy_version": sv("v1"), "generation": &types.AttributeValueMemberN{Value: "1"}, "digest": sv(stored.Digest)},
		"EVENT#" + id + "#00000000000000000001": {"pk": sv("EVENT#" + id + "#00000000000000000001"), "ledger_id": sv(id), "owner_id": sv(stored.OwnerID), "operation_id": sv(stored.OperationID), "related_operation_id": sv(""), "policy_version": sv("v1"), "kind": sv(stored.Kind), "generation": &types.AttributeValueMemberN{Value: "1"}, "previous": sv(""), "digest": sv(stored.Digest)},
	}
	if state, _, err := b.Lookup(ctx, lease, expected); err == nil || state != evidenceflow.Unknown {
		t.Fatal("legacy receipt accepted without owner fence")
	}
	db.rows["STATE#"+id+"#"+expected.OwnerID] = map[string]types.AttributeValue{"initialized": &types.AttributeValueMemberN{Value: "1"}}
	if state, _, err := b.Lookup(ctx, lease, expected); err == nil || state != evidenceflow.Unknown {
		t.Fatal("legacy receipt accepted with owner state present")
	}
	if _, err := lease.ConfirmOperation(ctx, expected); err == nil {
		t.Fatal("legacy receipt confirmed without fence")
	}
	fenceKey := "FENCED#" + id + "#" + stored.OperationID
	db.rows[fenceKey] = map[string]types.AttributeValue{"pk": sv(fenceKey), "owner_id": sv(stored.OwnerID), "kind": sv(stored.Kind), "digest": sv(stored.Digest), "generation": &types.AttributeValueMemberN{Value: "1"}, "format_version": &types.AttributeValueMemberN{Value: "1"}}
	if state, _, err := b.Lookup(ctx, lease, expected); err == nil || state != evidenceflow.Unknown {
		t.Fatal("missing head accepted")
	}
	headKey := "HEAD#" + id
	db.rows[headKey] = map[string]types.AttributeValue{"pk": sv(headKey), "generation": &types.AttributeValueMemberN{Value: "1"}, "digest": sv(stored.Digest)}
	if state, got, err := b.Lookup(ctx, lease, expected); err != nil || state != evidenceflow.Found || got != stored {
		t.Fatal("found receipt not propagated")
	}
	db.rows[headKey]["digest"] = sv("ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff")
	if state, _, err := b.Lookup(ctx, lease, expected); err == nil || state != evidenceflow.Unknown {
		t.Fatal("mismatched head accepted")
	}
	if _, err := lease.ConfirmOperation(ctx, expected); err == nil {
		t.Fatal("mismatched head confirmed")
	}
	other, _ := New(authority, "evidence", id)
	if _, _, err := other.Lookup(ctx, lease, expected); err == nil {
		t.Fatal("other bridge used session")
	}
}

func TestWithdrawalSessionBindsLedgerAndReportsAbsent(t *testing.T) {
	ctx := context.Background()
	id := "0123456789abcdef0123456789abcdef"
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: id, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	db := &stubDB{}
	authority, err := evidenceauthority.OpenForTest(ctx, db, stubIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(authority, "evidence", id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.AcquireWithdrawal(ctx, "11111111111111111111111111111111"); err == nil {
		t.Fatal("other ledger accepted")
	}
	s, err := b.AcquireWithdrawal(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.WithdrawalV2{Version: 2, LedgerID: id, OwnerID: "fedcba9876543210fedcba9876543210", OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z"}
	if state, err := s.LookupWithdrawal(ctx, e, nil); err != nil || state != evidenceflow.Absent {
		t.Fatalf("missing operation: %v %v", state, err)
	}
	db.fail = true
	if state, err := s.LookupWithdrawal(ctx, e, nil); err == nil || state != evidenceflow.Unknown {
		t.Fatal("failed read treated as absent")
	}
}

func TestBridgeAppendRequiresOwnerState(t *testing.T) {
	ctx := context.Background()
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: id, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	db := &stubDB{rows: map[string]map[string]types.AttributeValue{}}
	a, err := evidenceauthority.OpenForTest(ctx, db, stubIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(a, "evidence", id)
	if err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.Entry{LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "consent_granted", PolicyVersion: "v1", Generation: 1}
	e.Digest = restoreevidence.Digest(e)
	l, err := b.Acquire(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Append(ctx, l, restoreevidence.Head{LedgerID: id}, e); err == nil {
		t.Fatal("missing owner state accepted")
	}
	db.rows["STATE#"+id+"#"+owner] = map[string]types.AttributeValue{"initialized": &types.AttributeValueMemberN{Value: "1"}, "withdrawal": &types.AttributeValueMemberN{Value: "0"}, "pending": &types.AttributeValueMemberN{Value: "0"}, "consent_version": &types.AttributeValueMemberS{Value: ""}}
	if err := b.Append(ctx, l, restoreevidence.Head{LedgerID: id}, e); err != nil {
		t.Fatalf("known owner state rejected: %v", err)
	}
}

func TestConsentDrainChecksEventAndStableHead(t *testing.T) {
	ctx := context.Background()
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	cfg := evidenceauthority.Config{Account: "123456789012", Region: "ap-northeast-1", Table: "evidence", TableID: "fixture-id", LedgerID: id, PrincipalARN: "arn:aws:iam::123456789012:user/fixture"}
	db := &stubDB{}
	authority, err := evidenceauthority.OpenForTest(ctx, db, stubIdentity{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(authority, "evidence", id)
	if err != nil {
		t.Fatal(err)
	}
	e := restoreevidence.Entry{LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "consent_withdrawn", PolicyVersion: "v1", Generation: 1}
	e.Digest = restoreevidence.Digest(e)
	lease, err := b.Acquire(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	sv := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	nv := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	op := "OP#" + id + "#" + e.OperationID
	event := "EVENT#" + id + "#00000000000000000001"
	fence := "FENCED#" + id + "#" + e.OperationID
	state := "STATE#" + id + "#" + owner
	head := "HEAD#" + id
	db.rows = map[string]map[string]types.AttributeValue{head: {"pk": sv(head), "generation": nv("1"), "digest": sv(e.Digest)}, op: {"pk": sv(op), "owner_id": sv(owner), "kind": sv(e.Kind), "policy_version": sv("v1"), "generation": nv("1"), "digest": sv(e.Digest)}, event: {"pk": sv(event), "ledger_id": sv(id), "owner_id": sv(owner), "operation_id": sv(e.OperationID), "related_operation_id": sv(""), "policy_version": sv("v1"), "kind": sv(e.Kind), "generation": nv("1"), "previous": sv(""), "digest": sv(e.Digest)}, fence: {"pk": sv(fence), "owner_id": sv(owner), "kind": sv(e.Kind), "digest": sv(e.Digest), "generation": nv("1"), "format_version": nv("1")}, state: {"pk": sv(state), "initialized": nv("1"), "withdrawal": nv("1"), "pending": nv("0"), "consent_version": sv("")}}
	if done, err := b.ConfirmConsentDrain(ctx, lease, e); err != nil || !done {
		t.Fatal("valid drain", err)
	}
	saved := db.rows[op]
	delete(db.rows, op)
	if _, err = b.ConfirmConsentDrain(ctx, lease, e); err == nil {
		t.Fatal("missing operation accepted")
	}
	db.rows[op] = saved
	wrong := e
	wrong.OwnerID = "11111111111111111111111111111111"
	wrong.Digest = restoreevidence.Digest(wrong)
	if _, err = b.ConfirmConsentDrain(ctx, lease, wrong); err == nil {
		t.Fatal("other owner accepted")
	}
	wrong = e
	wrong.Generation = 2
	wrong.Previous = e.Digest
	wrong.Digest = restoreevidence.Digest(wrong)
	if _, err = b.ConfirmConsentDrain(ctx, lease, wrong); err == nil {
		t.Fatal("wrong generation accepted")
	}
	db.advanceOnState = true
	if _, err = b.ConfirmConsentDrain(ctx, lease, e); err == nil {
		t.Fatal("changed head accepted")
	}
}
