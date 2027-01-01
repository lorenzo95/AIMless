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

from . import paths, protocol



class Sync:
    def __init__(self, client, store):
        self.client = client
        self.store = store

    def fetch(self, peers) -> dict:
        """Fetch the new tail of each peer's stream. Daemon I/O only."""
        return {p: self.client.history(p, self.store.cursor(p)) for p in peers}

    def apply(self, peer: str, resp: dict) -> int:
        """Route a fetched history response into the store. Returns new count."""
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
            # Decide before ensure_room creates the room, so a brand-new
            # conversation cannot be made eligible by its own message.
            admit = can_admit_roster(self.store, conv, peer)
            self.store.ensure_room(conv, {m["node"]: m for m in members.values()})
            # A room can include non-buddies, and the tailcat transport admits only
            # registered peers, so an admissible roster must be registered or its
            # members' messages never reach us at all.
            if admit:
                self.client.register_room_members(members.values())


        new = self.store.ingest(conv, peer, seq, opened["ts"], opened["text"])
        return conv, new


def can_admit_roster(store, conv: str, sender: str) -> bool:
    """Whether a message's roster may grant transport admission to the peers it names.

    A room id is the hash of its member set, so a "valid" roster is only
    self-consistent: any sender can mint one naming any nodes they choose. The
    roster is therefore not its own authority. Two things are:

    * the room is one we already joined - and because the id is the hash of the
      member set, its roster can never differ from the set we agreed to;
    * the sender is already a contact, which is the buddy-introducing-peers case
      the room feature exists for.

    Anything else admits nothing. That closes the case the eager call left open:
    a peer we only ever reached because some roster named them must not be able to
    widen our admitted set further.
    """
    if store.is_room(conv):
        return True
    try:
        contacts = protocol.load_contacts(paths.contacts_path())
    except (OSError, ValueError):
        return False
    node = (sender or "").lower()
    return any(info.get("node", "").lower() == node
               for name, info in contacts.items() if name != "_self")

