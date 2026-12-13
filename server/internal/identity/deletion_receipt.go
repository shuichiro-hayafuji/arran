package identity

import (
	"crypto/sha256"
	"encoding/hex"
)

// DeletionReceipt is stable across retries and journal replay. Its input is
// the random immutable account identity, never a username or numeric user ID.
func DeletionReceipt(owner string) string {
	sum := sha256.Sum256([]byte("arran-deletion-receipt-v1:" + owner))
	return hex.EncodeToString(sum[:])
}

// Only this separate lookup hash may be sent to the database.
func DeletionLookup(receipt string) string {
	sum := sha256.Sum256([]byte("arran-deletion-lookup-v1:" + receipt))
	return hex.EncodeToString(sum[:])
}
