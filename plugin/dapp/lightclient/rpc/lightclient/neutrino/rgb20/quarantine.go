package rgb20

import (
	"encoding/hex"
	"time"
)

// quarantineBucket preserves malformed or undecodable records instead of silently dropping
// them. Operators can inspect the raw bytes and repair/migrate later.
var quarantineBucket = []byte("rgb20-quarantine")

type quarantinedRecord struct {
	Source        string `json:"source"`
	Key           string `json:"key"` // hex
	Raw           []byte `json:"raw"`
	Reason        string `json:"reason"`
	QuarantinedAt int64  `json:"quarantinedAt"`
}

// quarantineRecord copies (sourceBucket, key, raw) into quarantineBucket, then deletes the
// original entry. If the quarantine write fails the original entry is left in place.
func quarantineRecord(store KVStore, sourceBucket, key, raw []byte, reason string) error {
	if store == nil {
		return nil
	}
	rec := &quarantinedRecord{
		Source:        string(sourceBucket),
		Key:           hex.EncodeToString(key),
		Raw:           append([]byte(nil), raw...),
		Reason:        reason,
		QuarantinedAt: time.Now().Unix(),
	}
	qkey := []byte(string(sourceBucket) + ":" + hex.EncodeToString(key))
	if err := store.Put(quarantineBucket, qkey, mustJSON(rec)); err != nil {
		return err
	}
	return store.Delete(sourceBucket, key)
}
