package restoreevidence

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestLegacyReceiptNeverConfirmsWithoutFence(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	e := Entry{LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "consent_granted", PolicyVersion: "v1", Generation: 1}
	e.Digest = Digest(e)
	opKey := "OP#" + id + "#" + e.OperationID
	eventKey := "EVENT#" + id + "#00000000000000000001"
	fenceKey := "FENCED#" + id + "#" + e.OperationID
	rows := map[string]map[string]types.AttributeValue{
		opKey:    {"pk": stringValue(opKey), "owner_id": stringValue(owner), "kind": stringValue(e.Kind), "policy_version": stringValue(e.PolicyVersion), "generation": numberValue(1), "digest": stringValue(e.Digest)},
		eventKey: {"pk": stringValue(eventKey), "ledger_id": stringValue(id), "owner_id": stringValue(owner), "operation_id": stringValue(e.OperationID), "related_operation_id": stringValue(""), "policy_version": stringValue(e.PolicyVersion), "kind": stringValue(e.Kind), "generation": numberValue(1), "previous": stringValue(""), "digest": stringValue(e.Digest)},
	}
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		if in.ConsistentRead == nil || !*in.ConsistentRead {
			t.Fatal("weak read")
		}
		return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}}}
	for _, withState := range []bool{false, true} {
		if withState {
			rows["STATE#"+id+"#"+owner] = map[string]types.AttributeValue{"initialized": numberValue(1)}
		}
		if _, err := s.ConfirmOperation(context.Background(), e); !errors.Is(err, ErrUnknown) {
			t.Fatal("legacy confirmed")
		}
		if state, _, err := s.LookupOperation(context.Background(), e); state != LookupUnknown || !errors.Is(err, ErrUnknown) {
			t.Fatal("legacy found")
		}
	}
	rows[fenceKey] = fenceMarker(s, owner, e.OperationID, e.Kind, e.Generation, e.Digest, 1).Item
	if _, err := s.ConfirmOperation(context.Background(), e); err != nil {
		t.Fatalf("fenced confirm %v", err)
	}
	if state, _, err := s.LookupOperation(context.Background(), e); state != LookupFound || err != nil {
		t.Fatalf("fenced lookup %v %v", state, err)
	}
	rows[fenceKey]["owner_id"] = stringValue("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if _, err := s.ConfirmOperation(context.Background(), e); !errors.Is(err, ErrUnknown) {
		t.Fatal("mismatched fence accepted")
	}
}

func TestLegacyWithdrawalCannotBeConfirmedEvenWithFence(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	e := Entry{LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", Generation: 1}
	e.Digest = Digest(e)
	opKey := "OP#" + id + "#" + e.OperationID
	eventKey := "EVENT#" + id + "#00000000000000000001"
	fenceKey := "FENCED#" + id + "#" + e.OperationID
	rows := map[string]map[string]types.AttributeValue{
		opKey:    {"pk": stringValue(opKey), "owner_id": stringValue(owner), "kind": stringValue(e.Kind), "policy_version": stringValue(""), "generation": numberValue(1), "digest": stringValue(e.Digest)},
		eventKey: {"pk": stringValue(eventKey), "ledger_id": stringValue(id), "owner_id": stringValue(owner), "operation_id": stringValue(e.OperationID), "related_operation_id": stringValue(""), "policy_version": stringValue(""), "kind": stringValue(e.Kind), "generation": numberValue(1), "previous": stringValue(""), "digest": stringValue(e.Digest)},
	}
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}}}
	rows[fenceKey] = fenceMarker(s, owner, e.OperationID, e.Kind, e.Generation, e.Digest, 1).Item
	if _, err := s.ConfirmOperation(context.Background(), e); !errors.Is(err, ErrUnknown) {
		t.Fatal("legacy withdrawal confirmed")
	}
	if state, _, err := s.LookupOperation(context.Background(), e); state != LookupUnknown || !errors.Is(err, ErrUnknown) {
		t.Fatal("legacy withdrawal found")
	}
}

func TestCompletionRejectsUnfencedStartAndRechecksFence(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	start := Entry{LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "send_started", PolicyVersion: "v1", Generation: 1}
	start.Digest = Digest(start)
	opKey := "OP#" + id + "#" + start.OperationID
	eventKey := "EVENT#" + id + "#00000000000000000001"
	fenceKey := "FENCED#" + id + "#" + start.OperationID
	rows := map[string]map[string]types.AttributeValue{
		opKey:    {"pk": stringValue(opKey), "owner_id": stringValue(owner), "kind": stringValue(start.Kind), "policy_version": stringValue(start.PolicyVersion), "generation": numberValue(1), "digest": stringValue(start.Digest)},
		eventKey: {"pk": stringValue(eventKey), "ledger_id": stringValue(id), "owner_id": stringValue(owner), "operation_id": stringValue(start.OperationID), "related_operation_id": stringValue(""), "policy_version": stringValue(start.PolicyVersion), "kind": stringValue(start.Kind), "generation": numberValue(1), "previous": stringValue(""), "digest": stringValue(start.Digest)},
	}
	writes := 0
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		writes++
		c := in.TransactItems[len(in.TransactItems)-1].ConditionCheck
		if c == nil || c.Key["pk"].(*types.AttributeValueMemberS).Value != fenceKey || *c.ConditionExpression != "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version" || c.ExpressionAttributeValues[":digest"].(*types.AttributeValueMemberS).Value != start.Digest {
			t.Fatal("missing exact parent fence")
		}
		return nil, errors.New("fence changed before transaction")
	}}}
	done := Entry{LedgerID: id, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RelatedOperationID: start.OperationID, Kind: "send_completed", PolicyVersion: "v1", Generation: 2, Previous: start.Digest}
	done.Digest = Digest(done)
	if err := s.AppendOwnerFenced(context.Background(), Head{LedgerID: id, Generation: 1, Digest: start.Digest}, done); !errors.Is(err, ErrUnknown) || writes != 0 {
		t.Fatal("unfenced legacy start accepted")
	}
	rows[fenceKey] = fenceMarker(s, owner, start.OperationID, start.Kind, start.Generation, start.Digest, 1).Item
	if err := s.AppendOwnerFenced(context.Background(), Head{LedgerID: id, Generation: 1, Digest: start.Digest}, done); !errors.Is(err, ErrUnknown) || writes != 1 {
		t.Fatal("changed parent fence accepted")
	}
}

func TestWithdrawalCompletionRequiresFencedRequest(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	start := WithdrawalV2{Version: 2, LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z", Generation: 1}
	start.Digest = WithdrawalV2Digest(start)
	opKey := "OP#" + id + "#" + start.OperationID
	eventKey := "EVENT#" + id + "#00000000000000000001"
	markerKey := "WITHDRAW#" + id + "#" + owner
	fenceKey := "FENCED#" + id + "#" + start.OperationID
	rows := map[string]map[string]types.AttributeValue{
		opKey:     {"pk": stringValue(opKey), "owner_id": stringValue(owner), "kind": stringValue(start.Kind), "request_operation_id": stringValue(""), "requested_at": stringValue(start.RequestedAt), "generation": numberValue(1), "digest": stringValue(start.Digest), "format_version": numberValue(2)},
		eventKey:  {"pk": stringValue(eventKey), "ledger_id": stringValue(id), "owner_id": stringValue(owner), "operation_id": stringValue(start.OperationID), "request_operation_id": stringValue(""), "requested_at": stringValue(start.RequestedAt), "kind": stringValue(start.Kind), "generation": numberValue(1), "previous": stringValue(""), "digest": stringValue(start.Digest), "format_version": numberValue(2)},
		markerKey: {"pk": stringValue(markerKey), "operation_id": stringValue(start.OperationID), "requested_at": stringValue(start.RequestedAt)},
	}
	writes := 0
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		writes++
		c := in.TransactItems[len(in.TransactItems)-1].ConditionCheck
		if c == nil || c.Key["pk"].(*types.AttributeValueMemberS).Value != fenceKey || c.ExpressionAttributeValues[":digest"].(*types.AttributeValueMemberS).Value != start.Digest {
			t.Fatal("missing parent fence condition")
		}
		return nil, errors.New("fence changed")
	}}}
	done := WithdrawalV2{Version: 2, LedgerID: id, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RequestOperationID: start.OperationID, Kind: "withdrawal_completed", RequestedAt: start.RequestedAt, Generation: 2, Previous: start.Digest}
	done.Digest = WithdrawalV2Digest(done)
	if err := s.AppendWithdrawalV2OwnerFenced(context.Background(), Head{LedgerID: id, Generation: 1, Digest: start.Digest}, done); !errors.Is(err, ErrUnknown) || writes != 0 {
		t.Fatal("unfenced request accepted")
	}
	rows[fenceKey] = fenceMarker(s, owner, start.OperationID, start.Kind, start.Generation, start.Digest, 2).Item
	wrong := done
	wrong.Previous = Digest(Entry{LedgerID: id, OwnerID: owner, OperationID: "cccccccccccccccccccccccccccccccc", Kind: "send_started", PolicyVersion: "v1", Generation: 1})
	wrong.Digest = WithdrawalV2Digest(wrong)
	if err := s.AppendWithdrawalV2OwnerFenced(context.Background(), Head{LedgerID: id, Generation: 1, Digest: wrong.Previous}, wrong); !errors.Is(err, ErrUnknown) || writes != 0 {
		t.Fatal("adjacent completion with unrelated head submitted")
	}
	if err := s.AppendWithdrawalV2OwnerFenced(context.Background(), Head{LedgerID: id, Generation: 1, Digest: start.Digest}, done); !errors.Is(err, ErrUnknown) || writes != 1 {
		t.Fatal("changed request fence accepted")
	}
}
