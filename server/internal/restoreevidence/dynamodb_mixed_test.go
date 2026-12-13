package restoreevidence

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type mixedReadLease struct{ calls, failAt int }

func (l *mixedReadLease) Valid(context.Context) error {
	l.calls++
	if l.calls == l.failAt {
		return errors.New("lease unavailable")
	}
	return nil
}

func mixedDynamoFixture() (DynamoStore, map[string]map[string]types.AttributeValue, Head) {
	records := mixedFixture()
	head := sealMixed(records)
	items := map[string]map[string]types.AttributeValue{
		"HEAD#" + mixedLedger: {"pk": stringValue("HEAD#" + mixedLedger), "generation": numberValue(head.Generation), "digest": stringValue(head.Digest)},
	}
	for _, record := range records {
		if record.V1 != nil {
			e := record.V1
			key := fmt.Sprintf("EVENT#%s#%020d", mixedLedger, e.Generation)
			items[key] = map[string]types.AttributeValue{"pk": stringValue(key), "ledger_id": stringValue(e.LedgerID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "related_operation_id": stringValue(e.RelatedOperationID), "policy_version": stringValue(e.PolicyVersion), "kind": stringValue(e.Kind), "generation": numberValue(e.Generation), "previous": stringValue(e.Previous), "digest": stringValue(e.Digest)}
		} else {
			e := record.V2
			key := fmt.Sprintf("EVENT#%s#%020d", mixedLedger, e.Generation)
			items[key] = map[string]types.AttributeValue{"pk": stringValue(key), "ledger_id": stringValue(e.LedgerID), "owner_id": stringValue(e.OwnerID), "operation_id": stringValue(e.OperationID), "request_operation_id": stringValue(e.RequestOperationID), "requested_at": stringValue(e.RequestedAt), "format_version": numberValue(2), "kind": stringValue(e.Kind), "generation": numberValue(e.Generation), "previous": stringValue(e.Previous), "digest": stringValue(e.Digest)}
		}
	}
	store := DynamoStore{Table: "fixture", LedgerID: mixedLedger}
	return store, items, head
}

func mixedClient(t *testing.T, items map[string]map[string]types.AttributeValue) fakeDynamo {
	t.Helper()
	return fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		if in == nil || in.ConsistentRead == nil || !*in.ConsistentRead || in.TableName == nil || *in.TableName != "fixture" || len(in.Key) != 1 {
			t.Fatal("read was not a strongly consistent exact base-table key")
		}
		key, ok := in.Key["pk"].(*types.AttributeValueMemberS)
		if !ok || key == nil {
			t.Fatal("invalid key")
		}
		return &dynamodb.GetItemOutput{Item: items[key.Value]}, nil
	}}
}

func TestInspectMixedReadSupportsUnversionedV1AndExplicitV2(t *testing.T) {
	s, items, head := mixedDynamoFixture()
	s.Client = mixedClient(t, items)
	lease := &mixedReadLease{}
	got, err := s.InspectMixedRead(context.Background(), lease, int(head.Generation), []string{mixedOwner})
	if err != nil || got.Head != head || len(got.Inspection.Withdrawals) != 1 || !got.Inspection.Withdrawals[0].Completed || len(got.Inspection.ConsentEvents) != 1 {
		t.Fatalf("unexpected inspection: %#v, %v", got, err)
	}
	if lease.calls != int(head.Generation)+3 {
		t.Fatalf("lease checks: %d", lease.calls)
	}
}

func TestInspectMixedReadRejectsUncertainOrAmbiguousEvidence(t *testing.T) {
	event1 := fmt.Sprintf("EVENT#%s#%020d", mixedLedger, 1)
	event4 := fmt.Sprintf("EVENT#%s#%020d", mixedLedger, 4)
	headKey := "HEAD#" + mixedLedger
	cases := map[string]func(map[string]map[string]types.AttributeValue){
		"missing event":        func(m map[string]map[string]types.AttributeValue) { delete(m, event1) },
		"wrong event key":      func(m map[string]map[string]types.AttributeValue) { m[event1]["pk"] = stringValue("wrong") },
		"wrong ledger":         func(m map[string]map[string]types.AttributeValue) { m[event1]["ledger_id"] = stringValue(mixedOther) },
		"wrong attribute type": func(m map[string]map[string]types.AttributeValue) { m[event1]["owner_id"] = numberValue(3) },
		"typed nil attribute": func(m map[string]map[string]types.AttributeValue) {
			m[event1]["owner_id"] = (*types.AttributeValueMemberS)(nil)
		},
		"explicit legacy version": func(m map[string]map[string]types.AttributeValue) { m[event1]["format_version"] = numberValue(1) },
		"ambiguous v1 fields":     func(m map[string]map[string]types.AttributeValue) { m[event1]["requested_at"] = stringValue("x") },
		"missing v1 field":        func(m map[string]map[string]types.AttributeValue) { delete(m[event1], "policy_version") },
		"v2 missing version":      func(m map[string]map[string]types.AttributeValue) { delete(m[event4], "format_version") },
		"v2 unknown version":      func(m map[string]map[string]types.AttributeValue) { m[event4]["format_version"] = numberValue(3) },
		"v2 noncanonical version": func(m map[string]map[string]types.AttributeValue) {
			m[event4]["format_version"] = &types.AttributeValueMemberN{Value: "2.0"}
		},
		"v2 string version": func(m map[string]map[string]types.AttributeValue) { m[event4]["format_version"] = stringValue("2") },
		"v2 mixed fields":   func(m map[string]map[string]types.AttributeValue) { m[event4]["policy_version"] = stringValue("v1") },
		"v2 missing time":   func(m map[string]map[string]types.AttributeValue) { delete(m[event4], "requested_at") },
		"v2 changed time": func(m map[string]map[string]types.AttributeValue) {
			m[event4]["requested_at"] = stringValue("2026-11-24T15:00:01Z")
		},
		"head typed nil": func(m map[string]map[string]types.AttributeValue) {
			m[headKey]["pk"] = (*types.AttributeValueMemberS)(nil)
		},
		"head unknown attribute": func(m map[string]map[string]types.AttributeValue) { m[headKey]["extra"] = stringValue("x") },
		"head noncanonical generation": func(m map[string]map[string]types.AttributeValue) {
			m[headKey]["generation"] = &types.AttributeValueMemberN{Value: "05"}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s, items, _ := mixedDynamoFixture()
			mutate(items)
			s.Client = mixedClient(t, items)
			got, err := s.InspectMixedRead(context.Background(), &mixedReadLease{}, 10, []string{mixedOwner})
			if !errors.Is(err, ErrUnknown) || !reflect.DeepEqual(got, UntrustedDynamoInspection{}) {
				t.Fatalf("unconfirmed evidence accepted: %#v, %v", got, err)
			}
		})
	}
}

func TestInspectMixedReadRejectsHeadChangesLeaseLossAndLimits(t *testing.T) {
	s, items, _ := mixedDynamoFixture()
	s.Client = mixedClient(t, items)
	if got, err := s.InspectMixedRead(context.Background(), nil, 10, []string{mixedOwner}); !errors.Is(err, ErrUnknown) || !reflect.DeepEqual(got, UntrustedDynamoInspection{}) {
		t.Fatalf("missing lease accepted: %#v, %v", got, err)
	}
	for _, limit := range []int{-1, 0, 4, maxMixedReadEvents + 1} {
		s, items, _ := mixedDynamoFixture()
		s.Client = mixedClient(t, items)
		if got, err := s.InspectMixedRead(context.Background(), &mixedReadLease{}, limit, []string{mixedOwner}); !errors.Is(err, ErrUnknown) || !reflect.DeepEqual(got, UntrustedDynamoInspection{}) {
			t.Fatalf("limit %d accepted: %#v, %v", limit, got, err)
		}
	}
	for _, failAt := range []int{1, 2, 6, 7, 8} {
		s, items, _ := mixedDynamoFixture()
		s.Client = mixedClient(t, items)
		if got, err := s.InspectMixedRead(context.Background(), &mixedReadLease{failAt: failAt}, 10, []string{mixedOwner}); !errors.Is(err, ErrUnknown) || !reflect.DeepEqual(got, UntrustedDynamoInspection{}) {
			t.Fatalf("lost lease at %d accepted: %#v, %v", failAt, got, err)
		}
	}
	for _, failure := range []string{"changed head", "changed digest", "head attribute added", "nil event response", "event error", "overflow head", "empty head"} {
		t.Run(failure, func(t *testing.T) {
			s, items, _ := mixedDynamoFixture()
			if failure == "overflow head" {
				items["HEAD#"+mixedLedger]["generation"] = numberValue(math.MaxUint64)
			}
			if failure == "empty head" {
				items["HEAD#"+mixedLedger]["generation"] = numberValue(0)
				items["HEAD#"+mixedLedger]["digest"] = stringValue("")
			}
			client := mixedClient(t, items)
			headReads := 0
			s.Client = fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				key := in.Key["pk"].(*types.AttributeValueMemberS).Value
				if key == "HEAD#"+mixedLedger {
					headReads++
					if failure == "changed head" && headReads == 2 {
						return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"pk": stringValue(key), "generation": numberValue(6), "digest": stringValue("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}, nil
					}
					if failure == "changed digest" && headReads == 2 {
						return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"pk": stringValue(key), "generation": numberValue(5), "digest": stringValue("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")}}, nil
					}
					if failure == "head attribute added" && headReads == 2 {
						item := make(map[string]types.AttributeValue)
						for k, v := range items[key] {
							item[k] = v
						}
						item["unknown"] = stringValue("changed")
						return &dynamodb.GetItemOutput{Item: item}, nil
					}
				} else if failure == "nil event response" {
					return nil, nil
				} else if failure == "event error" {
					return nil, errors.New("timeout")
				}
				return client.get(in)
			}}
			if got, err := s.InspectMixedRead(context.Background(), &mixedReadLease{}, 10, []string{mixedOwner}); !errors.Is(err, ErrUnknown) || !reflect.DeepEqual(got, UntrustedDynamoInspection{}) {
				t.Fatalf("%s accepted: %#v, %v", failure, got, err)
			}
		})
	}
}

func TestInspectMixedReadRejectsRetainedByteBudgetWithoutFurtherReads(t *testing.T) {
	const total = 60
	policy := strings.Repeat("p", 300<<10) // Each item is smaller than DynamoDB's item size limit.
	digest := strings.Repeat("a", 64)
	headKey := "HEAD#" + mixedLedger
	reads, headReads := 0, 0
	s := DynamoStore{Table: "fixture", LedgerID: mixedLedger}
	s.Client = fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		if in.ConsistentRead == nil || !*in.ConsistentRead {
			t.Fatal("read was not strong")
		}
		key := in.Key["pk"].(*types.AttributeValueMemberS).Value
		if key == headKey {
			headReads++
			return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{"pk": stringValue(key), "generation": numberValue(total), "digest": stringValue(digest)}}, nil
		}
		reads++
		gen := uint64(reads)
		return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{
			"pk": stringValue(key), "ledger_id": stringValue(mixedLedger), "owner_id": stringValue(mixedOwner),
			"operation_id": stringValue(fmt.Sprintf("%032x", gen)), "related_operation_id": stringValue(""),
			"policy_version": stringValue(policy), "kind": stringValue("send_started"), "generation": numberValue(gen),
			"previous": stringValue(""), "digest": stringValue(digest),
		}}, nil
	}}
	got, err := s.InspectMixedRead(context.Background(), &mixedReadLease{}, total, []string{mixedOwner})
	if !errors.Is(err, ErrUnknown) || !reflect.DeepEqual(got, UntrustedDynamoInspection{}) {
		t.Fatalf("oversized history accepted: %#v, %v", got, err)
	}
	perEvent := len(mixedLedger) + len(mixedOwner) + 32 + len(policy) + len("send_started") + len(digest)
	if reads != maxMixedHistoryBytes/perEvent+1 || headReads != 1 {
		t.Fatalf("continued reading after limit: event reads=%d head reads=%d", reads, headReads)
	}
}
