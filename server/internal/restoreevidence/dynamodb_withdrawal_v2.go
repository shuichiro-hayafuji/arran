package restoreevidence

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// appendWithdrawalV2 is an unconnected storage candidate. Caller must fence all
// writers and establish table identity independently. Success is not consent,
// withdrawal acceptance, or permission to restore a database.
func (s DynamoStore) appendWithdrawalV2(ctx context.Context, expected Head, e WithdrawalV2) error {
	if !s.valid() || !validWithdrawalV2(e) || expected.LedgerID != s.LedgerID || e.LedgerID != s.LedgerID || expected.Generation == ^uint64(0) || e.Generation != expected.Generation+1 || e.Previous != expected.Digest || (expected.Generation == 0 && expected.Digest != "") || (expected.Generation > 0 && !validDigest(expected.Digest)) {
		return ErrUnknown
	}
	conditionHead := "#g = :old AND #d = :previous"
	conditionAbsent := "attribute_not_exists(pk)"
	update := "SET #g = :next, #d = :digest"
	requestKey := "WITHDRAW#" + s.LedgerID + "#" + e.OwnerID
	eventKey := fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, e.Generation)
	items := []types.TransactWriteItem{
		{Update: &types.Update{TableName: &s.Table, Key: pk(s.headKey()), ConditionExpression: &conditionHead, UpdateExpression: &update, ExpressionAttributeNames: map[string]string{"#g": "generation", "#d": "digest"}, ExpressionAttributeValues: map[string]types.AttributeValue{":old": numberValue(expected.Generation), ":previous": stringValue(expected.Digest), ":next": numberValue(e.Generation), ":digest": stringValue(e.Digest)}}},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &conditionAbsent, Item: map[string]types.AttributeValue{"pk": stringValue(eventKey), "format_version": numberValue(2), "ledger_id": stringValue(e.LedgerID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "request_operation_id": stringValue(e.RequestOperationID), "kind": stringValue(e.Kind), "requested_at": stringValue(e.RequestedAt), "generation": numberValue(e.Generation), "previous": stringValue(e.Previous), "digest": stringValue(e.Digest)}}},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &conditionAbsent, Item: map[string]types.AttributeValue{"pk": stringValue("OP#" + s.LedgerID + "#" + e.OperationID), "format_version": numberValue(2), "owner_id": stringValue(e.OwnerID), "kind": stringValue(e.Kind), "request_operation_id": stringValue(e.RequestOperationID), "requested_at": stringValue(e.RequestedAt), "generation": numberValue(e.Generation), "digest": stringValue(e.Digest)}}},
	}
	if e.Kind == "withdrawal_requested" {
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: &s.Table, ConditionExpression: &conditionAbsent, Item: map[string]types.AttributeValue{"pk": stringValue(requestKey), "operation_id": stringValue(e.OperationID), "requested_at": stringValue(e.RequestedAt)}}})
	} else {
		conditionRequest := "operation_id = :request AND requested_at = :requested"
		conditionOp := "format_version = :version AND #kind = :kind AND owner_id = :owner AND requested_at = :requested AND request_operation_id = :empty AND generation >= :one AND generation < :generation"
		opNames := map[string]string{"#kind": "kind"}
		opValues := map[string]types.AttributeValue{":version": numberValue(2), ":kind": stringValue("withdrawal_requested"), ":owner": stringValue(e.OwnerID), ":requested": stringValue(e.RequestedAt), ":empty": stringValue(""), ":one": numberValue(1), ":generation": numberValue(e.Generation)}
		if s.related != nil {
			conditionOp += " AND generation = :parentGeneration AND digest = :parentDigest"
			opValues[":parentGeneration"] = numberValue(s.related.generation)
			opValues[":parentDigest"] = stringValue(s.related.digest)
		}
		items = append(items,
			types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk(requestKey), ConditionExpression: &conditionRequest, ExpressionAttributeValues: map[string]types.AttributeValue{":request": stringValue(e.RequestOperationID), ":requested": stringValue(e.RequestedAt)}}},
			types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + e.RequestOperationID), ConditionExpression: &conditionOp, ExpressionAttributeNames: opNames, ExpressionAttributeValues: opValues}},
			types.TransactWriteItem{Put: &types.Put{TableName: &s.Table, ConditionExpression: &conditionAbsent, Item: map[string]types.AttributeValue{"pk": stringValue("FINISH#" + s.LedgerID + "#" + e.RequestOperationID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID)}}})
	}
	out, err := s.Client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if err != nil || out == nil {
		return ErrUnknown
	}
	return nil
}

func validWithdrawalV2(e WithdrawalV2) bool {
	if e.Version != 2 || e.Generation == 0 || !validID(e.LedgerID) || !validID(e.OwnerID) || !validID(e.OperationID) || !validDigest(e.Digest) || WithdrawalV2Digest(e) != e.Digest || (e.Generation == 1 && e.Previous != "") || (e.Generation > 1 && !validDigest(e.Previous)) {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, e.RequestedAt)
	if err != nil || t.IsZero() || t.Location() != time.UTC || t.Format(time.RFC3339Nano) != e.RequestedAt {
		return false
	}
	switch e.Kind {
	case "withdrawal_requested":
		return e.RequestOperationID == ""
	case "withdrawal_completed":
		return e.Generation > 1 && validID(e.RequestOperationID) && e.RequestOperationID != e.OperationID
	default:
		return false
	}
}

// LookupWithdrawalV2 distinguishes a successfully read empty operation key
// from a missing response. Found requires the exact durable DB attempt and all
// associated markers; an old or malformed operation is never treated absent.
func (s DynamoStore) LookupWithdrawalV2(ctx context.Context, expected WithdrawalV2, attempt *WithdrawalV2) (bool, bool, error) {
	if !s.valid() || expected.Version != 2 || expected.LedgerID != s.LedgerID || !validID(expected.OwnerID) || !validID(expected.OperationID) {
		return false, false, ErrUnknown
	}
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + expected.OperationID), ConsistentRead: boolptr(true)})
	if err != nil || out == nil {
		return false, false, ErrUnknown
	}
	if len(out.Item) == 0 {
		return true, false, nil
	}
	if attempt == nil || attempt.LedgerID != expected.LedgerID || attempt.OwnerID != expected.OwnerID || attempt.OperationID != expected.OperationID || attempt.Kind != expected.Kind || attempt.RequestedAt != expected.RequestedAt || attempt.RequestOperationID != expected.RequestOperationID || len(out.Item) != 8 || !matchesV2Strings(out.Item, map[string]string{"pk": "OP#" + s.LedgerID + "#" + expected.OperationID, "owner_id": attempt.OwnerID, "kind": attempt.Kind, "request_operation_id": attempt.RequestOperationID, "requested_at": attempt.RequestedAt, "digest": attempt.Digest}) {
		return false, false, ErrUnknown
	}
	v, vok := out.Item["format_version"].(*types.AttributeValueMemberN)
	g, gok := out.Item["generation"].(*types.AttributeValueMemberN)
	if !vok || v == nil || v.Value != "2" || !gok || g == nil || g.Value != strconv.FormatUint(attempt.Generation, 10) || s.ConfirmWithdrawalV2(ctx, *attempt) != nil {
		return false, false, ErrUnknown
	}
	return false, true, nil
}

// ConfirmWithdrawalV2 requires an exact receipt and the same event at its
// generation. A missing receipt is unknown, including after a lost response.
// This structural read does not prove table identity or the absence of writers.
func (s DynamoStore) ConfirmWithdrawalV2(ctx context.Context, expected WithdrawalV2) error {
	if err := s.confirmWithdrawalV2Raw(ctx, expected); err != nil {
		return ErrUnknown
	}
	return s.confirmFence(ctx, expected.OwnerID, expected.OperationID, expected.Kind, expected.Generation, expected.Digest, 2)
}

func (s DynamoStore) confirmWithdrawalV2Raw(ctx context.Context, expected WithdrawalV2) error {
	if !s.valid() || !validWithdrawalV2(expected) || expected.LedgerID != s.LedgerID {
		return ErrUnknown
	}
	key := "OP#" + s.LedgerID + "#" + expected.OperationID
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || out == nil || len(out.Item) != 8 {
		return ErrUnknown
	}
	values := map[string]string{"pk": key, "owner_id": expected.OwnerID, "kind": expected.Kind, "request_operation_id": expected.RequestOperationID, "requested_at": expected.RequestedAt, "digest": expected.Digest}
	for name, expectedValue := range values {
		v, ok := out.Item[name].(*types.AttributeValueMemberS)
		if !ok || v == nil || v.Value != expectedValue {
			return ErrUnknown
		}
	}
	version, versionOK := out.Item["format_version"].(*types.AttributeValueMemberN)
	generation, generationOK := out.Item["generation"].(*types.AttributeValueMemberN)
	if !versionOK || version == nil || version.Value != "2" || !generationOK || generation == nil || generation.Value != fmt.Sprint(expected.Generation) {
		return ErrUnknown
	}
	record, err := s.readMixedEvent(ctx, expected.Generation)
	if err != nil || record.Version != 2 || record.V1 != nil || record.V2 == nil || *record.V2 != expected {
		return ErrUnknown
	}
	requestID := expected.OperationID
	if expected.Kind == "withdrawal_completed" {
		requestID = expected.RequestOperationID
	}
	markerKey := "WITHDRAW#" + s.LedgerID + "#" + expected.OwnerID
	marker, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(markerKey), ConsistentRead: boolptr(true)})
	if err != nil || marker == nil || len(marker.Item) != 3 || !matchesV2Strings(marker.Item, map[string]string{"pk": markerKey, "operation_id": requestID, "requested_at": expected.RequestedAt}) {
		return ErrUnknown
	}
	if expected.Kind == "withdrawal_completed" {
		requestKey := "OP#" + s.LedgerID + "#" + requestID
		request, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(requestKey), ConsistentRead: boolptr(true)})
		if err != nil || request == nil || len(request.Item) != 8 || !matchesV2Strings(request.Item, map[string]string{"pk": requestKey, "owner_id": expected.OwnerID, "kind": "withdrawal_requested", "request_operation_id": "", "requested_at": expected.RequestedAt}) {
			return ErrUnknown
		}
		v, vok := request.Item["format_version"].(*types.AttributeValueMemberN)
		g, gok := request.Item["generation"].(*types.AttributeValueMemberN)
		d, dok := request.Item["digest"].(*types.AttributeValueMemberS)
		if !vok || v == nil || v.Value != "2" || !gok || g == nil || !dok || d == nil || !validDigest(d.Value) {
			return ErrUnknown
		}
		generation, parseErr := strconv.ParseUint(g.Value, 10, 64)
		if parseErr != nil || generation == 0 || generation >= expected.Generation || strconv.FormatUint(generation, 10) != g.Value {
			return ErrUnknown
		}
		requestEvent, readErr := s.readMixedEvent(ctx, generation)
		if readErr != nil || requestEvent.Version != 2 || requestEvent.V2 == nil || !validWithdrawalV2(*requestEvent.V2) || requestEvent.V2.OperationID != requestID || requestEvent.V2.OwnerID != expected.OwnerID || requestEvent.V2.RequestedAt != expected.RequestedAt || requestEvent.V2.Kind != "withdrawal_requested" || requestEvent.V2.Digest != d.Value || (generation+1 == expected.Generation && expected.Previous != d.Value) {
			return ErrUnknown
		}
		if s.confirmFence(ctx, expected.OwnerID, requestID, "withdrawal_requested", generation, d.Value, 2) != nil {
			return ErrUnknown
		}
		finishKey := "FINISH#" + s.LedgerID + "#" + requestID
		finish, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(finishKey), ConsistentRead: boolptr(true)})
		if err != nil || finish == nil || len(finish.Item) != 3 || !matchesV2Strings(finish.Item, map[string]string{"pk": finishKey, "owner_id": expected.OwnerID, "operation_id": expected.OperationID}) {
			return ErrUnknown
		}
	}
	return nil
}

func matchesV2Strings(item map[string]types.AttributeValue, expected map[string]string) bool {
	for name, want := range expected {
		value, ok := item[name].(*types.AttributeValueMemberS)
		if !ok || value == nil || value.Value != want {
			return false
		}
	}
	return true
}
