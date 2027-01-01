"""Removing a buddy must erase every trace of them; blocking must not.

The split the app now commits to:

* **Remove** - the relationship is over. Contact, direct history, attachment files,
  sync watermark, delivery records, unanswered requests and the daemon's journal and
  admission all go. Nothing of it should reappear if they are added again.
* **Block** - they are stopped, not deleted. Reachability is revoked and the tunnel
  dropped, but the record stays, because blocking is often exactly when you want to
  keep what was said.

Group conversations are excluded from a removal: their history belongs to the other
members too, so deleting one contact must not silently destroy it.
"""
import os
import shutil
import tempfile

from aimless.store import Store

PEER = "bb" * 32
OTHER = "cc" * 32
ROOM = "1" * 64


def _new():
    """A store with: a DM carrying an attachment, an untouched peer's DM, a shared
    room the peer is also in, plus watermark, pending request and mute state."""
    root = tempfile.mkdtemp()
    attach_root = os.path.join(root, "attachments")
    store = Store(os.path.join(root, "state.db"), "passphrase")
    peer_dir = os.path.join(attach_root, PEER)
    os.makedirs(peer_dir)
    peer_file = os.path.join(peer_dir, "1-report.txt")
    with open(peer_file, "w") as f:
        f.write("transcript material")
    # Outside the attachments tree: must survive any deletion the store performs.
    outside = os.path.join(root, "not-attachments.txt")
    with open(outside, "w") as f:
        f.write("unrelated file")

    # The room is created before anything is ingested into it: ensure_room never
    # overwrites an existing roster, so creating it afterwards would leave it empty
    # and the assertion below would be about nothing.
    store.ensure_room(ROOM, {PEER: {"node": PEER, "screen": "P"},
                          OTHER: {"node": OTHER, "screen": "O"}})
    store.ingest(PEER, PEER, 1, 100, "hello", attachment={"path": peer_file})
    store.ingest(OTHER, OTHER, 2, 101, "unrelated dm")
    store.ingest(ROOM, PEER, 3, 102, "said inside a room")
    store.set_cursor(PEER, 9)
    store.add_pending({"node": PEER, "text": "knock"})
    store.mute(PEER)
    store.set_blocked_screen(PEER, "Old Name")
    return root, attach_root, store, peer_file, outside


def _cleanup(root):
    shutil.rmtree(root, ignore_errors=True)


def test_drop_peer_clears_every_direct_trace():
    root, ar, store, peer_file, outside = _new()
    try:
        gone = store.drop_peer(PEER, attachments_root=ar)

        assert gone["messages"] == 1, gone
        assert store.messages(PEER) == []
        assert store.room_state(PEER) is None, "the conversation row must be gone"
        assert store.cursor(PEER) == 0, "a re-added peer must not resume mid-stream"
        assert store.pending() == [], "their unanswered request must go too"
        assert not store.is_muted(PEER), "a stale mute would silence a future peer"
        assert store.blocked_screen(PEER) is None
        assert not os.path.exists(peer_file), "their files survive on disk otherwise"
        assert os.path.isdir(os.path.join(ar, PEER)) is False, "the empty dir is theirs"
        assert os.path.exists(outside), "a file outside the tree must never be touched"
    finally:
        _cleanup(root)


def test_drop_peer_leaves_other_peers_and_shared_rooms_alone():
    root, ar, store, peer_file, outside = _new()
    try:
        store.drop_peer(PEER, attachments_root=ar)

        assert len(store.messages(OTHER)) == 1, "another buddy lost their history"
        assert len(store.messages(ROOM)) == 1, "a room must survive removing one member"
        assert PEER in store.members(ROOM), "the room roster must stay intact"
        assert store.cursor(OTHER) == 0
    finally:
        _cleanup(root)


def test_drop_peer_without_attachments_root_still_clears_rows():
    """Retention and removal are separate concerns: no attachments path must not
    turn into an error, and the database wipe is the part that matters."""
    root = tempfile.mkdtemp()
    try:
        store = Store(os.path.join(root, "s.db"), "passphrase")
        store.ingest(PEER, PEER, 1, 100, "hello")
        store.set_cursor(PEER, 4)
        gone = store.drop_peer(PEER)
        assert gone["attachments"] == 0
        assert store.messages(PEER) == []
        assert store.cursor(PEER) == 0
    finally:
        _cleanup(root)


def test_drop_peer_refuses_a_path_escaping_the_root():
    """The guard that matters: an attachment blob is stored data, and stored data
    must not be able to delete files elsewhere on the machine."""
    root = tempfile.mkdtemp()
    try:
        ar = os.path.join(root, "attachments")
        os.makedirs(os.path.join(ar, PEER))
        store = Store(os.path.join(root, "s.db"), "passphrase")
        victim = os.path.join(root, "keep-me.txt")
        with open(victim, "w") as f:
            f.write("do not delete")
        sneaky = os.path.join(ar, "..", "keep-me.txt")
        store.ingest(PEER, PEER, 1, 100, "hi", attachment={"path": sneaky})

        store.drop_peer(PEER, attachments_root=ar)
        assert os.path.exists(victim), "a path pointing out of the tree was followed"
        assert store.messages(PEER) == [], "the row wipe must still happen"
    finally:
        _cleanup(root)


def test_drop_peer_is_idempotent_for_an_unknown_node():
    root = tempfile.mkdtemp()
    try:
        store = Store(os.path.join(root, "s.db"), "passphrase")
        gone = store.drop_peer("ff" * 32, attachments_root=os.path.join(root, "att"))
        assert gone == {"messages": 0, "attachments": 0}, gone
    finally:
        _cleanup(root)
