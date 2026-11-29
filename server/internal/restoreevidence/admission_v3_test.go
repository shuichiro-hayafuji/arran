package restoreevidence

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestAdmissionV3AtomicReadback(t *testing.T) {
	ledger, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	parent := WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Generation: 1, Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z"}
	parent.Digest = WithdrawalV2Digest(parent)
	e := AdmissionV3{Version: 3, LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Generation: 2, PreparationOperationID: parent.OperationID, PreparationGeneration: 1, PreparationDigest: parent.Digest, LogicalAt: "2026-11-29T01:02:04Z", Previous: parent.Digest}
	e.Digest = AdmissionV3Digest(e)
	key := func(prefix string) string { return prefix + "#" + ledger + "#" + parent.OperationID }
	rows := map[string]map[string]types.AttributeValue{
		key("OP"):                                {"pk": stringValue(key("OP")), "format_version": numberValue(2), "owner_id": stringValue(owner), "kind": stringValue(parent.Kind), "request_operation_id": stringValue(""), "requested_at": stringValue(parent.RequestedAt), "generation": numberValue(1), "digest": stringValue(parent.Digest)},
		fmt.Sprintf("EVENT#%s#%020d", ledger, 1): {"pk": stringValue(fmt.Sprintf("EVENT#%s#%020d", ledger, 1)), "format_version": numberValue(2), "ledger_id": stringValue(ledger), "owner_id": stringValue(owner), "operation_id": stringValue(parent.OperationID), "request_operation_id": stringValue(""), "kind": stringValue(parent.Kind), "requested_at": stringValue(parent.RequestedAt), "generation": numberValue(1), "previous": stringValue(""), "digest": stringValue(parent.Digest)},
		"WITHDRAW#" + ledger + "#" + owner:       {"pk": stringValue("WITHDRAW#" + ledger + "#" + owner), "operation_id": stringValue(parent.OperationID), "requested_at": stringValue(parent.RequestedAt)},
		key("FENCED"):                            {"pk": stringValue(key("FENCED")), "owner_id": stringValue(owner), "kind": stringValue(parent.Kind), "generation": numberValue(1), "digest": stringValue(parent.Digest), "format_version": numberValue(2)},
	}
	calls, reads := 0, 0
	str := func(m map[string]types.AttributeValue, k string) string {
		if x, ok := m[k].(*types.AttributeValueMemberS); ok && x != nil {
			return x.Value
		}
		return ""
	}
	rows["HEAD#"+ledger] = map[string]types.AttributeValue{"pk": stringValue("HEAD#" + ledger), "generation": numberValue(1), "digest": stringValue(parent.Digest)}
	rows["STATE#"+ledger+"#"+owner] = map[string]types.AttributeValue{"initialized": numberValue(1), "withdrawal": numberValue(1), "pending": numberValue(0), "consent_version": stringValue("v1")}
	lost, mutate := false, false
	mutateCompletion := ""
	fake := fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		reads++
		if in.ConsistentRead == nil || !*in.ConsistentRead {
			t.Fatal("not strongly consistent")
		}
		return &dynamodb.GetItemOutput{Item: rows[str(in.Key, "pk")]}, nil
	}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		calls++
		if len(in.TransactItems) == 14 {
			u := in.TransactItems[0].Update
			if u == nil || str(u.Key, "pk") != "HEAD#"+ledger || u.ConditionExpression == nil || *u.ConditionExpression != "#g = :old AND #d = :previous" || u.UpdateExpression == nil || *u.UpdateExpression != "SET #g = :next, #d = :digest" || !reflect.DeepEqual(u.ExpressionAttributeNames, map[string]string{"#g": "generation", "#d": "digest"}) {
				t.Fatal("invalid head guard")
			}
			if mutateCompletion == "state" {
				rows["STATE#"+ledger+"#"+owner]["pending"] = numberValue(1)
			}
			if mutateCompletion == "parent" {
				rows["WITHDRAW#"+ledger+"#"+owner]["requested_at"] = stringValue("changed")
			}
			expectedKeys := []string{"OP#" + ledger + "#" + parent.OperationID, "FENCED#" + ledger + "#" + parent.OperationID, fmt.Sprintf("EVENT#%s#%020d", ledger, parent.Generation), "WITHDRAW#" + ledger + "#" + owner, "OP#" + ledger + "#" + e.OperationID, "FENCED#" + ledger + "#" + e.OperationID, fmt.Sprintf("EVENT#%s#%020d", ledger, e.Generation), "ADMISSION#" + ledger + "#" + parent.OperationID}
			expectedFields := [][]string{{"owner_id", "kind", "generation", "digest", "format_version", "requested_at", "request_operation_id"}, {"owner_id", "kind", "generation", "digest", "format_version"}, {"owner_id", "kind", "generation", "digest", "format_version", "ledger_id", "operation_id", "request_operation_id", "requested_at", "previous"}, {"operation_id", "requested_at"}, {"owner_id", "kind", "generation", "digest", "format_version"}, {"owner_id", "kind", "generation", "digest", "format_version"}, {"owner_id", "kind", "generation", "digest", "format_version", "ledger_id", "operation_id", "preparation_operation_id", "preparation_generation", "preparation_digest", "logical_at", "previous"}, {"owner_id", "operation_id", "digest"}}
			for i, wantKey := range expectedKeys {
				c := in.TransactItems[5+i].ConditionCheck
				if c == nil || str(c.Key, "pk") != wantKey {
					t.Fatal("wrong parent key")
				}
				fields := append([]string(nil), expectedFields[i]...)
				sort.Strings(fields)
				parts := make([]string, 0, len(fields))
				for n, field := range fields {
					name := fmt.Sprintf("#n%d", n)
					value := fmt.Sprintf(":v%d", n)
					parts = append(parts, name+" = "+value)
					if c.ExpressionAttributeNames[name] != field || !reflect.DeepEqual(c.ExpressionAttributeValues[value], rows[wantKey][field]) {
						return nil, errors.New("parent mismatch")
					}
				}
				if len(c.ExpressionAttributeNames) != len(fields) || len(c.ExpressionAttributeValues) != len(fields) || c.ConditionExpression == nil || *c.ConditionExpression != strings.Join(parts, " AND ") {
					t.Fatal("incomplete condition")
				}
			}
			state := in.TransactItems[13].ConditionCheck
			stateKey := "STATE#" + ledger + "#" + owner
			if state == nil || str(state.Key, "pk") != stateKey || state.ConditionExpression == nil || *state.ConditionExpression != "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)" || !reflect.DeepEqual(state.ExpressionAttributeNames, map[string]string{"#init": "initialized", "#withdrawal": "withdrawal", "#pending": "pending", "#consent": "consent_version"}) || !reflect.DeepEqual(state.ExpressionAttributeValues, map[string]types.AttributeValue{":one": numberValue(1), ":zero": numberValue(0), ":stringType": stringValue("S")}) {
				t.Fatal("invalid state check")
			}
			stateRow := rows[stateKey]
			if !reflect.DeepEqual(stateRow["initialized"], numberValue(1)) || !reflect.DeepEqual(stateRow["withdrawal"], numberValue(1)) || !reflect.DeepEqual(stateRow["pending"], numberValue(0)) {
				return nil, errors.New("state changed")
			}
			if _, ok := stateRow["consent_version"].(*types.AttributeValueMemberS); !ok {
				return nil, errors.New("consent changed")
			}
			keys := map[string]bool{}
			for _, it := range in.TransactItems {
				var key string
				if it.Put != nil {
					key = str(it.Put.Item, "pk")
					if rows[key] != nil || it.Put.ConditionExpression == nil || *it.Put.ConditionExpression != "attribute_not_exists(pk)" {
						return nil, errors.New("duplicate")
					}
				}
				if it.Update != nil {
					key = str(it.Update.Key, "pk")
					row := rows[key]
					if row == nil || !reflect.DeepEqual(row["generation"], it.Update.ExpressionAttributeValues[":old"]) || !reflect.DeepEqual(row["digest"], it.Update.ExpressionAttributeValues[":previous"]) {
						return nil, errors.New("head conflict")
					}
				}
				if it.ConditionCheck != nil {
					c := it.ConditionCheck
					key = str(c.Key, "pk")
					row := rows[key]
					if row == nil {
						return nil, errors.New("missing condition")
					}
					if key != "STATE#"+ledger+"#"+owner {
						for n, field := range c.ExpressionAttributeNames {
							v := strings.Replace(n, "#n", ":v", 1)
							if !reflect.DeepEqual(row[field], c.ExpressionAttributeValues[v]) {
								return nil, errors.New("changed parent")
							}
						}
					}
				}
				if key == "" || keys[key] {
					t.Fatal("duplicate transaction key")
				}
				keys[key] = true
			}
			for _, it := range in.TransactItems {
				if it.Put != nil {
					rows[str(it.Put.Item, "pk")] = it.Put.Item
				}
				if it.Update != nil {
					row := rows[str(it.Update.Key, "pk")]
					row["generation"] = it.Update.ExpressionAttributeValues[":next"]
					row["digest"] = it.Update.ExpressionAttributeValues[":digest"]
				}
			}
			if lost {
				return nil, errors.New("response lost")
			}
			return &dynamodb.TransactWriteItemsOutput{}, nil
		}
		if len(in.TransactItems) != 11 {
			t.Fatalf("transaction size %d", len(in.TransactItems))
		}
		keys := map[string]bool{}
		for _, item := range in.TransactItems {
			var key string
			switch {
			case item.Put != nil:
				key = str(item.Put.Item, "pk")
			case item.Update != nil:
				key = str(item.Update.Key, "pk")
			case item.ConditionCheck != nil:
				key = str(item.ConditionCheck.Key, "pk")
			default:
				t.Fatal("unexpected transaction item")
			}
			if key == "" || keys[key] {
				t.Fatal("duplicate or empty transaction key")
			}
			keys[key] = true
		}
		if mutate {
			rows["WITHDRAW#"+ledger+"#"+owner]["requested_at"] = stringValue("2026-11-29T01:02:05Z")
		}
		u := in.TransactItems[0].Update
		if u == nil || u.ConditionExpression == nil || *u.ConditionExpression != "#g = :old AND #d = :previous" || u.UpdateExpression == nil || *u.UpdateExpression != "SET #g = :next, #d = :digest" {
			t.Fatal("unguarded head")
		}
		headrow := rows[str(u.Key, "pk")]
		if headrow == nil || headrow["generation"].(*types.AttributeValueMemberN).Value != u.ExpressionAttributeValues[":old"].(*types.AttributeValueMemberN).Value || str(headrow, "digest") != str(u.ExpressionAttributeValues, ":previous") {
			return nil, errors.New("head conflict")
		}
		for _, it := range in.TransactItems {
			if it.Put != nil {
				if it.Put.ConditionExpression == nil || *it.Put.ConditionExpression != "attribute_not_exists(pk)" {
					t.Fatal("unguarded put")
				}
				if rows[str(it.Put.Item, "pk")] != nil {
					return nil, errors.New("duplicate")
				}
			}
		}
		for _, i := range []int{5, 6, 7} {
			c := in.TransactItems[i].ConditionCheck
			if c == nil || c.ConditionExpression == nil || str(c.ExpressionAttributeValues, ":owner") != owner || str(c.ExpressionAttributeValues, ":digest") != parent.Digest || c.ExpressionAttributeValues[":generation"].(*types.AttributeValueMemberN).Value != "1" || c.ExpressionAttributeValues[":version"].(*types.AttributeValueMemberN).Value != "2" {
				t.Fatal("parent condition absent")
			}
			row := rows[str(c.Key, "pk")]
			if row == nil || str(row, "owner_id") != owner || str(row, "digest") != parent.Digest {
				return nil, errors.New("parent mismatch")
			}
		}
		fence := in.TransactItems[6].ConditionCheck
		wantNames := map[string]string{"#kind": "kind", "#generation": "generation"}
		wantValues := map[string]types.AttributeValue{":owner": stringValue(owner), ":kind": stringValue(parent.Kind), ":generation": numberValue(parent.Generation), ":digest": stringValue(parent.Digest), ":version": numberValue(2)}
		if !reflect.DeepEqual(fence.ExpressionAttributeNames, wantNames) || !reflect.DeepEqual(fence.ExpressionAttributeValues, wantValues) {
			t.Fatal("fence bindings mismatch")
		}
		if str(fence.Key, "pk") != key("FENCED") || *fence.ConditionExpression != "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version" || fence.ExpressionAttributeNames["#kind"] != "kind" || fence.ExpressionAttributeNames["#generation"] != "generation" || str(fence.ExpressionAttributeValues, ":kind") != parent.Kind {
			t.Fatal("incorrect fence check")
		}
		parentEvent := in.TransactItems[7].ConditionCheck
		wantEventNames := map[string]string{"#kind": "kind", "#generation": "generation", "#previous": "previous"}
		wantEventValues := map[string]types.AttributeValue{":owner": stringValue(owner), ":kind": stringValue(parent.Kind), ":generation": numberValue(parent.Generation), ":digest": stringValue(parent.Digest), ":version": numberValue(2), ":ledger": stringValue(ledger), ":operation": stringValue(parent.OperationID), ":requested": stringValue(parent.RequestedAt), ":empty": stringValue(""), ":previous": stringValue(parent.Previous)}
		if !reflect.DeepEqual(parentEvent.ExpressionAttributeNames, wantEventNames) || !reflect.DeepEqual(parentEvent.ExpressionAttributeValues, wantEventValues) {
			t.Fatal("parent event bindings mismatch")
		}
		if str(parentEvent.Key, "pk") != fmt.Sprintf("EVENT#%s#%020d", ledger, parent.Generation) || *parentEvent.ConditionExpression != "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version AND ledger_id = :ledger AND operation_id = :operation AND requested_at = :requested AND request_operation_id = :empty AND #previous = :previous" || parentEvent.ExpressionAttributeNames["#previous"] != "previous" || str(parentEvent.ExpressionAttributeValues, ":ledger") != ledger || str(parentEvent.ExpressionAttributeValues, ":operation") != parent.OperationID || str(parentEvent.ExpressionAttributeValues, ":requested") != parent.RequestedAt || str(parentEvent.ExpressionAttributeValues, ":empty") != "" || str(parentEvent.ExpressionAttributeValues, ":previous") != parent.Previous {
			t.Fatal("incorrect parent event check")
		}
		if _, ok := parentEvent.ExpressionAttributeValues[":empty"].(*types.AttributeValueMemberS); !ok {
			t.Fatal("empty binding missing")
		}
		op := in.TransactItems[5].ConditionCheck
		if *op.ConditionExpression != "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version AND requested_at = :requested AND request_operation_id = :empty" || str(rows[str(op.Key, "pk")], "requested_at") != str(op.ExpressionAttributeValues, ":requested") || str(rows[str(op.Key, "pk")], "request_operation_id") != str(op.ExpressionAttributeValues, ":empty") {
			return nil, errors.New("parent op mismatch")
		}
		c := in.TransactItems[8].ConditionCheck
		if c == nil || c.ConditionExpression == nil || *c.ConditionExpression != "operation_id = :operation AND requested_at = :requested" {
			t.Fatal("withdrawal condition absent")
		}
		row := rows[str(c.Key, "pk")]
		if row == nil || str(row, "operation_id") != str(c.ExpressionAttributeValues, ":operation") || str(row, "requested_at") != str(c.ExpressionAttributeValues, ":requested") {
			return nil, errors.New("withdrawal mismatch")
		}
		finish := in.TransactItems[9].ConditionCheck
		if finish == nil || finish.ConditionExpression == nil || *finish.ConditionExpression != "attribute_not_exists(pk)" {
			t.Fatal("finish condition absent")
		}
		if rows[str(finish.Key, "pk")] != nil {
			return nil, errors.New("already completed")
		}
		state := in.TransactItems[10].ConditionCheck
		if state == nil || state.ConditionExpression == nil || *state.ConditionExpression != "#init = :one AND #withdrawal = :one AND #pending = :zero AND attribute_type(#consent, :stringType)" {
			t.Fatal("state condition absent")
		}
		stateRow := rows[str(state.Key, "pk")]
		if stateRow == nil || stateRow["initialized"].(*types.AttributeValueMemberN).Value != "1" || stateRow["withdrawal"].(*types.AttributeValueMemberN).Value != "1" || stateRow["pending"].(*types.AttributeValueMemberN).Value != "0" {
			return nil, errors.New("state missing")
		}
		for _, it := range in.TransactItems {
			if it.Put != nil {
				rows[str(it.Put.Item, "pk")] = it.Put.Item
			}
		}
		headrow["generation"] = u.ExpressionAttributeValues[":next"]
		headrow["digest"] = u.ExpressionAttributeValues[":digest"]
		if lost {
			return nil, errors.New("response lost")
		}
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}}
	s := DynamoStore{Client: fake, Table: "table", LedgerID: ledger}
	head := Head{LedgerID: ledger, Generation: 1, Digest: parent.Digest}
	expected := e
	expected.Version, expected.Generation, expected.Previous, expected.Digest = 4, 0, "", ""
	if _, _, err := s.LookupAdmissionV3(context.Background(), expected, nil, parent); err == nil || reads != 0 {
		t.Fatal("unknown expected version reached storage")
	}
	mutate = true
	if err := s.AppendAdmissionV3(context.Background(), head, parent, e); err == nil {
		t.Fatal("changed marker accepted")
	}
	mutate = false
	rows["WITHDRAW#"+ledger+"#"+owner]["requested_at"] = stringValue(parent.RequestedAt)
	rows[key("FINISH")] = map[string]types.AttributeValue{"pk": stringValue(key("FINISH"))}
	if err := s.AppendAdmissionV3(context.Background(), head, parent, e); err == nil {
		t.Fatal("completed preparation accepted")
	}
	delete(rows, key("FINISH"))
	lost = true
	if err := s.AppendAdmissionV3(context.Background(), head, parent, e); err == nil {
		t.Fatal("lost response accepted")
	}
	lost = false
	if err := s.ConfirmAdmissionV3(context.Background(), e, parent); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.readMixedEvent(context.Background(), e.Generation)
	if err != nil || loaded.Version != 3 || loaded.V3 == nil || *loaded.V3 != e {
		t.Fatalf("v3 round trip %+v %v", loaded, err)
	}
	second := e
	second.Generation = 3
	second.Previous = e.Digest
	second.OperationID = "cccccccccccccccccccccccccccccccc"
	second.Digest = AdmissionV3Digest(second)
	if err := s.AppendAdmissionV3(context.Background(), Head{LedgerID: ledger, Generation: 2, Digest: e.Digest}, parent, second); err == nil {
		t.Fatal("second admission accepted")
	}
	completion := CompletionV4{Version: 4, LedgerID: ledger, OwnerID: owner, OperationID: "dddddddddddddddddddddddddddddddd", RequestOperationID: parent.OperationID, AdmissionOperationID: e.OperationID, AdmissionGeneration: e.Generation, AdmissionDigest: e.Digest, EligibleAt: "2026-11-29T15:00:00Z", ProcessedAt: "2026-11-29T15:00:01Z", Generation: 3, Previous: e.Digest}
	completion.Digest = CompletionV4Digest(completion)
	completionExpected := completion
	completionExpected.Generation = 0
	completionExpected.Previous = ""
	completionExpected.Digest = ""
	for _, change := range []func(*WithdrawalV2, *AdmissionV3, *CompletionV4){
		func(p *WithdrawalV2, a *AdmissionV3, c *CompletionV4) {
			p.OwnerID = "11111111111111111111111111111111"
			p.Digest = WithdrawalV2Digest(*p)
		},
		func(p *WithdrawalV2, a *AdmissionV3, c *CompletionV4) {
			p.LedgerID = "11111111111111111111111111111111"
			p.Digest = WithdrawalV2Digest(*p)
		},
		func(p *WithdrawalV2, a *AdmissionV3, c *CompletionV4) {
			a.PreparationGeneration++
			a.Digest = AdmissionV3Digest(*a)
			c.AdmissionDigest = a.Digest
		},
		func(p *WithdrawalV2, a *AdmissionV3, c *CompletionV4) {
			a.LogicalAt = "2026-11-29T01:02:02Z"
			a.Digest = AdmissionV3Digest(*a)
			c.AdmissionDigest = a.Digest
		},
	} {
		pp, aa, cc := parent, e, completionExpected
		change(&pp, &aa, &cc)
		before := reads
		if _, _, err := s.LookupCompletionV4(context.Background(), cc, nil, pp, aa); err == nil || reads != before {
			t.Fatal("invalid parent read from store")
		}
	}
	wrongAttempt := completion
	wrongAttempt.OperationID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	wrongAttempt.Digest = CompletionV4Digest(wrongAttempt)
	beforeReads := reads
	if _, _, err := s.LookupCompletionV4(context.Background(), completionExpected, &wrongAttempt, parent, e); err == nil || reads != beforeReads {
		t.Fatal("different attempt read from store")
	}
	for _, mutation := range []string{"state", "parent"} {
		mutateCompletion = mutation
		if err := s.AppendCompletionV4(context.Background(), Head{LedgerID: ledger, Generation: e.Generation, Digest: e.Digest}, parent, e, completion); err == nil {
			t.Fatalf("%s mutation accepted", mutation)
		}
		rows["STATE#"+ledger+"#"+owner]["pending"] = numberValue(0)
		rows["WITHDRAW#"+ledger+"#"+owner]["requested_at"] = stringValue(parent.RequestedAt)
	}
	mutateCompletion = ""
	lost = true
	if err := s.AppendCompletionV4(context.Background(), Head{LedgerID: ledger, Generation: e.Generation, Digest: e.Digest}, parent, e, completion); err == nil {
		t.Fatal("lost completion response accepted")
	}
	lost = false
	absent, found, err := s.LookupCompletionV4(context.Background(), completionExpected, &completion, parent, e)
	if err != nil || absent || !found {
		t.Fatalf("completion retry failed: %v", err)
	}
	headRow := rows["HEAD#"+ledger]
	delete(rows, "HEAD#"+ledger)
	if _, _, err := s.LookupCompletionV4(context.Background(), completionExpected, &completion, parent, e); err == nil {
		t.Fatal("missing head accepted")
	}
	rows["HEAD#"+ledger] = headRow
	headRow["generation"] = numberValue(2)
	if _, _, err := s.LookupCompletionV4(context.Background(), completionExpected, &completion, parent, e); err == nil {
		t.Fatal("rolled back head accepted")
	}
	headRow["generation"] = numberValue(3)
	headRow["digest"] = stringValue(strings.Repeat("f", 64))
	if _, _, err := s.LookupCompletionV4(context.Background(), completionExpected, &completion, parent, e); err == nil {
		t.Fatal("wrong head digest accepted")
	}
	headRow["digest"] = stringValue(completion.Digest)
	delete(rows, "FINISH#"+ledger+"#"+parent.OperationID)
	if err := s.ConfirmCompletionV4(context.Background(), completion, parent, e); err == nil {
		t.Fatal("missing completion marker accepted")
	}
	delete(rows, "ADMISSION#"+ledger+"#"+parent.OperationID)
	if err := s.ConfirmAdmissionV3(context.Background(), e, parent); err == nil {
		t.Fatal("missing marker confirmed")
	}
	wrong := e
	wrong.LogicalAt = "2026-11-29T01:02:04.000000001Z"
	wrong.Digest = AdmissionV3Digest(wrong)
	before := calls
	if err := s.AppendAdmissionV3(context.Background(), head, parent, wrong); err == nil || calls != before {
		t.Fatal("noncanonical precision sent")
	}

}

func TestAdmissionV3History(t *testing.T) {
	ledger, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	p := WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Generation: 1, Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z"}
	p.Digest = WithdrawalV2Digest(p)
	e := AdmissionV3{Version: 3, LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Generation: 2, PreparationOperationID: p.OperationID, PreparationGeneration: 1, PreparationDigest: p.Digest, LogicalAt: "2026-11-29T01:02:04Z", Previous: p.Digest}
	e.Digest = AdmissionV3Digest(e)
	head := Head{LedgerID: ledger, Generation: 2, Digest: e.Digest}
	records := []MixedRecord{{Version: 2, V2: &p}, {Version: 3, V3: &e}}
	if _, err := InspectMixedHistory(head, records, []string{owner}); err != nil {
		t.Fatal(err)
	}
	e.PreparationDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	e.Digest = AdmissionV3Digest(e)
	head.Digest = e.Digest
	if _, err := InspectMixedHistory(head, records, []string{owner}); err == nil {
		t.Fatal("wrong parent accepted")
	}
	p.RequestedAt = "2026-11-29T14:59:00Z"
	p.Digest = WithdrawalV2Digest(p)
	e.PreparationDigest, e.Previous, e.LogicalAt = p.Digest, p.Digest, "2026-11-29T15:01:00Z"
	e.Digest = AdmissionV3Digest(e)
	head.Digest = e.Digest
	inspection, err := InspectMixedHistory(head, records, []string{owner})
	if err != nil || len(inspection.Admissions) != 1 || inspection.Admissions[0].LogicalAt != e.LogicalAt || inspection.Withdrawals[0].RequestedAt != p.RequestedAt {
		t.Fatal("preparation and acceptance times conflated")
	}
	if _, err := PlanOwnerStates(head, records, []string{owner}); err == nil {
		t.Fatal("legacy owner plan accepted v3")
	}
	invalid := append(append([]MixedRecord{}, records...), MixedRecord{Version: 4})
	head.Generation = 3
	partial, err := InspectMixedHistory(head, invalid, []string{owner})
	if err == nil || len(partial.Withdrawals) != 0 || len(partial.Admissions) != 0 {
		t.Fatal("unknown version returned partial history")
	}
}
