package wealthfolio

import (
	"crypto/sha256"
	"encoding/hex"
)

// SourceRecordKey returns the idempotency key Wealthfolio derives for a row
// carrying a source record ID (crates/core/src/activities/idempotency.rs
// compute_source_record_idempotency_key):
//
//	hex(sha256("source-record\x1f" + accountID + "\x1f" + sourceRecordID))
//
// Sending the same key on POST /activities makes our rows and any CSV import of
// the same records deduplicate against each other.
func SourceRecordKey(accountID, sourceRecordID string) string {
	h := sha256.New()
	h.Write([]byte("source-record\x1f"))
	h.Write([]byte(accountID))
	h.Write([]byte("\x1f"))
	h.Write([]byte(sourceRecordID))
	return hex.EncodeToString(h.Sum(nil))
}
