import json
import queue
import socket
import threading
import time


class DaemonError(Exception):
    pass


EVENT_OPS = ("recv", "acked")

RESPONSE_MAP = {
    "send": "queued",
    "block": "blocked",
    "unblock": "unblocked",
    "forget": "forgotten",
    "droptunnel": "dropped",

    "remove": "removed",


    "setpeers": "peers",
    "setrelay": "relay",
    "sendfile": "queued",
    "watch": "watching",
    "setadmission": "admission",

    "approve": "approved",

    "setstatus": "statusset",
    "pendingattachments": "pendingattachments",
    "fetchattachment": "fetchattachment",
    "ackfile": "ackfile",
}


class DaemonClient:
    def __init__(self, socket_path: str):
        self.socket_path = socket_path
        self.events: "queue.Queue[dict]" = queue.Queue()
        self._raw: "queue.Queue[dict]" = queue.Queue()
        self._stash: list = []
        self._send_lock = threading.Lock()
        self._roundtrip_lock = threading.Lock()
        self._id_lock = threading.Lock()
        self._id_counter = 0
        self._pending = {}
        self._pending_lock = threading.Lock()
        self._multiplex = False
        self._stop = threading.Event()
        self._want_reconnect = threading.Event()
        self._sock = None
        self._sockfile = None
        self._generation = 0
        try:
            self._connect()
        except Exception:
            self._close_socket()
            raise
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()

    def _new_id(self) -> str:
        with self._id_lock:
            self._id_counter += 1
            return f"r{self._id_counter}"

    def _connect(self):
        self._sock = socket.socket(socket.AF_UNIX)
        self._sock.connect(self.socket_path)
        self._sockfile = self._sock.makefile("r")
        self._generation += 1

    def _close_socket(self):
        # socket.close() alone does NOT free the fd while a makefile() reader is
        # alive (_io_refs); shutdown() also unblocks a reader thread stuck in readline.
        sock, self._sock, self._sockfile = self._sock, None, None
        if sock is not None:
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                sock.close()
            except Exception:
                pass

    def _reader_reconnect(self):
        self._close_socket()
        while not self._stop.is_set():
            try:
                self._connect()
                self._want_reconnect.clear()
                return True
            except OSError:
                if self._stop.wait(0.5):
                    return False
        return False

    def _wait_generation_change(self, old_gen: int, timeout: float) -> bool:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline and not self._stop.is_set():
            if self._generation != old_gen:
                return True
            time.sleep(0.05)
        return False

    def _read_loop(self):
        while not self._stop.is_set():
            if self._want_reconnect.is_set() or self._sock is None:
                if not self._reader_reconnect():
                    break
                continue
            try:
                line = self._sockfile.readline()
            except (OSError, ValueError, AttributeError):
                line = ""
            if not line:
                self._want_reconnect.set()
                continue
            try:
                msg = json.loads(line)
            except json.JSONDecodeError:
                continue
            if msg.get("op") in EVENT_OPS:
                self.events.put(msg)
                continue
            rid = msg.get("id")
            if rid is not None:
                with self._pending_lock:
                    mb = self._pending.get(rid)
                if mb is not None:
                    mb.put(msg)
                    continue
            self._raw.put(msg)

    def request(self, op: str, timeout: float = 10.0, **fields) -> dict:
        if self._multiplex:
            return self._request_multiplex(op, timeout, fields)
        return self._request_legacy(op, timeout, fields)

    def _request_legacy(self, op: str, timeout: float, fields: dict) -> dict:
        """Serialize-on-lock path, used until the daemon proves it echoes request
        ids (i.e. a pre-correlation daemon, or before the first reply arrives)."""
        req = {"op": op}
        req.update(fields)
        req["id"] = self._new_id()
        expected = RESPONSE_MAP.get(op, op)
        with self._roundtrip_lock:
            deadline = time.monotonic() + timeout
            sent_gen = self._generation
            sent = False
            while True:
                if self._sock is None or self._want_reconnect.is_set():
                    if not self._wait_generation_change(sent_gen, 10.0):
                        raise DaemonError(f"daemon unreachable ({op})")
                    deadline = time.monotonic() + timeout
                    sent = False
                if not sent:
                    try:
                        self._sock.sendall((json.dumps(req) + "\n").encode("utf-8"))
                        sent = True
                        sent_gen = self._generation
                    except (OSError, AttributeError):
                        self._want_reconnect.set()
                        if not self._wait_generation_change(sent_gen, 10.0):
                            raise DaemonError(f"daemon unreachable ({op})")
                        deadline = time.monotonic() + timeout
                        sent = False
                        continue
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise DaemonError(f"timeout waiting for response to {op}")
                try:
                    msg = self._raw.get(timeout=min(0.5, remaining))
                except queue.Empty:
                    continue
                if msg.get("op") in EVENT_OPS:
                    self.events.put(msg)
                    continue
                if msg.get("op") == "error":
                    # An error reply is the answer, not a stray event: without
                    # this the client waits for the timeout and reports
                    # "timeout waiting for response" instead of the reason.
                    raise DaemonError(msg.get("error", "unknown error"))
                if msg.get("op") != expected:
                    self._stash.append(msg)
                    continue
                if msg.get("id"):
                    self._multiplex = True
                return msg

    def _request_multiplex(self, op: str, timeout: float, fields: dict) -> dict:
        """Per-request id + pending-by-id registry; the send lock guards only the
        sendall, so concurrent in-flight requests share the connection."""
        req = {"op": op}
        req.update(fields)
        rid = self._new_id()
        req["id"] = rid
        mb = queue.Queue()
        with self._pending_lock:
            self._pending[rid] = mb
        try:
            deadline = time.monotonic() + timeout
            sent_gen = self._generation
            sent = False
            while True:
                if self._sock is None or self._want_reconnect.is_set():
                    if not self._wait_generation_change(sent_gen, 10.0):
                        raise DaemonError(f"daemon unreachable ({op})")
                    deadline = time.monotonic() + timeout
                    sent = False
                if not sent:
                    with self._send_lock:
                        try:
                            self._sock.sendall((json.dumps(req) + "\n").encode("utf-8"))
                            sent = True
                            sent_gen = self._generation
                        except (OSError, AttributeError):
                            self._want_reconnect.set()
                            sent = False
                    if not sent:
                        if not self._wait_generation_change(sent_gen, 10.0):
                            raise DaemonError(f"daemon unreachable ({op})")
                        deadline = time.monotonic() + timeout
                        continue
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise DaemonError(f"timeout waiting for response to {op}")
                try:
                    msg = mb.get(timeout=min(0.5, remaining))
                except queue.Empty:
                    continue
                if msg.get("op") == "error":
                    raise DaemonError(msg.get("error", "unknown error"))
                return msg
        finally:
            with self._pending_lock:
                self._pending.pop(rid, None)

    def next_event(self, timeout: float = None):
        try:
            return self.events.get(timeout=timeout)
        except queue.Empty:
            return None

    def close(self):
        self._stop.set()
        self._close_socket()


def presence_state(p, client):
    """(online, away, client_offline) for a daemon presence entry.

    One implementation for the window and the command line: they used to
    disagree about the same buddy - the CLI called a buddy with a closed
    client "online" while the window showed "client offline".

    `client_attached` comes from the peer's daemon: it only advertises a
    client while one is attached, so an always-on daemon with no client looks
    "client offline" even though messages are still delivered and queued.
    """
    if not bool(p.get("online")):
        return False, None, False
    if not p.get("client_attached", True):
        return False, "client offline - messages will be delivered", True
    away = None
    payload = p.get("status_payload")
    if payload:
        try:
            st = client.decrypt_status(payload)
            if st.get("away"):
                away = st["away"]
        except Exception:
            pass
    return True, away, False


class Client:
    def __init__(self, daemon: DaemonClient, identity, screen_name: str):
        self.daemon = daemon
        self.identity = identity
        self.pubkey_hex = bytes(identity.verify_key).hex()
        self.screen_name = screen_name
        self._node_key = None
        self._synced_addrs = {}

    def whoami(self) -> dict:
        return self.daemon.request("whoami")

    def node_key(self) -> str:
        if self._node_key is None:
            self._node_key = self.whoami()["key"]
        return self._node_key

    def transport(self) -> str:
        """The daemon's transport name ('yggdrasil' or 'tailcat')."""
        return self.daemon.request("status", timeout=5).get("transport", "yggdrasil")

    def add_contact(self, buddy_node_hex: str, addr: str = "") -> dict:
        return self.daemon.request("watch", to=buddy_node_hex, addr=addr)

    def register_room_members(self, members) -> None:
        """Admit every roster member to the daemon so they can reach us.

        A room can include people who are not buddies. The tailcat transport
        admits only registered peers, so without this a non-buddy member's
        handshake is ignored and their messages never arrive at all. The roster
        carries each member's dial address. Idempotent, and a no-op for
        Yggdrasil, where there are no addresses and peers route by node key.
        """
        my_node = self.node_key()
        for m in members or []:
            node, addr = m.get("node"), m.get("addr") or ""
            if not node or not addr or node == my_node:
                continue
            try:
                self.add_contact(node, addr)
            except DaemonError:
                pass

    def block(self, node_hex: str) -> dict:
        return self.daemon.request("block", to=node_hex)

    def unblock(self, node_hex: str) -> dict:
        return self.daemon.request("unblock", to=node_hex)


    def forget(self, node_hex: str) -> dict:
        """Withdraw a peer's dial address and admission outright, without adding it to
        the block list. A later invite the user genuinely accepts lets them back in with
        no unblocking step.

        Nothing in the GUI calls this. Declining a request drops the tunnel instead (see
        `drop_tunnel`), because revoking admission leaves a peer who can never prompt
        again and who appears in no list - neither buddy nor blocked. It stays as the
        daemon's revoke-without-erasing primitive, distinct from `remove_peer`.
        """
        return self.daemon.request("forget", to=node_hex)

    def drop_tunnel(self, node_hex: str) -> dict:
        """Tear down the live session with a peer, leaving admission and their dial
        address untouched.

        This is what declining a request does: the session we were holding with someone
        we just said no to goes away, but they can dial again, so their next message
        arrives and asks again. Block is the verb that revokes admission and makes a new
        tunnel impossible.

        Older daemons do not know the op; callers treat that as a no-op, since the
        client-side decline stands on its own.
        """
        return self.daemon.request("droptunnel", to=node_hex)


    def remove_peer(self, node_hex: str) -> dict:
        """Delete everything the daemon holds about a peer: its dial address and
        admission, its live tunnel, its presence entry, its journal and its stored
        attachment chunks.

        This is what "remove" means. It is deliberately distinct from `forget`,
        which revokes reachability but keeps the mail - declining an invitation is
        not the same decision as erasing a conversation you actually had.
        """
        return self.daemon.request("remove", to=node_hex)


    def approve(self, node_hex: str) -> dict:
        """Let a peer dial us without storing an address or an identity for them.

        A refused handshake tells us a node key and nothing else, so approving can
        only open the tunnel: their invite or message then arrives and says who they
        are. The daemon keeps block ahead of approval, so this can never undo a block.
        """
        return self.daemon.request("approve", to=node_hex)

    def refused(self) -> list:
        """Node keys the daemon turned away at the handshake, most recent first.

        This is the only visible sign that one-sided pairing has failed. Without it a
        peer who added us but was never added back simply vanishes: no message, no
        prompt, no error, and the sender sits on "sending" forever.
        """
        st = self.daemon.request("status", timeout=5)
        return [r.get("node") for r in (st.get("refused") or []) if r.get("node")]


    def blocklist(self) -> list:
        return self.daemon.request("blocklist", timeout=3).get("blocked", [])

    def streams(self) -> list:
        """Node keys the daemon holds a journal for, added to the contact list or not.

        A stranger's message is journalled on arrival, so this is how the app learns a
        conversation exists that it was never told about. Without it the catch-up poll
        only asks about threads it already has, and unseen mail is never fetched.
        """
        return self.daemon.request("status", timeout=5).get("streams") or []

    def admission(self) -> bool:
        """True when the daemon is in allowlist-only mode: only peers we have added
        may complete a handshake at all.

        This is daemon state, not a local preference, because it decides who can reach
        us rather than what we show. The default is False - anyone holding our address
        may deliver a message, and the contact request is what asks about it.
        """
        return bool(self.daemon.request("status", timeout=5).get("allowlist_only"))

    def set_admission(self, allowlist_only: bool) -> dict:
        """Switch admission policy. Returns the daemon's view of the new state, which
        is what the caller should trust rather than the value it asked for."""
        return self.daemon.request("setadmission", allowlist_only=bool(allowlist_only))



    def send(self, buddy_client_hex: str, buddy_node_hex: str, text: str, ts: int) -> dict:
        from . import protocol
        payload = protocol.seal_message(self.identity, buddy_client_hex, text, ts,
                                        screen=self.screen_name)
        return self.daemon.request("send", to=buddy_node_hex, payload=payload)

    def send_file(self, buddy_node_hex: str, payload_b64: str) -> dict:
        """Send one pre-built TypeFile chunk (20-byte header + sealed body)."""
        return self.daemon.request("sendfile", to=buddy_node_hex, payload=payload_b64)

    def send_file_room(self, members: list, conv: str, chunk: dict) -> dict:
        """Seal one TypeFile chunk per member (each has its own key) and fan it out."""
        from . import protocol
        import base64
        my_node = self.node_key()
        seqs = {}
        body = dict(chunk)
        body["conv"] = conv
        header = protocol.file_header(bytes.fromhex(body["transfer_id"]), body["index"], body["total"])
        for m in members:
            if m["node"] == my_node:
                continue
            if m.get("addr"):
                try:
                    self.add_contact(m["node"], m["addr"])
                except DaemonError:
                    pass
            sealed = protocol.seal_file_chunk(self.identity, m["pubkey"], body)
            payload = base64.b64encode(header + sealed).decode()
            resp = self.daemon.request("sendfile", to=m["node"], payload=payload)
            seqs[m["node"]] = resp.get("seq", 0)
        return seqs

    def pending_attachments(self, node_hex: str) -> list:
        return self.daemon.request("pendingattachments", **{"from": node_hex}, timeout=5).get("transfers", [])

    def set_peers(self, peers: list) -> dict:
        """Replace the daemon's peer list at runtime.

        The daemon validates the URIs, writes them to its config.json and
        applies the change, so the list survives a restart.
        """
        return self.daemon.request("setpeers", peer_list=list(peers), timeout=20)

    def fetch_attachment(self, node_hex: str, tid: str) -> list:
        return self.daemon.request("fetchattachment", **{"from": node_hex}, tid=tid, timeout=30).get("chunks", [])

    def ack_attachment(self, node_hex: str, tid: str) -> dict:
        return self.daemon.request("ackfile", **{"from": node_hex}, tid=tid)

    def send_room(self, members: list, conv: str, text: str, ts: int) -> dict:
        """members: full member set [{node, pubkey, screen, addr?}] including self;
        copy is sent to every member except self. Returns {node: seq} per stream."""
        from . import protocol
        triplets = [{"node": m["node"], "pubkey": m["pubkey"], "screen": m.get("screen", ""),
                     "addr": m.get("addr", "")} for m in members]
        my_node = self.node_key()
        seqs = {}
        for m in triplets:
            if m["node"] == my_node:
                continue
            if m.get("addr"):
                # Make sure the daemon can dial this member (tailcat) and watches
                # it for presence. Idempotent; a no-op for Yggdrasil (addr empty).
                try:
                    self.add_contact(m["node"], m["addr"])
                except DaemonError:
                    pass
            payload = protocol.seal_message(self.identity, m["pubkey"], text, ts,
                                            screen=self.screen_name, conv=conv, members=triplets)
            resp = self.daemon.request("send", to=m["node"], payload=payload)
            seqs[m["node"]] = resp.get("seq", 0)
        return seqs

    def set_status(self, buddy_client_hex: str, buddy_node_hex: str, away, addr: str = "") -> dict:
        from . import protocol
        payload = protocol.seal_status(
            self.identity, buddy_client_hex, self.screen_name, away, ts=int(time.time() * 1000),
            addr=addr)
        return self.daemon.request("setstatus", to=buddy_node_hex, payload=payload)

    def sync_contact_addrs(self, presence: dict, known_nodes=None):
        """Track buddies' current dial addresses from their signed, encrypted
        status, so a buddy that changed DERP region stays reachable without a new
        invite. Only re-registers when an address actually changes; restricted to
        known contacts when known_nodes is given. Runs off the main thread."""
        for node, p in presence.items():
            if known_nodes is not None and node not in known_nodes:
                continue
            payload = p.get("status_payload")
            if not payload:
                continue
            try:
                st = self.decrypt_status(payload)
            except Exception:
                continue
            addr = st.get("addr") or ""
            if not addr.startswith("tc"):
                continue
            if self._synced_addrs.get(node) == addr:
                continue
            try:
                self.add_contact(node, addr)
                self._synced_addrs[node] = addr
            except DaemonError:
                pass

    def history(self, buddy_node_hex: str, after_seq: int) -> list:
        return self.daemon.request("history", **{"from": buddy_node_hex, "seq": after_seq})

    def presence(self, timeout: float = 10.0) -> list:
        return self.daemon.request("presence", timeout=timeout).get("presence", [])

    def decrypt_recv(self, event: dict) -> dict:
        from . import protocol
        return protocol.open_message(self.identity, event["payload"])

    def decrypt_status(self, payload_b64: str) -> dict:
        from . import protocol
        return protocol.open_status(self.identity, payload_b64)
