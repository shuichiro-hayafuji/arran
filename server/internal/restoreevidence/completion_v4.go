package restoreevidence

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"
)

// CompletionV4 is local-candidate evidence. Its processed time is the DB
// operation timestamp, not proof of commit time or a trusted external writer.
type CompletionV4 struct {
	Version                                                                  uint32
	LedgerID, OwnerID, OperationID, RequestOperationID, AdmissionOperationID string
	Generation, AdmissionGeneration                                          uint64
	AdmissionDigest, EligibleAt, ProcessedAt, Previous, Digest               string
}

func CompletionV4Digest(e CompletionV4) string {
	h := sha256.New()
	for _, v := range []string{"arran-withdrawal-completion-v4", e.LedgerID, e.OwnerID, e.OperationID, e.RequestOperationID, e.AdmissionOperationID, e.AdmissionDigest, e.EligibleAt, e.ProcessedAt, e.Previous} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	var n [8]byte
	for _, v := range []uint64{uint64(e.Version), e.Generation, e.AdmissionGeneration} {
		binary.BigEndian.PutUint64(n[:], v)
		h.Write(n[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}
func validCompletionV4(e CompletionV4) bool {
	if e.Version != 4 || !validID(e.LedgerID) || !validID(e.OwnerID) || !validID(e.OperationID) || !validID(e.RequestOperationID) || !validID(e.AdmissionOperationID) || e.OperationID == e.RequestOperationID || e.OperationID == e.AdmissionOperationID || e.RequestOperationID == e.AdmissionOperationID || e.AdmissionGeneration == 0 || e.Generation <= e.AdmissionGeneration || !validDigest(e.AdmissionDigest) || !validDigest(e.Previous) || !validDigest(e.Digest) || CompletionV4Digest(e) != e.Digest {
		return false
	}
	if e.Generation == e.AdmissionGeneration+1 && e.Previous != e.AdmissionDigest {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, e.ProcessedAt)
	eligible, eligibleErr := time.Parse(time.RFC3339Nano, e.EligibleAt)
	jst := time.FixedZone("JST", 9*60*60)
	local := eligible.In(jst)
	return err == nil && eligibleErr == nil && !t.IsZero() && t.Location() == time.UTC && t.Format(time.RFC3339Nano) == e.ProcessedAt && t.Nanosecond()%1000 == 0 && !eligible.IsZero() && eligible.Location() == time.UTC && eligible.Format(time.RFC3339Nano) == e.EligibleAt && eligible.Nanosecond()%1000 == 0 && local.Hour() == 0 && local.Minute() == 0 && local.Second() == 0 && local.Nanosecond() == 0 && !t.Before(eligible)
}

// ValidCompletionV4 validates the complete local-candidate event.
func ValidCompletionV4(e CompletionV4) bool { return validCompletionV4(e) }
