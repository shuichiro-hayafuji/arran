package restoreevidence

import (
	"context"
	"fmt"
	"reflect"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// InspectConsentEpochV5Restore checks a quiescent ledger against an independently
// authenticated latest head and complete owner roster. The client must enforce
// the same lease on every read (FencedClient). Strong reads are not an atomic
// snapshot: excluding bypass writers, immutable table identity and monotonic
// heads remain prerequisites. Exact key reads cannot rule out arbitrary
// orphan rows. No DB change or cutover is authorized here.
func (s DynamoStore) InspectConsentEpochV5Restore(ctx context.Context, head Head, ownerIDs []string) (ConsentEpochV5Snapshot, error) {
	var zero ConsentEpochV5Snapshot
	lease, ok := s.Client.(ReadLease)
	if !ok || !s.valid() || ctx == nil || ctx.Err() != nil || head.LedgerID != s.LedgerID ||
		!validDigest(head.Digest) || head.Generation > maxConsentEpochV5History ||
		len(ownerIDs) == 0 || uint64(len(ownerIDs)) > head.Generation || lease.Valid(ctx) != nil {
		return zero, ErrUnknown
	}
	headKey := consentEpochV5Key(s.LedgerID, "HEAD", "")
	expected := snapshotV5Row{
		"pk": stringValue(headKey), "format_version": numberValue(5),
		"generation": numberValue(head.Generation), "digest": stringValue(head.Digest),
		"pending_total": numberValue(0),
	}
	checkHead := func() bool {
		legacy, err := s.snapshotRow(ctx, s.headKey())
		if err != nil || legacy != nil {
			return false
		}
		row, err := s.snapshotRow(ctx, headKey)
		return err == nil && reflect.DeepEqual(row, expected)
	}
	if !checkHead() {
		return zero, ErrUnknown
	}
	history := make([]ConsentEpochV5, 0, head.Generation)
	for n := uint64(1); n <= head.Generation; n++ {
		key := consentEpochV5Key(s.LedgerID, "EVENT", fmt.Sprintf("%020d", n))
		row, err := s.snapshotRow(ctx, key)
		if err != nil {
			return zero, ErrUnknown
		}
		e := ConsentEpochV5{
			Version: 5, LedgerID: s.LedgerID, Generation: n,
			OwnerID: row.str("owner_id"), OperationID: row.str("operation_id"),
			RelatedOperationID: row.str("related_operation_id"), Kind: row.str("kind"),
			PolicyVersion: row.str("policy_version"), ExpectedEpoch: row.num("expected_epoch"),
			Previous: row.str("previous"), Digest: row.str("digest"),
		}
		if !validConsentEpochV5(e) ||
			!reflect.DeepEqual(row, snapshotV5Row(consentEpochV5Item(key, e))) {
			return zero, ErrUnknown
		}
		opKey := consentEpochV5Key(s.LedgerID, "OP", e.OperationID)
		op, err := s.snapshotRow(ctx, opKey)
		if err != nil || !reflect.DeepEqual(op, snapshotV5Row(consentEpochV5Item(opKey, e))) {
			return zero, ErrUnknown
		}
		if e.Kind == "send_completed" {
			finishKey := consentEpochV5Key(s.LedgerID, "FINISH", e.RelatedOperationID)
			finish, err := s.snapshotRow(ctx, finishKey)
			if err != nil || len(finish) != 4 || !matchesV2Strings(finish, map[string]string{
				"pk": finishKey, "owner_id": e.OwnerID, "operation_id": e.OperationID, "digest": e.Digest,
			}) {
				return zero, ErrUnknown
			}
		}
		history = append(history, e)
	}

	snapshot := ConsentEpochV5Snapshot{Head: head}
	for _, owner := range ownerIDs {
		if !validID(owner) {
			return zero, ErrUnknown
		}
		for _, prefix := range []string{"REVOKED#", "WITHDRAW#", "STATE#"} {
			legacy, err := s.snapshotRow(ctx, prefix+s.LedgerID+"#"+owner)
			if err != nil || legacy != nil {
				return zero, ErrUnknown
			}
		}
		key := consentEpochV5Key(s.LedgerID, "STATE", owner)
		row, err := s.snapshotRow(ctx, key)
		if err != nil {
			return zero, ErrUnknown
		}
		state := ConsentEpochV5OwnerState{OwnerID: owner, ConsentVersion: row.str("consent_version"), Epoch: row.num("consent_epoch")}
		if len(state.ConsentVersion) > maxConsentEpochV5PolicyBytes || !reflect.DeepEqual(row, snapshotV5Row{
			"pk": stringValue(key), "format_version": numberValue(5), "owner_id": stringValue(owner),
			"consent_epoch": numberValue(state.Epoch), "consent_version": stringValue(state.ConsentVersion),
			"pending": numberValue(0), "withdrawal": numberValue(0),
		}) {
			return zero, ErrUnknown
		}
		snapshot.Owners = append(snapshot.Owners, state)
	}
	if CheckConsentEpochV5Snapshot(head, history, snapshot) != nil || !checkHead() || lease.Valid(ctx) != nil || ctx.Err() != nil {
		return zero, ErrUnknown
	}
	return snapshot, nil
}

type snapshotV5Row map[string]types.AttributeValue

func (s DynamoStore) snapshotRow(ctx context.Context, key string) (snapshotV5Row, error) {
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || out == nil {
		return nil, ErrUnknown
	}
	return out.Item, nil
}

// Decoded values are always checked by exact re-encoding of the full row,
// including the DynamoDB type, presence and canonical representation.
func (r snapshotV5Row) str(key string) string {
	if v, ok := r[key].(*types.AttributeValueMemberS); ok && v != nil {
		return v.Value
	}
	return ""
}

func (r snapshotV5Row) num(key string) uint64 {
	if v, ok := r[key].(*types.AttributeValueMemberN); ok && v != nil {
		if n, err := strconv.ParseUint(v.Value, 10, 64); err == nil {
			return n
		}
	}
	return 0
}
