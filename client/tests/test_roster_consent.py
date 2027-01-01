"""Roster admission must follow trust, not precede it.

A room id is the hash of its member set, so `valid_room_members` only proves a
roster is internally consistent - any sender can construct one naming any nodes
they choose. Registering it with the daemon is what makes a tailcat peer able to
reach us at all, so treating the roster as its own authority let any incoming
message silently widen the admitted set, including from a peer that a previous
roster had introduced. Deny, which leaves the sender "a stranger", never took
that reachability back.

The rule under test: admit a roster only for a room we already joined, or when
the sender is already a contact. Messages must still be stored either way, so the
user can see who was knocking before deciding.
"""
import os

from aimless import paths, protocol
from aimless.service import Sync, can_admit_roster
from aimless.store import Store

ME = "aa" * 32
CONTACT = "bb" * 32
STRANGER = "dd" * 32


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
        {"node": CONTACT, "pubkey": "p-contact", "screen": "Bob", "addr": "tcBOB"},
        {"node": STRANGER, "pubkey": "p-stranger", "screen": "Eve", "addr": "tcEVE"},
    ]


def _conv(members):
    return protocol.room_id([m["node"] for m in members])


def _as_contact(tmp_path, monkeypatch, node):
    """Make `node` a real contact, through the same path the app reads."""
    path = os.path.join(str(tmp_path), "contacts.json")
    contacts = {f"pal-{node[:6]}": {"pubkey": "p", "node": node, "screen": "Bob", "addr": "tcBOB"}}
    protocol.save_contacts(path, contacts)
    monkeypatch.setattr(paths, "contacts_path", lambda: path)
    return path


def test_roster_from_a_non_contact_admits_nobody(tmp_path):
    """The hole: a sender we are not in a room with and who is not a contact
    hands us a self-consistent roster. None of its members may be admitted."""
    members = _roster()
    client = FakeClient()
    sync = Sync(client, _store(tmp_path))

    opened = {"conv": _conv(members), "from": "p-stranger", "ts": 1,
              "text": "join my room", "screen": "Eve", "members": members}
    conv, _new = sync._route(STRANGER, 1, opened)

    assert conv == _conv(members), "the message must still route to its conversation"
    assert client.admitted == [], "an untrusted roster widened the admitted set"


def test_already_joined_room_still_admits_non_buddy_members(tmp_path):
    """The reason the call exists: once we are in the room, non-buddies must be
    admitted or their messages never arrive. The room id is the hash of its
    member set, so that roster can never differ from what we agreed to."""
    members = _roster()
    conv = _conv(members)
    client = FakeClient()
    store = _store(tmp_path)
    store.ensure_room(conv, {m["node"]: m for m in members})
    client.admitted.clear()
    sync = Sync(client, store)

    opened = {"conv": conv, "from": "p-stranger", "ts": 2,
              "text": "hello", "screen": "Eve", "members": members}
    sync._route(STRANGER, 2, opened)

    assert STRANGER in client.admitted or CONTACT in client.admitted, (
        "a member of a room we joined was not admitted - their messages can "
        "never reach us")


def test_contact_introducing_a_room_admits_its_members(tmp_path, monkeypatch):
    """A buddy naming a room with someone we have not met is the supported
    invite path, so it must keep admitting."""
    members = _roster()
    _as_contact(tmp_path, monkeypatch, CONTACT)
    client = FakeClient()
    sync = Sync(client, _store(tmp_path))

    opened = {"conv": _conv(members), "from": "p-contact", "ts": 3,
              "text": "meet Eve", "screen": "Bob", "members": members}
    sync._route(CONTACT, 3, opened)

    assert STRANGER in client.admitted, (
        "a contact's room invitation no longer admits the room it names")


def test_deferred_admission_still_stores_the_message(tmp_path):
    """Withholding admission must not swallow anything: the user has to be able
    to see who was knocking before deciding."""
    members = _roster()
    conv = _conv(members)
    client = FakeClient()
    store = _store(tmp_path)
    sync = Sync(client, store)

    opened = {"conv": conv, "from": "p-stranger", "ts": 4,
              "text": "please meet Eve", "screen": "Eve", "members": members}
    sync._route(STRANGER, 4, opened)

    assert store.messages(conv), "deferred admission also dropped the message"
    assert client.admitted == []


def test_can_admit_roster_is_conservative_when_contacts_unreadable(tmp_path, monkeypatch):
    """A contacts file we cannot parse must not become a reason to admit
    everyone - and must not be treated as an empty allowlist crash path either."""
    path = os.path.join(str(tmp_path), "contacts.json")
    with open(path, "w") as f:
        f.write("{not json")
    monkeypatch.setattr(paths, "contacts_path", lambda: path)
    store = _store(tmp_path)

    assert can_admit_roster(store, "0" * 64, CONTACT) is False
    store.ensure_room("1" * 64, {})
    assert can_admit_roster(store, "1" * 64, CONTACT) is True, (
        "an already joined room must stay admissible even if contacts are broken")
