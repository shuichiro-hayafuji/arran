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
	"testing"
)

type stubIdentity struct{}

func (stubIdentity) GetCallerIdentity(context.Context, *sts.GetCallerIdentityInput, ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	a := "123456789012"
	arn := "arn:aws:iam::123456789012:user/fixture"
	return &sts.GetCallerIdentityOutput{Account: &a, Arn: &arn}, nil
}

type stubDB struct {
	token string
	rows  map[string]map[string]types.AttributeValue
	fail  bool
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
	if len(in.TransactItems) != 6 || in.TransactItems[3].Put == nil || in.TransactItems[4].Update == nil || in.TransactItems[5].ConditionCheck == nil {
		return nil, errors.New("missing state or lease")
	}
	u := in.TransactItems[4].Update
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
	authority, err := evidenceauthority.Open(ctx, db, stubIdentity{}, cfg)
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
	if state, got, err := b.Lookup(ctx, lease, expected); err != nil || state != evidenceflow.Found || got != stored {
		t.Fatal("found receipt not propagated")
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
	authority, err := evidenceauthority.Open(ctx, db, stubIdentity{}, cfg)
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
	a, err := evidenceauthority.Open(ctx, db, stubIdentity{}, cfg)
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
