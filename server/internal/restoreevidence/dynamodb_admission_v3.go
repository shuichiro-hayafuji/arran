package restoreevidence

import (
	"context"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"time"
)

// AppendAdmissionV3 is an unconnected candidate. Caller must establish table
// identity and exclusive writer fencing; success does not authorize acceptance.
func (s DynamoStore) AppendAdmissionV3(ctx context.Context, head Head, parent WithdrawalV2, e AdmissionV3) error {
	if !s.valid() || !validAdmissionV3(e) || !validWithdrawalV2(parent) || parent.Kind != "withdrawal_requested" || parent.LedgerID != s.LedgerID || e.LedgerID != s.LedgerID || head.LedgerID != s.LedgerID || head.Generation == ^uint64(0) || e.Generation != head.Generation+1 || e.Previous != head.Digest || e.OwnerID != parent.OwnerID || e.PreparationOperationID != parent.OperationID || e.PreparationGeneration != parent.Generation || e.PreparationDigest != parent.Digest {
		return ErrUnknown
	}
	prepared, _ := time.Parse(time.RFC3339Nano, parent.RequestedAt)
	logical, _ := time.Parse(time.RFC3339Nano, e.LogicalAt)
	if logical.Before(prepared) || s.ConfirmWithdrawalV2(ctx, parent) != nil {
		return ErrUnknown
	}
	absent := "attribute_not_exists(pk)"
	headCond := "#g = :old AND #d = :previous"
	headUpdate := "SET #g = :next, #d = :digest"
	stateCond := "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)"
	parentCond := "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version"
	parentEventCond := parentCond + " AND ledger_id = :ledger AND operation_id = :operation AND requested_at = :requested AND request_operation_id = :empty AND #previous = :previous"
	parentOpCond := parentCond + " AND requested_at = :requested AND request_operation_id = :empty"
	requestCond := "operation_id = :operation AND requested_at = :requested"
	missing := "attribute_not_exists(pk)"
	names := map[string]string{"#kind": "kind", "#generation": "generation"}
	values := map[string]types.AttributeValue{":owner": stringValue(parent.OwnerID), ":kind": stringValue(parent.Kind), ":generation": numberValue(parent.Generation), ":digest": stringValue(parent.Digest), ":version": numberValue(2)}
	eventNames := map[string]string{"#kind": "kind", "#generation": "generation", "#previous": "previous"}
	eventValues := map[string]types.AttributeValue{":owner": stringValue(parent.OwnerID), ":kind": stringValue(parent.Kind), ":generation": numberValue(parent.Generation), ":digest": stringValue(parent.Digest), ":version": numberValue(2), ":ledger": stringValue(parent.LedgerID), ":operation": stringValue(parent.OperationID), ":requested": stringValue(parent.RequestedAt), ":empty": stringValue(""), ":previous": stringValue(parent.Previous)}
	opValues := map[string]types.AttributeValue{":owner": stringValue(parent.OwnerID), ":kind": stringValue(parent.Kind), ":generation": numberValue(parent.Generation), ":digest": stringValue(parent.Digest), ":version": numberValue(2), ":requested": stringValue(parent.RequestedAt), ":empty": stringValue("")}
	event := map[string]types.AttributeValue{"pk": stringValue(fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, e.Generation)), "format_version": numberValue(3), "ledger_id": stringValue(e.LedgerID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "kind": stringValue("admission_confirmed"), "generation": numberValue(e.Generation), "preparation_operation_id": stringValue(e.PreparationOperationID), "preparation_generation": numberValue(e.PreparationGeneration), "preparation_digest": stringValue(e.PreparationDigest), "logical_at": stringValue(e.LogicalAt), "previous": stringValue(e.Previous), "digest": stringValue(e.Digest)}
	op := map[string]types.AttributeValue{"pk": stringValue("OP#" + s.LedgerID + "#" + e.OperationID), "format_version": numberValue(3), "owner_id": stringValue(e.OwnerID), "kind": stringValue("admission_confirmed"), "generation": numberValue(e.Generation), "digest": stringValue(e.Digest)}
	items := []types.TransactWriteItem{
		{Update: &types.Update{TableName: &s.Table, Key: pk(s.headKey()), ConditionExpression: &headCond, UpdateExpression: &headUpdate, ExpressionAttributeNames: map[string]string{"#g": "generation", "#d": "digest"}, ExpressionAttributeValues: map[string]types.AttributeValue{":old": numberValue(head.Generation), ":previous": stringValue(head.Digest), ":next": numberValue(e.Generation), ":digest": stringValue(e.Digest)}}},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: event}}, {Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: op}}, {Put: fenceMarker(s, e.OwnerID, e.OperationID, "admission_confirmed", e.Generation, e.Digest, 3)},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: map[string]types.AttributeValue{"pk": stringValue("ADMISSION#" + s.LedgerID + "#" + parent.OperationID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "digest": stringValue(e.Digest)}}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + parent.OperationID), ConditionExpression: &parentOpCond, ExpressionAttributeNames: names, ExpressionAttributeValues: opValues}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("FENCED#" + s.LedgerID + "#" + parent.OperationID), ConditionExpression: &parentCond, ExpressionAttributeNames: names, ExpressionAttributeValues: values}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk(fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, parent.Generation)), ConditionExpression: &parentEventCond, ExpressionAttributeNames: eventNames, ExpressionAttributeValues: eventValues}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("WITHDRAW#" + s.LedgerID + "#" + e.OwnerID), ConditionExpression: &requestCond, ExpressionAttributeValues: map[string]types.AttributeValue{":operation": stringValue(parent.OperationID), ":requested": stringValue(parent.RequestedAt)}}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("FINISH#" + s.LedgerID + "#" + parent.OperationID), ConditionExpression: &missing}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("STATE#" + s.LedgerID + "#" + e.OwnerID), ConditionExpression: &stateCond, ExpressionAttributeNames: map[string]string{"#init": "initialized", "#withdrawal": "withdrawal", "#pending": "pending", "#consent": "consent_version"}, ExpressionAttributeValues: map[string]types.AttributeValue{":one": numberValue(1), ":zero": numberValue(0), ":stringType": stringValue("S")}}},
	}
	out, err := s.Client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if err != nil || out == nil {
		return ErrUnknown
	}
	return nil
}

// ConfirmAdmissionV3 verifies the complete event and its parent using strong
// reads; this does not establish authority or the absence of outside writers.
func (s DynamoStore) ConfirmAdmissionV3(ctx context.Context, e AdmissionV3, parent WithdrawalV2) error {
	if !s.valid() || !validAdmissionV3(e) || e.LedgerID != s.LedgerID || parent.LedgerID != e.LedgerID || parent.OwnerID != e.OwnerID || parent.OperationID != e.PreparationOperationID || parent.Generation != e.PreparationGeneration || parent.Digest != e.PreparationDigest || parent.Kind != "withdrawal_requested" || s.ConfirmWithdrawalV2(ctx, parent) != nil {
		return ErrUnknown
	}
	prepared, _ := time.Parse(time.RFC3339Nano, parent.RequestedAt)
	logical, _ := time.Parse(time.RFC3339Nano, e.LogicalAt)
	if logical.Before(prepared) {
		return ErrUnknown
	}
	item, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + e.OperationID), ConsistentRead: boolptr(true)})
	if err != nil || item == nil || len(item.Item) != 6 || !matchesV2Strings(item.Item, map[string]string{"pk": "OP#" + s.LedgerID + "#" + e.OperationID, "owner_id": e.OwnerID, "kind": "admission_confirmed", "digest": e.Digest}) {
		return ErrUnknown
	}
	v, ok := item.Item["format_version"].(*types.AttributeValueMemberN)
	if !ok || v == nil || v.Value != "3" {
		return ErrUnknown
	}
	g, ok := item.Item["generation"].(*types.AttributeValueMemberN)
	if !ok || g == nil || g.Value != fmt.Sprint(e.Generation) {
		return ErrUnknown
	}
	event, err := s.readMixedEvent(ctx, e.Generation)
	if err != nil || event.Version != 3 || event.V3 == nil || *event.V3 != e || s.confirmFence(ctx, e.OwnerID, e.OperationID, "admission_confirmed", e.Generation, e.Digest, 3) != nil {
		return ErrUnknown
	}
	key := "ADMISSION#" + s.LedgerID + "#" + parent.OperationID
	marker, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || marker == nil || len(marker.Item) != 4 || !matchesV2Strings(marker.Item, map[string]string{"pk": key, "owner_id": e.OwnerID, "operation_id": e.OperationID, "digest": e.Digest}) {
		return ErrUnknown
	}
	return nil
}

// LookupAdmissionV3 treats only a successful strong empty read as absent.
// A present operation must match the fixed attempt and every marker.
func (s DynamoStore) LookupAdmissionV3(ctx context.Context, expected AdmissionV3, attempt *AdmissionV3, parent WithdrawalV2) (bool, bool, error) {
	logical, timeErr := time.Parse(time.RFC3339Nano, expected.LogicalAt)
	prepared, preparedErr := time.Parse(time.RFC3339Nano, parent.RequestedAt)
	if !s.valid() || expected.Version != 3 || expected.Generation != 0 || expected.Previous != "" || expected.Digest != "" || expected.LedgerID != s.LedgerID || !validID(expected.OwnerID) || !validID(expected.OperationID) || !validWithdrawalV2(parent) || parent.Kind != "withdrawal_requested" || parent.LedgerID != expected.LedgerID || parent.OwnerID != expected.OwnerID || parent.OperationID != expected.PreparationOperationID || parent.Generation != expected.PreparationGeneration || parent.Digest != expected.PreparationDigest || timeErr != nil || preparedErr != nil || logical.IsZero() || logical.Location() != time.UTC || logical.Format(time.RFC3339Nano) != expected.LogicalAt || logical.Nanosecond()%1000 != 0 || logical.Before(prepared) {
		return false, false, ErrUnknown
	}
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + expected.OperationID), ConsistentRead: boolptr(true)})
	if err != nil || out == nil {
		return false, false, ErrUnknown
	}
	if len(out.Item) == 0 {
		return true, false, nil
	}
	if attempt == nil || attempt.LedgerID != expected.LedgerID || attempt.OwnerID != expected.OwnerID || attempt.OperationID != expected.OperationID || attempt.PreparationOperationID != expected.PreparationOperationID || attempt.PreparationGeneration != expected.PreparationGeneration || attempt.PreparationDigest != expected.PreparationDigest || attempt.LogicalAt != expected.LogicalAt || s.ConfirmAdmissionV3(ctx, *attempt, parent) != nil {
		return false, false, ErrUnknown
	}
	return false, true, nil
}
