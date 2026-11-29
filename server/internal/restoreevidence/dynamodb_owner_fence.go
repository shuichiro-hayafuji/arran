package restoreevidence

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// AppendOwnerFenced is an unconnected, stricter v1 writer. The owner state
// must already exist and be established from a complete, authenticated and
// frozen history. This API never creates or repairs that state. Legacy Append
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
	copyStore.Client = ownerTransactionClient{DynamoAPI: s.Client, update: u}
	return copyStore.Append(ctx, expected, e)
}

// AppendWithdrawalV2OwnerFenced shares the same owner row as v1 sends. It
// does not establish that the owner row, table, or enclosing lease is trusted.
func (s DynamoStore) AppendWithdrawalV2OwnerFenced(ctx context.Context, expected Head, e WithdrawalV2) error {
	u, err := s.ownerUpdate(e.OwnerID, e.Kind, "")
	if err != nil {
		return ErrUnknown
	}
	copyStore := s
	copyStore.Client = ownerTransactionClient{DynamoAPI: s.Client, update: u}
	return copyStore.AppendWithdrawalV2(ctx, expected, e)
}

type ownerTransactionClient struct {
	DynamoAPI
	update *types.Update
}

func (c ownerTransactionClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if c.DynamoAPI == nil || c.update == nil || in == nil {
		return nil, ErrUnknown
	}
	copyInput := *in
	copyInput.TransactItems = append(append([]types.TransactWriteItem(nil), in.TransactItems...), types.TransactWriteItem{Update: c.update})
	return c.DynamoAPI.TransactWriteItems(ctx, &copyInput, opts...)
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
