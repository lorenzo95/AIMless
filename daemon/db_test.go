package main

import (
	"strings"
	"testing"
)

// testDB opens a fresh SQLite store for a test datadir, closed automatically.
func testDB(t *testing.T, dir string) *DB {
	t.Helper()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// peerKeyedTables is every table the daemon keys by peer: the whole footprint one
// buddy has in the store. It is written out here rather than taken from the purge's
// own list, so a table the production code forgot to name fails this test instead of
// being skipped by it. meta is absent - it holds the schema stamp, not peer data, and
// must never be purged.
var peerKeyedTables = []string{"outbox", "outbox_seq", "inbox", "inbox_seen", "peer_state", "attach"}

// peerRowCount counts a peer's rows in one table.
func peerRowCount(t *testing.T, db *DB, table, peer string) int {
	t.Helper()
	// The table name comes from peerKeyedTables above and never from a caller, so
	// the concatenation cannot be steered by anything outside this file.
	var n int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE peer = ?`, peer).Scan(&n); err != nil {
		t.Fatalf("count %s rows for %s: %v", table, peer, err)
	}
	return n
}

// seedPeer writes at least one row into every peer-keyed table: a queued outbox
// entry and its seq counter, a trimmed inbox (which is what produces the
// inbox_seen replay guard and the peer_state row) and one attachment chunk.
func seedPeer(t *testing.T, db *DB, peer string) {
	t.Helper()
	j, err := NewOutboxJournal(db, peer)
	if err != nil {
		t.Fatalf("outbox journal: %v", err)
	}
	seq, err := j.NextSeq()
	if err != nil || seq != 1 {
		t.Fatalf("NextSeq = %d,%v want 1,nil", seq, err)
	}
	if err := j.Queue(seq, 1000, []byte("queued")); err != nil {
		t.Fatalf("queue: %v", err)
	}
	in, err := NewInboxStore(db, peer, 2)
	if err != nil {
		t.Fatalf("inbox store: %v", err)
	}
	for _, s := range []uint64{1, 2, 3} {
		if isNew, err := in.Add(s, int64(s)*10, []byte("msg")); err != nil || !isNew {
			t.Fatalf("inbox add %d: isNew=%v err=%v", s, isNew, err)
		}
	}
	as, err := NewAttachmentStore(db, peer, 1<<20)
	if err != nil {
		t.Fatalf("attachment store: %v", err)
	}
	if isNew, err := as.Add("tid-one", 0, 1, 3, 1000, []byte("chunk")); err != nil || !isNew {
		t.Fatalf("attach add: isNew=%v err=%v", isNew, err)
	}
}

// TestPurgePeerErasesEveryPeerKeyedTable is the storage half of removing a buddy:
// one call must clear all six peer-keyed tables for that peer and leave another
// peer's rows and the schema stamp alone.
func TestPurgePeerErasesEveryPeerKeyedTable(t *testing.T) {
	dir := t.TempDir()
	db := testDB(t, dir)
	gone, kept := strings.Repeat("a1", 32), strings.Repeat("b2", 32)
	seedPeer(t, db, gone)
	seedPeer(t, db, kept)

	keptRows := make(map[string]int, len(peerKeyedTables))
	for _, table := range peerKeyedTables {
		if n := peerRowCount(t, db, table, gone); n == 0 {
			t.Fatalf("setup: %s holds no rows for the doomed peer", table)
		}
		keptRows[table] = peerRowCount(t, db, table, kept)
		if keptRows[table] == 0 {
			t.Fatalf("setup: %s holds no rows for the bystander peer", table)
		}
	}

	if err := db.PurgePeer(gone); err != nil {
		t.Fatalf("PurgePeer: %v", err)
	}
	for _, table := range peerKeyedTables {
		if n := peerRowCount(t, db, table, gone); n != 0 {
			t.Fatalf("%s kept %d rows for the purged peer", table, n)
		}
		if n := peerRowCount(t, db, table, kept); n != keptRows[table] {
			t.Fatalf("%s: bystander rows = %d, want %d (the purge crossed peers)", table, n, keptRows[table])
		}
	}

	var meta int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM meta`).Scan(&meta); err != nil {
		t.Fatalf("count meta: %v", err)
	}
	if meta == 0 {
		t.Fatal("the purge took the meta table with it")
	}
	// Idempotent: a peer with nothing stored is not an error, so a remove can be
	// retried after a partial failure.
	if err := db.PurgePeer(strings.Repeat("cd", 32)); err != nil {
		t.Fatalf("PurgePeer of an unknown peer: %v", err)
	}
}
