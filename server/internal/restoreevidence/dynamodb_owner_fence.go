package restoreevidence

import (
	"context"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// AppendOwnerFenced is an unconnected, stricter v1 writer. The owner state
// must already exist and be established from a complete, authenticated and
// frozen history. This API never creates or repairs that state. Legacy images
// and direct clients can bypass these conditions; runtime must remain disabled
// until all writers are fenced and AWS permissions enforce that boundary.
func (s DynamoStore) AppendOwnerFenced(ctx context.Context, expected Head, e Entry) error {
	if e.Kind == "withdrawal_requested" || e.Kind == "withdrawal_completed" {
		return ErrUnknown // v1 withdrawal has no trustworthy request timestamp.
	}
	u, err := s.ownerUpdate(e.OwnerID, e.Kind, e.PolicyVersion)
	if err != nil {
		return ErrUnknown
	}
	copyStore := s
	var parent *relatedFence
	if e.Kind == "send_completed" {
		start, err := s.ConfirmOperation(ctx, Entry{LedgerID: e.LedgerID, OwnerID: e.OwnerID, OperationID: e.RelatedOperationID, Kind: "send_started", PolicyVersion: e.PolicyVersion})
		if err != nil || start.Generation >= e.Generation {
			return ErrUnknown
		}
		parent = &relatedFence{owner: e.OwnerID, operation: e.RelatedOperationID, kind: "send_started", generation: start.Generation, digest: start.Digest, version: 1}
	}
	copyStore.related = parent
	copyStore.Client = ownerTransactionClient{DynamoAPI: s.Client, update: u, marker: fenceMarker(s, e.OwnerID, e.OperationID, e.Kind, e.Generation, e.Digest, 1), parent: parent, table: s.Table, ledger: s.LedgerID, v1: &e}
	return copyStore.appendV1(ctx, expected, e)
}

// AppendWithdrawalV2OwnerFenced shares the same owner row as v1 sends. It
// does not establish that the owner row, table, or enclosing lease is trusted.
func (s DynamoStore) AppendWithdrawalV2OwnerFenced(ctx context.Context, expected Head, e WithdrawalV2) error {
	u, err := s.ownerUpdate(e.OwnerID, e.Kind, "")
	if err != nil {
		return ErrUnknown
	}
	copyStore := s
	var parent *relatedFence
	if e.Kind == "withdrawal_completed" {
		key := "OP#" + s.LedgerID + "#" + e.RequestOperationID
		out, readErr := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
		if readErr != nil || out == nil {
			return ErrUnknown
		}
		num, ok := out.Item["generation"].(*types.AttributeValueMemberN)
		if !ok || num == nil {
			return ErrUnknown
		}
		generation, parseErr := strconv.ParseUint(num.Value, 10, 64)
		if parseErr != nil || generation == 0 || generation >= e.Generation || strconv.FormatUint(generation, 10) != num.Value {
			return ErrUnknown
		}
		record, readErr := s.readMixedEvent(ctx, generation)
		if readErr != nil || record.Version != 2 || record.V2 == nil || record.V2.Kind != "withdrawal_requested" || record.V2.OwnerID != e.OwnerID || record.V2.OperationID != e.RequestOperationID || record.V2.RequestedAt != e.RequestedAt || s.ConfirmWithdrawalV2(ctx, *record.V2) != nil {
			return ErrUnknown
		}
		if generation+1 == e.Generation && e.Previous != record.V2.Digest {
			return ErrUnknown
		}
		parent = &relatedFence{owner: e.OwnerID, operation: e.RequestOperationID, kind: "withdrawal_requested", generation: generation, digest: record.V2.Digest, version: 2}
	}
	copyStore.related = parent
	copyStore.Client = ownerTransactionClient{DynamoAPI: s.Client, update: u, marker: fenceMarker(s, e.OwnerID, e.OperationID, e.Kind, e.Generation, e.Digest, 2), parent: parent, table: s.Table, ledger: s.LedgerID}
	return copyStore.appendWithdrawalV2(ctx, expected, e)
}

type ownerTransactionClient struct {
	DynamoAPI
	update        *types.Update
	marker        *types.Put
	parent        *relatedFence
	table, ledger string
	v1            *Entry
}

type relatedFence struct {
	owner, operation, kind, digest string
	generation, version            uint64
}

func (c ownerTransactionClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if c.DynamoAPI == nil || c.update == nil || c.marker == nil || in == nil {
		return nil, ErrUnknown
	}
	copyInput := *in
	copyInput.TransactItems = append([]types.TransactWriteItem(nil), in.TransactItems...)
	if c.v1 != nil {
		key := "REVOKED#" + c.ledger + "#" + c.v1.OwnerID
		condition := "attribute_not_exists(pk)"
		switch c.v1.Kind {
		case "consent_withdrawn":
			copyInput.TransactItems = append(copyInput.TransactItems, types.TransactWriteItem{Put: &types.Put{TableName: &c.table, ConditionExpression: &condition, Item: map[string]types.AttributeValue{"pk": stringValue(key), "owner_id": stringValue(c.v1.OwnerID), "operation_id": stringValue(c.v1.OperationID), "generation": numberValue(c.v1.Generation), "digest": stringValue(c.v1.Digest)}}})
		case "consent_granted", "send_started":
			copyInput.TransactItems = append(copyInput.TransactItems, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: &c.table, Key: pk(key), ConditionExpression: &condition}})
		}
	}
	copyInput.TransactItems = append(copyInput.TransactItems, types.TransactWriteItem{Put: c.marker}, types.TransactWriteItem{Update: c.update})
	if c.parent != nil {
		condition := "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version"
		copyInput.TransactItems = append(copyInput.TransactItems, types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{TableName: &c.table, Key: pk("FENCED#" + c.ledger + "#" + c.parent.operation), ConditionExpression: &condition, ExpressionAttributeNames: map[string]string{"#kind": "kind", "#generation": "generation"}, ExpressionAttributeValues: map[string]types.AttributeValue{":owner": stringValue(c.parent.owner), ":kind": stringValue(c.parent.kind), ":generation": numberValue(c.parent.generation), ":digest": stringValue(c.parent.digest), ":version": numberValue(c.parent.version)}}})
	}
	return c.DynamoAPI.TransactWriteItems(ctx, &copyInput, opts...)
}

func fenceMarker(s DynamoStore, owner, operation, kind string, generation uint64, digest string, version uint64) *types.Put {
	condition := "attribute_not_exists(pk)"
	return &types.Put{TableName: &s.Table, ConditionExpression: &condition, Item: map[string]types.AttributeValue{"pk": stringValue("FENCED#" + s.LedgerID + "#" + operation), "owner_id": stringValue(owner), "kind": stringValue(kind), "generation": numberValue(generation), "digest": stringValue(digest), "format_version": numberValue(version)}}
}

// ConfirmConsentStop checks the exact immutable marker written together with
// the withdrawal event. It cannot establish IAM isolation or old-writer exclusion.
func (s DynamoStore) ConfirmConsentStop(ctx context.Context, e Entry) error {
	if !s.valid() || e.LedgerID != s.LedgerID || !validID(e.OwnerID) || !validID(e.OperationID) || e.Kind != "consent_withdrawn" || e.Generation == 0 || e.Digest != Digest(e) {
		return ErrUnknown
	}
	key := "REVOKED#" + s.LedgerID + "#" + e.OwnerID
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || out == nil || len(out.Item) != 5 || !matchesV2Strings(out.Item, map[string]string{"pk": key, "owner_id": e.OwnerID, "operation_id": e.OperationID, "digest": e.Digest}) {
		return ErrUnknown
	}
	g, ok := out.Item["generation"].(*types.AttributeValueMemberN)
	if !ok || g == nil || g.Value != fmt.Sprint(e.Generation) {
		return ErrUnknown
	}
	return nil
}

func (s DynamoStore) confirmFence(ctx context.Context, owner, operation, kind string, generation uint64, digest string, version uint64) error {
	if !s.valid() || !validID(owner) || !validID(operation) || generation == 0 || !validDigest(digest) {
		return ErrUnknown
	}
	key := "FENCED#" + s.LedgerID + "#" + operation
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || out == nil || len(out.Item) != 6 || !matchesV2Strings(out.Item, map[string]string{"pk": key, "owner_id": owner, "kind": kind, "digest": digest}) {
		return ErrUnknown
	}
	v, vok := out.Item["format_version"].(*types.AttributeValueMemberN)
	g, gok := out.Item["generation"].(*types.AttributeValueMemberN)
	if !vok || v == nil || v.Value != fmt.Sprint(version) || !gok || g == nil || g.Value != fmt.Sprint(generation) {
		return ErrUnknown
	}
	return nil
}

func (s DynamoStore) ownerUpdate(owner, kind, policy string) (*types.Update, error) {
	if !s.valid() || !validID(owner) {
		return nil, ErrUnknown
	}
	condition := "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType)"
	values := map[string]types.AttributeValue{":one": numberValue(1), ":zero": numberValue(0), ":stringType": stringValue("S")}
	var update string
	switch kind {
	case "send_started":
		if policy == "" {
			return nil, ErrUnknown
		}
		condition += " AND #consent = :policy"
		values[":policy"] = stringValue(policy)
		update = "SET #pending = #pending + :one"
	case "send_completed":
		condition += " AND #pending >= :one"
		update = "SET #pending = #pending - :one"
	case "consent_granted":
		if policy == "" {
			return nil, ErrUnknown
		}
		condition += " AND #pending = :zero"
		values[":policy"] = stringValue(policy)
		update = "SET #consent = :policy"
	case "consent_withdrawn":
		condition = "#init = :one AND (#withdrawal = :zero OR #withdrawal = :one) AND #pending >= :zero AND attribute_type(#consent, :stringType)"
		values[":empty"] = stringValue("")
		update = "SET #consent = :empty"
	case "withdrawal_requested":
		condition += " AND #pending = :zero"
		update = "SET #withdrawal = :one"
	case "withdrawal_completed":
		condition = "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)"
		update = "SET #withdrawal = :one"
	default:
		return nil, ErrUnknown
	}
	return &types.Update{TableName: &s.Table, Key: pk("STATE#" + s.LedgerID + "#" + owner), ConditionExpression: &condition, UpdateExpression: &update, ExpressionAttributeNames: map[string]string{"#init": "initialized", "#withdrawal": "withdrawal", "#pending": "pending", "#consent": "consent_version"}, ExpressionAttributeValues: values}, nil
}

// ReadConsentDrain observes a candidate owner state; the caller must hold the
// verified exclusive lease and recheck it while recording the resulting receipt.
func (s DynamoStore) ReadConsentDrain(ctx context.Context, owner string) (bool, error) {
	if !s.valid() || !validID(owner) {
		return false, ErrUnknown
	}
	k := "STATE#" + s.LedgerID + "#" + owner
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(k), ConsistentRead: boolptr(true)})
	if err != nil || out == nil || len(out.Item) != 5 {
		return false, ErrUnknown
	}
	key, kok := out.Item["pk"].(*types.AttributeValueMemberS)
	initialized, iok := out.Item["initialized"].(*types.AttributeValueMemberN)
	withdrawal, wok := out.Item["withdrawal"].(*types.AttributeValueMemberN)
	pending, pok := out.Item["pending"].(*types.AttributeValueMemberN)
	consent, cok := out.Item["consent_version"].(*types.AttributeValueMemberS)
	if !kok || key == nil || key.Value != k || !iok || initialized == nil || initialized.Value != "1" || !wok || withdrawal == nil || (withdrawal.Value != "0" && withdrawal.Value != "1") || !pok || pending == nil || !cok || consent == nil || consent.Value != "" {
		return false, ErrUnknown
	}
	n, err := strconv.ParseUint(pending.Value, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != pending.Value {
		return false, ErrUnknown
	}
	return n == 0, nil
}
