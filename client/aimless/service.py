"""Conversation sync: the one place that fetches, decrypts, routes and stores.

The daemon journals everything a peer ever sent us in a single per-peer stream.
Previously each conversation scanned and filtered that stream separately, which
is why three cursors, repeated decryption and per-conversation ingestion existed.
Here every entry is decrypted once, routed by its ``conv`` field, and stored;
one watermark per peer tracks progress. Any caller can sync any peer and every
conversation benefits.

``fetch`` only talks to the daemon (safe on a worker thread); ``apply`` only
touches the store (run it on the UI thread). ``sync_peer`` is the synchronous
convenience for the CLI.
"""

from . import protocol
from .store import ROOM_INVITED, ROOM_JOINED


class Sync:
    def __init__(self, client, store, known_nodes=None):
        self.client = client
        self.store = store
        # A callable returning the node keys already in the user's contact list,
        # supplied by the session. Absent means "everyone is known", so callers with no
        # user to prompt (the CLI) never queue requests.
        self._known_nodes = known_nodes
        self._known_cache = None

    def _reset_known_cache(self):
        """Called at the start of each pass so a contact added moments ago is
        reflected, without re-reading contacts.json once per replayed message."""
        self._known_cache = None

    def _known(self, peer: str) -> bool:
        """Whether this peer is already one of ours.

        An unavailable answer counts as known: a failing contacts read must not
        manufacture prompts for people who are already added.
        """
        if self._known_nodes is None:
            return True
        if self._known_cache is None:
            try:
                self._known_cache = {n for n in self._known_nodes() if n}
            except Exception:
                self._known_cache = set()
        return peer in self._known_cache

    def fetch(self, peers) -> dict:
        """Fetch the new tail of each peer's stream. Daemon I/O only."""
        return {p: self.client.history(p, self.store.cursor(p)) for p in peers}


    def apply(self, peer: str, resp: dict) -> int:
        """Route a fetched history response into the store. Returns new count."""
        self._reset_known_cache()
        after = self.store.cursor(peer)

        max_seen = after
        added = 0
        for m in resp.get("msgs", []):
            seq = m.get("seq", 0)
            if seq > max_seen:
                max_seen = seq
            try:
                opened = protocol.open_message(self.client.identity, m["payload"])
            except (ValueError, KeyError):
                continue
            _conv, new = self._route(peer, seq, opened)
            if new:
                added += 1
        # Advance even when nothing routed (message for another conversation,
        # or undecryptable) so the shared stream is never re-scanned.
        if max_seen > after:
            self.store.set_cursor(peer, max_seen)
        return added

    def sync_peer(self, peer: str) -> int:
        return self.apply(peer, self.fetch([peer])[peer])

    def sync_peers(self, peers) -> int:
        return sum(self.apply(p, r) for p, r in self.fetch(peers).items())

    def on_event(self, event: dict):
        """Handle a live daemon recv event. Returns (conv, is_new)."""
        peer = event.get("from")
        if not peer:
            return None, False
        try:
            opened = self.client.decrypt_recv(event)
        except (ValueError, KeyError):
            return None, False
        return self.ingest_opened(peer, event.get("seq", 0), opened)

    def ingest_opened(self, peer: str, seq: int, opened: dict):
        """Store an already-decrypted message and advance the peer watermark."""
        self._reset_known_cache()
        conv, new = self._route(peer, seq, opened)

        if seq > self.store.cursor(peer):
            self.store.set_cursor(peer, seq)
        return conv, new

    def _route(self, peer: str, seq: int, opened: dict):
        conv = opened.get("conv") or peer
        # A roster is only used when it hashes to the conversation id, and an
        # existing roster is never overwritten (store.ensure_room). Otherwise
        # a peer could rewrite the room we are in and receive our replies.
        members = protocol.valid_room_members(conv, opened.get("members"))
        if members:
            roster = {m["node"]: m for m in members.values()}
            if self.store.room_state(conv) is None:
                # A room we have never answered is created as an invitation. The
                # backlog is stored so nothing is lost, but the room is not listed
                # and nobody in it becomes reachable until the user says yes: a
                # peer must not be able to enroll us by sending a message.
                self.store.ensure_room(conv, roster, state=ROOM_INVITED)
            else:
                # ensure_room never changes an existing state, so an answered room
                # cannot be dragged back to invited and an invited one cannot
                # self-join by being written to again.
                self.store.ensure_room(conv, roster)
            if can_admit_roster(self.store, conv):
                # A joined room can include non-buddies, and the tailcat transport
                # admits only registered peers: register or their messages never
                # reach us at all.
                self.client.register_room_members(members.values())
        new = self.store.ingest(conv, peer, seq, opened["ts"], opened["text"])
        if (new and not members and conv == peer
                and not self.store.is_muted(peer) and not self._known(peer)):
            # A DM from a peer we have never added. The live receive path raises a
            # contact request for exactly this case, but most traffic reaches the UI
            # through history replay, and replay had no such branch: an unknown peer's
            # messages were stored, then hidden by the sidebar for want of a contact
            # entry. "delivered" with nothing on screen was the result.
            self.store.add_pending({
                "node": peer, "pubkey": opened.get("from"),
                "screen": opened.get("screen") or peer[:8],
                "conv": peer, "members": [],
                "seq": seq, "ts": opened["ts"], "text": opened["text"],
            })
        return conv, new



def can_admit_roster(store, conv: str) -> bool:
    """Whether the roster of ``conv`` may grant transport admission.

    Consent is the test, not the roster. A room id is the hash of its member set,
    so a roster can only ever prove that it is self-consistent: anyone can mint one
    naming any nodes they like and address it to the id they computed from them.
    Nothing about the roster itself says the user agreed to it.

    So only a room the user joined admits its roster. Rooms the user created are
    joined on insertion; rooms a peer introduced begin as invitations and admit
    nobody until answered. ``ROOM_JOINED_BUDDIES`` is deliberately excluded - the
    point of choosing it is that nobody new becomes reachable.
    """
    return store.room_state(conv) == ROOM_JOINED
