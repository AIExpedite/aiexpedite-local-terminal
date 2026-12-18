// whatsapp_names_store.go — the sealed `names` table in outbox.db.
//
// One row per person (their canonical identity), indexed by an HMAC of the
// JID and sealed under the outbox key, like the identity table
// (whatsapp_identity.go): the file holds no name and no number in the clear.
// A row holds whether the cloud has a chat for the person (known), the name
// sources whatsmeow does not store itself, a stamp (an HMAC and a time) per
// whatsmeow-stored source, and what was last sent (rank, time, HMAC of the
// name, isSelf). The table belongs to the link: it lives and dies with
// outbox.db, so unlink, an erase and deregistration wipe it, and a dormant
// link keeps it.
//
// A row that records an emitted name is written in the same transaction as
// the record that carries the name (AppendNamed), so neither is durable
// without the other. The meta table holds the reconcile cursor (an index,
// never a JID) and the known-chats seed's progress.
package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
)

// Meta keys. All begin with "names_", which the key-loss discard clears.
const (
	whatsAppNamesMetaPrefix           = "names_"
	whatsAppNamesMetaReconcilePending = "names_reconcile_pending"
	whatsAppNamesMetaReconcileCursor  = "names_reconcile_cursor"
	whatsAppNamesMetaSeed             = "names_seed"
	whatsAppNamesMetaSeeded           = "names_seeded"
)

type whatsAppNameSlot struct {
	Name string `json:"n"`
	At   int64  `json:"a"`
}

type whatsAppNameStamp struct {
	Digest string `json:"d"`
	At     int64  `json:"a"`
}

// whatsAppNameEmitted is what the cloud was last sent for the person.
type whatsAppNameEmitted struct {
	Rank    int    `json:"r,omitempty"`
	At      int64  `json:"a,omitempty"`
	Digest  string `json:"d,omitempty"`
	Self    bool   `json:"s,omitempty"`
	Cleared bool   `json:"c,omitempty"`
}

type whatsAppNameRow struct {
	JID     string                       `json:"j"`
	Known   bool                         `json:"k,omitempty"`
	Slots   map[string]whatsAppNameSlot  `json:"s,omitempty"`
	Stamps  map[string]whatsAppNameStamp `json:"t,omitempty"`
	Emitted *whatsAppNameEmitted         `json:"e,omitempty"`
	// Joined lists the retired identities whose Slots were taken into this
	// row (whatsAppNameBook.rowLocked).
	Joined []string `json:"f,omitempty"`
}

// whatsAppNameStore is where the book keeps its rows: the outbox, or a map in
// tests.
type whatsAppNameStore interface {
	nameRow(jid string) (whatsAppNameRow, bool)
	// nameDigest is a keyed hash of a name: equal names compare equal
	// without a second plaintext copy.
	nameDigest(name string) string
	// commitNames writes rows and meta (a "" value deletes the key) in one
	// transaction.
	commitNames(rows []whatsAppNameRow, meta map[string]string) error
	// knownNameKeys is every known row's index, sorted: the reconcile order.
	knownNameKeys() []string
	nameRowByKey(key string) (whatsAppNameRow, bool)
	nameMeta(key string) string
}

const whatsAppNamesIndexLabel = "aiexpedite-whatsapp-names-index-v1"

func deriveWhatsAppNamesIndexKey(outboxKey []byte) []byte {
	m := hmac.New(sha256.New, outboxKey)
	m.Write([]byte(whatsAppNamesIndexLabel))
	return m.Sum(nil)
}

func (ob *whatsAppOutbox) nameIndex(jid string) []byte {
	m := hmac.New(sha256.New, ob.namesKey)
	m.Write([]byte("jid:" + jid))
	return m.Sum(nil)
}

func (ob *whatsAppOutbox) namesAAD(index []byte) []byte {
	return append([]byte(ob.linkID+":names:"), index...)
}

func (ob *whatsAppOutbox) nameDigest(name string) string {
	m := hmac.New(sha256.New, ob.namesKey)
	m.Write([]byte("name:" + name))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// loadNames reads the table into memory (one small row per person with a
// chat or a name source). A row that does not open is skipped.
func (ob *whatsAppOutbox) loadNames() error {
	ob.names = map[string]whatsAppNameRow{}
	rows, err := ob.db.Query(`SELECT k, nonce, payload FROM names`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k, nonce, payload []byte
		if err := rows.Scan(&k, &nonce, &payload); err != nil {
			return err
		}
		plain, err := ob.aead.Open(nil, nonce, payload, ob.namesAAD(k))
		if err != nil {
			continue
		}
		var row whatsAppNameRow
		err = json.Unmarshal(plain, &row)
		clear(plain)
		if err != nil || row.JID == "" {
			continue
		}
		ob.names[hex.EncodeToString(k)] = row
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ob.loadNamesMeta()
}

func (ob *whatsAppOutbox) loadNamesMeta() error {
	ob.namesMeta = map[string]string{}
	rows, err := ob.db.Query(`SELECT k, v FROM meta WHERE k LIKE 'names\_%' ESCAPE '\'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		ob.namesMeta[k] = v
	}
	return rows.Err()
}

func (ob *whatsAppOutbox) nameRow(jid string) (whatsAppNameRow, bool) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	row, ok := ob.names[hex.EncodeToString(ob.nameIndex(jid))]
	return cloneWhatsAppNameRow(row), ok
}

func (ob *whatsAppOutbox) nameRowByKey(key string) (whatsAppNameRow, bool) {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	row, ok := ob.names[key]
	return cloneWhatsAppNameRow(row), ok
}

func (ob *whatsAppOutbox) knownNameKeys() []string {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	keys := make([]string, 0, len(ob.names))
	for k, row := range ob.names {
		if row.Known {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func (ob *whatsAppOutbox) nameMeta(key string) string {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	return ob.namesMeta[key]
}

// sealedWhatsAppNameRow is a row ready to write.
type sealedWhatsAppNameRow struct {
	key            []byte
	nonce, payload []byte
	row            whatsAppNameRow
}

func (ob *whatsAppOutbox) sealNameRows(rows []whatsAppNameRow) ([]sealedWhatsAppNameRow, error) {
	out := make([]sealedWhatsAppNameRow, 0, len(rows))
	for _, row := range rows {
		plain, err := json.Marshal(row)
		if err != nil {
			return nil, err
		}
		k := ob.nameIndex(row.JID)
		nonce := make([]byte, ob.aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			return nil, err
		}
		sealed := ob.aead.Seal(nil, nonce, plain, ob.namesAAD(k))
		clear(plain)
		out = append(out, sealedWhatsAppNameRow{key: k, nonce: nonce, payload: sealed, row: cloneWhatsAppNameRow(row)})
	}
	return out, nil
}

func writeWhatsAppNamesTx(tx *sql.Tx, sealed []sealedWhatsAppNameRow, meta map[string]string) error {
	for _, s := range sealed {
		if _, err := tx.Exec(`INSERT INTO names (k, nonce, payload) VALUES (?, ?, ?)
			ON CONFLICT(k) DO UPDATE SET nonce = excluded.nonce, payload = excluded.payload`, s.key, s.nonce, s.payload); err != nil {
			return err
		}
	}
	for k, v := range meta {
		if !strings.HasPrefix(k, whatsAppNamesMetaPrefix) {
			return errors.New("names meta key outside its prefix")
		}
		var err error
		if v == "" {
			_, err = tx.Exec(`DELETE FROM meta WHERE k = ?`, k)
		} else {
			_, err = tx.Exec(`INSERT INTO meta (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// cacheNamesLocked applies what a committed transaction wrote. Caller holds mu.
func (ob *whatsAppOutbox) cacheNamesLocked(sealed []sealedWhatsAppNameRow, meta map[string]string) {
	for _, s := range sealed {
		ob.names[hex.EncodeToString(s.key)] = s.row
	}
	for k, v := range meta {
		if v == "" {
			delete(ob.namesMeta, k)
		} else {
			ob.namesMeta[k] = v
		}
	}
}

func (ob *whatsAppOutbox) commitNames(rows []whatsAppNameRow, meta map[string]string) error {
	if len(rows) == 0 && len(meta) == 0 {
		return nil
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	sealed, err := ob.sealNameRows(rows)
	if err != nil {
		return err
	}
	tx, err := ob.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeWhatsAppNamesTx(tx, sealed, meta); err != nil {
		return err
	}
	// A row is filed under an identity, and may record a retired one as taken
	// in (Joined): the staged identities that say so are durable with it.
	if len(rows) > 0 {
		if err := ob.writePendingIdentitiesLocked(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(rows) > 0 {
		clear(ob.pendingIdentities)
	}
	ob.cacheNamesLocked(sealed, meta)
	return nil
}

// AppendNamed is Append with name rows and names meta written in the same
// transaction: an emitted name is never recorded without the record that
// carries it, nor the other way round. With no records it only commits the
// rows. A refused history append (errWhatsAppOutboxFull) writes nothing.
func (ob *whatsAppOutbox) AppendNamed(records []whatsAppRecord, history bool, rows []whatsAppNameRow, meta map[string]string) error {
	if len(records) == 0 {
		return ob.commitNames(rows, meta)
	}
	if len(rows) == 0 && len(meta) == 0 {
		return ob.Append(records, history)
	}
	ob.mu.Lock()
	defer ob.mu.Unlock()
	if ob.closed {
		return errWhatsAppOutboxClosed
	}
	defer ob.beginWrite()()
	sealed, err := ob.sealNameRows(rows)
	if err != nil {
		return err
	}
	if err := ob.appendLocked(records, history, func(tx *sql.Tx) error {
		return writeWhatsAppNamesTx(tx, sealed, meta)
	}); err != nil {
		return err
	}
	ob.cacheNamesLocked(sealed, meta)
	return nil
}

func countWhatsAppNameRows(db *sql.DB) (int64, error) {
	var n int64
	err := db.QueryRow(`SELECT COUNT(*) FROM names`).Scan(&n)
	return n, err
}

func cloneWhatsAppNameRow(row whatsAppNameRow) whatsAppNameRow {
	out := row
	if row.Slots != nil {
		out.Slots = make(map[string]whatsAppNameSlot, len(row.Slots))
		for k, v := range row.Slots {
			out.Slots[k] = v
		}
	}
	if row.Stamps != nil {
		out.Stamps = make(map[string]whatsAppNameStamp, len(row.Stamps))
		for k, v := range row.Stamps {
			out.Stamps[k] = v
		}
	}
	if row.Emitted != nil {
		e := *row.Emitted
		out.Emitted = &e
	}
	out.Joined = slices.Clone(row.Joined)
	return out
}

/* ---------------------------- the test store ----------------------------- */

// memoryWhatsAppNameStore is the book's store in tests.
type memoryWhatsAppNameStore struct {
	mu   sync.Mutex
	rows map[string]whatsAppNameRow
	meta map[string]string
}

func newMemoryWhatsAppNameStore() *memoryWhatsAppNameStore {
	return &memoryWhatsAppNameStore{rows: map[string]whatsAppNameRow{}, meta: map[string]string{}}
}

func (s *memoryWhatsAppNameStore) nameRow(jid string) (whatsAppNameRow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[jid]
	return cloneWhatsAppNameRow(row), ok
}
func (s *memoryWhatsAppNameStore) nameRowByKey(key string) (whatsAppNameRow, bool) {
	return s.nameRow(key)
}
func (s *memoryWhatsAppNameStore) nameDigest(name string) string { return "d:" + name }
func (s *memoryWhatsAppNameStore) commitNames(rows []whatsAppNameRow, meta map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range rows {
		s.rows[row.JID] = cloneWhatsAppNameRow(row)
	}
	for k, v := range meta {
		if v == "" {
			delete(s.meta, k)
		} else {
			s.meta[k] = v
		}
	}
	return nil
}
func (s *memoryWhatsAppNameStore) knownNameKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k, row := range s.rows {
		if row.Known {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}
func (s *memoryWhatsAppNameStore) nameMeta(key string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.meta[key]
}
