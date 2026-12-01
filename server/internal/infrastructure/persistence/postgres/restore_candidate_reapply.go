package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// restoreCandidateInput is a local, untrusted candidate. CandidateID is only an
// idempotency label: it is not proof of DB identity, external authority or isolation.
type restoreCandidateInput struct {
	RunID, CandidateID string
	Head               restoreevidence.Head
	Records            []restoreevidence.MixedRecord
}
type restoreCandidateOwner struct {
	User                             int64
	Owner, Consent, CompletionDigest string
	Completed                        bool
}
type restoreConsentCandidate struct {
	User                                        int64
	Operation, Owner, Ledger, Policy, Requested string
	DrainPresent                                bool
	DrainGeneration                             int64
	DrainDigest                                 string
}
type restoreCandidatePlan struct {
	Candidate         string
	Head              restoreevidence.Head
	Owners            []restoreCandidateOwner
	ConsentCandidates []restoreConsentCandidate
}

// checkConsentCandidateBudget rejects excessive DB-owned strings in SQL before
// fetching any candidate payload into Go. Limits apply even to known versions.
func checkConsentCandidateBudget(ctx context.Context, tx *sql.Tx, expected int, maxBytes int64) error {
	var count, bytes int64
	var known bool
	if expected < 0 || maxBytes < 0 || tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(octet_length(operation_id)::bigint+octet_length(owner_id)::bigint+octet_length(ledger_id)::bigint+octet_length(policy_version)::bigint+octet_length(requested_policy_version)::bigint),0),COALESCE(bool_and(EXISTS(SELECT 1 FROM ai_consent_policy_versions p WHERE p.version=c.policy_version) AND EXISTS(SELECT 1 FROM ai_consent_policy_versions p WHERE p.version=c.requested_policy_version)),TRUE) FROM consent_withdrawal_candidates c`).Scan(&count, &bytes, &known) != nil || count != int64(expected) || bytes > maxBytes || !known {
		return errEvidenceIntentUnknown
	}
	return nil
}

// reapplyRestoreCandidate is deliberately unconnected to runtime or publication.
// Callers must independently establish DB identity, writer fencing and head freshness.
func (r *Repository) reapplyRestoreCandidate(ctx context.Context, in restoreCandidateInput) error {
	fail := func() error { return errEvidenceIntentUnknown }
	if r == nil || r.db == nil || !evidenceIDPattern.MatchString(in.RunID) || !evidenceIDPattern.MatchString(in.CandidateID) || in.Head.Generation == 0 || in.Head.Generation > uint64(^uint64(0)>>1) || restoreevidence.ValidateMixedBudget(in.Records) != nil {
		return fail()
	}
	tx, err := r.db.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fail()
	}
	defer tx.Rollback()
	// Lock against phantoms and concurrent writes, not as a claim of external isolation.
	tables := []string{"users", "auth_sessions", "ai_user_consents", "ai_consent_policy_versions", "ai_consent_inflight", "consent_withdrawal_candidates", "consent_withdrawal_drains", "consent_external_intents", "ai_usage_operations", "chat_requests", "admin_notifications", "sync_consultation_reservations", "withdrawal_requests", "evidence_intents", "evidence_operation_namespace", "withdrawal_v2_cancellations", "withdrawal_admission_candidates", "withdrawal_admission_attempts", "withdrawal_admission_confirmations", "withdrawal_materialization_candidates", "withdrawal_completion_candidates", "withdrawal_completion_attempts", "restore_candidate_runs"}
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='5s'`); err != nil {
		return fail()
	}
	for _, table := range tables {
		if _, err = tx.ExecContext(ctx, `LOCK TABLE `+table+` IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return fail()
		}
		var unsafe bool
		if tx.QueryRowContext(ctx, `SELECT relrowsecurity OR relforcerowsecurity FROM pg_class WHERE oid=to_regclass($1) AND relkind='r'`, table).Scan(&unsafe) != nil || unsafe {
			return fail()
		}
	}
	// External-first intent restore/reconciliation is not implemented. Never
	// publish a local plan that silently drops one, even if already witnessed.
	var externalIntent bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_external_intents)`).Scan(&externalIntent) != nil || externalIntent {
		return fail()
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,evidence_owner_id,is_active FROM users ORDER BY evidence_owner_id`)
	if err != nil {
		return fail()
	}
	type person struct {
		id     int64
		owner  string
		active bool
	}
	var people []person
	var owners []string
	for rows.Next() {
		var p person
		if rows.Scan(&p.id, &p.owner, &p.active) != nil || p.id <= 0 || !evidenceIDPattern.MatchString(p.owner) {
			rows.Close()
			return fail()
		}
		if len(people) >= 10000 {
			rows.Close()
			return fail()
		}
		people = append(people, p)
		owners = append(owners, p.owner)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(people) == 0 {
		return fail()
	}
	inspection, err := restoreevidence.InspectMixedHistory(in.Head, in.Records, owners)
	if err != nil {
		return fail()
	}
	ownerIDs := map[string]int64{}
	for _, p := range people {
		ownerIDs[p.owner] = p.id
	}
	type nsrow struct {
		owner           int64
		source, request string
	}
	expectedNS := map[string]nsrow{}
	for _, record := range in.Records {
		var op, owner, source, request string
		switch {
		case record.V1 != nil:
			op, owner, source = record.V1.OperationID, record.V1.OwnerID, "intent"
		case record.V2 != nil:
			op, owner, source = record.V2.OperationID, record.V2.OwnerID, "intent"
		case record.V3 != nil:
			op, owner, source, request = record.V3.OperationID, record.V3.OwnerID, "admission_confirmation", record.V3.PreparationOperationID
		case record.V4 != nil:
			op, owner, source, request = record.V4.OperationID, record.V4.OwnerID, "withdrawal_completion", record.V4.RequestOperationID
		default:
			return fail()
		}
		id, ok := ownerIDs[owner]
		if !ok || expectedNS[op] != (nsrow{}) {
			return fail()
		}
		expectedNS[op] = nsrow{id, source, request}
	}
	checkNamespace := func() error {
		rows, err := tx.QueryContext(ctx, `SELECT operation_id,owner_user_id,source,request_operation_id FROM evidence_operation_namespace`)
		if err != nil {
			return fail()
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var op string
			var got nsrow
			if rows.Scan(&op, &got.owner, &got.source, &got.request) != nil {
				return fail()
			}
			expected, ok := expectedNS[op]
			if !ok || seen[op] || expected != got {
				return fail()
			}
			seen[op] = true
		}
		if rows.Err() != nil || len(seen) != len(expectedNS) {
			return fail()
		}
		return nil
	}
	if checkNamespace() != nil {
		return fail()
	}

	// All candidates require an explicit latest consent event; no grant is invented.
	consent := map[string]string{}
	seen := map[string]bool{}
	for _, rec := range in.Records {
		if rec.V1 != nil {
			seen[rec.V1.OwnerID] = true
			if rec.V1.Kind == "consent_granted" {
				consent[rec.V1.OwnerID] = rec.V1.PolicyVersion
			} else if rec.V1.Kind == "consent_withdrawn" {
				consent[rec.V1.OwnerID] = ""
			}
		}
		if rec.V2 != nil {
			seen[rec.V2.OwnerID] = true
		}
		if rec.V3 != nil {
			seen[rec.V3.OwnerID] = true
		}
		if rec.V4 != nil {
			seen[rec.V4.OwnerID] = true
		}
	}
	eventsByOwner := map[string][]restoreevidence.Entry{}
	for _, rec := range in.Records {
		if rec.V1 != nil {
			eventsByOwner[rec.V1.OwnerID] = append(eventsByOwner[rec.V1.OwnerID], *rec.V1)
		}
	}
	// A new-format local consent withdrawal must match an external v1 event;
	// an older event without its immutable candidate remains on hold.
	externalRevokes := map[string]restoreevidence.Entry{}
	for _, rec := range in.Records {
		if rec.V1 != nil && rec.V1.Kind == "consent_withdrawn" {
			externalRevokes[rec.V1.OperationID] = *rec.V1
		}
	}
	checkConsentCandidates := func() ([]restoreConsentCandidate, error) {
		if checkConsentCandidateBudget(ctx, tx, len(externalRevokes), 16*1024*1024) != nil {
			return nil, fail()
		}
		// A missing drain is the normal unconfirmed state. Existing rows are
		// bounded in SQL before reading their fields and must match exactly.
		var drains int64
		var validDrains bool
		if tx.QueryRowContext(ctx, `SELECT count(*),COALESCE(bool_and(operation_id ~ '^[0-9a-f]{32}$' AND owner_id ~ '^[0-9a-f]{32}$' AND ledger_id ~ '^[0-9a-f]{32}$' AND event_digest ~ '^[0-9a-f]{64}$' AND event_generation>0),TRUE) FROM consent_withdrawal_drains`).Scan(&drains, &validDrains) != nil || drains > int64(len(externalRevokes)) || !validDrains {
			return nil, fail()
		}
		rows, err := tx.QueryContext(ctx, `SELECT c.user_id,c.operation_id,c.owner_id,c.ledger_id,c.policy_version,c.requested_policy_version,d.user_id,d.owner_id,d.ledger_id,d.event_generation,d.event_digest FROM consent_withdrawal_candidates c LEFT JOIN consent_withdrawal_drains d ON d.user_id=c.user_id AND d.operation_id=c.operation_id ORDER BY c.operation_id`)
		if err != nil {
			return nil, fail()
		}
		var all []restoreConsentCandidate
		seen := map[string]bool{}
		for rows.Next() {
			var c restoreConsentCandidate
			var drainUser, drainGeneration sql.NullInt64
			var drainOwner, drainLedger, drainDigest sql.NullString
			if rows.Scan(&c.User, &c.Operation, &c.Owner, &c.Ledger, &c.Policy, &c.Requested, &drainUser, &drainOwner, &drainLedger, &drainGeneration, &drainDigest) != nil {
				rows.Close()
				return nil, fail()
			}
			e, ok := externalRevokes[c.Operation]
			id, ownerOK := ownerIDs[c.Owner]
			if !ok || !ownerOK || seen[c.Operation] || c.User != id || e.OwnerID != c.Owner || e.LedgerID != c.Ledger || e.PolicyVersion != c.Policy || c.Requested == "" {
				rows.Close()
				return nil, fail()
			}
			if drainUser.Valid || drainOwner.Valid || drainLedger.Valid || drainGeneration.Valid || drainDigest.Valid {
				if !drainUser.Valid || drainUser.Int64 != c.User || !drainOwner.Valid || drainOwner.String != c.Owner || !drainLedger.Valid || drainLedger.String != c.Ledger || !drainGeneration.Valid || drainGeneration.Int64 <= 0 || uint64(drainGeneration.Int64) != e.Generation || !drainDigest.Valid || drainDigest.String != e.Digest {
					rows.Close()
					return nil, fail()
				}
				c.DrainPresent = true
				c.DrainGeneration = drainGeneration.Int64
				c.DrainDigest = drainDigest.String
			}
			seen[c.Operation] = true
			all = append(all, c)
			if len(all) > len(externalRevokes) {
				rows.Close()
				return nil, fail()
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil || len(seen) != len(externalRevokes) {
			return nil, fail()
		}
		var seenDrains int64
		for _, c := range all {
			if c.DrainPresent {
				seenDrains++
			}
		}
		if seenDrains != drains {
			return nil, fail()
		}
		for _, c := range all {
			var known bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ai_consent_policy_versions WHERE version=$1) AND EXISTS(SELECT 1 FROM ai_consent_policy_versions WHERE version=$2)`, c.Policy, c.Requested).Scan(&known) != nil || !known {
				return nil, fail()
			}
			valid, err := validateConsentCandidates(ctx, tx, c.User, c.Operation, false)
			if err != nil || !valid {
				return nil, fail()
			}
		}
		return all, nil
	}
	consentSnapshot, err := checkConsentCandidates()
	if err != nil {
		return fail()
	}
	checkV1 := func(user int64, owner string) error {
		// Every existing local v1 intent must match a witnessed external event,
		// and each external v1 event must have its exact local receipt.
		var intentCount int
		if tx.QueryRowContext(ctx, `SELECT count(*) FROM evidence_intents WHERE user_id=$1 AND format_version=1`, user).Scan(&intentCount) != nil || intentCount != len(eventsByOwner[owner]) {
			return fail()
		}
		for _, event := range eventsByOwner[owner] {
			var ok bool
			if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM evidence_intents i JOIN evidence_operation_namespace n ON n.operation_id=i.operation_id AND n.owner_user_id=i.user_id AND n.source='intent' WHERE i.user_id=$1 AND i.format_version=1 AND i.operation_id=$2 AND i.owner_id=$3 AND i.ledger_id=$4 AND i.kind=$5 AND i.policy_version=$6 AND COALESCE(i.related_operation_id,'')=$7 AND i.state='witnessed' AND i.attempt_generation=$8 AND i.attempt_previous=$9 AND i.attempt_digest=$10 AND i.event_generation=$8 AND i.event_digest=$10)`, user, event.OperationID, event.OwnerID, event.LedgerID, event.Kind, event.PolicyVersion, event.RelatedOperationID, int64(event.Generation), event.Previous, event.Digest).Scan(&ok) != nil || !ok {
				return fail()
			}
		}
		return nil
	}
	completions := map[string]restoreevidence.CompletionV4{}
	for _, e := range inspection.Completions {
		if _, exists := completions[e.OwnerID]; exists {
			return fail()
		}
		completions[e.OwnerID] = e
	}
	for _, w := range inspection.Withdrawals {
		if !w.Completed {
			return fail()
		}
		if _, ok := completions[w.OwnerID]; !ok {
			return fail()
		}
	}
	checkWithdrawalRows := func(user int64, owner string, completed bool) error {
		want := 0
		if completed {
			want = 1
		}
		for _, table := range []string{"withdrawal_admission_candidates", "withdrawal_admission_attempts", "withdrawal_admission_confirmations", "withdrawal_materialization_candidates", "withdrawal_completion_candidates", "withdrawal_completion_attempts"} {
			var count int
			if tx.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE user_id=$1`, user).Scan(&count) != nil || count != want {
				return fail()
			}
		}
		var v2Count, cancelCount, nsIntent, nsAdmission, nsCompletion, requestCount int
		if tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM evidence_intents WHERE user_id=$1 AND format_version=2),(SELECT count(*) FROM withdrawal_v2_cancellations WHERE user_id=$1),(SELECT count(*) FROM evidence_operation_namespace WHERE owner_user_id=$1 AND source='intent'),(SELECT count(*) FROM evidence_operation_namespace WHERE owner_user_id=$1 AND source='admission_confirmation'),(SELECT count(*) FROM evidence_operation_namespace WHERE owner_user_id=$1 AND source='withdrawal_completion'),(SELECT count(*) FROM withdrawal_requests WHERE user_id=$1)`, user).Scan(&v2Count, &cancelCount, &nsIntent, &nsAdmission, &nsCompletion, &requestCount) != nil || v2Count != want || cancelCount != 0 || nsIntent != len(eventsByOwner[owner])+want || nsAdmission != want || nsCompletion != want || requestCount != want {
			return fail()
		}
		return nil
	}
	candidateOwners := map[string]bool{}
	for _, candidate := range consentSnapshot {
		candidateOwners[candidate.Owner] = true
	}
	plan := restoreCandidatePlan{Candidate: in.CandidateID, Head: in.Head, ConsentCandidates: consentSnapshot}
	for _, p := range people {
		cv, known := consent[p.owner]
		if !known || !seen[p.owner] {
			return fail()
		}
		if cv != "" && candidateOwners[p.owner] {
			return fail()
		}

		busy, err := withdrawalUnresolvedWork(ctx, tx, p.id)
		if err != nil || busy {
			return fail()
		}
		if checkV1(p.id, p.owner) != nil {
			return fail()
		}
		var granted sql.NullString
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT granted_version,withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, p.id).Scan(&granted, &pending)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fail()
		}
		if cv != "" && (err != nil || !granted.Valid || granted.String != cv || pending) {
			return fail()
		}
		e, completed := completions[p.owner]
		var hasRequest bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM withdrawal_requests WHERE user_id=$1)`, p.id).Scan(&hasRequest) != nil || (!completed && (hasRequest || !p.active)) {
			return fail()
		}
		if checkWithdrawalRows(p.id, p.owner, completed) != nil {
			return fail()
		}
		item := restoreCandidateOwner{User: p.id, Owner: p.owner, Consent: cv, Completed: completed}
		if completed {
			journal, err := loadCompletionV4Candidate(ctx, tx, p.id, p.owner, e.RequestOperationID, false)
			if err != nil || journal.Attempt == nil || *journal.Attempt != e {
				return fail()
			}
			item.CompletionDigest = e.Digest
		}
		plan.Owners = append(plan.Owners, item)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return fail()
	}
	sum := sha256.Sum256(encoded)
	digest := hex.EncodeToString(sum[:])
	var candidate, ledger, headDigest, planDigest string
	var generation int64
	err = tx.QueryRowContext(ctx, `SELECT candidate_id,ledger_id,head_generation,head_digest,plan_digest FROM restore_candidate_runs WHERE run_id=$1`, in.RunID).Scan(&candidate, &ledger, &generation, &headDigest, &planDigest)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fail()
	}
	var otherRun bool
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM restore_candidate_runs WHERE run_id<>$1)`, in.RunID).Scan(&otherRun) != nil || otherRun {
		return fail()
	}
	if exists && (candidate != in.CandidateID || ledger != in.Head.LedgerID || generation != int64(in.Head.Generation) || headDigest != in.Head.Digest || planDigest != digest) {
		return fail()
	}
	for _, p := range plan.Owners {
		if p.Consent == "" {
			res, err := tx.ExecContext(ctx, `INSERT INTO ai_user_consents(user_id,granted_version,withdrawal_pending) VALUES($1,NULL,TRUE) ON CONFLICT(user_id) DO UPDATE SET granted_version=NULL,withdrawal_pending=TRUE,updated_at=CURRENT_TIMESTAMP`, p.User)
			if err != nil {
				return fail()
			}
			n, err := res.RowsAffected()
			if err != nil || n != 1 {
				return fail()
			}
			var ok bool
			if tx.QueryRowContext(ctx, `SELECT granted_version IS NULL AND withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, p.User).Scan(&ok) != nil || !ok {
				return fail()
			}
		}
		if p.Completed {
			res, err := tx.ExecContext(ctx, `UPDATE users SET is_active=FALSE WHERE id=$1 AND evidence_owner_id=$2`, p.User, p.Owner)
			if err != nil {
				return fail()
			}
			n, err := res.RowsAffected()
			if err != nil || n != 1 {
				return fail()
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM auth_sessions WHERE user_id=$1`, p.User); err != nil {
				return fail()
			}
			var safe bool
			if tx.QueryRowContext(ctx, `SELECT NOT is_active AND NOT EXISTS(SELECT 1 FROM auth_sessions WHERE user_id=$1) FROM users WHERE id=$1 AND evidence_owner_id=$2`, p.User, p.Owner).Scan(&safe) != nil || !safe {
				return fail()
			}
		}
	}
	if !exists {
		res, err := tx.ExecContext(ctx, `INSERT INTO restore_candidate_runs(run_id,candidate_id,ledger_id,head_generation,head_digest,plan_digest) VALUES($1,$2,$3,$4,$5,$6)`, in.RunID, in.CandidateID, in.Head.LedgerID, int64(in.Head.Generation), in.Head.Digest, digest)
		if err != nil {
			return fail()
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return fail()
		}
	}
	// Flush deferred constraint triggers before re-reading the complete result.
	if _, err = tx.ExecContext(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return fail()
	}
	if tx.QueryRowContext(ctx, `SELECT candidate_id,ledger_id,head_generation,head_digest,plan_digest FROM restore_candidate_runs WHERE run_id=$1`, in.RunID).Scan(&candidate, &ledger, &generation, &headDigest, &planDigest) != nil || candidate != in.CandidateID || ledger != in.Head.LedgerID || generation != int64(in.Head.Generation) || headDigest != in.Head.Digest || planDigest != digest {
		return fail()
	}
	finalConsent, err := checkConsentCandidates()
	if checkNamespace() != nil || err != nil || !reflect.DeepEqual(consentSnapshot, finalConsent) {
		return fail()
	}
	var runCount int
	if tx.QueryRowContext(ctx, `SELECT count(*) FROM restore_candidate_runs`).Scan(&runCount) != nil || runCount != 1 {
		return fail()
	}
	// Triggers can modify earlier rows while later rows or the run receipt are
	// written. Re-read the complete result and original evidence before commit.
	var userCount int
	if tx.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&userCount) != nil || userCount != len(plan.Owners) {
		return fail()
	}
	for _, p := range plan.Owners {
		if checkV1(p.User, p.Owner) != nil {
			return fail()
		}
		if checkWithdrawalRows(p.User, p.Owner, p.Completed) != nil {
			return fail()
		}

		var active bool
		var actual string
		if tx.QueryRowContext(ctx, `SELECT evidence_owner_id,is_active FROM users WHERE id=$1`, p.User).Scan(&actual, &active) != nil || actual != p.Owner || (p.Completed && active) || (!p.Completed && !active) {
			return fail()
		}
		var granted sql.NullString
		var pending bool
		if tx.QueryRowContext(ctx, `SELECT granted_version,withdrawal_pending FROM ai_user_consents WHERE user_id=$1`, p.User).Scan(&granted, &pending) != nil || (p.Consent == "" && (granted.Valid || !pending)) || (p.Consent != "" && (pending || !granted.Valid || granted.String != p.Consent)) {
			return fail()
		}
		busy, err := withdrawalUnresolvedWork(ctx, tx, p.User)
		if err != nil || busy {
			return fail()
		}
		if p.Completed {
			e := completions[p.Owner]
			current, err := loadCompletionV4(ctx, tx, p.User, p.Owner, e.RequestOperationID)
			if err != nil || current.Attempt == nil || *current.Attempt != e {
				return fail()
			}
		}
	}
	// Table locks do not block triggers running inside this transaction.
	if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM consent_external_intents)`).Scan(&externalIntent) != nil || externalIntent {
		return fail()
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("restore candidate outcome unconfirmed: %w", errEvidenceIntentUnknown)
	}
	return nil
}
