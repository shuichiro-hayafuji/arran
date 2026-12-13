package restoreevidence

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// exactCheck checks each expected attribute again inside the write transaction.
// Pre-read validation and the caller's exclusive writer boundary remain required.
func (s DynamoStore) exactCheck(key string, fields map[string]types.AttributeValue) types.TransactWriteItem {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	names := map[string]string{}
	values := map[string]types.AttributeValue{}
	conditions := make([]string, 0, len(keys))
	for i, k := range keys {
		n := fmt.Sprintf("#n%d", i)
		v := fmt.Sprintf(":v%d", i)
		names[n] = k
		values[v] = fields[k]
		conditions = append(conditions, n+" = "+v)
	}
	expression := strings.Join(conditions, " AND ")
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk(key), ConditionExpression: &expression, ExpressionAttributeNames: names, ExpressionAttributeValues: values}}
}

// AppendCompletionV4 is unconnected. Its caller must establish table identity,
// exclusive fencing and DB receipt provenance; it does not authorize recovery.
func (s DynamoStore) AppendCompletionV4(ctx context.Context, head Head, prep WithdrawalV2, a AdmissionV3, e CompletionV4) error {
	if !s.valid() || !validCompletionV4(e) || !validAdmissionV3(a) || !validWithdrawalV2(prep) || head.LedgerID != s.LedgerID || e.LedgerID != s.LedgerID || a.LedgerID != s.LedgerID || head.Generation == ^uint64(0) || e.Generation != head.Generation+1 || e.Previous != head.Digest || e.OwnerID != a.OwnerID || e.AdmissionOperationID != a.OperationID || e.AdmissionGeneration != a.Generation || e.AdmissionDigest != a.Digest || e.RequestOperationID != prep.OperationID || a.PreparationOperationID != prep.OperationID || s.ConfirmAdmissionV3(ctx, a, prep) != nil {
		return ErrUnknown
	}
	eligible, _ := time.Parse(time.RFC3339Nano, e.EligibleAt)
	logical, _ := time.Parse(time.RFC3339Nano, a.LogicalAt)
	if !eligible.After(logical) {
		return ErrUnknown
	}
	absent := "attribute_not_exists(pk)"
	headCond := "#g = :old AND #d = :previous"
	headUpdate := "SET #g = :next, #d = :digest"
	event := map[string]types.AttributeValue{"pk": stringValue(fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, e.Generation)), "format_version": numberValue(4), "ledger_id": stringValue(e.LedgerID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "kind": stringValue("withdrawal_completed_v4"), "generation": numberValue(e.Generation), "request_operation_id": stringValue(e.RequestOperationID), "admission_operation_id": stringValue(e.AdmissionOperationID), "admission_generation": numberValue(e.AdmissionGeneration), "admission_digest": stringValue(e.AdmissionDigest), "eligible_at": stringValue(e.EligibleAt), "processed_at": stringValue(e.ProcessedAt), "previous": stringValue(e.Previous), "digest": stringValue(e.Digest)}
	op := map[string]types.AttributeValue{"pk": stringValue("OP#" + s.LedgerID + "#" + e.OperationID), "format_version": numberValue(4), "owner_id": stringValue(e.OwnerID), "kind": stringValue("withdrawal_completed_v4"), "generation": numberValue(e.Generation), "digest": stringValue(e.Digest)}
	admissionFields := map[string]types.AttributeValue{"owner_id": stringValue(e.OwnerID), "kind": stringValue("admission_confirmed"), "generation": numberValue(a.Generation), "digest": stringValue(a.Digest), "format_version": numberValue(3)}
	eventFields := map[string]types.AttributeValue{"owner_id": stringValue(e.OwnerID), "kind": stringValue("admission_confirmed"), "generation": numberValue(a.Generation), "digest": stringValue(a.Digest), "format_version": numberValue(3), "ledger_id": stringValue(e.LedgerID), "operation_id": stringValue(a.OperationID), "preparation_operation_id": stringValue(prep.OperationID), "preparation_generation": numberValue(prep.Generation), "preparation_digest": stringValue(prep.Digest), "logical_at": stringValue(a.LogicalAt), "previous": stringValue(a.Previous)}
	markerFields := map[string]types.AttributeValue{"owner_id": stringValue(e.OwnerID), "operation_id": stringValue(a.OperationID), "digest": stringValue(a.Digest)}
	prepFields := map[string]types.AttributeValue{"owner_id": stringValue(e.OwnerID), "kind": stringValue("withdrawal_requested"), "generation": numberValue(prep.Generation), "digest": stringValue(prep.Digest), "format_version": numberValue(2), "requested_at": stringValue(prep.RequestedAt), "request_operation_id": stringValue("")}
	prepFence := map[string]types.AttributeValue{"owner_id": stringValue(e.OwnerID), "kind": stringValue("withdrawal_requested"), "generation": numberValue(prep.Generation), "digest": stringValue(prep.Digest), "format_version": numberValue(2)}
	prepEvent := map[string]types.AttributeValue{"owner_id": stringValue(e.OwnerID), "kind": stringValue("withdrawal_requested"), "generation": numberValue(prep.Generation), "digest": stringValue(prep.Digest), "format_version": numberValue(2), "ledger_id": stringValue(e.LedgerID), "operation_id": stringValue(prep.OperationID), "request_operation_id": stringValue(""), "requested_at": stringValue(prep.RequestedAt), "previous": stringValue(prep.Previous)}
	prepMarker := map[string]types.AttributeValue{"operation_id": stringValue(prep.OperationID), "requested_at": stringValue(prep.RequestedAt)}
	stateCond := "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)"
	items := []types.TransactWriteItem{
		{Update: &types.Update{TableName: &s.Table, Key: pk(s.headKey()), ConditionExpression: &headCond, UpdateExpression: &headUpdate, ExpressionAttributeNames: map[string]string{"#g": "generation", "#d": "digest"}, ExpressionAttributeValues: map[string]types.AttributeValue{":old": numberValue(head.Generation), ":previous": stringValue(head.Digest), ":next": numberValue(e.Generation), ":digest": stringValue(e.Digest)}}},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: event}}, {Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: op}}, {Put: fenceMarker(s, e.OwnerID, e.OperationID, "withdrawal_completed_v4", e.Generation, e.Digest, 4)},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: map[string]types.AttributeValue{"pk": stringValue("FINISH#" + s.LedgerID + "#" + e.RequestOperationID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "digest": stringValue(e.Digest)}}},
		s.exactCheck("OP#"+s.LedgerID+"#"+prep.OperationID, prepFields), s.exactCheck("FENCED#"+s.LedgerID+"#"+prep.OperationID, prepFence), s.exactCheck(fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, prep.Generation), prepEvent), s.exactCheck("WITHDRAW#"+s.LedgerID+"#"+e.OwnerID, prepMarker),
		s.exactCheck("OP#"+s.LedgerID+"#"+a.OperationID, admissionFields), s.exactCheck("FENCED#"+s.LedgerID+"#"+a.OperationID, admissionFields), s.exactCheck(fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, a.Generation), eventFields), s.exactCheck("ADMISSION#"+s.LedgerID+"#"+prep.OperationID, markerFields),
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("STATE#" + s.LedgerID + "#" + e.OwnerID), ConditionExpression: &stateCond, ExpressionAttributeNames: map[string]string{"#init": "initialized", "#withdrawal": "withdrawal", "#pending": "pending", "#consent": "consent_version"}, ExpressionAttributeValues: map[string]types.AttributeValue{":one": numberValue(1), ":zero": numberValue(0), ":stringType": stringValue("S")}}},
	}
	out, err := s.Client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if err != nil || out == nil {
		return ErrUnknown
	}
	return nil
}

// ConfirmCompletionV4 requires every immutable marker and exact parent chain.
func (s DynamoStore) ConfirmCompletionV4(ctx context.Context, e CompletionV4, prep WithdrawalV2, a AdmissionV3) error {
	if !s.valid() || !validCompletionV4(e) || e.LedgerID != s.LedgerID || e.OwnerID != a.OwnerID || e.AdmissionOperationID != a.OperationID || e.AdmissionGeneration != a.Generation || e.AdmissionDigest != a.Digest || e.RequestOperationID != prep.OperationID || s.ConfirmAdmissionV3(ctx, a, prep) != nil {
		return ErrUnknown
	}
	eligible, _ := time.Parse(time.RFC3339Nano, e.EligibleAt)
	logical, _ := time.Parse(time.RFC3339Nano, a.LogicalAt)
	if !eligible.After(logical) {
		return ErrUnknown
	}
	head, err := s.ReadWithdrawalHead(ctx)
	if err != nil || head.Generation < e.Generation || (head.Generation == e.Generation && head.Digest != e.Digest) {
		return ErrUnknown
	}
	op, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + e.OperationID), ConsistentRead: boolptr(true)})
	if err != nil || op == nil || len(op.Item) != 6 || !matchesV2Strings(op.Item, map[string]string{"pk": "OP#" + s.LedgerID + "#" + e.OperationID, "owner_id": e.OwnerID, "kind": "withdrawal_completed_v4", "digest": e.Digest}) {
		return ErrUnknown
	}
	version, ok := op.Item["format_version"].(*types.AttributeValueMemberN)
	if !ok || version == nil || version.Value != "4" {
		return ErrUnknown
	}
	gen, ok := op.Item["generation"].(*types.AttributeValueMemberN)
	if !ok || gen == nil || gen.Value != fmt.Sprint(e.Generation) {
		return ErrUnknown
	}
	event, err := s.readMixedEvent(ctx, e.Generation)
	if err != nil || event.V4 == nil || *event.V4 != e || s.confirmFence(ctx, e.OwnerID, e.OperationID, "withdrawal_completed_v4", e.Generation, e.Digest, 4) != nil {
		return ErrUnknown
	}
	key := "FINISH#" + s.LedgerID + "#" + e.RequestOperationID
	marker, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || marker == nil || len(marker.Item) != 4 || !matchesV2Strings(marker.Item, map[string]string{"pk": key, "owner_id": e.OwnerID, "operation_id": e.OperationID, "digest": e.Digest}) {
		return ErrUnknown
	}
	return nil
}

// LookupCompletionV4 distinguishes a successful empty OP read from unknown.
// A present event requires an exact fixed attempt and complete marker readback.
func (s DynamoStore) LookupCompletionV4(ctx context.Context, expected CompletionV4, attempt *CompletionV4, prep WithdrawalV2, a AdmissionV3) (bool, bool, error) {
	probe := expected
	probe.Generation = a.Generation + 1
	probe.Previous = a.Digest
	probe.Digest = CompletionV4Digest(probe)
	if !s.valid() || expected.Generation != 0 || expected.Previous != "" || expected.Digest != "" || a.Generation == ^uint64(0) || !validCompletionV4(probe) || !validAdmissionV3(a) || !validWithdrawalV2(prep) || prep.Kind != "withdrawal_requested" || expected.LedgerID != s.LedgerID || prep.LedgerID != expected.LedgerID || a.LedgerID != expected.LedgerID || prep.OwnerID != expected.OwnerID || expected.OwnerID != a.OwnerID || expected.RequestOperationID != prep.OperationID || expected.AdmissionOperationID != a.OperationID || expected.AdmissionGeneration != a.Generation || expected.AdmissionDigest != a.Digest || a.PreparationOperationID != prep.OperationID || a.PreparationGeneration != prep.Generation || a.PreparationDigest != prep.Digest {
		return false, false, ErrUnknown
	}
	eligible, _ := time.Parse(time.RFC3339Nano, expected.EligibleAt)
	logical, _ := time.Parse(time.RFC3339Nano, a.LogicalAt)
	prepared, _ := time.Parse(time.RFC3339Nano, prep.RequestedAt)
	if logical.Before(prepared) || !eligible.After(logical) {
		return false, false, ErrUnknown
	}
	if attempt != nil {
		exact := *attempt
		exact.Generation, exact.Previous, exact.Digest = 0, "", ""
		if exact != expected || !validCompletionV4(*attempt) {
			return false, false, ErrUnknown
		}
	}
	op, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk("OP#" + s.LedgerID + "#" + expected.OperationID), ConsistentRead: boolptr(true)})
	if err != nil || op == nil {
		return false, false, ErrUnknown
	}
	if len(op.Item) == 0 {
		return true, false, nil
	}
	if attempt == nil {
		return false, false, ErrUnknown
	}
	exact := *attempt
	exact.Generation = 0
	exact.Previous = ""
	exact.Digest = ""
	if exact != expected || s.ConfirmCompletionV4(ctx, *attempt, prep, a) != nil {
		return false, false, ErrUnknown
	}
	return false, true, nil
}
