package restoreevidence

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestWithdrawalV2AtomicStorageAndReadback(t *testing.T) {
	ledger, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	head := Head{LedgerID: ledger}
	records := map[string]map[string]types.AttributeValue{}
	lost, calls := false, 0
	str := func(m map[string]types.AttributeValue, key string) string {
		if v, ok := m[key].(*types.AttributeValueMemberS); ok && v != nil {
			return v.Value
		}
		return ""
	}
	client := fakeDynamo{
		get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if in.ConsistentRead == nil || !*in.ConsistentRead {
				t.Fatal("read is not strongly consistent")
			}
			return &dynamodb.GetItemOutput{Item: records[str(in.Key, "pk")]}, nil
		},
		write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			calls++
			if len(in.TransactItems) < 4 || in.TransactItems[1].Put == nil || in.TransactItems[2].Put == nil {
				t.Fatal("missing event or operation")
			}
			event := in.TransactItems[1].Put.Item
			requestID := str(event, "request_operation_id")
			ownerID := str(event, "owner_id")
			u := in.TransactItems[0].Update
			if u == nil || *u.ConditionExpression != "#g = :old AND #d = :previous" || *u.UpdateExpression != "SET #g = :next, #d = :digest" || u.ExpressionAttributeNames["#g"] != "generation" || u.ExpressionAttributeNames["#d"] != "digest" || str(u.Key, "pk") != "HEAD#"+ledger {
				t.Fatal("incorrect head transaction")
			}
			next := u.ExpressionAttributeValues[":next"].(*types.AttributeValueMemberN).Value
			if next != event["generation"].(*types.AttributeValueMemberN).Value || str(u.ExpressionAttributeValues, ":digest") != str(event, "digest") {
				t.Fatal("head update does not match event")
			}
			if u == nil || u.ExpressionAttributeValues[":old"].(*types.AttributeValueMemberN).Value != fmt.Sprint(head.Generation) || str(u.ExpressionAttributeValues, ":previous") != head.Digest {
				return nil, errors.New("head conflict")
			}
			for _, item := range in.TransactItems[1:] {
				switch {
				case item.Put != nil:
					if item.Put.ConditionExpression == nil || *item.Put.ConditionExpression != "attribute_not_exists(pk)" || records[str(item.Put.Item, "pk")] != nil {
						return nil, errors.New("duplicate")
					}
				case item.ConditionCheck != nil:
					old := records[str(item.ConditionCheck.Key, "pk")]
					c := item.ConditionCheck
					switch *c.ConditionExpression {
					case "operation_id = :request AND requested_at = :requested":
						if str(c.Key, "pk") != "WITHDRAW#"+ledger+"#"+ownerID || str(c.ExpressionAttributeValues, ":request") != requestID || str(c.ExpressionAttributeValues, ":requested") != str(event, "requested_at") {
							t.Fatal("incorrect marker condition")
						}
						if old == nil || str(old, "operation_id") != str(c.ExpressionAttributeValues, ":request") || str(old, "requested_at") != str(c.ExpressionAttributeValues, ":requested") {
							return nil, errors.New("request mismatch")
						}
					case "format_version = :version AND #kind = :kind AND owner_id = :owner AND requested_at = :requested AND request_operation_id = :empty AND generation >= :one AND generation < :generation":
						if str(c.Key, "pk") != "OP#"+ledger+"#"+requestID || str(c.ExpressionAttributeValues, ":owner") != ownerID || str(c.ExpressionAttributeValues, ":kind") != "withdrawal_requested" || str(c.ExpressionAttributeValues, ":requested") != str(event, "requested_at") || c.ExpressionAttributeValues[":version"].(*types.AttributeValueMemberN).Value != "2" || c.ExpressionAttributeValues[":generation"].(*types.AttributeValueMemberN).Value != event["generation"].(*types.AttributeValueMemberN).Value {
							t.Fatal("incorrect request op condition")
						}
						var earlier uint64
						if old != nil {
							earlier, _ = strconv.ParseUint(old["generation"].(*types.AttributeValueMemberN).Value, 10, 64)
						}
						current, _ := strconv.ParseUint(c.ExpressionAttributeValues[":generation"].(*types.AttributeValueMemberN).Value, 10, 64)
						if c.ExpressionAttributeNames["#kind"] != "kind" || c.ExpressionAttributeValues[":one"].(*types.AttributeValueMemberN).Value != "1" || old == nil || str(old, "owner_id") != str(c.ExpressionAttributeValues, ":owner") || str(old, "kind") != str(c.ExpressionAttributeValues, ":kind") || str(old, "requested_at") != str(c.ExpressionAttributeValues, ":requested") || str(old, "request_operation_id") != str(c.ExpressionAttributeValues, ":empty") || old["format_version"].(*types.AttributeValueMemberN).Value != c.ExpressionAttributeValues[":version"].(*types.AttributeValueMemberN).Value || earlier < 1 || earlier >= current {
							return nil, errors.New("request op mismatch")
						}
					default:
						t.Fatal("unexpected condition")
					}
				default:
					t.Fatal("unexpected transaction item")
				}
			}
			for _, item := range in.TransactItems[1:] {
				if item.Put != nil {
					records[str(item.Put.Item, "pk")] = item.Put.Item
				}
			}
			head.Generation, _ = strconv.ParseUint(next, 10, 64)
			head.Digest = str(u.ExpressionAttributeValues, ":digest")
			if lost {
				lost = false
				return nil, errors.New("response lost")
			}
			return &dynamodb.TransactWriteItemsOutput{}, nil
		},
	}
	s := DynamoStore{Client: client, Table: "fixture", LedgerID: ledger}
	e := WithdrawalV2{Version: 2, LedgerID: ledger, Generation: 1, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z"}
	e.Digest = WithdrawalV2Digest(e)
	if absent, found, err := s.LookupWithdrawalV2(context.Background(), e, nil); err != nil || !absent || found {
		t.Fatal("empty operation was not absent")
	}
	lost = true
	if err := s.appendWithdrawalV2(context.Background(), head, e); !errors.Is(err, ErrUnknown) {
		t.Fatalf("lost response: %v", err)
	}
	if err := s.confirmWithdrawalV2Raw(context.Background(), e); err != nil {
		t.Fatalf("readback: %v", err)
	}
	if err := s.ConfirmWithdrawalV2(context.Background(), e); !errors.Is(err, ErrUnknown) {
		t.Fatal("unfenced request confirmed")
	}
	fenceKey := "FENCED#" + ledger + "#" + e.OperationID
	records[fenceKey] = fenceMarker(s, owner, e.OperationID, e.Kind, e.Generation, e.Digest, 2).Item
	if err := s.ConfirmWithdrawalV2(context.Background(), e); err != nil {
		t.Fatalf("fenced request: %v", err)
	}
	if absent, found, err := s.LookupWithdrawalV2(context.Background(), e, &e); err != nil || absent || !found {
		t.Fatal("exact fenced operation not found")
	}
	if _, _, err := s.LookupWithdrawalV2(context.Background(), e, nil); err == nil {
		t.Fatal("found without fixed attempt")
	}
	badAttempt := e
	badAttempt.Digest = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, _, err := s.LookupWithdrawalV2(context.Background(), e, &badAttempt); err == nil {
		t.Fatal("mismatched first receipt accepted")
	}
	markerKey := "WITHDRAW#" + ledger + "#" + owner
	marker := records[markerKey]
	delete(records, markerKey)
	if err := s.confirmWithdrawalV2Raw(context.Background(), e); !errors.Is(err, ErrUnknown) {
		t.Fatal("missing request marker accepted")
	}
	if _, _, err := s.LookupWithdrawalV2(context.Background(), e, &e); err == nil {
		t.Fatal("incomplete fenced receipt accepted")
	}
	records[markerKey] = marker
	if err := s.appendWithdrawalV2(context.Background(), Head{LedgerID: ledger}, e); !errors.Is(err, ErrUnknown) {
		t.Fatal("retry accepted")
	}
	wrong := e
	wrong.Generation = 2
	wrong.Previous = head.Digest
	wrong.OperationID = "cccccccccccccccccccccccccccccccc"
	wrong.Digest = WithdrawalV2Digest(wrong)
	if err := s.appendWithdrawalV2(context.Background(), head, wrong); !errors.Is(err, ErrUnknown) {
		t.Fatal("duplicate owner accepted")
	}
	wrong.RequestedAt = "2026-11-29T05:00:00Z"
	wrong.Digest = WithdrawalV2Digest(wrong)
	if err := s.appendWithdrawalV2(context.Background(), head, wrong); !errors.Is(err, ErrUnknown) {
		t.Fatal("duplicate owner with different timestamp accepted")
	}
	done := WithdrawalV2{Version: 2, LedgerID: ledger, Generation: 2, OwnerID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", OperationID: "dddddddddddddddddddddddddddddddd", RequestOperationID: e.OperationID, Kind: "withdrawal_completed", RequestedAt: e.RequestedAt, Previous: head.Digest}
	done.Digest = WithdrawalV2Digest(done)
	if err := s.appendWithdrawalV2(context.Background(), head, done); !errors.Is(err, ErrUnknown) {
		t.Fatal("other owner accepted")
	}
	done.OwnerID = owner
	done.Digest = WithdrawalV2Digest(done)
	delete(records, markerKey)
	if err := s.appendWithdrawalV2(context.Background(), head, done); !errors.Is(err, ErrUnknown) {
		t.Fatal("completion without request marker accepted")
	}
	records[markerKey] = marker
	requestKey := "OP#" + ledger + "#" + e.OperationID
	request := records[requestKey]
	delete(records, requestKey)
	if err := s.appendWithdrawalV2(context.Background(), head, done); !errors.Is(err, ErrUnknown) {
		t.Fatal("orphan marker accepted")
	}
	records[requestKey] = request
	request["owner_id"] = stringValue("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err := s.appendWithdrawalV2(context.Background(), head, done); !errors.Is(err, ErrUnknown) {
		t.Fatal("request with mismatched owner accepted")
	}
	request["owner_id"] = stringValue(owner)
	request["generation"] = numberValue(0)
	if err := s.appendWithdrawalV2(context.Background(), head, done); !errors.Is(err, ErrUnknown) {
		t.Fatal("zero request generation accepted")
	}
	request["generation"] = numberValue(1)
	request["request_operation_id"] = stringValue("cccccccccccccccccccccccccccccccc")
	if err := s.appendWithdrawalV2(context.Background(), head, done); !errors.Is(err, ErrUnknown) {
		t.Fatal("nonempty request reference accepted")
	}
	request["request_operation_id"] = stringValue("")
	if err := s.appendWithdrawalV2(context.Background(), head, done); err != nil {
		t.Fatalf("completion: %v", err)
	}
	if err := s.confirmWithdrawalV2Raw(context.Background(), done); err != nil {
		t.Fatalf("completion readback: %v", err)
	}
	if err := s.ConfirmWithdrawalV2(context.Background(), done); !errors.Is(err, ErrUnknown) {
		t.Fatal("unfenced completion confirmed")
	}
	doneFenceKey := "FENCED#" + ledger + "#" + done.OperationID
	records[doneFenceKey] = fenceMarker(s, owner, done.OperationID, done.Kind, done.Generation, done.Digest, 2).Item
	if err := s.ConfirmWithdrawalV2(context.Background(), done); err != nil {
		t.Fatalf("fenced completion: %v", err)
	}
	finishKey := "FINISH#" + ledger + "#" + e.OperationID
	finish := records[finishKey]
	delete(records, finishKey)
	if err := s.confirmWithdrawalV2Raw(context.Background(), done); !errors.Is(err, ErrUnknown) {
		t.Fatal("missing completion marker accepted")
	}
	records[finishKey] = finish
	finish["operation_id"] = stringValue("cccccccccccccccccccccccccccccccc")
	if err := s.confirmWithdrawalV2Raw(context.Background(), done); !errors.Is(err, ErrUnknown) {
		t.Fatal("mismatched completion marker accepted")
	}
	finish["operation_id"] = stringValue(done.OperationID)
	repeat := done
	repeat.OperationID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	repeat.Generation = 3
	repeat.Previous = head.Digest
	repeat.Digest = WithdrawalV2Digest(repeat)
	if err := s.appendWithdrawalV2(context.Background(), head, repeat); !errors.Is(err, ErrUnknown) {
		t.Fatal("duplicate completion accepted")
	}
	if calls != 12 || head.Generation != 2 {
		t.Fatalf("calls %d head %d", calls, head.Generation)
	}
}

func TestWithdrawalV2RejectsInvalidAndUnknown(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	e := WithdrawalV2{Version: 2, LedgerID: id, Generation: 1, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z"}
	e.Digest = WithdrawalV2Digest(e)
	calls := 0
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: fakeDynamo{write: func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		calls++
		return nil, nil
	}, get: func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) { return nil, nil }}}
	for _, edit := range []func(*WithdrawalV2){func(x *WithdrawalV2) { x.Version = 3 }, func(x *WithdrawalV2) { x.RequestedAt = "2026-11-29T10:02:03+09:00" }, func(x *WithdrawalV2) { x.Kind = "withdrawal_completed" }, func(x *WithdrawalV2) { x.OwnerID = "wrong" }} {
		bad := e
		edit(&bad)
		bad.Digest = WithdrawalV2Digest(bad)
		if err := s.appendWithdrawalV2(context.Background(), Head{LedgerID: id}, bad); !errors.Is(err, ErrUnknown) {
			t.Fatal("invalid input accepted")
		}
	}
	if calls != 0 {
		t.Fatal("invalid input reached DynamoDB")
	}
	if err := s.confirmWithdrawalV2Raw(context.Background(), e); !errors.Is(err, ErrUnknown) {
		t.Fatal("missing receipt accepted")
	}
	if err := s.appendWithdrawalV2(context.Background(), Head{LedgerID: id}, e); !errors.Is(err, ErrUnknown) || calls != 1 {
		t.Fatal("unknown transaction accepted")
	}
}
