package restoreevidence

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"unicode/utf8"
)

// maxConsentEpochV5History bounds both append and whole-history validation.
const maxConsentEpochV5History uint64 = 100000

// With at most one state per event, retained version text stays under 16 MiB.
const maxConsentEpochV5PolicyBytes = 80

func validConsentEpochV5Policy(policy string) bool {
	return policy != "" && len(policy) <= maxConsentEpochV5PolicyBytes && utf8.ValidString(policy)
}

// ConsentEpochV5 is an unconnected history contract, not an authorization or
// a proof that the caller's head is current. Only exclusively v5 histories
// are accepted. Previous formats require a separately verified migration.
type ConsentEpochV5 struct {
	Version                                                                 uint32
	LedgerID, OwnerID, OperationID, RelatedOperationID, Kind, PolicyVersion string
	Generation, ExpectedEpoch                                               uint64
	Previous, Digest                                                        string
}

func ConsentEpochV5Digest(e ConsentEpochV5) string {
	h := sha256.New()
	for _, s := range []string{"arran-consent-epoch-v5", e.LedgerID, e.OwnerID, e.OperationID, e.RelatedOperationID, e.Kind, e.PolicyVersion, e.Previous} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	var n [8]byte
	for _, v := range []uint64{uint64(e.Version), e.Generation, e.ExpectedEpoch} {
		binary.BigEndian.PutUint64(n[:], v)
		h.Write(n[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// consentEpochV5PendingBounds reserves one completion slot for every open
// send, including sends owned by other users of this ledger.
func consentEpochV5PendingBounds(generation uint64, kind string) (minimum, maximum uint64, ok bool) {
	if generation >= maxConsentEpochV5History {
		return 0, 0, false
	}
	remaining := maxConsentEpochV5History - generation
	switch kind {
	case "send_started":
		if remaining < 2 {
			return 0, 0, false
		}
		return 0, remaining - 2, true
	case "send_completed":
		return 1, remaining, true
	default:
		return 0, remaining - 1, true
	}
}

type consentEpochOwner struct {
	epoch   uint64
	policy  string
	pending uint64
}
type consentEpochStart struct {
	owner, policy string
	epoch         uint64
	finished      bool
}

var errConsentEpochUnconfirmed = errors.New("consent epoch evidence unconfirmed")

// ConfirmConsentEpochV5 validates the entire ordered v5 history against head
// before confirming an exact immutable event. In particular it does not compare
// the receipt to mutable current owner state, so a later withdrawal is allowed.
// A verified authority, exclusive writers and an authentic latest head are
// mandatory external preconditions; this function cannot establish them and
// must not be used to enable sends, DB changes, restore, or publication.
func ConfirmConsentEpochV5(head Head, history []ConsentEpochV5, expected ConsentEpochV5) error {
	if _, _, err := replayConsentEpochV5(head, history); err != nil {
		return err
	}
	for _, e := range history {
		if e == expected {
			return nil
		}
	}
	return errConsentEpochUnconfirmed
}

// ConsentEpochV5OwnerState is a decoded owner row at a specific snapshot head.
type ConsentEpochV5OwnerState struct {
	OwnerID, ConsentVersion string
	Epoch, Pending          uint64
}

// ConsentEpochV5Snapshot is the caller's complete set of decoded owner rows
// with the head and total from the same observation.
type ConsentEpochV5Snapshot struct {
	Head         Head
	Owners       []ConsentEpochV5OwnerState
	PendingTotal uint64
}

// CheckConsentEpochV5Snapshot compares a decoded snapshot against independently
// supplied head and replayed v5 history. Every owner must occur in the history
// and in the snapshot exactly once. The caller must establish the latest
// head's authenticity, isolate writers, and ensure all fields were present,
// correctly typed and read at the same head. A matching nonzero pending total
// still represents unfinished sends. Success is only a consistency check;
// this does not reconcile PostgreSQL, apply a restore or authorize cutover.
func CheckConsentEpochV5Snapshot(head Head, history []ConsentEpochV5, snapshot ConsentEpochV5Snapshot) error {
	if snapshot.Head != head || len(snapshot.Owners) > len(history) {
		return errConsentEpochUnconfirmed
	}
	owners, pendingTotal, err := replayConsentEpochV5(head, history)
	if err != nil {
		return err
	}
	if len(snapshot.Owners) != len(owners) || snapshot.PendingTotal != pendingTotal {
		return errConsentEpochUnconfirmed
	}
	for _, row := range snapshot.Owners {
		state, ok := owners[row.OwnerID]
		if !ok || row.ConsentVersion != state.policy || row.Epoch != state.epoch || row.Pending != state.pending {
			return errConsentEpochUnconfirmed
		}
		delete(owners, row.OwnerID)
	}
	return nil
}

func replayConsentEpochV5(head Head, history []ConsentEpochV5) (map[string]consentEpochOwner, uint64, error) {
	if !validID(head.LedgerID) || head.Generation == 0 || !validDigest(head.Digest) || uint64(len(history)) != head.Generation || uint64(len(history)) > maxConsentEpochV5History {
		return nil, 0, errConsentEpochUnconfirmed
	}
	owners := map[string]consentEpochOwner{}
	starts := map[string]consentEpochStart{}
	operations := map[string]bool{}
	previous := ""
	var pendingTotal uint64
	for i, e := range history {
		if !validConsentEpochV5Policy(e.PolicyVersion) || e.Version != 5 || e.LedgerID != head.LedgerID || e.Generation != uint64(i)+1 || !validID(e.OwnerID) || !validID(e.OperationID) || e.Previous != previous || !validDigest(e.Digest) || ConsentEpochV5Digest(e) != e.Digest || operations[e.OperationID] {
			return nil, 0, errConsentEpochUnconfirmed
		}
		minimum, maximum, ok := consentEpochV5PendingBounds(uint64(i), e.Kind)
		if !ok || pendingTotal < minimum || pendingTotal > maximum {
			return nil, 0, errConsentEpochUnconfirmed
		}
		operations[e.OperationID] = true
		o := owners[e.OwnerID]
		switch e.Kind {
		case "consent_granted":
			if e.RelatedOperationID != "" || o.pending != 0 || e.ExpectedEpoch != o.epoch || o.epoch == ^uint64(0) {
				return nil, 0, errConsentEpochUnconfirmed
			}
			o.epoch++
			o.policy = e.PolicyVersion
		case "consent_withdrawn":
			if e.RelatedOperationID != "" || e.ExpectedEpoch != o.epoch || o.epoch == ^uint64(0) {
				return nil, 0, errConsentEpochUnconfirmed
			}
			o.epoch++
			o.policy = ""
		case "send_started":
			if e.RelatedOperationID != "" || e.PolicyVersion != o.policy || e.ExpectedEpoch != o.epoch || o.pending == ^uint64(0) {
				return nil, 0, errConsentEpochUnconfirmed
			}
			o.pending++
			pendingTotal++
			starts[e.OperationID] = consentEpochStart{owner: e.OwnerID, policy: e.PolicyVersion, epoch: e.ExpectedEpoch}
		case "send_completed":
			st, ok := starts[e.RelatedOperationID]
			if !ok || st.finished || st.owner != e.OwnerID || st.policy != e.PolicyVersion || e.ExpectedEpoch != st.epoch || o.pending == 0 {
				return nil, 0, errConsentEpochUnconfirmed
			}
			st.finished = true
			starts[e.RelatedOperationID] = st
			o.pending--
			pendingTotal--
		default:
			return nil, 0, errConsentEpochUnconfirmed
		}
		owners[e.OwnerID] = o
		previous = e.Digest
	}
	if previous != head.Digest {
		return nil, 0, errConsentEpochUnconfirmed
	}
	return owners, pendingTotal, nil
}
