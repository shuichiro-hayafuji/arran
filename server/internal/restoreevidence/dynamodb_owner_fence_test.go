package restoreevidence

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestOwnerFenceRejectsMissingStateAndCompetingSendWithdrawal(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	var mu sync.Mutex
	stateExists := false
	pending, withdrawn := 0, 0
	consent := "v1"
	head := Head{LedgerID: id}
	writes := 0
	str := func(m map[string]types.AttributeValue, k string) string {
		v, _ := m[k].(*types.AttributeValueMemberS)
		if v == nil {
			return ""
		}
		return v.Value
	}
	client := fakeDynamo{write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(in.TransactItems) < 4 {
			t.Fatal("missing transaction items")
		}
		h := in.TransactItems[0].Update
		u := in.TransactItems[len(in.TransactItems)-1].Update
		if h == nil || u == nil || str(u.Key, "pk") != "STATE#"+id+"#"+owner || u.ExpressionAttributeNames["#init"] != "initialized" || u.ExpressionAttributeNames["#pending"] != "pending" || u.ExpressionAttributeNames["#withdrawal"] != "withdrawal" || u.ExpressionAttributeNames["#consent"] != "consent_version" {
			t.Fatal("incorrect state update")
		}
		if !stateExists || h.ExpressionAttributeValues[":old"].(*types.AttributeValueMemberN).Value != fmt.Sprint(head.Generation) || str(h.ExpressionAttributeValues, ":previous") != head.Digest {
			return nil, errors.New("state or head unavailable")
		}
		switch *u.UpdateExpression {
		case "SET #pending = #pending + :one":
			if *u.ConditionExpression != "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #consent = :policy" {
				t.Fatal("missing start condition")
			}
			if withdrawn != 0 || consent != str(u.ExpressionAttributeValues, ":policy") {
				return nil, errors.New("start rejected")
			}
			pending++
		case "SET #withdrawal = :one":
			if *u.ConditionExpression != "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #pending = :zero" {
				t.Fatal("missing withdrawal condition")
			}
			if withdrawn != 0 || pending != 0 {
				return nil, errors.New("withdrawal rejected")
			}
			withdrawn = 1
		default:
			t.Fatalf("unexpected update %s", *u.UpdateExpression)
		}
		writes++
		head.Generation++
		head.Digest = str(h.ExpressionAttributeValues, ":digest")
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}}
	s := DynamoStore{Client: client, Table: "fixture", LedgerID: id}
	start := Entry{LedgerID: id, Generation: 1, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: "send_started", PolicyVersion: "v1"}
	start.Digest = Digest(start)
	request := WithdrawalV2{Version: 2, LedgerID: id, Generation: 1, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z"}
	request.Digest = WithdrawalV2Digest(request)
	if err := s.AppendOwnerFenced(context.Background(), Head{LedgerID: id}, start); !errors.Is(err, ErrUnknown) {
		t.Fatal("missing state allowed")
	}
	if err := s.AppendWithdrawalV2OwnerFenced(context.Background(), Head{LedgerID: id}, request); !errors.Is(err, ErrUnknown) {
		t.Fatal("missing state allowed withdrawal")
	}
	stateExists = true
	results := make(chan error, 2)
	go func() { results <- s.AppendOwnerFenced(context.Background(), Head{LedgerID: id}, start) }()
	go func() { results <- s.AppendWithdrawalV2OwnerFenced(context.Background(), Head{LedgerID: id}, request) }()
	success := 0
	for i := 0; i < 2; i++ {
		if <-results == nil {
			success++
		}
	}
	if success != 1 || writes != 1 || (pending == 1 && withdrawn == 1) {
		t.Fatalf("success=%d writes=%d pending=%d withdrawn=%d", success, writes, pending, withdrawn)
	}
	if err := s.AppendOwnerFenced(context.Background(), Head{LedgerID: id}, start); !errors.Is(err, ErrUnknown) {
		t.Fatal("stale retry accepted")
	}
	if pending == 1 {
		request.Generation = 2
		request.Previous = head.Digest
		request.Digest = WithdrawalV2Digest(request)
		if err := s.AppendWithdrawalV2OwnerFenced(context.Background(), head, request); !errors.Is(err, ErrUnknown) {
			t.Fatal("withdrawal accepted during unfinished send")
		}
	} else {
		start.Generation = 2
		start.Previous = head.Digest
		start.Digest = Digest(start)
		if err := s.AppendOwnerFenced(context.Background(), head, start); !errors.Is(err, ErrUnknown) {
			t.Fatal("send accepted after withdrawal")
		}
	}
}

func TestOwnerFenceConstructsAllStateTransitions(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	s := DynamoStore{Client: fakeDynamo{}, Table: "fixture", LedgerID: id}
	for _, tc := range []struct{ kind, policy, expected string }{
		{"send_started", "v1", "SET #pending = #pending + :one"},
		{"send_completed", "v1", "SET #pending = #pending - :one"},
		{"consent_granted", "v1", "SET #consent = :policy"},
		{"consent_withdrawn", "v1", "SET #consent = :empty"},
		{"withdrawal_requested", "", "SET #withdrawal = :one"},
		{"withdrawal_completed", "", "SET #withdrawal = :one"},
	} {
		u, err := s.ownerUpdate(owner, tc.kind, tc.policy)
		if err != nil || *u.UpdateExpression != tc.expected || u.ConditionExpression == nil {
			t.Fatalf("%s: %v", tc.kind, err)
		}
	}
	if _, err := s.ownerUpdate(owner, "send_started", ""); !errors.Is(err, ErrUnknown) {
		t.Fatal("empty consent version accepted")
	}
	if _, err := s.ownerUpdate(owner, "unknown", "v1"); !errors.Is(err, ErrUnknown) {
		t.Fatal("unknown kind accepted")
	}
}

func TestRevocationFenceIsInSameTransaction(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	for _, kind := range []string{"consent_withdrawn", "consent_granted", "send_started"} {
		t.Run(kind, func(t *testing.T) {
			found := 0
			c := fakeDynamo{write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
				for _, item := range in.TransactItems {
					if item.Put != nil && item.Put.Item["pk"].(*types.AttributeValueMemberS).Value == "REVOKED#"+id+"#"+owner {
						if kind != "consent_withdrawn" || item.Put.ConditionExpression == nil || *item.Put.ConditionExpression != "attribute_not_exists(pk)" {
							t.Fatal("invalid revoke marker")
						}
						found++
					}
					if item.ConditionCheck != nil && item.ConditionCheck.Key["pk"].(*types.AttributeValueMemberS).Value == "REVOKED#"+id+"#"+owner {
						if kind == "consent_withdrawn" || item.ConditionCheck.ConditionExpression == nil || *item.ConditionCheck.ConditionExpression != "attribute_not_exists(pk)" {
							t.Fatal("invalid revoke condition")
						}
						found++
					}
				}
				return &dynamodb.TransactWriteItemsOutput{}, nil
			}}
			s := DynamoStore{Client: c, Table: "fixture", LedgerID: id}
			e := Entry{LedgerID: id, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Kind: kind, PolicyVersion: "v1", Generation: 1}
			e.Digest = Digest(e)
			if err := s.AppendOwnerFenced(context.Background(), Head{LedgerID: id}, e); err != nil || found != 1 {
				t.Fatalf("marker=%d err=%v", found, err)
			}
		})
	}
}

func TestOwnerFenceCompletionRequiresMatchingStart(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	start := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	previous := Digest(Entry{LedgerID: id, OwnerID: owner, OperationID: start, Kind: "send_started", PolicyVersion: "v1", Generation: 1})
	opKey := "OP#" + id + "#" + start
	eventKey := "EVENT#" + id + "#00000000000000000001"
	fenceKey := "FENCED#" + id + "#" + start
	rows := map[string]map[string]types.AttributeValue{
		opKey:    {"pk": stringValue(opKey), "owner_id": stringValue(owner), "kind": stringValue("send_started"), "policy_version": stringValue("v1"), "generation": numberValue(1), "digest": stringValue(previous)},
		eventKey: {"pk": stringValue(eventKey), "ledger_id": stringValue(id), "owner_id": stringValue(owner), "operation_id": stringValue(start), "related_operation_id": stringValue(""), "policy_version": stringValue("v1"), "kind": stringValue("send_started"), "generation": numberValue(1), "previous": stringValue(""), "digest": stringValue(previous)},
		fenceKey: {"pk": stringValue(fenceKey), "owner_id": stringValue(owner), "kind": stringValue("send_started"), "generation": numberValue(1), "digest": stringValue(previous), "format_version": numberValue(1)},
	}
	calls := 0
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		return &dynamodb.GetItemOutput{Item: rows[in.Key["pk"].(*types.AttributeValueMemberS).Value]}, nil
	}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		calls++
		if len(in.TransactItems) != 8 {
			t.Fatal("completion must include original five items and state")
		}
		check := in.TransactItems[3].ConditionCheck
		if check == nil || *check.ConditionExpression != "owner_id = :owner AND #kind = :started AND policy_version = :policy AND #generation = :generation AND digest = :digest" || check.Key["pk"].(*types.AttributeValueMemberS).Value != "OP#"+id+"#"+start || check.ExpressionAttributeValues[":owner"].(*types.AttributeValueMemberS).Value != owner || check.ExpressionAttributeValues[":policy"].(*types.AttributeValueMemberS).Value != "v1" || check.ExpressionAttributeValues[":digest"].(*types.AttributeValueMemberS).Value != previous {
			t.Fatal("completion is not bound to matching owner and consent version")
		}
		state := in.TransactItems[6].Update
		if state == nil || *state.ConditionExpression != "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType) AND #pending >= :one" || *state.UpdateExpression != "SET #pending = #pending - :one" {
			t.Fatal("completion does not condition and decrement pending")
		}
		if in.TransactItems[7].ConditionCheck == nil || in.TransactItems[7].ConditionCheck.Key["pk"].(*types.AttributeValueMemberS).Value != fenceKey {
			t.Fatal("missing parent fence condition")
		}
		return nil, errors.New("uncertain response")
	}}}
	e := Entry{LedgerID: id, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", RelatedOperationID: start, PolicyVersion: "v1", Kind: "send_completed", Generation: 2, Previous: previous}
	e.Digest = Digest(e)
	if err := s.AppendOwnerFenced(context.Background(), Head{LedgerID: id, Generation: 1, Digest: previous}, e); !errors.Is(err, ErrUnknown) || calls != 1 {
		t.Fatal("unknown completion accepted")
	}
}

func TestOwnerFenceConsentAndCompletionSequence(t *testing.T) {
	id, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	head := Head{LedgerID: id}
	pending, withdrawn := 0, 0
	consent, consentType := "v1", true
	records := map[string]map[string]types.AttributeValue{}
	str := func(m map[string]types.AttributeValue, k string) string {
		v, _ := m[k].(*types.AttributeValueMemberS)
		if v == nil {
			return ""
		}
		return v.Value
	}
	client := fakeDynamo{get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
		return &dynamodb.GetItemOutput{Item: records[str(in.Key, "pk")]}, nil
	}, write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		h := in.TransactItems[0].Update
		var state *types.Update
		for _, item := range in.TransactItems {
			if item.Update != nil && strings.HasPrefix(str(item.Update.Key, "pk"), "STATE#") {
				state = item.Update
			}
		}
		if h == nil || state == nil || str(state.Key, "pk") != "STATE#"+id+"#"+owner || str(state.ExpressionAttributeValues, ":stringType") != "S" {
			t.Fatal("incorrect transaction")
		}
		if !strings.Contains(*state.ConditionExpression, "attribute_type(#consent, :stringType)") {
			t.Fatal("state consent type is not checked")
		}
		if !consentType || h.ExpressionAttributeValues[":old"].(*types.AttributeValueMemberN).Value != fmt.Sprint(head.Generation) || str(h.ExpressionAttributeValues, ":previous") != head.Digest {
			return nil, errors.New("state or head unavailable")
		}
		for _, item := range in.TransactItems[1:] {
			switch {
			case item.Update != nil:
				if item.Update != state {
					t.Fatal("unexpected update")
				}
			case item.Put != nil:
				if records[str(item.Put.Item, "pk")] != nil {
					return nil, errors.New("duplicate")
				}
			case item.ConditionCheck != nil:
				c := item.ConditionCheck
				old := records[str(c.Key, "pk")]
				if *c.ConditionExpression == "attribute_not_exists(pk)" {
					if old != nil {
						return nil, errors.New("revocation exists")
					}
					continue
				}
				if old == nil {
					return nil, errors.New("start missing")
				}
				switch *c.ConditionExpression {
				case "owner_id = :owner AND #kind = :started AND policy_version = :policy AND #generation = :generation AND digest = :digest":
					if str(old, "owner_id") != str(c.ExpressionAttributeValues, ":owner") || str(old, "kind") != str(c.ExpressionAttributeValues, ":started") || str(old, "policy_version") != str(c.ExpressionAttributeValues, ":policy") || str(old, "digest") != str(c.ExpressionAttributeValues, ":digest") || old["generation"].(*types.AttributeValueMemberN).Value != c.ExpressionAttributeValues[":generation"].(*types.AttributeValueMemberN).Value {
						return nil, errors.New("start mismatch")
					}
				case "owner_id = :owner AND #kind = :kind AND #generation = :generation AND digest = :digest AND format_version = :version":
					if str(old, "owner_id") != str(c.ExpressionAttributeValues, ":owner") || str(old, "kind") != str(c.ExpressionAttributeValues, ":kind") || str(old, "digest") != str(c.ExpressionAttributeValues, ":digest") || old["generation"].(*types.AttributeValueMemberN).Value != c.ExpressionAttributeValues[":generation"].(*types.AttributeValueMemberN).Value || old["format_version"].(*types.AttributeValueMemberN).Value != c.ExpressionAttributeValues[":version"].(*types.AttributeValueMemberN).Value {
						return nil, errors.New("fence mismatch")
					}
				default:
					t.Fatal("unknown condition")
				}
			default:
				t.Fatal("invalid item")
			}
		}
		base := "#init = :one AND #withdrawal = :zero AND #pending >= :zero AND attribute_type(#consent, :stringType)"
		if withdrawn != 0 && *state.UpdateExpression != "SET #consent = :empty" {
			return nil, errors.New("withdrawn")
		}
		switch *state.UpdateExpression {
		case "SET #pending = #pending + :one":
			if *state.ConditionExpression != base+" AND #consent = :policy" {
				t.Fatal("bad send condition")
			}
			if consent != str(state.ExpressionAttributeValues, ":policy") {
				return nil, errors.New("consent mismatch")
			}
			pending++
		case "SET #pending = #pending - :one":
			if *state.ConditionExpression != base+" AND #pending >= :one" {
				t.Fatal("bad completion condition")
			}
			if pending < 1 {
				return nil, errors.New("no pending")
			}
			pending--
		case "SET #consent = :empty":
			if *state.ConditionExpression != "#init = :one AND (#withdrawal = :zero OR #withdrawal = :one) AND #pending >= :zero AND attribute_type(#consent, :stringType)" {
				t.Fatal("bad revoke condition")
			}
			empty, ok := state.ExpressionAttributeValues[":empty"].(*types.AttributeValueMemberS)
			if !ok || empty == nil || empty.Value != "" {
				t.Fatal("withdrawal did not clear consent")
			}
			consent = empty.Value
		case "SET #consent = :policy":
			if *state.ConditionExpression != base+" AND #pending = :zero" {
				t.Fatal("bad grant condition")
			}
			if pending != 0 {
				return nil, errors.New("send still pending")
			}
			consent = str(state.ExpressionAttributeValues, ":policy")
		default:
			t.Fatal("unexpected transition")
		}
		for _, item := range in.TransactItems {
			if item.Put != nil {
				records[str(item.Put.Item, "pk")] = item.Put.Item
			}
		}
		head.Generation++
		head.Digest = str(h.ExpressionAttributeValues, ":digest")
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}}
	s := DynamoStore{LedgerID: id, Table: "fixture", Client: client}
	event := func(kind, op, related string) Entry {
		e := Entry{LedgerID: id, OwnerID: owner, OperationID: op, RelatedOperationID: related, Kind: kind, PolicyVersion: "v1", Generation: head.Generation + 1, Previous: head.Digest}
		e.Digest = Digest(e)
		return e
	}
	appendEvent := func(e Entry) error { return s.AppendOwnerFenced(context.Background(), head, e) }
	start := event("send_started", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
	if err := appendEvent(start); err != nil {
		t.Fatal(err)
	}
	if err := appendEvent(event("consent_withdrawn", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "")); err != nil {
		t.Fatal(err)
	}
	if err := appendEvent(event("consent_granted", "cccccccccccccccccccccccccccccccc", "")); !errors.Is(err, ErrUnknown) {
		t.Fatal("regrant during send accepted")
	}
	if err := appendEvent(event("send_started", "dddddddddddddddddddddddddddddddd", "")); !errors.Is(err, ErrUnknown) {
		t.Fatal("send after consent withdrawal accepted")
	}
	finish := event("send_completed", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", start.OperationID)
	if err := appendEvent(finish); err != nil {
		t.Fatal(err)
	}
	if err := appendEvent(event("send_completed", "ffffffffffffffffffffffffffffffff", start.OperationID)); !errors.Is(err, ErrUnknown) {
		t.Fatal("duplicate completion accepted")
	}
	if pending != 0 {
		t.Fatal("duplicate completion decremented pending")
	}
	if err := appendEvent(event("consent_granted", "cccccccccccccccccccccccccccccccc", "")); !errors.Is(err, ErrUnknown) {
		t.Fatal("regrant after withdrawal accepted", err)
	}
	consentType = false
	if err := appendEvent(event("consent_granted", "11111111111111111111111111111111", "")); !errors.Is(err, ErrUnknown) {
		t.Fatal("bad consent type accepted for grant")
	}
	if err := appendEvent(event("send_completed", "22222222222222222222222222222222", start.OperationID)); !errors.Is(err, ErrUnknown) {
		t.Fatal("bad consent type accepted for completion")
	}
	req := WithdrawalV2{Version: 2, LedgerID: id, OwnerID: owner, OperationID: "33333333333333333333333333333333", Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:02:03Z", Generation: head.Generation + 1, Previous: head.Digest}
	req.Digest = WithdrawalV2Digest(req)
	if err := s.AppendWithdrawalV2OwnerFenced(context.Background(), head, req); !errors.Is(err, ErrUnknown) {
		t.Fatal("bad consent type accepted for withdrawal")
	}
}

func TestConsentWithdrawalAfterAccountPreparation(t *testing.T) {
	ledger, owner := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	prep := WithdrawalV2{Version: 2, LedgerID: ledger, OwnerID: owner, OperationID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Generation: 1, Kind: "withdrawal_requested", RequestedAt: "2026-11-29T01:00:00Z"}
	prep.Digest = WithdrawalV2Digest(prep)
	e := Entry{LedgerID: ledger, OwnerID: owner, OperationID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Generation: 2, Kind: "consent_withdrawn", PolicyVersion: "v1", Previous: prep.Digest}
	e.Digest = Digest(e)
	head := Head{LedgerID: ledger, Generation: 1, Digest: prep.Digest}
	calls := 0
	client := fakeDynamo{write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		calls++
		u := in.TransactItems[len(in.TransactItems)-1].Update
		if u == nil || u.ConditionExpression == nil || *u.ConditionExpression != "#init = :one AND (#withdrawal = :zero OR #withdrawal = :one) AND #pending >= :zero AND attribute_type(#consent, :stringType)" || *u.UpdateExpression != "SET #consent = :empty" {
			t.Fatal("wrong consent withdrawal guard")
		}
		if u.ExpressionAttributeValues[":one"].(*types.AttributeValueMemberN).Value != "1" || u.ExpressionAttributeValues[":zero"].(*types.AttributeValueMemberN).Value != "0" {
			t.Fatal("incorrect guard values")
		}
		return &dynamodb.TransactWriteItemsOutput{}, nil
	}}
	s := DynamoStore{Client: client, Table: "fixture", LedgerID: ledger}
	if err := s.AppendOwnerFenced(context.Background(), head, e); err != nil || calls != 1 {
		t.Fatal("revocation rejected after preparation", err)
	}
	records := []MixedRecord{{Version: 2, V2: &prep}, {Version: 1, V1: &e}}
	if _, err := InspectMixedHistory(Head{LedgerID: ledger, Generation: 2, Digest: e.Digest}, records, []string{owner}); err != nil {
		t.Fatal("mixed history rejected revocation", err)
	}
	grant := e
	grant.Kind = "consent_granted"
	grant.Digest = Digest(grant)
	records[1].V1 = &grant
	if _, err := InspectMixedHistory(Head{LedgerID: ledger, Generation: 2, Digest: grant.Digest}, records, []string{owner}); err == nil {
		t.Fatal("grant allowed after account preparation")
	}
}
