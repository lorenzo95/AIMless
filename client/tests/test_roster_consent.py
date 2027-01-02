"""Room consent: joining is the moment reachability is granted, not receiving.

A room id is the hash of its member set, so `valid_room_members` only proves a
roster is internally consistent - any sender can construct one naming any nodes
they choose, then address it to the id they computed from them. Registering that
roster with the daemon is what makes a tailcat peer able to reach us at all, so
treating the roster as its own authority let an inbound message widen the admitted
set without anyone agreeing to anything.

The rule under test: a roster may only be admitted for a room the user joined.
Rooms the user created are joined on insertion; rooms a peer introduced begin as
invitations, are stored but not listed, and admit nobody until answered.
"""
import os

from aimless import protocol
from aimless.service import Sync, can_admit_roster
from aimless.store import ROOM_INVITED, ROOM_JOINED, ROOM_JOINED_BUDDIES, Store



ME = "aa" * 32
BOB = "bb" * 32
CAROL = "dd" * 32


class FakeClient:
    def __init__(self, self_node=ME):
        self.self_node = self_node
        self.admitted = []

    def node_key(self):
        return self.self_node

    def register_room_members(self, members):
        for m in members:
            if m.get("addr") and m.get("node") and m["node"] != self.self_node:
                self.admitted.append(m["node"])


def _store(tmp_path):
    return Store(os.path.join(str(tmp_path), "aimless.db"), "passphrase")


def _roster():
    return [
        {"node": ME, "pubkey": "p-me", "screen": "me", "addr": "tcME"},
        {"node": BOB, "pubkey": "p-bob", "screen": "Bob", "addr": "tcBOB"},
        {"node": CAROL, "pubkey": "p-carol", "screen": "Carol", "addr": "tcCAROL"},
    ]


def _conv(members):
    return protocol.room_id([m["node"] for m in members])


def _invite_message(members):
    return {"conv": _conv(members), "from": "p-carol", "ts": 1,
            "text": "join us", "screen": "Carol", "members": members}


def test_roster_from_an_unanswered_room_admits_nobody(tmp_path):
    """The hole: a self-consistent roster for a room nobody agreed to."""
    members = _roster()
    client = FakeClient()
    store = _store(tmp_path)
    sync = Sync(client, store)

    conv, _new = sync._route(CAROL, 1, _invite_message(members))

    assert conv == _conv(members), "the message must still route to its conversation"
    assert client.admitted == [], "an unanswered roster widened the admitted set"
    assert store.room_state(conv) == ROOM_INVITED
    assert conv not in store.rooms(), "an invited room must not appear as joined"


def test_created_room_admits_its_roster(tmp_path):
    """Whoever creates a room has agreed to it, so its members are admissible -
    this is the case an over-strict gate would silently break."""
    members = _roster()
    conv = _conv(members)
    client = FakeClient()
    store = _store(tmp_path)
    store.ensure_room(conv, {m["node"]: m for m in members})
    sync = Sync(client, store)

    sync._route(CAROL, 2, _invite_message(members))

    assert can_admit_roster(store, conv) is True
    assert CAROL in client.admitted and BOB in client.admitted


def test_buddies_only_join_admits_nobody_new(tmp_path):
    """The middle option has to mean something: joining without widening reach.
    The room is listed, but no roster node is admitted by virtue of the roster."""
    members = _roster()
    conv = _conv(members)
    client = FakeClient()
    store = _store(tmp_path)
    store.ensure_room(conv, {m["node"]: m for m in members})
    store.set_room_state(conv, ROOM_JOINED_BUDDIES)

    assert conv in store.rooms(), "a buddies-only room is still a room we are in"
    assert can_admit_roster(store, conv) is False, (
        "buddies-only admitted the roster, which is what the option rules out")


def test_a_declined_room_stays_invited_so_it_can_ask_again(tmp_path):
    """Declining is per message: there is no sticky refused state. A room the user
    turned down stays invited, keeps admitting nobody, stays off the list, and asks
    again when the next message arrives. An earlier version marked it refused, which
    was a block wearing a different name - permanent, and visible nowhere to undo."""
    members = _roster()
    conv = _conv(members)
    client = FakeClient()
    store = _store(tmp_path)

    for seq in (3, 4):
        Sync(client, store)._route(CAROL, seq, _invite_message(members))
        assert client.admitted == [], "an unanswered room admitted its roster"
        assert conv not in store.rooms(), "an unanswered room was listed"
        assert store.room_state(conv) == ROOM_INVITED, (
            "the room left the invited state without the user joining it")



def test_answering_does_not_downgrade_a_joined_room(tmp_path):
    """ensure_room runs on every inbound roster. It must never drag an answered
    room back to an unanswered state, or the prompt would return forever."""
    members = _roster()
    conv = _conv(members)
    store = _store(tmp_path)
    store.ensure_room(conv, {m["node"]: m for m in members})
    store.set_room_state(conv, ROOM_JOINED)

    store.ensure_room(conv, {m["node"]: m for m in members})
    assert store.room_state(conv) == ROOM_JOINED


def test_deferred_admission_still_stores_the_message(tmp_path):
    """Withholding admission must not swallow anything: the user has to be able to
    see what was being asked before deciding."""
    members = _roster()
    conv = _conv(members)
    client = FakeClient()
    store = _store(tmp_path)

    Sync(client, store)._route(CAROL, 4, _invite_message(members))

    assert store.messages(conv), "deferred admission also dropped the message"
    assert client.admitted == []


def test_old_databases_get_rooms_marked_joined(tmp_path):
    """The consent column arrives with a default of joined on purpose: a new column
    defaulting to invited would silently lock everyone out of rooms they are in."""
    import sqlite3

    path = os.path.join(str(tmp_path), "legacy.db")
    conn = sqlite3.connect(path)
    conn.execute("CREATE TABLE conversations (id TEXT PRIMARY KEY, dm INTEGER NOT NULL DEFAULT 1,"
                 " members BLOB, muted INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0,"
                 " created INTEGER NOT NULL DEFAULT 0)")
    conn.execute("INSERT INTO conversations(id, dm, members) VALUES(?, 0, '{}')", ("legacy-room",))
    conn.commit()
    conn.close()

    store = Store(path, "passphrase")
    assert store.room_state("legacy-room") == ROOM_JOINED
    assert store.rooms() == ["legacy-room"]
