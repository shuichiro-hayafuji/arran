package restoreevidence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"time"
)

// RecoveryManifest is an offline input. Its digest must come from an independent,
// authenticated source after freezing writers, never from the DB being recovered.
type RecoveryManifest struct {
	RunID, CandidateID, Database          string
	DatabaseOID                           uint32
	Account, PrincipalARN, Table, TableID string
	DeletionLedgerID, DeletionHead        string
	Head                                  Head
	ConsentOwners                         []string
	Owners                                []RecoveryOwner
}

type RecoveryOwner struct {
	OwnerID                  string
	UserID                   int64
	Status                   string
	RequestedAt, CompletedAt string
}

const MaxManifestBytes = 4 << 20

func ParseRecoveryManifest(data []byte, pin string, now time.Time) (RecoveryManifest, error) {
	var m RecoveryManifest
	sum := sha256.Sum256(data)
	if len(data) > MaxManifestBytes || hex.EncodeToString(sum[:]) != pin || json.Unmarshal(data, &m) != nil {
		return RecoveryManifest{}, ErrUnknown
	}
	// Require a single canonical representation, including explicit empty fields.
	// This rejects omitted statuses, case aliases, duplicate keys and nulls.
	encoded, err := json.Marshal(m)
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, data) != nil || !bytes.Equal(encoded, compact.Bytes()) ||
		!validID(m.RunID) || !validID(m.CandidateID) || m.DatabaseOID == 0 || len(m.Database) > 63 ||
		!regexp.MustCompile("^arran_restore_[a-z0-9_]+$").MatchString(m.Database) ||
		m.Account == "" || m.PrincipalARN == "" || m.Table == "" || m.TableID == "" ||
		!validID(m.DeletionLedgerID) || !validDigest(m.DeletionHead) || !validID(m.Head.LedgerID) || !validDigest(m.Head.Digest) || m.Head.Generation > maxConsentEpochV5History ||
		m.Owners == nil || len(m.Owners) > 10000 || len(m.ConsentOwners) == 0 || uint64(len(m.ConsentOwners)) > m.Head.Generation {
		return RecoveryManifest{}, ErrUnknown
	}
	seen := map[string]bool{}
	for _, id := range m.ConsentOwners {
		if !validID(id) || seen[id] {
			return RecoveryManifest{}, ErrUnknown
		}
		seen[id] = true
	}
	ids, owners := map[int64]bool{}, map[string]bool{}
	for _, o := range m.Owners {
		if o.UserID <= 0 || ids[o.UserID] || !validID(o.OwnerID) || owners[o.OwnerID] || !o.valid(now) {
			return RecoveryManifest{}, ErrUnknown
		}
		ids[o.UserID] = true
		owners[o.OwnerID] = true
	}
	return m, nil
}

func (o RecoveryOwner) valid(now time.Time) bool {
	if o.Status == "active" {
		return o.RequestedAt == "" && o.CompletedAt == ""
	}
	parse := func(raw string) (time.Time, bool) {
		t, err := time.Parse(time.RFC3339Nano, raw)
		return t, err == nil && t.Year() > 0 && !t.After(now) && t.UTC().Format(time.RFC3339Nano) == raw && t.Nanosecond()%1000 == 0
	}
	requested, ok := parse(o.RequestedAt)
	if !ok {
		return false
	}
	if o.Status == "legacy_pending" || o.Status == "deletion_pending" {
		return o.CompletedAt == ""
	}
	completed, ok := parse(o.CompletedAt)
	jst := time.FixedZone("JST", 9*3600)
	t := requested.In(jst)
	cutoff := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, jst)
	return o.Status == "legacy_completed" && ok && !completed.Before(cutoff)
}
