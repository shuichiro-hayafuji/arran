package restoreevidence

import (
	"context"
	"fmt"
	"reflect"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// consentEpochV5Key isolates new candidate records from all v1-v4 keys.
// It cannot prevent an old writer with independent credentials from operating.
func consentEpochV5Key(ledger, kind, id string) string {
	return "V5#" + ledger + "#" + kind + "#" + id
}

func validConsentEpochV5(e ConsentEpochV5) bool {
	return e.Version == 5 && validID(e.LedgerID) && validID(e.OwnerID) && validID(e.OperationID) && validConsentEpochV5Policy(e.PolicyVersion) && ((e.RelatedOperationID == "" && (e.Kind == "consent_granted" || e.Kind == "consent_withdrawn" || e.Kind == "send_started")) || (e.Kind == "send_completed" && validID(e.RelatedOperationID) && e.RelatedOperationID != e.OperationID)) && e.Generation > 0 && e.ExpectedEpoch != ^uint64(0) && ((e.Generation == 1 && e.Previous == "") || (e.Generation > 1 && validDigest(e.Previous))) && validDigest(e.Digest) && ConsentEpochV5Digest(e) == e.Digest
}

func consentEpochV5Item(key string, e ConsentEpochV5) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": stringValue(key), "format_version": numberValue(5), "ledger_id": stringValue(e.LedgerID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "kind": stringValue(e.Kind), "related_operation_id": stringValue(e.RelatedOperationID), "policy_version": stringValue(e.PolicyVersion), "generation": numberValue(e.Generation), "expected_epoch": numberValue(e.ExpectedEpoch), "previous": stringValue(e.Previous), "digest": stringValue(e.Digest)}
}

// AppendConsentEpochV5 is an unconnected candidate. It atomically conditions
// a v5 head and owner epoch, then inserts immutable full event and OP records.
// The initial head (with numeric pending_total) and owner must already exist. A runtime caller must prove
// authenticated identity, authoritative initialization, exclusive writer and
// IAM boundaries, and atomically fence the lease. This method does none of
// those and its successful return is not permission to change DB or send.
func (s DynamoStore) AppendConsentEpochV5(ctx context.Context, head Head, e ConsentEpochV5) error {
	if !s.valid() || !validConsentEpochV5(e) || head.LedgerID != s.LedgerID || e.LedgerID != s.LedgerID || e.Generation != head.Generation+1 || e.Previous != head.Digest || (head.Generation == 0 && head.Digest != "") || (head.Generation > 0 && !validDigest(head.Digest)) {
		return ErrUnknown
	}
	minimum, maximum, ok := consentEpochV5PendingBounds(head.Generation, e.Kind)
	if !ok {
		return ErrUnknown
	}
	absent := "attribute_not_exists(pk)"
	headCond := "format_version = :version AND #g = :old AND #d = :previous AND #total BETWEEN :minimum AND :maximum"
	headUpdate := "SET #g = :next, #d = :digest"
	headValues := map[string]types.AttributeValue{
		":version": numberValue(5), ":old": numberValue(head.Generation), ":previous": stringValue(head.Digest),
		":next": numberValue(e.Generation), ":digest": stringValue(e.Digest),
		":minimum": numberValue(minimum), ":maximum": numberValue(maximum),
	}
	switch e.Kind {
	case "send_started":
		headUpdate += ", #total = #total + :one"
		headValues[":one"] = numberValue(1)
	case "send_completed":
		headUpdate += ", #total = #total - :one"
		headValues[":one"] = numberValue(1)
	}
	stateCond := "format_version = :version AND owner_id = :owner AND #epoch = :epoch AND #withdrawal = :zero AND #pending >= :zero"
	stateNames := map[string]string{"#epoch": "consent_epoch", "#withdrawal": "withdrawal", "#pending": "pending"}
	stateValues := map[string]types.AttributeValue{":version": numberValue(5), ":owner": stringValue(e.OwnerID), ":epoch": numberValue(e.ExpectedEpoch), ":zero": numberValue(0)}
	var stateUpdate string
	switch e.Kind {
	case "consent_granted", "consent_withdrawn":
		stateNames["#consent"] = "consent_version"
		stateValues[":stringType"] = stringValue("S")
		stateCond += " AND attribute_type(#consent, :stringType)"
		next := e.PolicyVersion
		if e.Kind == "consent_granted" {
			stateCond += " AND #pending = :zero"
		} else {
			next = ""
		}
		stateValues[":nextEpoch"] = numberValue(e.ExpectedEpoch + 1)
		stateValues[":nextConsent"] = stringValue(next)
		stateUpdate = "SET #epoch = :nextEpoch, #consent = :nextConsent"
	case "send_started":
		stateNames["#consent"] = "consent_version"
		stateValues[":policy"] = stringValue(e.PolicyVersion)
		stateValues[":one"] = numberValue(1)
		stateCond += " AND #consent = :policy"
		stateUpdate = "SET #pending = #pending + :one"
	case "send_completed":
		stateValues[":one"] = numberValue(1)
		stateCond = "format_version = :version AND owner_id = :owner AND #epoch >= :epoch AND (#withdrawal = :zero OR #withdrawal = :one) AND #pending >= :one"
		stateUpdate = "SET #pending = #pending - :one"
	}
	items := []types.TransactWriteItem{
		{Update: &types.Update{TableName: &s.Table, Key: pk(consentEpochV5Key(s.LedgerID, "HEAD", "")), ConditionExpression: &headCond, UpdateExpression: &headUpdate, ExpressionAttributeNames: map[string]string{"#g": "generation", "#d": "digest", "#total": "pending_total"}, ExpressionAttributeValues: headValues}},
		{Update: &types.Update{TableName: &s.Table, Key: pk(consentEpochV5Key(s.LedgerID, "STATE", e.OwnerID)), ConditionExpression: &stateCond, UpdateExpression: &stateUpdate, ExpressionAttributeNames: stateNames, ExpressionAttributeValues: stateValues}},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: consentEpochV5Item(consentEpochV5Key(s.LedgerID, "EVENT", fmt.Sprintf("%020d", e.Generation)), e)}},
		{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: consentEpochV5Item(consentEpochV5Key(s.LedgerID, "OP", e.OperationID), e)}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk("REVOKED#" + s.LedgerID + "#" + e.OwnerID), ConditionExpression: &absent}},
		{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk(s.headKey()), ConditionExpression: &absent}},
	}
	if e.Kind == "send_completed" {
		start, err := s.readConsentEpochV5Start(ctx, e)
		if err != nil || (start.Generation+1 == e.Generation && start.Digest != e.Previous) {
			return ErrUnknown
		}
		parentCond := "format_version = :version AND ledger_id = :ledger AND owner_id = :owner AND operation_id = :operation AND #kind = :kind AND policy_version = :policy AND related_operation_id = :empty AND expected_epoch = :epoch AND #generation = :generation AND #previous = :previous AND digest = :digest"
		parentNames := map[string]string{"#kind": "kind", "#generation": "generation", "#previous": "previous"}
		parentValues := map[string]types.AttributeValue{":version": numberValue(5), ":ledger": stringValue(e.LedgerID), ":owner": stringValue(e.OwnerID), ":operation": stringValue(e.RelatedOperationID), ":kind": stringValue("send_started"), ":policy": stringValue(e.PolicyVersion), ":empty": stringValue(""), ":epoch": numberValue(e.ExpectedEpoch), ":generation": numberValue(start.Generation), ":previous": stringValue(start.Previous), ":digest": stringValue(start.Digest)}
		for _, key := range []string{consentEpochV5Key(s.LedgerID, "OP", e.RelatedOperationID), consentEpochV5Key(s.LedgerID, "EVENT", fmt.Sprintf("%020d", start.Generation))} {
			items = append(items, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: &s.Table, Key: pk(key), ConditionExpression: &parentCond, ExpressionAttributeNames: parentNames, ExpressionAttributeValues: parentValues}})
		}
		items = append(items, types.TransactWriteItem{Put: &types.Put{TableName: &s.Table, ConditionExpression: &absent, Item: map[string]types.AttributeValue{"pk": stringValue(consentEpochV5Key(s.LedgerID, "FINISH", e.RelatedOperationID)), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "digest": stringValue(e.Digest)}}})
	}

	out, err := s.Client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if err != nil || out == nil {
		return ErrUnknown
	}
	return nil
}

// ConfirmConsentEpochV5Receipt checks the complete fixed event and operation
// record using strong base-table reads. It deliberately never consults mutable
// owner state: later reconsent or withdrawal must not invalidate an old receipt.
// This verifies neither history continuity nor authority identity/freshness.
func (s DynamoStore) ConfirmConsentEpochV5Receipt(ctx context.Context, e ConsentEpochV5) error {
	if !s.valid() || !validConsentEpochV5(e) || e.LedgerID != s.LedgerID {
		return ErrUnknown
	}
	for _, key := range []string{consentEpochV5Key(s.LedgerID, "EVENT", fmt.Sprintf("%020d", e.Generation)), consentEpochV5Key(s.LedgerID, "OP", e.OperationID)} {
		out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
		if err != nil || out == nil || !reflect.DeepEqual(out.Item, consentEpochV5Item(key, e)) {
			return ErrUnknown
		}
	}
	if e.Kind == "send_completed" {
		if _, err := s.readConsentEpochV5Start(ctx, e); err != nil {
			return ErrUnknown
		}
		finishKey := consentEpochV5Key(s.LedgerID, "FINISH", e.RelatedOperationID)
		finish, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(finishKey), ConsistentRead: boolptr(true)})
		if err != nil || finish == nil || len(finish.Item) != 4 || !matchesV2Strings(finish.Item, map[string]string{"pk": finishKey, "owner_id": e.OwnerID, "operation_id": e.OperationID, "digest": e.Digest}) {
			return ErrUnknown
		}
	}
	return nil
}

func (s DynamoStore) readConsentEpochV5Start(ctx context.Context, e ConsentEpochV5) (ConsentEpochV5, error) {
	key := consentEpochV5Key(s.LedgerID, "OP", e.RelatedOperationID)
	parent, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || parent == nil || len(parent.Item) != 12 {
		return ConsentEpochV5{}, ErrUnknown
	}
	prev, ok := parent.Item["previous"].(*types.AttributeValueMemberS)
	if !ok || prev == nil {
		return ConsentEpochV5{}, ErrUnknown
	}
	digest, ok := parent.Item["digest"].(*types.AttributeValueMemberS)
	if !ok || digest == nil {
		return ConsentEpochV5{}, ErrUnknown
	}
	gen, ok := parent.Item["generation"].(*types.AttributeValueMemberN)
	if !ok || gen == nil {
		return ConsentEpochV5{}, ErrUnknown
	}
	n, err := strconv.ParseUint(gen.Value, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != gen.Value || n >= e.Generation {
		return ConsentEpochV5{}, ErrUnknown
	}
	start := ConsentEpochV5{Version: 5, LedgerID: e.LedgerID, OwnerID: e.OwnerID, OperationID: e.RelatedOperationID, Kind: "send_started", PolicyVersion: e.PolicyVersion, ExpectedEpoch: e.ExpectedEpoch, Generation: n, Previous: prev.Value, Digest: digest.Value}
	if s.ConfirmConsentEpochV5Receipt(ctx, start) != nil {
		return ConsentEpochV5{}, ErrUnknown
	}
	return start, nil
}
