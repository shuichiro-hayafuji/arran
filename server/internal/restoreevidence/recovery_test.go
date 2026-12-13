package restoreevidence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestParseRecoveryManifest(t *testing.T) {
	now := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	id := func(s string) string { return strings.Repeat(s, 32) }
	m := RecoveryManifest{RunID: id("1"), CandidateID: id("2"), DeletionLedgerID: strings.Repeat("a", 32), DeletionHead: strings.Repeat("b", 64), Database: "arran_restore_new", DatabaseOID: 123, Account: "123456789012", Table: "trial", TableID: "fixed", PrincipalARN: "role", Head: Head{LedgerID: id("3"), Generation: 2, Digest: id("4") + id("5")}, ConsentOwners: []string{id("6"), id("8")}, Owners: []RecoveryOwner{{OwnerID: id("6"), UserID: 1, Status: "active"}, {OwnerID: id("7"), UserID: 2, Status: "legacy_completed", RequestedAt: "2026-07-07T14:59:59.999999Z", CompletedAt: "2026-07-07T15:00:00Z"}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	digest := func(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
	if _, err := ParseRecoveryManifest(raw, digest(raw), now); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRecoveryManifest(raw, id("0")+id("0"), now); err == nil {
		t.Fatal("wrong pin")
	}
	for _, tc := range [][2]string{
		{"arran_restore_new", "arran_production"},
		{`"Status":"active",`, ""},
		{`"Status":"active"`, `"Status":"legacy_completed","Status":"active"`},
		{`"Status":"active"`, `"Status":"unknown"`},
		{id("7"), id("6")}, {id("8"), id("6")},
		{`"UserID":2`, `"UserID":1`},
		{"14:59:59.999999Z", "15:00:00Z"},
		{"15:00:00Z", "14:59:59.999999Z"},
		{"14:59:59.999999Z", "14:59:59.9999991Z"},
		{"2026-07-07T15", "2026-07-08T15"},
	} {
		b := []byte(strings.Replace(string(raw), tc[0], tc[1], 1))
		if _, err := ParseRecoveryManifest(b, digest(b), now); err == nil {
			t.Errorf("accepted %s", tc[1])
		}
	}
}
