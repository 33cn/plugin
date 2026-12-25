package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var (
	errNotFound        = errors.New("consignment not found")
	errFileConflict    = errors.New("consignment file cannot be changed")
	errAckConflict     = errors.New("ack cannot be changed")
	errAckUnauthorized = errors.New("bridge authentication required")
)

// entry is the on-disk metadata record for one consignment. The consignment
// bytes live in a separate content-addressed blob; this record is the index.
//
// Several consignments may share one recipient_id: an address-based RGB
// invoice uses the recipient's script as its beneficiary, so every invoice to
// the same script yields the same recipient_id. They are kept as a queue and
// delivered oldest-first.
type entry struct {
	RecipientID string    `json:"recipient_id"`
	TxID        string    `json:"txid"`
	Vout        *uint32   `json:"vout,omitempty"`
	Hash        string    `json:"hash"`
	Size        int64     `json:"size"`
	CreatedAt   time.Time `json:"created_at"`
	Ack         *bool     `json:"ack,omitempty"`
	// BridgePosted is true when the consignment was uploaded with valid bridge credentials
	// (the bridge's withdrawal delivery). It lets the gateway tell a bridge-posted withdrawal
	// consignment apart from a user-posted bridge deposit consignment sharing the same
	// recipient_id when deciding whether an ACK must be authenticated as the bridge.
	BridgePosted bool `json:"bridge_posted,omitempty"`
}

// store keeps consignments on disk, indexed by recipient_id and addressed by
// the SHA-256 of their content. All exported behaviour takes the same mutex,
// so concurrent posts cannot interleave with cleanup.
type store struct {
	mu     sync.Mutex
	dir    string
	blobs  string
	index  string
	tmp    string
	ttl    time.Duration
	logger *log.Logger
	now    func() time.Time

	// entries maps recipient_id to that recipient's queue, oldest first.
	entries map[string][]*entry

	// orphanGCBlocked is set when an index file failed to load. Deleting
	// blobs then could destroy data referenced by the unreadable index.
	orphanGCBlocked bool
}

func openStore(dir string, ttl time.Duration, logger *log.Logger) (*store, error) {
	if dir == "" {
		return nil, errors.New("empty data directory")
	}
	if ttl <= 0 {
		return nil, errors.New("ttl must be positive")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	s := &store{
		dir:     abs,
		blobs:   filepath.Join(abs, "blobs"),
		index:   filepath.Join(abs, "index"),
		tmp:     filepath.Join(abs, "tmp"),
		ttl:     ttl,
		logger:  logger,
		now:     time.Now,
		entries: make(map[string][]*entry),
	}
	if s.logger == nil {
		s.logger = log.New(os.Stderr, "", log.LstdFlags)
	}
	for _, d := range []string{s.dir, s.blobs, s.index, s.tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}
	// Temporary files are only created by a running process; anything left
	// here is from a crash or a previous process and is safe to discard.
	if leftovers, err := os.ReadDir(s.tmp); err == nil {
		for _, de := range leftovers {
			_ = os.Remove(filepath.Join(s.tmp, de.Name()))
		}
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	if n, err := s.cleanup(); err != nil {
		s.logger.Printf("startup cleanup: %v", err)
	} else if n > 0 {
		s.logger.Printf("startup cleanup removed %d expired consignments", n)
	}
	return s, nil
}

func (s *store) load() error {
	files, err := os.ReadDir(s.index)
	if err != nil {
		return fmt.Errorf("read index directory: %w", err)
	}
	for _, de := range files {
		if de.IsDir() || filepath.Ext(de.Name()) != ".json" {
			continue
		}
		path := filepath.Join(s.index, de.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			s.logger.Printf("index %s: %v (orphan blob cleanup disabled)", de.Name(), err)
			s.orphanGCBlocked = true
			continue
		}
		var e entry
		if err := json.Unmarshal(data, &e); err != nil {
			s.logger.Printf("index %s: %v (orphan blob cleanup disabled)", de.Name(), err)
			s.orphanGCBlocked = true
			continue
		}
		if !validEntry(&e) {
			s.logger.Printf("index %s: invalid record (orphan blob cleanup disabled)", de.Name())
			s.orphanGCBlocked = true
			continue
		}
		s.entries[e.RecipientID] = append(s.entries[e.RecipientID], &e)
	}
	for _, queue := range s.entries {
		sort.Slice(queue, func(i, j int) bool { return queue[i].CreatedAt.Before(queue[j].CreatedAt) })
	}
	return nil
}

func validEntry(e *entry) bool {
	if e.RecipientID == "" || len(e.RecipientID) > maxRecipientIDLen {
		return false
	}
	if e.CreatedAt.IsZero() || e.Size < 0 {
		return false
	}
	if !validHash(e.Hash) || !validTxID(e.TxID) {
		return false
	}
	return true
}

func validHash(h string) bool {
	if len(h) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

func validTxID(txid string) bool {
	return validHash(txid)
}

// indexPath is one file per (recipient_id, txid): a recipient may have several
// outstanding consignments, each with its own ACK.
func (s *store) indexPath(recipientID, txid string) string {
	sum := sha256.Sum256([]byte(recipientID + "\x00" + txid))
	return filepath.Join(s.index, hex.EncodeToString(sum[:])+".json")
}

func (s *store) blobPath(hash string) string {
	return filepath.Join(s.blobs, hash)
}

func (s *store) expired(e *entry, now time.Time) bool {
	return !now.Before(e.CreatedAt.Add(s.ttl))
}

// post stores data for recipientID. It returns true on the first upload and
// false when the exact same content is uploaded again. A different file for
// the same (recipientID, txid) is rejected with errFileConflict; a different
// txid is queued behind the existing consignments. Expired entries are
// dropped first, so a recipient ID can be reused after its TTL.
func (s *store) post(recipientID, txid string, vout *uint32, data []byte) (bool, error) {
	return s.postWithAuth(recipientID, txid, vout, data, false)
}

// postWithAuth is post with the bridge-posted flag recorded on a newly stored entry. An
// idempotent repeat by the authenticated bridge promotes an existing entry to BridgePosted.
func (s *store) postWithAuth(recipientID, txid string, vout *uint32, data []byte, bridgePosted bool) (bool, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	queue := s.pruneLocked(recipientID, now)
	for _, prev := range queue {
		if prev.TxID != txid {
			continue
		}
		s.entries[recipientID] = queue
		if prev.Hash == hash {
			if bridgePosted && !prev.BridgePosted {
				prev.BridgePosted = true
				if err := s.writeIndex(prev); err != nil {
					prev.BridgePosted = false
					return false, err
				}
			}
			return false, nil
		}
		return false, errFileConflict
	}

	if err := s.writeBlob(hash, data); err != nil {
		return false, err
	}
	e := &entry{
		RecipientID:  recipientID,
		TxID:         txid,
		Vout:         copyUint32(vout),
		Hash:         hash,
		Size:         int64(len(data)),
		CreatedAt:    now,
		BridgePosted: bridgePosted,
	}
	if err := s.writeIndex(e); err != nil {
		return false, err
	}
	s.entries[recipientID] = append(queue, e)
	return true, nil
}

// accepted reports whether e carries a positive ACK.
func accepted(e *entry) bool {
	return e.Ack != nil && *e.Ack
}

// pendingLocked returns the consignment a consumer should receive next. A NACK is a verdict
// too, but it never consumes the entry: the rejection may come from a stale consumer that was
// not the intended recipient (every address-based invoice to the same script shares a
// recipient_id). NACKed entries are therefore kept, but deferred behind entries that have never
// been rejected, so one stale take cannot block the queue. When only rejected entries remain the
// oldest is retried, letting the receive the consignment actually belongs to accept it.
//
// The order depends only on persisted state (Ack, queue order), so a restart delivers the same
// entry a running process would.
func (s *store) pendingLocked(recipientID string, now time.Time) *entry {
	var fresh, rejected *entry
	for _, e := range s.entries[recipientID] {
		if s.expired(e, now) || accepted(e) {
			continue
		}
		if e.Ack == nil {
			if fresh == nil {
				fresh = e
			}
		} else if rejected == nil {
			rejected = e
		}
	}
	if fresh != nil {
		return fresh
	}
	return rejected
}

// newestLocked returns the newest live entry for a recipient, or nil.
func (s *store) newestLocked(recipientID string, now time.Time) *entry {
	var newest *entry
	for _, e := range s.entries[recipientID] {
		if !s.expired(e, now) {
			newest = e
		}
	}
	return newest
}

// get returns the next consignment for recipientID as ordered by pendingLocked. Only a positive
// ACK consumes an entry.
func (s *store) get(recipientID string) (entry, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	e := s.pendingLocked(recipientID, s.now())
	if e == nil {
		return entry{}, nil, errNotFound
	}
	data, err := os.ReadFile(s.blobPath(e.Hash))
	if err != nil {
		return entry{}, nil, fmt.Errorf("read consignment blob: %w", err)
	}
	out := *e
	out.Vout = copyUint32(e.Vout)
	out.Ack = copyBool(e.Ack)
	return out, data, nil
}

// getAck returns (nil, nil) when the consignment exists but has not been
// acknowledged yet. With txid empty, the newest consignment's ACK is returned.
func (s *store) getAck(recipientID, txid string) (*bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	target := s.ackTargetLocked(recipientID, txid, s.now())
	if target == nil {
		return nil, errNotFound
	}
	return copyBool(target.Ack), nil
}

// ackTargetLocked selects the entry ack.post/getAck would target for (recipientID, txid).
// With txid set it picks that consignment; otherwise it picks the consignment get would have
// returned (pendingLocked), falling back to the newest live one so repeating the same ACK is
// idempotent and a different value is a conflict. Callers must hold s.mu.
func (s *store) ackTargetLocked(recipientID, txid string, now time.Time) *entry {
	if txid == "" {
		if target := s.pendingLocked(recipientID, now); target != nil {
			return target
		}
		return s.newestLocked(recipientID, now)
	}
	for _, e := range s.entries[recipientID] {
		if s.expired(e, now) {
			continue
		}
		if e.TxID == txid {
			return e
		}
	}
	return nil
}

// applyAckLocked records an ACK on an already-selected entry. A NACK is not final: the entry
// stays pending (and is deferred) so a later consumer that validates the same consignment can
// still accept it. A positive ACK is final; changing it back is a conflict. Callers must hold s.mu.
func (s *store) applyAckLocked(target *entry, ack bool) (bool, error) {
	if target.Ack != nil {
		if *target.Ack == ack {
			return false, nil
		}
		if *target.Ack {
			return false, errAckConflict
		}
		// A rejected consignment may be accepted later; the assignment below records that.
	}
	prev := target.Ack
	target.Ack = &ack
	if err := s.writeIndex(target); err != nil {
		target.Ack = prev
		return false, err
	}
	return true, nil
}

// postAck records an ACK without any bridge-recipient authorization checks. It targets the same
// entry as postAckAuthorized and is used by callers/tests for non-bridge recipients.
func (s *store) postAck(recipientID, txid string, ack bool) (bool, error) {
	return s.postAckAuthorized(recipientID, txid, ack, false, false)
}

// postAckAuthorized atomically selects the targeted entry, decides whether the caller may ACK
// it, and records the ACK/conflict under a single lock. Selecting and writing in one critical
// section closes the TOCTOU window where the targeted consignment could change between an
// authorization pre-check and the actual write.
//
// F5 semantics: when recipientID belongs to a bridge deposit invoice (bridgeRecipient), an
// anonymous caller may only ACK a consignment that was posted by the bridge (BridgePosted, e.g.
// the bridge's own withdrawal delivery sharing the recipient_id). A user-posted deposit
// consignment, or a missing target, requires the bridge credential (errAckUnauthorized).
// Non-bridge recipients are unaffected.
func (s *store) postAckAuthorized(recipientID, txid string, ack bool, bridgeRecipient, bridgeAuthOK bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	target := s.ackTargetLocked(recipientID, txid, s.now())
	if bridgeRecipient && !bridgeAuthOK {
		if target == nil || !target.BridgePosted {
			return false, errAckUnauthorized
		}
	}
	if target == nil {
		return false, errNotFound
	}
	return s.applyAckLocked(target, ack)
}

// queueStats is a snapshot of the live consignment queue: how many entries are waiting in
// total, how many were accepted, and how many were rejected (NACKed) but are still pending.
type queueStats struct {
	Pending int
	Acked   int
	Nacked  int
}

// queueStats counts live entries. Expired entries are ignored, matching what a consumer can
// actually receive.
func (s *store) queueStats() queueStats {
	if s == nil {
		return queueStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out queueStats
	for _, queue := range s.entries {
		for _, e := range queue {
			if s.expired(e, now) {
				continue
			}
			out.Pending++
			if e.Ack == nil {
				continue
			}
			if *e.Ack {
				out.Acked++
			} else {
				out.Nacked++
			}
		}
	}
	return out
}

// pruneLocked drops expired entries for one recipient and returns the live
// queue. Callers must hold the mutex.
func (s *store) pruneLocked(recipientID string, now time.Time) []*entry {
	queue := s.entries[recipientID]
	kept := queue[:0]
	for _, e := range queue {
		if s.expired(e, now) {
			if err := os.Remove(s.indexPath(e.RecipientID, e.TxID)); err != nil && !os.IsNotExist(err) {
				s.logger.Printf("remove expired index: %v", err)
			}
			continue
		}
		kept = append(kept, e)
	}
	if len(kept) == 0 {
		delete(s.entries, recipientID)
		return nil
	}
	s.entries[recipientID] = kept
	return kept
}

// cleanup removes expired index records and any blob no longer referenced by a
// live record.
func (s *store) cleanup() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanupLocked()
}

func (s *store) cleanupLocked() (int, error) {
	now := s.now()
	removed := 0
	for id := range s.entries {
		before := len(s.entries[id])
		s.pruneLocked(id, now)
		removed += before - len(s.entries[id])
	}
	if s.orphanGCBlocked {
		return removed, nil
	}
	if err := s.gcOrphansLocked(); err != nil {
		return removed, err
	}
	return removed, nil
}

func (s *store) gcOrphansLocked() error {
	referenced := make(map[string]struct{})
	for _, queue := range s.entries {
		for _, e := range queue {
			referenced[e.Hash] = struct{}{}
		}
	}
	files, err := os.ReadDir(s.blobs)
	if err != nil {
		return fmt.Errorf("read blob directory: %w", err)
	}
	for _, de := range files {
		if de.IsDir() {
			continue
		}
		if _, ok := referenced[de.Name()]; ok {
			continue
		}
		if err := os.Remove(filepath.Join(s.blobs, de.Name())); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove orphan blob: %w", err)
		}
	}
	return nil
}

func (s *store) writeBlob(hash string, data []byte) error {
	path := s.blobPath(hash)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat blob: %w", err)
	}
	return writeFileAtomic(s.tmp, s.blobs, hash, data)
}

func (s *store) writeIndex(e *entry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encode index: %w", err)
	}
	return writeFileAtomic(s.tmp, s.index, filepath.Base(s.indexPath(e.RecipientID, e.TxID)), data)
}

// writeFileAtomic writes data to a temporary file, fsyncs it, then renames it
// into dir. After a crash either the old file or the complete new file exists.
func writeFileAtomic(tmpDir, dstDir, name string, data []byte) (err error) {
	f, err := os.CreateTemp(tmpDir, "tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err = os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err = os.Rename(tmpName, filepath.Join(dstDir, name)); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	return syncDir(dstDir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory for sync: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}
	return nil
}

func copyUint32(v *uint32) *uint32 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func copyBool(v *bool) *bool {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}
