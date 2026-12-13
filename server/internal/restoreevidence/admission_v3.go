package restoreevidence

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"
)

// AdmissionV3 links a proposed DB logical acceptance time to one fixed v2
// preparation. Its presence does not itself prove a trusted writer, a durable
// DB commit, acceptance, eligibility, or permission to publish.
type AdmissionV3 struct {
	Version                                                uint32
	LedgerID, OwnerID, OperationID, PreparationOperationID string
	Generation, PreparationGeneration                      uint64
	PreparationDigest, LogicalAt, Previous, Digest         string
}

func AdmissionV3Digest(e AdmissionV3) string {
	h := sha256.New()
	for _, value := range []string{"arran-admission-evidence-v3", e.LedgerID, e.OwnerID, e.OperationID, e.PreparationOperationID, e.PreparationDigest, e.LogicalAt, e.Previous} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(value)))
		h.Write(n[:])
		h.Write([]byte(value))
	}
	var n [8]byte
	for _, value := range []uint64{uint64(e.Version), e.Generation, e.PreparationGeneration} {
		binary.BigEndian.PutUint64(n[:], value)
		h.Write(n[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func validAdmissionV3(e AdmissionV3) bool {
	if e.Version != 3 || !validID(e.LedgerID) || !validID(e.OwnerID) || !validID(e.OperationID) || !validID(e.PreparationOperationID) || e.OperationID == e.PreparationOperationID || e.PreparationGeneration == 0 || e.Generation <= e.PreparationGeneration || !validDigest(e.PreparationDigest) || !validDigest(e.Previous) || !validDigest(e.Digest) || AdmissionV3Digest(e) != e.Digest {
		return false
	}
	if e.Generation == e.PreparationGeneration+1 && e.Previous != e.PreparationDigest {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, e.LogicalAt)
	return err == nil && !t.IsZero() && t.Location() == time.UTC && t.Format(time.RFC3339Nano) == e.LogicalAt && t.Nanosecond()%1000 == 0
}
