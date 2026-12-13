package restoreevidence

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestConsentEpochV5AtomicCandidateAndFixedReceipt(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "consent_granted", PolicyVersion: "v1", ExpectedEpoch: 2, Generation: 4, Previous: strings.Repeat("a", 64)}
	e.Digest = ConsentEpochV5Digest(e)
	head := Head{LedgerID: ledger, Generation: 3, Digest: e.Previous}
	records := map[string]map[string]types.AttributeValue{}
	writes := 0
	f := fakeDynamo{write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		writes++
		if len(in.TransactItems) != 6 {
			t.Fatal("missing atomic items")
		}
		h := in.TransactItems[0].Update
		o := in.TransactItems[1].Update
		if h == nil || o == nil || !strings.Contains(*h.ConditionExpression, "format_version = :version") || !strings.Contains(*o.ConditionExpression, "#epoch = :epoch") || !strings.Contains(*o.ConditionExpression, "#pending = :zero") || o.ExpressionAttributeValues[":epoch"].(*types.AttributeValueMemberN).Value != "2" || o.ExpressionAttributeValues[":nextEpoch"].(*types.AttributeValueMemberN).Value != "3" {
			t.Fatal("missing version, expected epoch or pending conditions")
		}
		legacy := in.TransactItems[4].ConditionCheck
		if legacy == nil || legacy.Key["pk"].(*types.AttributeValueMemberS).Value != "REVOKED#"+ledger+"#"+owner || *legacy.ConditionExpression != "attribute_not_exists(pk)" {
			t.Fatal("legacy revocation marker not fenced")
		}
		for _, item := range in.TransactItems[2:4] {
			p := item.Put
			if p == nil || *p.ConditionExpression != "attribute_not_exists(pk)" {
				t.Fatal("receipt is not immutable")
			}
			records[p.Item["pk"].(*types.AttributeValueMemberS).Value] = p.Item
		}
		return nil, errors.New("response lost after commit")
	}, get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		if in.ConsistentRead == nil || !*in.ConsistentRead {
			t.Fatal("read was not strong")
		}
		return &dynamodb.GetItemOutput{Item: records[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}}
	s := DynamoStore{Client: f, Table: "fixture", LedgerID: ledger}
	if !errors.Is(s.AppendConsentEpochV5(context.Background(), head, e), ErrUnknown) {
		t.Fatal("uncertain response accepted")
	}
	if s.ConfirmConsentEpochV5Receipt(context.Background(), e) != nil {
		t.Fatal("exact fixed receipt not recoverable")
	}
	key := consentEpochV5Key(ledger, "EVENT", fmt.Sprintf("%020d", e.Generation))
	records[key]["expected_epoch"] = numberValue(1)
	if s.ConfirmConsentEpochV5Receipt(context.Background(), e) == nil {
		t.Fatal("tampered epoch accepted")
	}
	bad := e
	bad.ExpectedEpoch = 3
	if s.ConfirmConsentEpochV5Receipt(context.Background(), bad) == nil {
		t.Fatal("mismatched intent accepted")
	}
	if writes != 1 {
		t.Fatal("unexpected write")
	}
}

func TestConsentEpochV5SendCandidateFencesStartAndCompletion(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	operation := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	parent := "cccccccccccccccccccccccccccccccc"
	for _, kind := range []string{"send_started", "send_completed"} {
		t.Run(kind, func(t *testing.T) {
			e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: operation, Kind: kind, PolicyVersion: "v1", ExpectedEpoch: 1, Generation: 4, Previous: strings.Repeat("a", 64)}
			if kind == "send_completed" {
				e.RelatedOperationID = parent
			}
			e.Digest = ConsentEpochV5Digest(e)
			start := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: parent, Kind: "send_started", PolicyVersion: "v1", ExpectedEpoch: 1, Generation: 2, Previous: strings.Repeat("d", 64)}
			start.Digest = ConsentEpochV5Digest(start)
			f := fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				key := in.Key["pk"].(*types.AttributeValueMemberS).Value
				return &dynamodb.GetItemOutput{Item: consentEpochV5Item(key, start)}, nil
			}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
				update := in.TransactItems[1].Update
				if kind == "send_started" {
					if len(in.TransactItems) != 6 || !strings.Contains(*update.ConditionExpression, "#epoch = :epoch") || !strings.Contains(*update.ConditionExpression, "#consent = :policy") || *update.UpdateExpression != "SET #pending = #pending + :one" {
						t.Fatal("send start missing epoch or consent fence")
					}
				} else {
					if len(in.TransactItems) != 9 || !strings.Contains(*update.ConditionExpression, "#epoch >= :epoch") || !strings.Contains(*update.ConditionExpression, "#pending >= :one") || in.TransactItems[6].ConditionCheck == nil || !strings.Contains(*in.TransactItems[6].ConditionCheck.ConditionExpression, "expected_epoch = :epoch") || in.TransactItems[7].ConditionCheck == nil || in.TransactItems[8].Put == nil || *in.TransactItems[8].Put.ConditionExpression != "attribute_not_exists(pk)" {
						t.Fatal("completion missing start or unique finish fence")
					}
				}
				return &dynamodb.TransactWriteItemsOutput{}, nil
			}}
			s := DynamoStore{Client: f, Table: "fixture", LedgerID: ledger}
			if err := s.AppendConsentEpochV5(context.Background(), Head{LedgerID: ledger, Generation: 3, Digest: e.Previous}, e); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConsentEpochV5CompletionReceiptRequiresParentAndUniqueFinish(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	start := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "send_started", PolicyVersion: "v1", ExpectedEpoch: 1, Generation: 3, Previous: strings.Repeat("a", 64)}
	start.Digest = ConsentEpochV5Digest(start)
	done := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: "cccccccccccccccccccccccccccccccc", RelatedOperationID: start.OperationID, Kind: "send_completed", PolicyVersion: "v1", ExpectedEpoch: 1, Generation: 5, Previous: strings.Repeat("b", 64)}
	done.Digest = ConsentEpochV5Digest(done)
	rows := map[string]map[string]types.AttributeValue{}
	for _, e := range []ConsentEpochV5{start, done} {
		for _, key := range []string{consentEpochV5Key(ledger, "EVENT", fmt.Sprintf("%020d", e.Generation)), consentEpochV5Key(ledger, "OP", e.OperationID)} {
			rows[key] = consentEpochV5Item(key, e)
		}
	}
	finish := consentEpochV5Key(ledger, "FINISH", start.OperationID)
	rows[finish] = map[string]types.AttributeValue{"pk": stringValue(finish), "owner_id": stringValue(owner), "operation_id": stringValue(done.OperationID), "digest": stringValue(done.Digest)}
	s := DynamoStore{Table: "fixture", LedgerID: ledger, Client: fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		if in.ConsistentRead == nil || !*in.ConsistentRead {
			t.Fatal("not strong")
		}
		return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}}}
	if s.ConfirmConsentEpochV5Receipt(context.Background(), done) != nil {
		t.Fatal("valid completion receipt rejected")
	}
	rows[finish]["operation_id"] = stringValue(start.OperationID)
	if s.ConfirmConsentEpochV5Receipt(context.Background(), done) == nil {
		t.Fatal("wrong finish accepted")
	}
}

// This fake implements the conditions used by the v5 candidate rather than
// returning canned transaction outcomes. It is not an AWS integration test.
func TestConsentEpochV5StatefulConditions(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rows := map[string]map[string]types.AttributeValue{}
	headKey := consentEpochV5Key(ledger, "HEAD", "")
	stateKey := consentEpochV5Key(ledger, "STATE", owner)
	rows[headKey] = map[string]types.AttributeValue{"pk": stringValue(headKey), "format_version": numberValue(5), "generation": numberValue(0), "digest": stringValue(""), "pending_total": numberValue(0)}
	rows[stateKey] = map[string]types.AttributeValue{"pk": stringValue(stateKey), "format_version": numberValue(5), "owner_id": stringValue(owner), "consent_epoch": numberValue(0), "consent_version": stringValue(""), "pending": numberValue(0), "withdrawal": numberValue(0)}
	sv := func(v types.AttributeValue) string {
		if x, ok := v.(*types.AttributeValueMemberS); ok {
			return x.Value
		}
		return "<invalid string>"
	}
	nv := func(v types.AttributeValue) string {
		if x, ok := v.(*types.AttributeValueMemberN); ok {
			return x.Value
		}
		return "<invalid number>"
	}
	f := fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		return &dynamodb.GetItemOutput{Item: rows[sv(in.Key["pk"])]}, nil
	}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		h, u := in.TransactItems[0].Update, in.TransactItems[1].Update
		hr, sr := rows[sv(h.Key["pk"])], rows[sv(u.Key["pk"])]
		hv, uv := h.ExpressionAttributeValues, u.ExpressionAttributeValues
		reject := func() (*dynamodb.TransactWriteItemsOutput, error) { return nil, errors.New("condition failed") }
		if nv(hr["format_version"]) != "5" || nv(hr["generation"]) != nv(hv[":old"]) || sv(hr["digest"]) != sv(hv[":previous"]) || nv(sr["format_version"]) != "5" || sv(sr["owner_id"]) != sv(uv[":owner"]) {
			return reject()
		}
		total, totalErr := strconv.ParseUint(nv(hr["pending_total"]), 10, 64)
		if strings.Contains(*h.ConditionExpression, "#total BETWEEN :minimum AND :maximum") {
			minimum, minErr := strconv.ParseUint(nv(hv[":minimum"]), 10, 64)
			maximum, maxErr := strconv.ParseUint(nv(hv[":maximum"]), 10, 64)
			if totalErr != nil || minErr != nil || maxErr != nil || total < minimum || total > maximum {
				return reject()
			}
		}
		epoch, err := strconv.ParseUint(nv(sr["consent_epoch"]), 10, 64)
		if err != nil {
			return reject()
		}
		want, err := strconv.ParseUint(nv(uv[":epoch"]), 10, 64)
		if err != nil {
			return reject()
		}
		pending, err := strconv.ParseUint(nv(sr["pending"]), 10, 64)
		if err != nil {
			return reject()
		}
		if strings.Contains(*u.ConditionExpression, "#epoch = :epoch") && epoch != want {
			return reject()
		}
		if strings.Contains(*u.ConditionExpression, "#epoch >= :epoch") && epoch < want {
			return reject()
		}
		if strings.Contains(*u.ConditionExpression, "#pending = :zero") && pending != 0 {
			return reject()
		}
		if strings.Contains(*u.ConditionExpression, "#pending >= :one") && pending == 0 {
			return reject()
		}
		if strings.Contains(*u.ConditionExpression, "#consent = :policy") && sv(sr["consent_version"]) != sv(uv[":policy"]) {
			return reject()
		}
		for _, item := range in.TransactItems[2:] {
			if item.Put != nil {
				if rows[sv(item.Put.Item["pk"])] != nil {
					return reject()
				}
			} else if item.ConditionCheck != nil {
				c := item.ConditionCheck
				row := rows[sv(c.Key["pk"])]
				if *c.ConditionExpression == "attribute_not_exists(pk)" {
					if row != nil {
						return reject()
					}
				} else {
					if row == nil || sv(row["digest"]) != sv(c.ExpressionAttributeValues[":digest"]) || sv(row["owner_id"]) != sv(c.ExpressionAttributeValues[":owner"]) || nv(row["expected_epoch"]) != nv(c.ExpressionAttributeValues[":epoch"]) {
						return reject()
					}
				}
			}
		}
		hr["generation"] = hv[":next"]
		hr["digest"] = hv[":digest"]
		switch {
		case strings.Contains(*h.UpdateExpression, "#total = #total + :one"):
			hr["pending_total"] = numberValue(total + 1)
		case strings.Contains(*h.UpdateExpression, "#total = #total - :one"):
			hr["pending_total"] = numberValue(total - 1)
		}
		switch *u.UpdateExpression {
		case "SET #epoch = :nextEpoch, #consent = :nextConsent":
			sr["consent_epoch"] = uv[":nextEpoch"]
			sr["consent_version"] = uv[":nextConsent"]
		case "SET #pending = #pending + :one":
			sr["pending"] = numberValue(pending + 1)
		case "SET #pending = #pending - :one":
			sr["pending"] = numberValue(pending - 1)
		default:
			t.Fatal("unexpected update")
		}
		for _, item := range in.TransactItems[2:] {
			if item.Put != nil {
				rows[sv(item.Put.Item["pk"])] = item.Put.Item
			}
		}
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}}
	s := DynamoStore{Client: f, Table: "fixture", LedgerID: ledger}
	seq := 0
	event := func(kind, policy, related string, epoch uint64) (Head, ConsentEpochV5) {
		seq++
		gen, _ := strconv.ParseUint(nv(rows[headKey]["generation"]), 10, 64)
		h := Head{LedgerID: ledger, Generation: gen, Digest: sv(rows[headKey]["digest"])}
		e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: fmt.Sprintf("%032x", seq), RelatedOperationID: related, Kind: kind, PolicyVersion: policy, ExpectedEpoch: epoch, Generation: gen + 1, Previous: h.Digest}
		e.Digest = ConsentEpochV5Digest(e)
		return h, e
	}
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		value types.AttributeValue
	}{{"missing", nil}, {"string", stringValue("0")}} {
		t.Run("old head pending total "+tc.name, func(t *testing.T) {
			if tc.value == nil {
				delete(rows[headKey], "pending_total")
			} else {
				rows[headKey]["pending_total"] = tc.value
			}
			t.Cleanup(func() { rows[headKey]["pending_total"] = numberValue(0) })
			h, e := event("consent_withdrawn", "v1", "", 0)
			if s.AppendConsentEpochV5(ctx, h, e) == nil || nv(rows[headKey]["generation"]) != "0" || nv(rows[stateKey]["consent_epoch"]) != "0" || rows[consentEpochV5Key(ledger, "OP", e.OperationID)] != nil {
				t.Fatal("invalid head counter did not stop append")
			}
		})
	}
	oldHead := "HEAD#" + ledger
	rows[oldHead] = map[string]types.AttributeValue{"pk": stringValue(oldHead)}
	h, blocked := event("consent_withdrawn", "v1", "", 0)
	if s.AppendConsentEpochV5(ctx, h, blocked) == nil {
		t.Fatal("legacy head accepted")
	}
	delete(rows, oldHead)
	h, revoke := event("consent_withdrawn", "old", "", 0)
	if s.AppendConsentEpochV5(ctx, h, revoke) != nil {
		t.Fatal("withdraw before consent rejected")
	}
	h, stale := event("consent_granted", "v1", "", 0)
	if s.AppendConsentEpochV5(ctx, h, stale) == nil {
		t.Fatal("old grant after withdrawal accepted")
	}
	h, grant := event("consent_granted", "v1", "", 1)
	if s.AppendConsentEpochV5(ctx, h, grant) != nil {
		t.Fatal("fresh grant rejected")
	}
	h, update := event("consent_granted", "v2", "", 2)
	if s.AppendConsentEpochV5(ctx, h, update) != nil {
		t.Fatal("policy update rejected")
	}
	h, start := event("send_started", "v2", "", 3)
	if s.AppendConsentEpochV5(ctx, h, start) != nil {
		t.Fatal("send start rejected")
	}
	h, start2 := event("send_started", "v2", "", 3)
	if s.AppendConsentEpochV5(ctx, h, start2) != nil {
		t.Fatal("second send start rejected")
	}
	h, revoke2 := event("consent_withdrawn", "another-version", "", 3)
	if s.AppendConsentEpochV5(ctx, h, revoke2) != nil {
		t.Fatal("all-version withdrawal rejected")
	}
	h, done := event("send_completed", "v2", start.OperationID, 3)
	if s.AppendConsentEpochV5(ctx, h, done) != nil {
		t.Fatal("old send completion rejected")
	}
	h, duplicate := event("send_completed", "v2", start.OperationID, 3)
	if nv(rows[stateKey]["pending"]) != "1" {
		t.Fatal("second send must remain pending")
	}
	if s.AppendConsentEpochV5(ctx, h, duplicate) == nil {
		t.Fatal("duplicate completion accepted while another send is pending")
	}
	if nv(rows[stateKey]["pending"]) != "1" || nv(rows[headKey]["generation"]) != fmt.Sprint(h.Generation) || sv(rows[headKey]["digest"]) != h.Digest || rows[consentEpochV5Key(ledger, "OP", duplicate.OperationID)] != nil || s.ConfirmConsentEpochV5Receipt(ctx, done) != nil {
		t.Fatal("rejected duplicate changed state or prior receipt")
	}
	h, done2 := event("send_completed", "v2", start2.OperationID, 3)
	if s.AppendConsentEpochV5(ctx, h, done2) != nil || nv(rows[stateKey]["pending"]) != "0" {
		t.Fatal("second send completion failed")
	}
	if s.ConfirmConsentEpochV5Receipt(ctx, grant) != nil || s.ConfirmConsentEpochV5Receipt(ctx, done) != nil {
		t.Fatal("prior receipts lost after later transitions")
	}

	// Fast-forward the head after setting up the two owners. All unaffected
	// rows stand for an already verified prefix of the ledger.
	h, grantAgain := event("consent_granted", "v2", "", 4)
	if s.AppendConsentEpochV5(ctx, h, grantAgain) != nil {
		t.Fatal("fresh grant rejected")
	}
	secondOwner := "cccccccccccccccccccccccccccccccc"
	secondKey := consentEpochV5Key(ledger, "STATE", secondOwner)
	rows[secondKey] = map[string]types.AttributeValue{"pk": stringValue(secondKey), "format_version": numberValue(5), "owner_id": stringValue(secondOwner), "consent_epoch": numberValue(1), "consent_version": stringValue("v2"), "pending": numberValue(0), "withdrawal": numberValue(0)}
	rows[headKey]["generation"] = numberValue(maxConsentEpochV5History - 3)
	h, open := event("send_started", "v2", "", 5)
	if s.AppendConsentEpochV5(ctx, h, open) != nil || nv(rows[headKey]["pending_total"]) != "1" {
		t.Fatal("start failed to reserve a completion slot")
	}
	checkRejected := func(h Head, e ConsentEpochV5) {
		t.Helper()
		if s.AppendConsentEpochV5(ctx, h, e) == nil || nv(rows[headKey]["generation"]) != fmt.Sprint(h.Generation) || sv(rows[headKey]["digest"]) != h.Digest || nv(rows[headKey]["pending_total"]) != "1" || nv(rows[secondKey]["pending"]) != "0" || rows[consentEpochV5Key(ledger, "OP", e.OperationID)] != nil {
			t.Fatal("rejected append changed the ledger or consumed a completion slot")
		}
	}
	h, blockedStart := event("send_started", "v2", "", 1)
	blockedStart.OwnerID = secondOwner
	blockedStart.Digest = ConsentEpochV5Digest(blockedStart)
	checkRejected(h, blockedStart)

	h, lastUnreserved := event("consent_withdrawn", "v2", "", 1)
	lastUnreserved.OwnerID = secondOwner
	lastUnreserved.Digest = ConsentEpochV5Digest(lastUnreserved)
	if s.AppendConsentEpochV5(ctx, h, lastUnreserved) != nil {
		t.Fatal("last unreserved slot could not be used")
	}
	h, blockedWithdraw := event("consent_withdrawn", "v2", "", 2)
	blockedWithdraw.OwnerID = secondOwner
	blockedWithdraw.Digest = ConsentEpochV5Digest(blockedWithdraw)
	checkRejected(h, blockedWithdraw)

	h, last := event("send_completed", "v2", open.OperationID, 5)
	if s.AppendConsentEpochV5(ctx, h, last) != nil || nv(rows[headKey]["pending_total"]) != "0" || nv(rows[stateKey]["pending"]) != "0" || nv(rows[headKey]["generation"]) != fmt.Sprint(maxConsentEpochV5History) || s.ConfirmConsentEpochV5Receipt(ctx, last) != nil {
		t.Fatal("reserved slot could not be used to complete the open send")
	}
}

func TestConsentEpochV5WriterRespectsHistoryLimit(t *testing.T) {
	ledger := "0123456789abcdef0123456789abcdef"
	owner := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	writes := 0
	s := DynamoStore{Table: "fixture", LedgerID: ledger, Client: fakeDynamo{write: func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		writes++
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}}}
	for _, tc := range []struct {
		name   string
		head   uint64
		accept bool
	}{{"last permitted", maxConsentEpochV5History - 1, true}, {"at limit", maxConsentEpochV5History, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h := Head{LedgerID: ledger, Generation: tc.head, Digest: strings.Repeat("a", 64)}
			e := ConsentEpochV5{Version: 5, LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "consent_granted", PolicyVersion: "v1", ExpectedEpoch: 0, Generation: tc.head + 1, Previous: h.Digest}
			e.Digest = ConsentEpochV5Digest(e)
			before := writes
			err := s.AppendConsentEpochV5(context.Background(), h, e)
			if tc.accept && (err != nil || writes != before+1) {
				t.Fatal("last permitted append rejected")
			}
			if !tc.accept && (err == nil || writes != before) {
				t.Fatal("append beyond validation limit reached authority")
			}
		})
	}
}
