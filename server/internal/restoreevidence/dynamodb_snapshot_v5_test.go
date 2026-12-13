package restoreevidence

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type snapshotClient struct {
	fakeDynamo
	lost bool
}

func (c *snapshotClient) Valid(context.Context) error {
	if c.lost {
		return ErrUnknown
	}
	return nil
}

func TestInspectConsentEpochV5Restore(t *testing.T) {
	ledger, owner := strings.Repeat("a", 32), strings.Repeat("b", 32)
	key := func(kind, id string) string { return consentEpochV5Key(ledger, kind, id) }
	for _, tc := range []string{"ok", "no lease", "lost lease", "head changed", "legacy", "revoked", "legacy withdrawal", "legacy state", "pending", "missing event", "wrong op", "bad epoch type", "missing finish", "wrong state", "missing zero", "withdrawal", "unknown attribute", "failed read", "wrong roster", "duplicate owner", "wrong trusted head"} {
		t.Run(tc, func(t *testing.T) {
			rows := map[string]snapshotV5Row{}
			head := Head{LedgerID: ledger}
			for i, kind := range []string{"consent_granted", "send_started", "send_completed"} {
				e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, Kind: kind, PolicyVersion: "v1", OperationID: fmt.Sprintf("%032d", i+1), Previous: head.Digest, Generation: uint64(i + 1)}
				if i > 0 {
					e.ExpectedEpoch = 1
				}
				if i == 2 {
					e.RelatedOperationID = fmt.Sprintf("%032d", 2)
				}
				e.Digest = ConsentEpochV5Digest(e)
				for _, k := range []string{key("EVENT", fmt.Sprintf("%020d", i+1)), key("OP", e.OperationID)} {
					rows[k] = consentEpochV5Item(k, e)
				}
				if i == 2 {
					k := key("FINISH", e.RelatedOperationID)
					rows[k] = snapshotV5Row{"pk": stringValue(k), "owner_id": stringValue(owner), "operation_id": stringValue(e.OperationID), "digest": stringValue(e.Digest)}
				}
				head.Generation, head.Digest = e.Generation, e.Digest
			}
			h, s := key("HEAD", ""), key("STATE", owner)
			rows[h] = snapshotV5Row{"pk": stringValue(h), "format_version": numberValue(5), "generation": numberValue(3), "digest": stringValue(head.Digest), "pending_total": numberValue(0)}
			rows[s] = snapshotV5Row{"pk": stringValue(s), "format_version": numberValue(5), "owner_id": stringValue(owner), "consent_epoch": numberValue(1), "consent_version": stringValue("v1"), "pending": numberValue(0), "withdrawal": numberValue(0)}
			owners := []string{owner}
			switch tc {
			case "legacy":
				rows["HEAD#"+ledger] = pk("HEAD#" + ledger)
			case "revoked":
				rows["REVOKED#"+ledger+"#"+owner] = pk("REVOKED#" + ledger + "#" + owner)
			case "legacy withdrawal":
				rows["WITHDRAW#"+ledger+"#"+owner] = pk("WITHDRAW#" + ledger + "#" + owner)
			case "legacy state":
				rows["STATE#"+ledger+"#"+owner] = pk("STATE#" + ledger + "#" + owner)
			case "pending":
				rows[h]["pending_total"] = numberValue(1)
			case "missing event":
				delete(rows, key("EVENT", fmt.Sprintf("%020d", 2)))
			case "wrong op":
				rows[key("OP", fmt.Sprintf("%032d", 2))]["owner_id"] = stringValue(ledger)
			case "bad epoch type":
				rows[key("EVENT", fmt.Sprintf("%020d", 1))]["expected_epoch"] = stringValue("0")
			case "missing finish":
				delete(rows, key("FINISH", fmt.Sprintf("%032d", 2)))
			case "wrong state":
				rows[s]["consent_epoch"] = numberValue(2)
			case "missing zero":
				delete(rows[s], "pending")
			case "withdrawal":
				rows[s]["withdrawal"] = numberValue(1)
			case "unknown attribute":
				rows[h]["unknown"] = numberValue(0)
			case "wrong roster":
				owners[0] = ledger
			case "duplicate owner":
				owners = append(owners, owner)
			case "wrong trusted head":
				head.Digest = strings.Repeat("1", 64)
			}
			client := &snapshotClient{}
			reads := 0
			client.get = func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				if in.ConsistentRead == nil || !*in.ConsistentRead || *in.TableName != "fixture" {
					t.Fatal("wrong read")
				}
				k := in.Key["pk"].(*types.AttributeValueMemberS).Value
				if k == h {
					reads++
					if reads == 2 {
						if tc == "head changed" {
							rows[h]["generation"] = numberValue(4)
						}
						if tc == "lost lease" {
							client.lost = true
						}
					}
				}
				if k == "HEAD#"+ledger && tc == "failed read" {
					return nil, ErrUnknown
				}
				return &dynamodb.GetItemOutput{Item: rows[k]}, nil
			}
			store := DynamoStore{Client: client, Table: "fixture", LedgerID: ledger}
			if tc == "no lease" {
				store.Client = client.fakeDynamo
			}
			got, err := store.InspectConsentEpochV5Restore(context.Background(), head, owners)
			if tc == "ok" {
				want := ConsentEpochV5Snapshot{Head: head, Owners: []ConsentEpochV5OwnerState{{OwnerID: owner, Epoch: 1, ConsentVersion: "v1"}}}
				if err != nil || reads != 2 || !reflect.DeepEqual(got, want) {
					t.Fatalf("got %+v err %v reads %d", got, err, reads)
				}
			} else if err != ErrUnknown || !reflect.DeepEqual(got, ConsentEpochV5Snapshot{}) {
				t.Fatalf("unsafe result %+v %v", got, err)
			}
		})
	}
}

func TestConsentEpochV5PolicyByteLimit(t *testing.T) {
	if 2*maxConsentEpochV5History*maxConsentEpochV5PolicyBytes > 16<<20 {
		t.Fatal("version text exceeds the snapshot budget")
	}
	for _, tc := range []struct {
		name, version string
		want          bool
	}{
		{"80 bytes", strings.Repeat("版", 26) + "xx", true},
		{"81 bytes", strings.Repeat("版", 26) + "xxx", false},
		{"invalid UTF-8", "v\xff", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, owner, operation := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
			version := tc.version
			e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: operation, Generation: 1, Kind: "consent_granted", PolicyVersion: version}
			e.Digest = ConsentEpochV5Digest(e)
			head := Head{LedgerID: ledger, Generation: 1, Digest: e.Digest}
			h := consentEpochV5Key(ledger, "HEAD", "")
			s := consentEpochV5Key(ledger, "STATE", owner)
			rows := map[string]snapshotV5Row{
				h: {"pk": stringValue(h), "format_version": numberValue(5), "generation": numberValue(1), "digest": stringValue(e.Digest), "pending_total": numberValue(0)},
				s: {"pk": stringValue(s), "format_version": numberValue(5), "owner_id": stringValue(owner), "consent_epoch": numberValue(1), "consent_version": stringValue(version), "pending": numberValue(0), "withdrawal": numberValue(0)},
			}
			for _, key := range []string{consentEpochV5Key(ledger, "EVENT", fmt.Sprintf("%020d", 1)), consentEpochV5Key(ledger, "OP", operation)} {
				rows[key] = consentEpochV5Item(key, e)
			}
			client := &snapshotClient{}
			client.get = func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
			}
			wrote := false
			client.write = func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
				wrote = true
				return &dynamodb.TransactWriteItemsOutput{}, nil
			}
			store := DynamoStore{Client: client, Table: "fixture", LedgerID: ledger}
			appendErr := store.AppendConsentEpochV5(context.Background(), Head{LedgerID: ledger}, e)
			replayErr := ConfirmConsentEpochV5(head, []ConsentEpochV5{e}, e)
			_, readErr := store.InspectConsentEpochV5Restore(context.Background(), head, []string{owner})
			want := tc.want
			if wrote != want || (appendErr == nil) != want || (replayErr == nil) != want || (readErr == nil) != want {
				t.Fatalf("wrote=%t append=%v replay=%v read=%v", wrote, appendErr, replayErr, readErr)
			}
		})
	}
}
