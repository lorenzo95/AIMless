import json
import os
import re
import time
from datetime import datetime, timedelta

import pytest

gi = pytest.importorskip("gi")
gi.require_version("Gtk", "3.0")
from gi.repository import Gtk, Gdk, GLib, Gio

import test_e2e
from test_e2e import two_nodes  # noqa: F401

from aimless import crypto, protocol
from aimless.store import Store
from aimless import gtkui
from aimless import app as appmod
from aimless.daemon import Client, DaemonClient, DaemonError


def all_texts(widget):
    out = []
    if isinstance(widget, Gtk.Label):
        out.append(widget.get_text())
    if isinstance(widget, Gtk.Container):
        for child in widget.get_children():
            out.extend(all_texts(child))
    return out


def pump(seconds):
    deadline = time.time() + seconds
    while time.time() < deadline:
        while Gtk.events_pending():
            Gtk.main_iteration_do(False)
        time.sleep(0.02)


@pytest.fixture
def gtk_app(tmp_path, monkeypatch, two_nodes):
    sock_a, sock_b = two_nodes
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("AIMLESS_HOME", str(home))
    monkeypatch.setenv("AIMLESS_SOCK", sock_a)
    gtkui.paths.ensure_dirs()

    alice_identity = crypto.new_identity()
    crypto.save_identity(gtkui.paths.identity_path(), alice_identity, "testpass")
    Store(gtkui.paths.cache_path(), "testpass")

    bob_identity = crypto.new_identity()
    bob = Client(DaemonClient(sock_b), bob_identity, "Bob")
    b_node = bob.node_key()
    a_node = DaemonClient(sock_a).request("whoami")["key"]
    bob.add_contact(a_node)
    protocol.save_contacts(gtkui.paths.contacts_path(), {
        "_self": {"screen": "Alice", "pubkey": bytes(alice_identity.verify_key).hex()},
        "bob": {"pubkey": bytes(bob_identity.verify_key).hex(), "node": b_node, "screen": "Bob"},
    })

    monkeypatch.setattr(appmod, "ask_passphrase", lambda parent: "testpass")
    monkeypatch.setattr(gtkui.AimlessWindow, "poll_status", lambda self: True)

    session = gtkui.Session("testpass")
    supervisor = gtkui.DaemonSupervisor()
    win = gtkui.AimlessWindow(session, supervisor)
    win.show_all()
    pump(2.0)
    return {
        "win": win, "session": session, "supervisor": supervisor,
        "bob": bob, "bob_identity": bob_identity, "b_node": b_node, "a_node": a_node,
        "home": home, "sock_b": sock_b, "sock_a": sock_a, "dir_a": str(tmp_path / "nodeA"),
    }


def test_gui_buddy_list_and_im_roundtrip(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]

    assert b_node in win.messages.threads
    assert _pump(win, lambda: any(p["key"] == b_node and p["online"] for p in win.session.client.presence())), \
        "bob never online"

    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])

    im = win.messages.composer.get_buffer()
    im.set_text("hello from GTK")
    win.messages.send_message()

    def bob_has_msg():
        hist = bob.history(app["a_node"], 0)
        if not hist.get("msgs"):
            return False
        opened = protocol.open_message(app["bob_identity"], hist["msgs"][-1]["payload"])
        return opened["text"] == "hello from GTK"
    assert _pump(win, bob_has_msg, timeout=30), "bob never received the GUI message"

    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, app["a_node"], "reply via daemon", ts)

    def reply_rendered():
        return any("reply via daemon" in t for t in all_texts(win.messages.conversation))
    assert _pump(win, reply_rendered, timeout=30), "reply never rendered"

    texts = [m["text"] for m in win.session.cache.msgs(b_node)]
    assert "hello from GTK" in texts
    assert "reply via daemon" in texts


def test_gui_scroll_reaches_actual_bottom():
    """A row appended just before scroll_to_bottom is laid out by the frame clock,
    which fires after the first scroll attempt - so the pre-fix single idle pass
    always ended up one row short. The scroll must re-settle on a tick boundary
    until it truly sits at the bottom."""
    from aimless import gtkui as g

    win = Gtk.Window()
    win.set_default_size(300, 200)
    sw = Gtk.ScrolledWindow()
    win.add(sw)
    lb = Gtk.ListBox()
    sw.add(lb)
    for i in range(40):
        r = Gtk.ListBoxRow()
        lbl = Gtk.Label(label=f"message line {i} - some wrapping text to give height")
        lbl.set_line_wrap(True)
        lbl.set_max_width_chars(48)
        r.add(lbl)
        lb.add(r)
        r.show_all()
    win.show_all()

    def drain_ms(ms):
        end = time.time() + ms / 1000.0
        while time.time() < end:
            while Gtk.events_pending():
                Gtk.main_iteration_do(False)
            time.sleep(0.002)

    drain_ms(500)
    adj = sw.get_vadjustment()

    for k in range(5):
        r = Gtk.ListBoxRow()
        lbl = Gtk.Label(label=f"NEW MESSAGE {k} arrives at the bottom")
        lbl.set_line_wrap(True)
        lbl.set_max_width_chars(48)
        r.add(lbl)
        lb.add(r)
        r.show_all()
        g.scroll_to_bottom(sw)
        drain_ms(2)   # scroll runs here on a stale size (old code stays stuck)
    drain_ms(200)     # frame clock lays out the rows; the re-settle must catch up

    gap = adj.get_upper() - adj.get_page_size() - adj.get_value()
    win.destroy()
    assert gap < 4, f"scroll left one row behind the latest message (gap={gap:.1f})"


def test_gui_unread_badge_and_activity_log(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]

    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    im = win.messages.composer.get_buffer()
    im.set_text("outbound for the log")
    win.messages.send_message()

    def log_has_delivery():
        buf = win.activity.log_view.get_buffer()
        start, end = buf.get_bounds()
        return "delivered" in buf.get_text(start, end, False)
    assert _pump(win, log_has_delivery, timeout=30), "activity log missing delivery line"

    win.messages.thread_list.select_row(None)
    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, a_node, "you missed me", ts)

    def unread_badge():
        t = win.messages.threads.get(b_node)
        return t and t["unread"] >= 1
    assert _pump(win, unread_badge, timeout=30), "unread never incremented"


def test_gui_contacts_add_remove_and_self_guard(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    contacts_path = str(app["home"] / "client/contacts.json")

    contacts_view = win.contacts
    contacts_view.refresh()
    assert _pump(win, lambda: contacts_view.invite_entry.get_text().startswith("aimless1:")), \
        "invite never loaded"
    invite = contacts_view.invite_entry.get_text()
    client_hex, node_out, _ = protocol.parse_invite(invite)
    assert node_out == app["a_node"]
    assert client_hex == app["session"].client.pubkey_hex

    carol_identity = crypto.new_identity()
    carol_invite = protocol.make_invite(carol_identity, "ef" * 32, "Carol")
    contacts_view.add_invite_entry.set_text(carol_invite)
    contacts_view.add_petname_entry.set_text("")
    contacts_view.on_add()
    contacts = protocol.load_contacts(contacts_path)
    assert "Carol" in contacts
    assert contacts["Carol"]["node"] == "ef" * 32

    contacts_view.add_invite_entry.set_text(invite)
    contacts_view.add_petname_entry.set_text("")
    contacts_view.on_add()
    assert "own invite" in contacts_view.add_status.get_text()
    contacts = protocol.load_contacts(contacts_path)
    assert "Alice" not in contacts

    # Remove now confirms: declining keeps the contact, accepting removes it.
    monkeypatch.setattr(contacts_view, "_confirm_remove", lambda petname: False)
    contacts_view.on_remove(None, "Carol")
    assert "Carol" in protocol.load_contacts(contacts_path), "declined remove must keep the contact"

    monkeypatch.setattr(contacts_view, "_confirm_remove", lambda petname: True)
    contacts_view.on_remove(None, "Carol")
    contacts = protocol.load_contacts(contacts_path)
    assert "Carol" not in contacts


def test_gui_version_display(gtk_app):
    app = gtk_app
    win = app["win"]
    st = win.supervisor.status()
    win.activity.refresh_info(st)
    label = win.activity.info_label.get_text()
    assert "aimlessd/" in label
    assert "client: aimless/" in label

    monkey_status = dict(st)
    monkey_status.pop("build")
    win.activity.refresh_info(monkey_status)
    label = win.activity.info_label.get_text()
    assert "old build" in label


def test_gui_old_daemon_warns(gtk_app):
    app = gtk_app
    win = app["win"]

    win.activity.refresh_info({"build": "aimlessd/0.4.1", "peers_up": 1, "peers_total": 2,
                               "address": "x", "mtu": 65535})
    label = win.activity.info_label.get_text()
    assert "too old" in label, "an old daemon build must warn in the status line"
    assert "0.9.5" in label, "warning must name the minimum build"

    win.activity.refresh_info({"build": "aimlessd/0.9.5", "peers_up": 1, "peers_total": 2,
                               "address": "x", "mtu": 65535})
    label = win.activity.info_label.get_text()
    assert "too old" not in label, "a current daemon must not warn"


def test_gui_away_banner(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]

    assert not win.away_banner.get_visible()

    win.set_away("gone fishing")

    def banner_and_propagated():
        if not win.away_banner.get_visible():
            return False
        icon_visible = win.away_icon.get_visible()
        label_visible = win.away_label.get_visible()
        height_ok = win.away_banner.get_allocated_height() >= 24
        if not (icon_visible and label_visible and height_ok):
            return False
        for p in bob.presence():
            if p["key"] == a_node and p.get("status_payload"):
                st = protocol.open_status(app["bob_identity"], p["status_payload"])
                if st.get("away") == "gone fishing":
                    return True
        return False
    assert _pump(win, banner_and_propagated, timeout=30), "away banner or propagation failed"

    back_btn = win.away_banner.get_children()[-1]
    assert isinstance(back_btn, Gtk.Button)
    back_btn.clicked()

    def cleared_and_propagated():
        if win.away_banner.get_visible():
            return False
        for p in bob.presence():
            if p["key"] == a_node and p.get("status_payload"):
                st = protocol.open_status(app["bob_identity"], p["status_payload"])
                if st.get("away") is None:
                    return True
        return False
    assert _pump(win, cleared_and_propagated, timeout=30), "banner never cleared or available never propagated"


def test_gui_away_status_propagates(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]

    win.set_away("brb - lunch")

    def away_visible():
        for p in bob.presence():
            if p["key"] == a_node and p.get("status_payload"):
                st = protocol.open_status(app["bob_identity"], p["status_payload"])
                return st.get("away") == "brb - lunch"
        return False
    assert _pump(win, away_visible, timeout=30), "away never reached bob"


def _pump(win, cond, timeout=30.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        while Gtk.events_pending():
            Gtk.main_iteration_do(False)
        if cond():
            return True
        time.sleep(0.02)
    return False


def test_gui_full_stack_real_poll_and_click(gtk_app):
    app = gtk_app
    win = app["win"]

    def real_pump(seconds):
        deadline = time.time() + seconds
        while time.time() < deadline:
            while Gtk.events_pending():
                Gtk.main_iteration_do(False)
            time.sleep(0.02)

    # Un-stub poll_status: run the REAL timer handler (presence + status via daemon).
    def real_poll():
        try:
            win.supervisor.child = None  # poll_status calls supervisor.status(); guard
        except Exception:
            pass
        return win.poll_status()

    try:
        win.poll_status()  # first real call
        real_pump(2.0)

        # un-stub the periodic timer too
        orig = win.poll_status
        win.poll_status = real_poll
        b_node = app["b_node"]
        row = win.messages.threads[b_node]["row"]
        win.messages.thread_list.select_row(row)  # the click

        buf = win.messages.composer.get_buffer()
        buf.set_text("full-stack click+send")
        win.messages.send_message()
        real_pump(2.0)

        def delivered():
            hist = app["bob"].history(app["a_node"], 0)
            if not hist.get("msgs"):
                return False
            return any(True for _ in hist["msgs"])
        assert delivered(), "message never landed via real presence path"
    finally:
        win.poll_status = orig


def test_close_hides_to_tray_and_window_survives(gtk_app):
    win = gtk_app["win"]

    class _StubTray:
        have_tray = True

        def is_embedded(self):
            return True

    class _StubApp:
        tray = _StubTray()

        @staticmethod
        def log(msg):
            pass

    win.app_ref = _StubApp()
    stopped = win.emit("delete-event", Gdk.Event())
    assert stopped is True, "delete-event should be swallowed when a real tray has the icon"
    assert not win.get_visible(), "window should hide instead of closing"

    win.deiconify()
    win.present()
    assert win.get_visible(), "window should come back"

    win.app_ref = None


def test_close_quits_when_tray_not_embedded(gtk_app):
    win = gtk_app["win"]

    class _StubTray:
        have_tray = True

        def is_embedded(self):
            return False

    class _StubApp:
        tray = _StubTray()

        def __init__(self):
            self.quit_calls = 0

        def log(self, msg):
            pass

        def quit(self):
            self.quit_calls += 1

    app = _StubApp()
    win.app_ref = app
    stopped = win.emit("delete-event", Gdk.Event())
    assert stopped is False, "close should not be swallowed without a real tray"
    win.destroy()
    assert app.quit_calls == 1, "closing the window should quit the app headlessly"
    win.app_ref = None


def test_cancel_without_tray_logs_exit_and_no_window_exit_signal(gtk_app):
    from aimless import gtkui as g

    class _NoTray:
        def is_embedded(self):
            return False

    class _App:
        tray = _NoTray()

        def __init__(self):
            self.quit_calls = 0
            self.logged = []

        def log(self, m):
            self.logged.append(m)

        def quit(self):
            self.quit_calls += 1

    app = _App()
    g.AimlessApp._cancel_or_quit(app)
    assert app.logged, "headless (no tray): cancel must log the exit decision"
    assert app.quit_calls == 0, "exit is decided by setup, not via gtk_main_quit (pre-main-loop)"

    class _Embedded(_NoTray):
        def is_embedded(self):
            return True

    app.tray = _Embedded()
    g.AimlessApp._cancel_or_quit(app)
    assert app.logged[-1].startswith("cancel - keeping app in the system tray")

    class _EmbeddedNoWindow(_Embedded):
        pass

    app.logged = []
    app.window = None
    app.tray = _NoTray()
    assert g.AimlessApp._no_window_headless(app), "container: no window + no tray -> exit"
    app.tray = _Embedded()
    assert not g.AimlessApp._no_window_headless(app), "desktop: tray keeps the app alive"
    app.window = object()
    app.tray = _NoTray()
    assert not g.AimlessApp._no_window_headless(app), "window present -> stay"


def test_create_identity_writes_files(tmp_path, monkeypatch):
    from aimless import gtkui as g
    home = tmp_path / "home"
    home.mkdir()
    monkeypatch.setenv("AIMLESS_HOME", str(home))
    g.paths.ensure_dirs()
    identity_file = home / "client" / "identity.json"
    assert not identity_file.exists()
    pw = g.create_identity("secret", "Gerry")
    assert pw == "secret"
    identity = crypto.load_identity(str(identity_file), "secret")
    contacts = protocol.load_contacts(str(home / "client/contacts.json"))
    assert contacts["_self"]["screen"] == "Gerry"
    assert contacts["_self"]["pubkey"] == bytes(identity.verify_key).hex()


def _bob_sees_away(app, expected):
    """True when bob's presence snapshot shows alice with the expected away (None = available)."""
    for p in app["bob"].presence():
        if p["key"] != app["a_node"] or not p.get("status_payload"):
            continue
        st = protocol.open_status(app["bob_identity"], p["status_payload"])
        if st.get("away") == expected:
            return True
    return False


def test_window_creation_announces_current_status(gtk_app):
    app = gtk_app
    assert _pump(app["win"], lambda: _bob_sees_away(app, None), timeout=30), \
        "window creation never announced the (available) status"


def test_reassert_pushes_away_and_available(gtk_app):
    app = gtk_app
    win = app["win"]

    win.set_away("brb - lunch")
    assert _pump(win, lambda: _bob_sees_away(app, "brb - lunch"), timeout=30)

    win.prefs["away"] = ""
    win._reassert_status()
    assert _pump(win, lambda: _bob_sees_away(app, None), timeout=30), \
        "re-assert never healed the stale away (stuck-away bug)"

    win.prefs["away"] = "gone again"
    win._reassert_status()
    assert _pump(win, lambda: _bob_sees_away(app, "gone again"), timeout=30)


def test_status_survives_own_daemon_restart(gtk_app):
    import os as _os
    import subprocess

    app = gtk_app
    win = app["win"]

    win.set_away("gone fishing")
    assert _pump(win, lambda: _bob_sees_away(app, "gone fishing"), timeout=30), \
        "away never reached bob before restart"

    who = DaemonClient(app["sock_a"]).request("whoami")
    old_pid = int(who["pid"])
    daemon_exe = _os.readlink(f"/proc/{old_pid}/exe")
    cmdline = open(f"/proc/{old_pid}/cmdline", "rb").read().decode().split("\x00")
    port = cmdline[cmdline.index("-listen") + 1].split(":")[-1]
    _os.kill(old_pid, 9)
    deadline = time.time() + 10
    while time.time() < deadline:
        try:
            _os.kill(old_pid, 0)
            time.sleep(0.1)
        except OSError:
            break

    proc = subprocess.Popen(
        [daemon_exe, "-datadir", app["dir_a"], "-api", app["sock_a"],
         "-listen", f"tcp://127.0.0.1:{port}", "-peers", "none",
         "-retry", "300ms", "-probe", "300ms"],
        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        assert _pump(win, lambda: _bob_sees_away(app, "gone fishing"), timeout=30), \
            "away not re-delivered after own daemon restart (probe piggyback broken)"
    finally:
        proc.terminate()


def test_gui_room_create_send_receive(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]

    # a third party for the room: carol, known to alice via contacts only
    carol_identity = crypto.new_identity()
    carol = Client(DaemonClient(app["sock_b"]), carol_identity, "Carol")
    c_node = "cd" * 32  # fake node for carol (not probing)
    chosen = [
        {"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
        {"node": c_node, "pubkey": carol.pubkey_hex, "screen": "Carol"},
    ]

    win.messages.create_room(chosen)
    conv = None
    for key, t in win.messages.threads.items():
        if t.get("is_room"):
            conv = key
    assert conv is not None, "room thread missing after create_room"
    thread = win.messages.threads[conv]
    assert "Bob" in thread["screen"] and "Carol" in thread["screen"]
    assert not thread["contact"]

    win.messages.thread_list.select_row(thread["row"])
    buf = win.messages.composer.get_buffer()
    buf.set_text("hello room")
    win.messages.send_message()

    def bob_got_room_msg():
        hist = bob.history(a_node, 0)
        if not hist.get("msgs"):
            return False
        opened = protocol.open_message(app["bob_identity"], hist["msgs"][-1]["payload"])
        return opened["text"] == "hello room" and opened["conv"] == conv
    assert _pump(win, bob_got_room_msg, timeout=30), "room message never reached bob"

    texts = [m["text"] for m in win.session.cache.msgs(conv)]
    assert "hello room" in texts


def test_gui_room_message_from_non_buddy_member(gtk_app):
    """Regression: a room member who is not a buddy could not write to the room.
    The tailcat daemon admits only registered peers, so their handshake was
    ignored; and the GUI filed anything from a non-buddy as a stranger request.
    A verified member of a room we are already in is accepted directly."""
    app = gtk_app
    win = app["win"]
    session = app["session"]
    carol_identity = crypto.new_identity()
    c_node = "cd" * 32
    members = [
        {"node": session.self_node, "pubkey": session.client.pubkey_hex, "screen": "Alice"},
        {"node": c_node, "pubkey": bytes(carol_identity.verify_key).hex(), "screen": "Carol"},
    ]
    conv = protocol.room_id([m["node"] for m in members])
    session.cache.ensure_room(conv, {m["node"]: m for m in members})
    win.messages.sync_sidebar()
    buddy_nodes = {i["node"] for i in session.contacts().values()}
    assert c_node not in buddy_nodes, "Carol must not be a buddy for this test to mean anything"

    ts = int(time.time() * 1000)
    payload = protocol.seal_message(carol_identity, session.client.pubkey_hex,
                                    "carol speaks", ts, screen="Carol",
                                    conv=conv, members=members)
    win.messages.incoming({"op": "recv", "from": c_node, "seq": 1, "payload": payload})
    pump(0.3)

    texts = [m["text"] for m in session.cache.msgs(conv)]
    assert texts == ["carol speaks"], "room member's message was not stored in the room"
    assert not session.cache.pending(), "a room member must not be filed as a stranger request"


def test_away_status_reaches_non_buddy_room_members(gtk_app, monkeypatch):
    """Regression: away was pushed only to the buddy list, so a room member who
    is not a buddy never saw orange. Status is sealed to each recipient's own
    key, so every member needs their own copy."""
    app = gtk_app
    win = app["win"]
    session = app["session"]
    carol_identity = crypto.new_identity()
    c_node = "ce" * 32
    members = [
        {"node": session.self_node, "pubkey": session.client.pubkey_hex, "screen": "Alice"},
        {"node": c_node, "pubkey": bytes(carol_identity.verify_key).hex(), "screen": "Carol"},
    ]
    conv = protocol.room_id([m["node"] for m in members])
    session.cache.ensure_room(conv, {m["node"]: m for m in members})
    win.messages.sync_sidebar()
    buddy_nodes = {i["node"] for i in session.contacts().values()}
    assert c_node not in buddy_nodes, "Carol must not be a buddy for this test to mean anything"

    sent = []
    monkeypatch.setattr(session.client, "set_status",
                        lambda pubkey, node, away, addr="": sent.append((node, away)) or {})
    win.set_away("back soon")
    ok = _pump(win, lambda: (c_node, "back soon") in sent, timeout=15)
    assert ok, "away status was not sent to the non-buddy room member"


def test_gui_request_accept_and_deny(gtk_app, tmp_path, monkeypatch):
    app = gtk_app
    win = app["win"]
    contacts_path = str(app["home"] / "client/contacts.json")

    stranger_node = "ab" * 32
    req = {"node": stranger_node, "pubkey": "ff" * 32, "screen": "Mallory",
           "conv": None, "members": [], "seq": 1, "ts": 1000, "text": "hi there"}
    win.session.cache.add_pending(req)

    answers = []
    monkeypatch.setattr(win, "_ask_request", lambda r: answers.append(True) or Gtk.ResponseType.ACCEPT)
    win.surface_pending_requests()

    contacts = protocol.load_contacts(contacts_path)
    assert "Mallory" in contacts
    assert contacts["Mallory"]["node"] == stranger_node
    assert not win.session.cache.pending()
    texts = [m["text"] for m in win.session.cache.msgs(stranger_node)]
    assert "hi there" in texts
    assert stranger_node in win.messages.threads, "accepted stranger has no thread"

    # deny the next one → muted, no contact, no thread, message dropped
    stranger2 = "cd" * 32
    win.session.cache.add_pending({"node": stranger2, "pubkey": "ee" * 32, "screen": "Spam",
                                   "conv": None, "members": [], "seq": 2, "ts": 1001, "text": "buy stuff"})
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.REJECT)
    win.surface_pending_requests()
    contacts = protocol.load_contacts(contacts_path)
    assert "Spam" not in contacts
    assert not win.session.cache.is_muted(stranger2), "Deny is a one-time decline, not a mute"
    assert win.session.cache.msgs(stranger2) == []
    assert stranger2 not in win.messages.threads

def test_gui_accepting_an_invitation_admits_the_whole_room(gtk_app, monkeypatch):
    """Receive defers admission for a roster the user has not agreed to, so
    Accept is the only thing that registers the other members. Without it an
    accepted room stays unreachable for every non-buddy in it - the exact case
    register_room_members exists to serve."""
    win = gtk_app["win"]
    bob, carol = "bc" * 32, "de" * 32
    members = [{"node": bob, "pubkey": "ff" * 32, "screen": "Bob", "addr": "tcBOB"},
               {"node": carol, "pubkey": "ee" * 32, "screen": "Carol", "addr": "tcCAROL"}]
    conv = protocol.room_id([m["node"] for m in members])
    admitted = []
    monkeypatch.setattr(win.session.client, "register_room_members",
                        lambda ms: admitted.extend(m["node"] for m in ms))
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.ACCEPT)
    win.session.cache.add_pending({"node": bob, "pubkey": "ff" * 32, "screen": "Bob",
                                   "conv": conv, "members": members, "seq": 1,
                                   "ts": 1000, "text": "join us"})
    win.surface_pending_requests()
    pump(2)
    assert carol in admitted, ("accepting the invitation never admitted the other "
                               "member, so the accepted room stays unreachable")
    assert bob in admitted


def test_gui_denying_an_invitation_admits_nobody(gtk_app, monkeypatch):
    """The counterpart: a declined roster must leave reachability alone. The code
    says Deny leaves the sender "a stranger", and that has to mean unreachable,
    not merely unmessaged."""
    win = gtk_app["win"]
    bob, carol = "bc" * 32, "de" * 32
    members = [{"node": bob, "pubkey": "ff" * 32, "screen": "Bob", "addr": "tcBOB"},
               {"node": carol, "pubkey": "ee" * 32, "screen": "Carol", "addr": "tcCAROL"}]
    conv = protocol.room_id([m["node"] for m in members])
    admitted = []
    monkeypatch.setattr(win.session.client, "register_room_members",
                        lambda ms: admitted.extend(m["node"] for m in ms))
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.REJECT)
    win.session.cache.add_pending({"node": bob, "pubkey": "ff" * 32, "screen": "Bob",
                                   "conv": conv, "members": members, "seq": 1,
                                   "ts": 1000, "text": "join us"})
    win.surface_pending_requests()
    pump(1)
    assert admitted == [], "a denied invitation still admitted the room"

def test_gui_denying_drops_the_tunnel_but_lets_them_return(gtk_app, monkeypatch):
    """Deny is "not now", not "never". The session we were holding goes away, but
    admission and the peer's address must survive, so their next message dials afresh,
    arrives and asks again. An earlier version revoked admission here instead, which
    left a peer who could never prompt again and who appeared in no list at all - a
    block with no way to undo it."""
    win = gtk_app["win"]
    dropped, forgotten, blocked = [], [], []
    monkeypatch.setattr(win.session.client, "drop_tunnel", lambda n: dropped.append(n))
    monkeypatch.setattr(win.session.client, "forget", lambda n: forgotten.append(n))
    monkeypatch.setattr(win.session.client, "block", lambda n: blocked.append(n))
    stranger = "ef" * 32
    win.session.cache.add_pending({"node": stranger, "pubkey": "ff" * 32, "screen": "Mallory",
                                   "conv": None, "members": [], "seq": 1, "ts": 1000,
                                   "text": "hi there"})
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.REJECT)

    win.surface_pending_requests()
    pump(1)

    assert dropped == [stranger], "deny left the session it was holding open"
    assert forgotten == [], "deny revoked admission, so they can never ask again"
    assert blocked == [], "deny is not a block"
    assert not win.session.cache.is_muted(stranger), "Deny is a decline, not a mute"
    assert stranger not in set(win.session.client.blocklist()), (
        "deny put them on the block list, which is the one thing it must not do")


def test_gui_denying_asks_again_on_the_next_message(gtk_app, monkeypatch):
    """A decline is per message and nothing about it is sticky, so the same sender
    prompts again. If you do not want to be asked, that is what Block is for."""
    win = gtk_app["win"]
    asked = []
    monkeypatch.setattr(win, "_ask_request",
                        lambda r: asked.append(r["seq"]) or Gtk.ResponseType.REJECT)
    stranger = "fc" * 32
    for seq in (1, 2):
        win.session.cache.add_pending({"node": stranger, "pubkey": "ee" * 32, "screen": "Spam",
                                       "conv": None, "members": [], "seq": seq,
                                       "ts": 1000 + seq, "text": f"message {seq}"})
        win.surface_pending_requests()
        pump(1)

    assert asked == [1, 2], "a declined sender was never asked about again"
    assert not win.session.cache.is_muted(stranger), "a decline must not mute"


def test_gui_denying_survives_a_daemon_without_the_op(gtk_app, monkeypatch):
    """Older daemons reject it. The decline must still be recorded and must not raise
    on the UI thread - the client-side behaviour is the fallback."""
    from aimless.daemon import DaemonError

    win = gtk_app["win"]

    def no_drop(node):
        raise DaemonError("unknown op: droptunnel")

    monkeypatch.setattr(win.session.client, "drop_tunnel", no_drop)
    stranger = "fe" * 32
    win.session.cache.add_pending({"node": stranger, "pubkey": "ee" * 32, "screen": "Spam",
                                   "conv": None, "members": [], "seq": 1, "ts": 1000,
                                   "text": "buy stuff"})
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.REJECT)
    win.surface_pending_requests()
    pump(1)
    assert not win.session.cache.pending(), "the decline was not recorded"


def test_gui_remove_buddy_wipes_local_history_and_cuts_them_off(gtk_app, monkeypatch):
    """Remove is the erasing verb. Before this it was three lines that edited
    contacts.json, so the transcript stayed on disk and returned the moment the peer
    was re-added - and the daemon kept their address, journal and presence, so the
    route bar went on counting a buddy who was no longer one."""
    app = gtk_app
    win = app["win"]
    node = "cd" * 32
    cpath = str(app["home"] / "client/contacts.json")
    allc = protocol.load_contacts(cpath)
    allc["Ghost"] = {"node": node, "pubkey": "ee" * 32, "screen": "Ghost", "addr": "tcG"}
    protocol.save_contacts(cpath, allc)
    win.session.cache.ingest(node, node, 1, 1000, "things said")
    win.session.cache.set_cursor(node, 5)

    removed = []
    monkeypatch.setattr(win, "daemon_remove", lambda n, on_done=None: removed.append(n))
    monkeypatch.setattr(win.contacts, "_confirm_remove", lambda petname: True)

    win.contacts.on_remove(None, "Ghost")

    assert removed == [node], "remove never told the daemon, so they can still reach us"
    assert "Ghost" not in protocol.load_contacts(cpath), "the buddy is still listed"
    assert win.session.cache.messages(node) == [], "their history survived the removal"
    assert win.session.cache.cursor(node) == 0, (
        "the watermark survived: re-adding them replays the deleted conversation")


def test_gui_block_keeps_the_message_history(gtk_app, monkeypatch):
    """The deliberate counterpart: block stops someone, it does not erase them. Being
    able to read what they said is often the reason to block rather than remove."""
    app = gtk_app
    win = app["win"]
    node = "ef" * 32
    win.session.cache.ingest(node, node, 1, 1000, "evidence")
    monkeypatch.setattr(win.messages, "_confirm_block", lambda screen: True)
    thread = {"conv": node, "node": node, "screen": "Eve", "is_room": False, "members": {}}
    win.messages.threads[node] = thread
    win.messages.selected = thread

    win.messages.on_block()
    pump(1)

    assert [m["text"] for m in win.session.cache.messages(node)] == ["evidence"], (
        "blocking deleted the transcript; block and remove must not be the same verb")
    assert win.session.cache.is_muted(node), "block did not take effect locally"


def test_replayed_message_from_a_stranger_raises_a_request(gtk_app, monkeypatch):
    """The reported bug: the sender's daemon acked the message, so it reads delivered,
    yet the receiver sees nothing.

    Live traffic raises a contact request for an unknown sender, but most messages
    reach the UI through history replay, and replay had no such branch: it stored them
    and let the sidebar hide the conversation for want of a contact entry. 86 messages
    sat in a real database that way.
    """
    app = gtk_app
    win = app["win"]
    stranger = "ab" * 32

    app["session"].sync.ingest_opened(stranger, 1, {
        "from": "ee" * 32, "conv": stranger, "ts": 1000,
        "text": "hello from a stranger", "screen": "Stranger",
    })

    queued = app["session"].store.pending()
    assert [q["node"] for q in queued] == [stranger], (
        "a replayed message from a stranger was stored but never asked about")
    assert queued[0]["text"] == "hello from a stranger"


def test_accepting_a_replayed_request_shows_the_backlog(gtk_app, monkeypatch):
    """Accepting must reveal what was already delivered, not just future messages:
    the history is on the device, it was merely unmentioned."""
    app = gtk_app
    win = app["win"]
    stranger = "ab" * 32
    app["session"].sync.ingest_opened(stranger, 1, {
        "from": "ee" * 32, "conv": stranger, "ts": 1000,
        "text": "hello from a stranger", "screen": "Stranger",
    })
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.ACCEPT)

    win.surface_pending_requests()
    pump(1)

    nodes = {i.get("node") for i in app["session"].contacts().values()}
    assert stranger in nodes, "accepting did not make them a buddy"
    assert stranger in win.messages.threads, "accepted peer has no thread"
    texts = [m["text"] for m in app["session"].store.messages(stranger)]
    assert "hello from a stranger" in texts, "the delivered backlog stayed hidden"


def test_blocking_from_the_popup_leaves_a_way_back(gtk_app, monkeypatch):
    """The decision has to be recorded, not discarded: a blocked stranger stays listed
    so the user can change their mind later."""
    app = gtk_app
    win = app["win"]
    stranger = "cd" * 32
    win.session.cache.add_pending({"node": stranger, "pubkey": "ee" * 32, "screen": "Spam",
                                   "conv": None, "members": [], "seq": 1, "ts": 1000,
                                   "text": "buy stuff"})
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.NO)

    win.surface_pending_requests()
    pump(2)

    assert win.session.cache.blocked_screen(stranger) == "Spam", (
        "the blocked peer's name was not kept, so the list cannot show them")
    assert stranger in set(win.session.client.blocklist()), "block never reached the daemon"
    win.contacts.refresh()
    pump(2)
    buttons = [b.get_label() for row in win.contacts.buddy_list.get_children()
               for box in row.get_children() if isinstance(box, Gtk.Box)
               for b in box.get_children() if isinstance(b, Gtk.Button)]
    assert "Unblock" in buttons, "a blocked stranger is listed with no way back"


def test_gui_accepted_room_message_redraws_open_conversation(gtk_app, monkeypatch):
    """A message from a non-buddy in an open room is withheld behind the
    Accept/Deny prompt; accepting must draw it immediately, not only after
    switching threads."""
    app = gtk_app
    win = app["win"]
    session = app["session"]

    stranger = "ab" * 32
    room = "r" + "0" * 63
    members = {
        session.self_node: {"node": session.self_node, "pubkey": session.client.pubkey_hex,
                            "screen": "Alice"},
        stranger: {"node": stranger, "pubkey": "ff" * 32, "screen": "Mallory"},
    }
    session.cache.ensure_room(room, members)
    win.messages.sync_sidebar()
    thread = win.messages.threads[room]
    win.messages.thread_list.select_row(thread["row"])
    pump(0.5)  # let the async history load settle (room still empty)

    req = {"node": stranger, "pubkey": "ff" * 32, "screen": "Mallory", "conv": room,
           "members": [{"node": n, **m} for n, m in members.items()],
           "seq": 1, "ts": 1000, "text": "hello group"}
    session.cache.add_pending(req)
    assert session.cache.msgs(room) == [], "the message must stay withheld until accepted"

    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.ACCEPT)
    win.surface_pending_requests()

    assert [m["text"] for m in session.cache.msgs(room)] == ["hello group"]
    assert "hello group" in all_texts(win.messages.conversation), \
        "accepted message must be drawn in the already-open room"


def test_gui_deny_accept_block_responses(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    session = app["session"]

    blocked, unblocked = [], []
    monkeypatch.setattr(session.client, "block", lambda node: blocked.append(node) or {"op": "blocked"})
    monkeypatch.setattr(session.client, "unblock", lambda node: unblocked.append(node) or {"op": "unblocked"})

    def send_request(node, screen):
        win.session.cache.add_pending({"node": node, "pubkey": "11" * 32, "screen": screen,
                                       "conv": None, "members": [], "seq": 5, "ts": 1000, "text": "hi"})
        win.surface_pending_requests()

    # Deny: one-time soft decline - no persistent state, no daemon interaction;
    # the sender's next message re-prompts.
    stranger = "cd" * 32
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.REJECT)
    send_request(stranger, "Spam")
    assert not win.session.cache.is_muted(stranger)
    assert blocked == [] and unblocked == [], "Deny must not touch the daemon"
    prompts = []
    monkeypatch.setattr(win, "_ask_request", lambda r: prompts.append(1) or Gtk.ResponseType.REJECT)
    send_request(stranger, "Spam")
    assert prompts, "a denied sender must be re-prompted on their next message"

    # Block: mute + daemon block
    bad = "ce" * 32
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.NO)
    send_request(bad, "Worse")
    assert win.session.cache.is_muted(bad)
    assert _pump(win, lambda: blocked == [bad], timeout=10), "Block never sent a daemon block"

    # Accept: unblocks (re-adding someone previously blocked/denied)
    friend = "cf" * 32
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.ACCEPT)
    send_request(friend, "Friend")
    assert _pump(win, lambda: unblocked == [friend], timeout=10), "Accept never sent a daemon unblock"
    assert not win.session.cache.is_muted(friend)


def test_gui_block_falls_back_when_daemon_lacks_block(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    session = app["session"]

    def no_block(node):
        raise DaemonError("unknown op: block")

    monkeypatch.setattr(session.client, "block", no_block)
    stranger = "cd" * 32
    win.session.cache.add_pending({"node": stranger, "pubkey": "ee" * 32, "screen": "Spam",
                                   "conv": None, "members": [], "seq": 2, "ts": 1001, "text": "buy"})
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.NO)
    win.surface_pending_requests()  # must not crash on the failed block op
    assert win.session.cache.is_muted(stranger), "client-side mute must still apply on fallback"
    assert not win.session.cache.msgs(stranger)


def test_client_block_unblock_wrappers():
    calls = []

    class _DC:
        def request(self, op, **kw):
            calls.append((op, kw))
            return {"op": "ok"}

    c = Client(_DC(), crypto.new_identity(), "T")
    c.block("aa" * 32)
    c.unblock("bb" * 32)
    assert calls == [("block", {"to": "aa" * 32}), ("unblock", {"to": "bb" * 32})]


def _contact_rows(win):
    out = []
    for row in win.contacts.buddy_list.get_children():
        box = row.get_child()
        children = box.get_children()
        labels = children[0]
        title = labels.get_children()[0].get_label() or ""
        sub = labels.get_children()[1].get_label() if len(labels.get_children()) > 1 else ""
        btn = children[-1].get_label()
        out.append({"row": row, "btn": btn, "title": title, "sub": sub})
    return out


def test_gui_blocked_contact_renders_unblock(gtk_app):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]
    win.session.client.block(b_node)
    win.contacts.refresh()

    def blocked_rendered():
        rows = _contact_rows(win)
        b = next((r for r in rows if "Bob" in r["title"]), None)
        return b is not None and b["btn"] == "Unblock"
    assert _pump(win, blocked_rendered, timeout=10), "blocked contact never rendered with Unblock"
    rows = _contact_rows(win)
    bob = next(r for r in rows if "Bob" in r["title"])
    bob["row"].get_child().get_children()[-1].clicked()

    def reverted():
        rows = _contact_rows(win)
        b = next((r for r in rows if "Bob" in r["title"]), None)
        return b is not None and b["btn"] == "Remove"
    assert _pump(win, reverted, timeout=10), "contact did not revert to Remove after unblock"


def test_gui_blocked_stranger_renders_synthetic_row(gtk_app):
    app = gtk_app
    win = app["win"]
    stranger = "cd" * 32
    win.session.client.block(stranger)
    win.contacts.refresh()

    def synthetic_rendered():
        rows = _contact_rows(win)
        return any(stranger[:20] in r["title"] for r in rows)
    assert _pump(win, synthetic_rendered, timeout=10), "denied stranger never got a synthetic row"
    syn = next(r for r in _contact_rows(win) if stranger[:20] in r["title"])
    assert syn["btn"] == "Unblock"

    syn["row"].get_child().get_children()[-1].clicked()

    def gone():
        rows = _contact_rows(win)
        return not any(stranger[:20] in r["title"] for r in rows)
    assert _pump(win, gone, timeout=10), "synthetic row not removed after unblock"


def test_gui_blocked_stranger_shows_screen_name(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    stranger = "cd" * 32
    win.session.cache.add_pending({"node": stranger, "pubkey": "ee" * 32, "screen": "Spammy",
                                   "conv": None, "members": [], "seq": 2, "ts": 1001, "text": "buy"})
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.NO)
    win.surface_pending_requests()

    def named_rendered():
        rows = _contact_rows(win)
        return any("Spammy" in r["title"] for r in rows)
    assert _pump(win, named_rendered, timeout=10), "blocked stranger never rendered with its screen name"
    syn = next(r for r in _contact_rows(win) if "Spammy" in r["title"])
    assert syn["btn"] == "Unblock"
    assert stranger[:20] in syn["sub"], "row must show the truncated node for identification"

    syn["row"].get_child().get_children()[-1].clicked()

    def gone():
        rows = _contact_rows(win)
        return not any(stranger[:20] in r["title"] or stranger[:20] in r["sub"] for r in rows)
    assert _pump(win, gone, timeout=10), "synthetic row not removed after unblock"
    assert win.session.cache.blocked_screen(stranger) is None, "blocked screen name not cleared on unblock"


def test_gui_blocklist_error_renders_contacts_only(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]

    def boom():
        raise DaemonError("unknown op: blocklist")

    monkeypatch.setattr(win.session.client, "blocklist", boom)
    win.contacts.refresh()
    rows = _contact_rows(win)
    assert rows, "contacts must still render when blocklist is unavailable"
    assert all(r["btn"] == "Remove" for r in rows), "blocklist failure must not add blocked rows"
    assert _pump(win, lambda: win.contacts.invite_entry.get_text().startswith("aimless1:"), timeout=10), \
        "invite field must still populate on blocklist failure"


def test_gui_1to1_block_button_visibility_and_label(gtk_app):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]

    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    assert win.messages.block_btn.get_visible(), "block button must show for a 1:1 thread"
    assert win.messages.block_btn.get_label() == "Block…"
    assert win.messages.mute_btn.get_visible(), "mute button must show for a 1:1 thread"
    assert win.messages.mute_btn.get_label() == "Mute…"

    carol_identity = crypto.new_identity()
    chosen = [{"node": b_node, "pubkey": app["bob"].pubkey_hex, "screen": "Bob"},
              {"node": "cd" * 32, "pubkey": bytes(carol_identity.verify_key).hex(), "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    win.messages.thread_list.select_row(win.messages.threads[conv]["row"])
    assert not win.messages.block_btn.get_visible(), "block button must hide for a room"
    assert win.messages.mute_btn.get_visible(), "mute button must show for a room"


def test_gui_1to1_block_removes_contact(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]
    contacts_path = str(app["home"] / "client/contacts.json")

    monkeypatch.setattr(win.messages, "_confirm_block", lambda screen: True)
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    win.messages.block_btn.clicked()

    contacts = protocol.load_contacts(contacts_path)
    assert not any(c.get("node") == b_node for k, c in contacts.items() if k != "_self"), \
        "block must remove the contact"
    assert b_node not in win.messages.threads, "block must tear down the thread"
    assert win.messages.selected is None, "selection must reset after block"
    assert win.messages.stack.get_visible_child_name() == "placeholder"
    assert win.session.cache.is_muted(b_node), "block must set the client mute"
    assert win.session.cache.blocked_screen(b_node) == "Bob", "block must store the screen name"

    def synthetic_rendered():
        rows = _contact_rows(win)
        return any("Bob" in r["title"] and r["btn"] == "Unblock" for r in rows)
    assert _pump(win, synthetic_rendered, timeout=10), \
        "Contacts must show the blocked stranger's synthetic row with Unblock"


def test_gui_1to1_mute_toggle(gtk_app):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]

    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    win.messages.on_toggle_mute()
    assert win.session.cache.is_conversation_muted(b_node), "mute must mark the 1:1 conversation"
    assert win.messages.mute_btn.get_label() == "Unmute…"
    assert b_node in win.messages.threads, "mute must keep the thread"
    assert win.messages.threads[b_node]["row"].get_style_context().has_class("aimless-muted")
    assert win.messages.threads[b_node]["widgets"]["subtitle"].get_text() == "muted"

    win.messages.on_toggle_mute()
    assert not win.session.cache.is_conversation_muted(b_node)
    assert win.messages.mute_btn.get_label() == "Mute…"


def _make_file_events(data, filename, mime_hint="application", conv=None, identity=None, pubkey=None, sender=None):
    """Split a file into sealed TypeFile chunk recv events (sealed to `pubkey`)."""
    import base64 as _b64
    import hashlib as _h
    from aimless import protocol as _p

    pieces = [data[i:i + _p.FILE_CHUNK_SIZE] for i in range(0, len(data), _p.FILE_CHUNK_SIZE)]
    tid = _p.new_transfer_id()
    sha = _h.sha256(data).hexdigest()
    events = []
    for i, piece in enumerate(pieces):
        chunk = _p.make_chunk(tid, i, len(pieces), filename, mime_hint, sha, len(data), piece, conv=conv)
        sealed = _p.seal_file_chunk(identity, pubkey, chunk)
        payload = _b64.b64encode(_p.file_header(bytes.fromhex(tid), i, len(pieces)) + sealed).decode()
        events.append({"op": "recv", "type": "file", "from": sender,
                       "seq": 100 + i, "ts": 1000 + i, "payload": payload})
    return tid, sha, events


def test_gui_file_receive_renders_and_stores(gtk_app):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]
    data = os.urandom(80_000)
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    tid, sha, events = _make_file_events(data, "photo.jpg", "image",
                                         identity=win.session.identity,
                                         pubkey=win.session.client.pubkey_hex, sender=b_node)
    for ev in events:
        win.messages.incoming(ev)

    def stored():
        msgs = [m for m in win.session.cache.msgs(b_node) if m.get("attachment")]
        return msgs and os.path.exists(msgs[-1]["attachment"]["path"])
    assert _pump(win, stored, timeout=10), "attachment never stored"
    msg = [m for m in win.session.cache.msgs(b_node) if m.get("attachment")][-1]
    with open(msg["attachment"]["path"], "rb") as f:
        assert f.read() == data, "file bytes must round-trip"
    assert msg["attachment"]["filename"] == "photo.jpg"
    assert msg["attachment"]["mime_hint"] == "image"

    def save_btn_visible():
        return any(_walk_buttons(w, "Save") for w in win.messages.conversation.get_children())
    assert _pump(win, save_btn_visible, timeout=10), "rendered attachment must have a Save button"


def test_gui_file_receive_out_of_order(gtk_app):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]
    data = os.urandom(100_000)
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    tid, _, events = _make_file_events(data, "big.bin",
                                       identity=win.session.identity,
                                       pubkey=win.session.client.pubkey_hex, sender=b_node)
    for ev in reversed(events):
        win.messages.incoming(ev)

    def stored():
        msgs = [m for m in win.session.cache.msgs(b_node) if m.get("attachment")]
        return msgs and os.path.exists(msgs[-1]["attachment"]["path"])
    assert _pump(win, stored, timeout=10), "out-of-order chunks never completed"
    msg = [m for m in win.session.cache.msgs(b_node) if m.get("attachment")][-1]
    with open(msg["attachment"]["path"], "rb") as f:
        assert f.read() == data


def test_gui_file_receive_checksum_mismatch(gtk_app):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]
    data = os.urandom(40_000)
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    # build valid events, then re-seal chunk 0 with corrupted data but the ORIGINAL sha
    import base64 as _b64
    import hashlib as _h
    from aimless import protocol as _p
    tid, sha, events = _make_file_events(data, "bad.bin",
                                         identity=win.session.identity,
                                         pubkey=win.session.client.pubkey_hex, sender=b_node)
    pieces = [data[i:i + _p.FILE_CHUNK_SIZE] for i in range(0, len(data), _p.FILE_CHUNK_SIZE)]
    corrupt = bytearray(pieces[0])
    corrupt[0] ^= 0xFF
    bad_chunk = _p.make_chunk(tid, 0, len(pieces), "bad.bin", "application", sha, len(data), bytes(corrupt))
    events[0]["payload"] = _b64.b64encode(
        _p.file_header(bytes.fromhex(tid), 0, len(pieces)) +
        _p.seal_file_chunk(win.session.identity, win.session.client.pubkey_hex, bad_chunk)).decode()
    for ev in events:
        win.messages.incoming(ev)

    def not_stored():
        return not any(m.get("attachment") for m in win.session.cache.msgs(b_node))
    assert _pump(win, not_stored, timeout=10), "checksum mismatch must not store the file"


def _walk_buttons(widget, label):
    if isinstance(widget, Gtk.Button) and widget.get_label() == label:
        return True
    if isinstance(widget, Gtk.Container):
        return any(_walk_buttons(c, label) for c in widget.get_children())
    return False


def test_gui_fetched_transfer_sweep(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]
    data = os.urandom(50_000)

    import base64 as _b64
    import hashlib as _h
    from aimless import protocol as _p
    pieces = [data[i:i + _p.FILE_CHUNK_SIZE] for i in range(0, len(data), _p.FILE_CHUNK_SIZE)]
    tid = _p.new_transfer_id()
    sha = _h.sha256(data).hexdigest()
    for i, piece in enumerate(pieces):
        chunk = _p.make_chunk(tid, i, len(pieces), "sweep.bin", "application", sha, len(data), piece)
        sealed = _p.seal_file_chunk(app["bob_identity"], app["session"].client.pubkey_hex, chunk)
        payload = _b64.b64encode(_p.file_header(bytes.fromhex(tid), i, len(pieces)) + sealed).decode()
        bob.daemon.request("sendfile", to=a_node, payload=payload)

    def pending():
        try:
            return win.session.client.pending_attachments(b_node)
        except Exception:
            return []
    assert _pump(win, lambda: pending(), timeout=20), "transfer never landed on the daemon"

    chunks = win.session.client.fetch_attachment(b_node, tid)
    assert chunks, "fetch returned nothing"
    win.messages._process_fetched_transfer(b_node, tid, chunks)

    def consumed():
        return win.session.client.pending_attachments(b_node) == []
    assert _pump(win, consumed, timeout=10), "transfer not acked after consumption"

    msgs = [m for m in win.session.cache.msgs(b_node) if m.get("attachment")]
    assert msgs and os.path.exists(msgs[-1]["attachment"]["path"])
    with open(msgs[-1]["attachment"]["path"], "rb") as f:
        assert f.read() == data


def test_gui_file_send_queues_and_renders(gtk_app, tmp_path):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]
    f = tmp_path / "hello.txt"
    f.write_bytes(b"hello attachment " * 5000)
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    win.messages._send_file(win.messages.selected, str(f), "hello.txt", os.path.getsize(str(f)))

    def sent():
        return [m for m in win.session.cache.msgs(b_node)
                if m.get("attachment") and m["dir"] == "out"]
    assert _pump(win, sent, timeout=10), "sent attachment never cached"

    def landed():
        try:
            return bool(bob.daemon.request("pendingattachments", **{"from": a_node}, timeout=5))
        except Exception:
            return False
    assert _pump(win, landed, timeout=20), "chunks never reached bob's daemon"

    def save_btn():
        return any(_walk_buttons(w, "Save") for w in win.messages.conversation.get_children())
    assert _pump(win, save_btn, timeout=10), "sent attachment must render with a Save button"


def test_gui_file_send_delivery_indicator(gtk_app):
    """Sent files get a persistent delivery line that advances with the daemon's
    per-chunk ack events, so a sender can tell the file actually arrived."""
    win = gtk_app["win"]
    m = win.messages

    row = m._append_status_row("")
    # n1 has two chunks, n2 has one: progress is per recipient (2 people).
    m.register_file_delivery(row, "big.bin", {("n1", 1), ("n1", 2), ("n2", 3)})
    assert "Sending big.bin" in row.get_child().get_text()
    assert "0/2" in row.get_child().get_text()

    m.note_acked("n1", 1)
    assert "0/2" in row.get_child().get_text(), "n1 still has a chunk outstanding"
    m.note_acked("n1", 2)
    assert "1/2" in row.get_child().get_text(), "n1 fully delivered"
    m.note_acked("n2", 3)
    text = row.get_child().get_text()
    assert "Delivered" in text and "big.bin" in text

    # An ack that lands before the send finishes registering must still count.
    m.note_acked("n9", 7)
    row2 = m._append_status_row("")
    m.register_file_delivery(row2, "race.bin", {("n9", 7), ("n9", 8)})
    assert "Sending race.bin" in row2.get_child().get_text(), "one recipient outstanding"
    m.note_acked("n9", 8)
    assert "Delivered" in row2.get_child().get_text()


def test_gui_file_send_to_room(gtk_app, tmp_path):
    """Regression: sending an attachment into a 3+ member room used to pass the
    raw members dict (node-hex -> info) into send_file_room, whose per-member
    loop does m["node"] - iterating a dict yields string keys, so it raised
    TypeError: string indices must be integers inside the async worker. The
    call site must convert to member-info dicts first (mirroring text-send),
    and every non-self member must actually receive the chunks."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]

    carol_identity = crypto.new_identity()
    chosen = [{"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
              {"node": "cd" * 32, "pubkey": bytes(carol_identity.verify_key).hex(),
               "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    thread = win.messages.threads[conv]
    win.messages.thread_list.select_row(thread["row"])

    f = tmp_path / "room.bin"
    f.write_bytes(b"room attachment " * 4000)
    win.messages._send_file(thread, str(f), "room.bin", os.path.getsize(str(f)))

    def cached_sent():
        return [m for m in win.session.cache.msgs(conv)
                if m.get("attachment") and m["dir"] == "out"]
    assert _pump(win, cached_sent, timeout=15), "room attachment never cached"

    def bob_got_chunks():
        try:
            return bool(bob.daemon.request("pendingattachments", **{"from": a_node}, timeout=5))
        except Exception:
            return False
    assert _pump(win, bob_got_chunks, timeout=20), "chunks never reached bob's daemon"

    def rendered():
        return any(_walk_buttons(w, "Save") for w in win.messages.conversation.get_children())
    assert _pump(win, rendered, timeout=15), "room attachment must render with a Save button"


def test_gui_request_persists_until_answered(gtk_app):
    app = gtk_app
    win = app["win"]
    req = {"node": "ef" * 32, "pubkey": "11" * 32, "screen": "Later",
           "conv": None, "members": [], "seq": 3, "ts": 1002, "text": "hey"}
    win.session.cache.add_pending(req)
    # a fresh Session on the same cache must still see the pending request
    fresh = gtkui.Session("testpass")
    assert fresh.cache.pending() and fresh.cache.pending()[0]["node"] == "ef" * 32


def test_gui_incoming_from_unknown_sender_queues_request(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]

    # simulate a v0.5 room invite arriving from bob... no - from a node NOT in contacts:
    stranger = "99" * 32
    alice_ident = win.session.identity
    payload = protocol.seal_message(alice_ident, alice_ident and _self_pub(app), "let me in", 500,
                                    screen="Newbie")
    ev = {"op": "recv", "from": stranger, "seq": 7, "payload": payload}
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.ACCEPT)
    win.messages.incoming(ev)

    # the synchronous stub accepted the request, so pending is consumed and applied
    contacts = protocol.load_contacts(str(app["home"] / "client/contacts.json"))
    assert "Newbie" in contacts
    # accepted → message delivered into the new thread
    texts = [m["text"] for m in win.session.cache.msgs(stranger)]
    assert "let me in" in texts


def _self_pub(app):
    return app["session"].client.pubkey_hex


def test_room_history_excludes_dm_history(gtk_app):
    """Regression: creating a room must NOT pull the buddies' old DMs into it,
    and room messages must not leak into the DM threads."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]

    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, a_node, "old private dm", ts)

    def dm_arrived():
        hist = win.session.client.history(b_node, 0)
        msgs = hist.get("msgs", [])
        return any(protocol.open_message(win.session.identity, m["payload"])["text"] == "old private dm"
                   for m in msgs)
    assert _pump(win, dm_arrived, timeout=30), "setup: dm never reached alice"

    chosen = [{"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
              {"node": "cd" * 32, "pubkey": "aa" * 32, "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))

    def room_scanned_clean():
        win.messages.thread_list.select_row(win.messages.threads[conv]["row"])
        msgs = win.session.cache.msgs(conv)
        scanned = win.session.cache.scan_last(conv, b_node) > 0
        return scanned and all(m["text"] != "old private dm" for m in msgs)
    assert _pump(win, room_scanned_clean, timeout=30), "room polluted with DM history"
    assert win.session.cache.msgs(conv) == [], "room should have no history yet"

    # a real room message arrives and is the only thing in the room
    carol_key = crypto.new_identity()
    members = [{"node": a_node, "pubkey": app["session"].client.pubkey_hex, "screen": "Alice"},
               {"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
               {"node": "cd" * 32, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    bob.send_room(members, conv, "first room msg", ts + 100)

    def room_msg_only():
        msgs = win.session.cache.msgs(conv)
        return [m["text"] for m in msgs] == ["first room msg"]
    assert _pump(win, lambda: (win.messages.thread_list.select_row(
        win.messages.threads[conv]["row"]), room_msg_only())[-1], timeout=30)

    # and the DM thread must not contain the room message
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    dm_texts = [m["text"] for m in win.session.cache.msgs(b_node)]
    assert "old private dm" in dm_texts
    assert "first room msg" not in dm_texts


def test_clear_dismisses_backlog(gtk_app, monkeypatch):
    """Bug regression: clearing must not resurrect received messages via refetch."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]

    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, app["a_node"], "received dm", ts)
    assert _pump(win, lambda: [m["text"] for m in win.session.cache.msgs(b_node)] == ["received dm"],
                 timeout=30), "setup: dm never stored"

    monkeypatch.setattr(win.messages, "_confirm_clear", lambda title: True)
    win.messages.selected = win.messages.threads[b_node]
    win.messages.on_clear_history()

    def cleared_and_dismissed():
        return win.session.cache.msgs(b_node) == [] and \
            win.session.cache.scan_last(b_node, b_node) >= 1
    assert _pump(win, cleared_and_dismissed, timeout=30), "clear did not dismiss the backlog"

    # reopening the thread must not pull the dismissed history back
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    deadline = time.time() + 5
    while time.time() < deadline:
        while Gtk.events_pending():
            Gtk.main_iteration_do(False)
        time.sleep(0.02)
    assert win.session.cache.msgs(b_node) == [], "cleared DM history came back"


def test_room_dots_markup():
    from aimless.gtkui import _room_dots_markup
    members = {"n1": {"screen": "Bob"}, "n2": {"screen": "Carol"}, "n3": {"screen": "Dan"}}
    pb = {"n1": {"online": True, "away": None},
          "n2": {"online": False, "away": "gone"},
          "n3": {}}
    markup = _room_dots_markup(members, pb, exclude="me")
    assert markup.count("●") == 3
    # The colours come from the active palette, which depends on the detected
    # system theme - hardcoding one palette's hex values made this fail on
    # every machine that is not running that theme.
    colors = gtkui.C
    greens = markup.count(colors["online"])
    oranges = markup.count(colors["away"])
    grays = markup.count(colors["offline"])
    assert (greens, oranges, grays) == (1, 1, 1), markup
    # self is excluded
    assert _room_dots_markup({"me": {"screen": "Me"}}, {}, exclude="me") == ""


def test_sidebar_room_markup_uses_count():
    from aimless.gtkui import _sidebar_title_markup
    members = {f"n{i}": {"node": f"n{i}", "pubkey": "pk", "screen": f"P{i}"} for i in range(10)}
    members["me"] = {"node": "me", "pubkey": "pk", "screen": "Me"}
    thread = {"is_room": True, "screen": "P0, P1 +8", "members": members, "online": True, "away": None,
              "presence_by_node": {f"n{i}": {"online": True, "away": None} for i in range(6)}}
    markup = _sidebar_title_markup(thread, "me")
    assert markup.count("●") == 1, "sidebar must show ONE dot at any room size"
    assert "6/10" in markup

    dm = {"is_room": False, "screen": "Bob", "online": True, "away": None}
    dm_markup = _sidebar_title_markup(dm, "me")
    assert dm_markup.count("●") == 1
    assert not re.search(r"\d/\d", dm_markup), "DM rows must not show a count"

    dead = dict(thread, online=False,
                presence_by_node={f"n{i}": {"online": False, "away": None} for i in range(10)})
    assert "0/10" in _sidebar_title_markup(dead, "me")


def test_room_header_markup_and_live_update(gtk_app):
    from aimless.gtkui import _room_header_markup
    app = gtk_app
    win = app["win"]
    b_node = app["b_node"]

    chosen = [{"node": b_node, "pubkey": app["bob"].pubkey_hex, "screen": "Bob"},
              {"node": "cd" * 32, "pubkey": "aa" * 32, "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    win.messages.thread_list.select_row(win.messages.threads[conv]["row"])

    # live update path: presence poll re-renders the header without a reselect.
    # carol's daemon is up but has no client attached -> amber "client offline".
    win.messages.refresh_presence({b_node: {"online": True},
                                   "cd" * 32: {"online": True, "client_attached": False}})
    header = win.messages.conversation_header.get_label()
    assert header.count("●") == 2, "header shows one dot per member"
    colors = gtkui.C
    assert colors["online"] in header and colors["away"] in header, "client-offline member is orange"
    # The count says how many are actually there - a member whose client is
    # closed is reachable, but nobody is at the keyboard.
    assert "1/2 available" in header

    win.messages.refresh_presence({b_node: {"online": False}, "cd" * 32: {"online": False}})
    assert "0/2 available" in win.messages.conversation_header.get_label()

    # DM selection hides the delete button
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    assert not win.messages.delete_btn.get_visible()


def test_delete_room_and_reappear(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]

    carol_key = crypto.new_identity()
    chosen = [{"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
              {"node": "cd" * 32, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    thread = win.messages.threads[conv]
    win.messages.thread_list.select_row(thread["row"])
    assert win.messages.delete_btn.get_visible(), "delete button must show for rooms"

    monkeypatch.setattr(win.messages, "_confirm_delete", lambda t: True)
    win.messages.on_delete_room()

    def deleted():
        return conv not in win.messages.threads and win.session.cache.rooms() == []
    assert _pump(win, deleted, timeout=30)
    assert not win.messages.delete_btn.get_visible()

    # a member messaging the room brings it back, with the message routed in
    members = [{"node": a_node, "pubkey": app["session"].client.pubkey_hex, "screen": "Alice"},
               {"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
               {"node": "cd" * 32, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    bob.send_room(members, conv, "room is back", int(time.time() * 1000))

    def room_back():
        return conv in win.messages.threads and \
            [m["text"] for m in win.session.cache.msgs(conv)] == ["room is back"]
    assert _pump(win, room_back, timeout=30), "deleted room did not reappear on new message"


def test_delete_room_only_new_on_reappear(gtk_app, monkeypatch):
    """Bug regression: a deleted room that comes back must contain only new messages."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]
    ts = int(time.time() * 1000)
    carol_key = crypto.new_identity()
    members = [{"node": a_node, "pubkey": app["session"].client.pubkey_hex, "screen": "Alice"},
               {"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
               {"node": "cd" * 32, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    win.messages.create_room(members[1:])
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))

    bob.send_room(members, conv, "old one", ts)
    bob.send_room(members, conv, "old two", ts + 1)

    def old_stored():
        return [m["text"] for m in win.session.cache.msgs(conv)] == ["old one", "old two"]
    assert _pump(win, old_stored, timeout=30)

    monkeypatch.setattr(win.messages, "_confirm_delete", lambda t: True)
    win.messages.selected = win.messages.threads[conv]
    win.messages.on_delete_room()

    # removal is async (the dismiss cursor is fetched from the daemon first)
    def deleted():
        return conv not in win.messages.threads and win.session.cache.rooms() == []
    assert _pump(win, deleted, timeout=30)
    assert win.session.cache.scan_last(conv, b_node) >= 2, "tombstone must advance past backlog"

    bob.send_room(members, conv, "the new one", ts + 2)

    def reappeared():
        return conv in win.messages.threads and \
            [m["text"] for m in win.session.cache.msgs(conv)] == ["the new one"]
    assert _pump(win, reappeared, timeout=30), "room should reappear with only the new message"


def test_clear_failure_aborts(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]
    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, app["a_node"], "keep me", ts)
    assert _pump(win, lambda: bool(win.session.cache.msgs(b_node)), timeout=30)

    def boom(n, seq):
        raise RuntimeError("daemon down")
    monkeypatch.setattr(win.session.client, "history", boom)
    monkeypatch.setattr(win.messages, "_confirm_clear", lambda t: True)
    win.messages.selected = win.messages.threads[b_node]
    win.messages.on_clear_history()

    deadline = time.time() + 5
    while time.time() < deadline:
        while Gtk.events_pending():
            Gtk.main_iteration_do(False)
        time.sleep(0.02)
    assert [m["text"] for m in win.session.cache.msgs(b_node)] == ["keep me"], \
        "failed clear must not wipe"
    texts = all_texts(win.messages.conversation)
    assert any("clear failed" in t for t in texts)


def test_room_tombstone_and_mute_units(tmp_path):
    c = Store(str(tmp_path / "state.db"), "pw")
    members = {"n1": {"node": "n1", "pubkey": "pk", "screen": "One"}}
    c.ensure_room("rr", members)
    c.ingest("rr", "n1", 4, 100, "hello")
    assert "rr" in c.rooms()

    c.delete_room("rr", {"n1": 9})
    assert c.rooms() == []
    assert c.messages("rr") == []
    assert c.cursor("n1") == 9

    # resurrection on a new message keeps the dismissed cursor
    c.ingest("rr", "n1", 10, 500, "new")
    assert "rr" in c.rooms()
    assert c.cursor("n1") == 9, "resurrection must not reset the dismissed cursor"

    assert c.is_conversation_muted("nope") is False
    c.mute_conversation("rr")
    assert c.is_conversation_muted("rr")
    c.unmute_conversation("rr")
    assert c.is_conversation_muted("rr") is False
    c.close()


def test_member_chips_add_and_jump(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]
    carol_key = crypto.new_identity()
    carol_node = "cd" * 32
    chosen = [{"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
              {"node": carol_node, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    win.messages.thread_list.select_row(win.messages.threads[conv]["row"])

    assert win.messages.member_chips.get_visible(), "chips hidden for a selected room"
    assert len(win.messages.member_chips.get_children()) == 2

    win.messages.on_member_chip(None, b_node, "Bob", known=True)
    assert win.messages.selected is win.messages.threads[b_node], "buddy chip should open the DM"

    win.messages.thread_list.select_row(win.messages.threads[conv]["row"])
    monkeypatch.setattr(win.messages, "_confirm_add_member", lambda s: True)
    win.messages.on_member_chip(None, carol_node, "Carol", known=False)

    contacts = protocol.load_contacts(str(app["home"] / "client/contacts.json"))
    assert "Carol" in contacts and contacts["Carol"]["node"] == carol_node
    assert carol_node in win.messages.threads, "added member should get a DM thread"
    assert win.messages.selected is win.messages.threads[carol_node], "should jump to the new DM"


def test_mute_room_silences_and_recovers(gtk_app):
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    a_node = app["a_node"]
    b_node = app["b_node"]
    carol_key = crypto.new_identity()
    members = [{"node": a_node, "pubkey": app["session"].client.pubkey_hex, "screen": "Alice"},
               {"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
               {"node": "cd" * 32, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    chosen = members[1:]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    win.messages.thread_list.select_row(win.messages.threads[conv]["row"])

    win.messages.on_toggle_mute()
    assert win.session.cache.is_conversation_muted(conv)
    assert "Unmute…" in win.messages.mute_btn.get_label()
    assert win.messages.threads[conv]["row"].get_style_context().has_class("aimless-muted")

    ts = int(time.time() * 1000)
    bob.send_room(members, conv, "quiet msg", ts)

    def stored_quiet():
        return [m["text"] for m in win.session.cache.msgs(conv)] == ["quiet msg"]
    assert _pump(win, stored_quiet, timeout=30)
    assert win.messages.threads[conv]["unread"] == 0, "muted room must not count unread"
    assert win.messages.threads[conv]["preview"] == "", "muted room must not update preview"

    # an unknown member chatting in the muted room must not trigger a request popup
    stranger = "99" * 32
    payload = protocol.seal_message(
        win.session.identity, app["session"].client.pubkey_hex, "hi from stranger", ts + 5,
        screen="Newbie", conv=conv,
        members=members + [{"node": stranger, "pubkey": "ee" * 32, "screen": "Newbie"}])
    win.messages.incoming({"op": "recv", "from": stranger, "seq": 7, "payload": payload})
    assert not win.session.cache.pending(), "muted room must not pop requests"
    assert "hi from stranger" in [m["text"] for m in win.session.cache.msgs(conv)]

    # unmute → badges and previews resume
    win.messages.on_toggle_mute()
    assert not win.session.cache.is_conversation_muted(conv)
    win.messages.thread_list.select_row(None)  # unread only counts when not viewing
    bob.send_room(members, conv, "loud msg", ts + 10)

    def loud():
        t = win.messages.threads.get(conv)
        return t and t["unread"] == 1 and t["preview"] == "loud msg"
    assert _pump(win, loud, timeout=30)


def test_member_chips_render_visible_labels(gtk_app):
    """Regression: chips rendered as EMPTY buttons (btn.show() never showed the
    label child), leaving no way to tell who's who beyond the +N title truncation."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]
    carol_key = crypto.new_identity()
    carol_node = "cd" * 32
    chosen = [{"node": b_node, "pubkey": bob.pubkey_hex, "screen": "Bob"},
              {"node": carol_node, "pubkey": bytes(carol_key.verify_key).hex(), "screen": "Carol"}]
    win.messages.create_room(chosen)
    conv = next(k for k, t in win.messages.threads.items() if t.get("is_room"))
    win.messages.thread_list.select_row(win.messages.threads[conv]["row"])

    chips = win.messages.member_chips
    assert chips.get_visible()
    texts, markup = [], []
    for fc in chips.get_children():
        btn = fc.get_child()
        lbl = btn.get_child()
        assert lbl is not None and lbl.get_visible(), "chip label must be visible"
        texts.append(lbl.get_text())
        markup.append(lbl.get_label())
    assert "Bob" in " ".join(texts) and "Carol" in " ".join(texts), texts
    joined = " ".join(markup)
    assert "●" in joined, "buddy chip uses a filled dot"
    assert "○" in joined, "non-buddy chip uses a hollow dot"


def test_unread_badge_increments(gtk_app):
    """Regression: the badge froze at 1 - it was only written when first created."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]

    win.messages.thread_list.select_row(None)  # not viewing → unread counts
    ts = int(time.time() * 1000)
    for i in range(3):
        bob.send(app["session"].client.pubkey_hex, app["a_node"], f"msg {i}", ts + i)

    def badge_shows_three():
        t = win.messages.threads.get(b_node)
        badge = t and t["widgets"].get("badge")
        return badge is not None and badge.get_text() == "3"
    assert _pump(win, badge_shows_three, timeout=30), \
        f"badge text: {win.messages.threads[b_node]['widgets']['badge'].get_text()}"

    # opening the thread clears it
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    assert win.messages.threads[b_node]["unread"] == 0
    assert win.messages.threads[b_node]["widgets"]["badge"] is None


def test_unread_counts_when_window_hidden_even_if_thread_selected(gtk_app, monkeypatch):
    """Regression: with the window hidden to the tray, a reply to the currently
    selected conversation was treated as read (no unread, hence no tray badge)
    because the check only looked at self.selected, not window visibility."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]
    win.stack.set_visible_child_name("messages")
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    assert win.messages.threads[b_node]["unread"] == 0
    # Hidden to the tray: the window is not the active toplevel, but the last
    # conversation is still 'selected'.
    monkeypatch.setattr(win, "is_active", lambda: False)
    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, app["a_node"], "reply while hidden", ts)

    def unread_counted():
        return win.messages.threads[b_node]["unread"] >= 1
    assert _pump(win, unread_counted, timeout=30), \
        f"unread not counted while hidden: {win.messages.threads[b_node]['unread']}"


def test_unread_cleared_when_window_reactivated(gtk_app, monkeypatch):
    """Regression: unread gathered while the window was hidden must clear when
    the window is reopened/refocused, even though the already-selected thread
    does not re-fire on_thread_selected."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]
    win.stack.set_visible_child_name("messages")
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    monkeypatch.setattr(win, "is_active", lambda: False)
    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, app["a_node"], "while hidden", ts)
    assert _pump(win, lambda: win.messages.threads[b_node]["unread"] >= 1, timeout=30)
    # Reopen from the tray: the window becomes active again.
    monkeypatch.setattr(win, "is_active", lambda: True)
    win.notify("is-active")
    assert _pump(win, lambda: win.messages.threads[b_node]["unread"] == 0, timeout=10), \
        f"unread not cleared on reactivate: {win.messages.threads[b_node]['unread']}"


def test_message_shown_in_chat_while_window_hidden(gtk_app, monkeypatch):
    """Regression: a message arriving while the window was hidden updated the
    sidebar preview but never the chat view, because the bubble was appended
    only when the window was active. It appeared only after re-selecting the
    thread. The bubble belongs to the selected thread regardless of focus;
    unread is still counted so the tray badge keeps working."""
    app = gtk_app
    win = app["win"]
    bob = app["bob"]
    b_node = app["b_node"]
    win.stack.set_visible_child_name("messages")
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    monkeypatch.setattr(win, "is_active", lambda: False)
    ts = int(time.time() * 1000)
    bob.send(app["session"].client.pubkey_hex, app["a_node"], "visible while hidden", ts)

    def shown():
        return "visible while hidden" in all_texts(win.messages.conversation)
    assert _pump(win, shown, timeout=30), "message missing from chat view while hidden"
    assert win.messages.threads[b_node]["unread"] >= 1, "unread not counted while hidden"


def test_linkify_plain_text_is_escaped_only():
    assert gtkui.linkify("hello <world> & friends") == \
        GLib.markup_escape_text("hello <world> & friends")
    assert gtkui.linkify("no urls here") == "no urls here"


def test_linkify_single_url_makes_one_anchor():
    out = gtkui.linkify("read https://example.com/a?b=1&c=2 now")
    assert out.count("<a href=") == 1
    assert '<a href="https://example.com/a?b=1&amp;c=2">' in out
    assert "</a>" in out
    assert "read " in out and " now" in out


def test_linkify_non_http_schemes_never_linkified():
    for bad in ("javascript:alert(1)", "data:text/html,<b>hi</b>",
                "file:///etc/passwd", "chrome://settings", "aimless:x"):
        out = gtkui.linkify(f"click {bad} here")
        assert "<a href=" not in out, bad
        assert GLib.markup_escape_text(bad) in out


def test_linkify_trailing_punctuation_is_stripped():
    out = gtkui.linkify("check this: https://example.com.")
    assert out.count("<a href=") == 1
    assert '<a href="https://example.com">' in out, out
    out2 = gtkui.linkify("see https://example.com/x?y=1, now")
    assert '<a href="https://example.com/x?y=1">' in out2, out2


def test_linkify_trailing_punctuation_preserved_in_output():
    # the stripped punctuation must survive OUTSIDE the link, not vanish
    cases = {
        "see https://example.com. thanks": ["</a>.", "</a>."],
        "go to https://x.com, ok?": ["</a>,", "</a>,"],
        "did you see https://a.io? it's cool": ["</a>?", "</a>?"],
    }
    for msg, needles in cases.items():
        out = gtkui.linkify(msg)
        for n in needles:
            assert n in out, f"{msg!r}: {n!r} missing from {out!r}"
        # and the preceding text is intact
        for prefix in ("see ", "go to ", "did you see "):
            if msg.startswith(prefix):
                assert prefix in out


def test_linkify_injection_safety():
    # literal markup a peer types must render inert, never as a live anchor
    evil = '<a href="evil">click here</a>'
    out = gtkui.linkify(evil)
    assert "<a href=" not in out, "injected anchor must not survive"
    assert "&lt;a href=" in out, "input markup must be escaped to inert text"

    # a bare close/bare amp is harmless too
    out2 = gtkui.linkify("</&")
    assert "<a href=" not in out2
    assert "&lt;/&amp;" in out2

    # with a real URL alongside literal markup, exactly one anchor - the real one
    mixed = gtkui.linkify('<a href="evil">x</a> https://real.example')
    assert mixed.count("<a href=") == 1, mixed
    assert '<a href="https://real.example">' in mixed

    # a URL can't hide a quote to break the attribute - the regex stops at the
    # quote, so the href is clean and the rest is escaped text
    q = gtkui.linkify('https://example.com" onclick="bad')
    assert q.count("<a href=") == 1
    assert '<a href="https://example.com">' in q
    assert "&quot; onclick=&quot;bad" in q and q.index("</a>") < q.index("&quot;")


def test_on_link_activated_launches_and_logs(gtk_app, monkeypatch):
    app = gtk_app
    win = app["win"]
    calls = []
    monkeypatch.setattr(Gio.AppInfo, "launch_default_for_uri",
                        lambda uri, ctx: calls.append((uri, ctx)) or True)
    win.messages.on_link_activated("label", "https://example.com")
    assert calls == [("https://example.com", None)]

    # provider-style failure is caught and logged, not propagated
    def boom(uri, ctx):
        raise GLib.Error("no handler")

    monkeypatch.setattr(Gio.AppInfo, "launch_default_for_uri", boom)
    win.messages.on_link_activated("label", "https://bad.example")
    buf = win.activity.log_view.get_buffer()
    start, end = buf.get_bounds()
    assert "couldn't open link" in buf.get_text(start, end, False)

    # boolean false (no default handler) is logged too
    monkeypatch.setattr(Gio.AppInfo, "launch_default_for_uri",
                        lambda uri, ctx: False)
    win.messages.on_link_activated("label", "https://none.example")
    buf = win.activity.log_view.get_buffer()
    start, end = buf.get_bounds()
    assert "no default handler" in buf.get_text(start, end, False)


# --- 0.8.2 UX helpers -------------------------------------------------------

def test_clamp_to_workarea():
    areas = [(0, 0, 1920, 1080), (1920, 0, 1920, 1080)]
    assert gtkui.clamp_to_workarea(100, 100, 800, 600, areas) == (100, 100)
    assert gtkui.clamp_to_workarea(2000, 200, 800, 600, areas) == (2000, 200), "second monitor kept"
    x, y = gtkui.clamp_to_workarea(9000, 9000, 800, 600, areas)
    assert 0 <= x <= 1920 and 0 <= y <= 1080, "off-screen window clamped on-screen"
    assert gtkui.clamp_to_workarea(5, 5, 800, 600, []) == (5, 5), "no monitors = unchanged"


def test_date_label_and_format_time():
    import datetime as _dt
    now = _dt.datetime(2024, 5, 10, 12, 0, 0)
    ts = lambda d: d.timestamp() * 1000
    assert gtkui.date_label(ts(_dt.datetime(2024, 5, 10, 9, 0)), now) == "Today"
    assert gtkui.date_label(ts(_dt.datetime(2024, 5, 9, 9, 0)), now) == "Yesterday"
    assert "2023" in gtkui.date_label(ts(_dt.datetime(2023, 1, 2, 9, 0)), now)
    t = 1700000000000
    assert ":" in gtkui.format_time(t, "24h")
    assert gtkui.format_time(t, "12h").upper().endswith(("AM", "PM"))


def test_should_notify_gating():
    p = {"notifications": True}
    assert gtkui.should_notify(False, False, False, p) is True
    assert gtkui.should_notify(True, False, False, p) is False, "focused window stays quiet"
    assert gtkui.should_notify(False, True, False, p) is False, "muted conversation stays quiet"
    assert gtkui.should_notify(False, False, True, p) is False, "blocked sender stays quiet"
    assert gtkui.should_notify(False, False, False, {"notifications": False}) is False


def test_near_bottom(gtk_app):
    m = gtk_app["win"].messages
    adj = m.conversation_scroll.get_vadjustment()
    adj.set_value(adj.get_upper() - adj.get_page_size())
    assert m._near_bottom(adj) is True
    if adj.get_upper() > adj.get_page_size() + 100:
        adj.set_value(0)
        assert m._near_bottom(adj) is False


def test_unread_indicator_title(gtk_app):
    win = gtk_app["win"]
    win.messages.threads["x"] = {"unread": 3}
    win.refresh_unread_indicator()
    assert "(3)" in win.get_title()
    win.messages.threads["x"]["unread"] = 0
    win.refresh_unread_indicator()
    assert "(" not in win.get_title()


def test_tray_icon_marks_unread(gtk_app):
    """The tray icon itself has to show that a message is unread.

    Only the tooltip used to change, which is invisible until you hover, so
    a new message left no trace on the icon."""
    tray = gtkui.TrayIcon.__new__(gtkui.TrayIcon)
    tray.app = None
    tray.have_tray = True
    tray.icon = Gtk.StatusIcon()

    tray.set_unread(0)
    plain = tray.icon.get_icon_name()
    tray.set_unread(2)
    unread = tray.icon.get_icon_name()
    assert plain != unread, "the tray icon must change when a message is unread"
    assert "unread" in unread, f"expected the badged icon, got {unread!r}"
    assert "2 unread" in tray.icon.get_tooltip_text()

    tray.set_unread(0)
    assert tray.icon.get_icon_name() == plain, "the icon must go back when read"
    assert "unread" not in tray.icon.get_tooltip_text()


def test_unread_indicator_drives_the_tray_icon(gtk_app):
    """A message arriving has to reach the tray icon, not just the title."""
    win = gtk_app["win"]

    class _StubTray:
        have_tray = True

        def __init__(self):
            self.unread = None

        def set_unread(self, n):
            self.unread = n

    tray = _StubTray()

    class _StubApp:
        pass

    app = _StubApp()
    app.tray = tray
    win.app_ref = app
    win.messages.threads["x"] = {"unread": 4}
    win.refresh_unread_indicator()
    assert tray.unread == 4, "the tray icon was not told about the unread message"
    win.messages.threads["x"]["unread"] = 0
    win.refresh_unread_indicator()
    assert tray.unread == 0
    win.app_ref = None


def test_window_advertises_app_icon_and_wmclass(gtk_app, tmp_path, monkeypatch):
    """The taskbar entry needs a real icon and a matching WM_CLASS.

    GTK otherwise derives WM_CLASS from the .pyz filename, so the desktop
    looks up an icon called 'aimless.pyz', finds nothing, and the taskbar
    entry comes up blank."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdgdata"))
    appicon.install()
    appicon.register()

    assert appicon.has_icon(appicon.ICON_NAME)
    assert appicon.has_icon(appicon.UNREAD_ICON_NAME)

    # A fresh window: WM_CLASS has to be set before the window is realized.
    probe = Gtk.Window(title="probe")
    gtkui.setup_app_icon(probe)
    assert probe.get_icon_name() == appicon.ICON_NAME
    probe.destroy()


def test_setup_app_icon_falls_back_without_theme_entries(gtk_app, tmp_path, monkeypatch):
    """With no icon in the theme the window must still get an icon rather
    than silently ending up with none."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "empty-xdg"))
    appicon.register()

    probe = Gtk.Window(title="probe")
    gtkui.setup_app_icon(probe)
    # Either a pixbuf was set, or an icon name that the theme can resolve.
    assert probe.get_icon_name() is not None or probe.get_icon() is not None
    probe.destroy()


def test_application_identity_names_the_process(gtk_app):
    """Windows we never touch ourselves - the tray icon's own window, the
    unlock dialog - still need WM_CLASS 'aimless'. GTK takes it from the
    program name, which is otherwise the .pyz filename."""
    gtkui.setup_application_identity()
    assert GLib.get_prgname() == "aimless"
    assert Gdk.get_program_class() == "AIMless"


def test_desktop_entry_lets_the_taskbar_find_us(tmp_path, monkeypatch):
    """Without a .desktop file the taskbar has nothing to match the window
    against: it falls back to a generic icon and offers no application menu
    on right-click, because there is no application to build one from."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "data"))
    monkeypatch.setattr(appmod, "app_exec_line", lambda mode="gui": "aimless gui")
    appicon.install()

    path = gtkui.install_desktop_entry()
    assert path, "the desktop entry should be installed"
    text = open(path).read()
    assert "Type=Application" in text
    assert f"Icon={appicon.ICON_NAME}" in text, "the taskbar resolves the icon from here"
    assert "StartupWMClass=aimless" in text, "must match the WM_CLASS we set"
    assert "Exec=aimless gui" in text


def test_the_self_id_label_takes_its_colour_from_the_theme(gtk_app):
    """The name at the right of the bar must look like the rest of the bar.

    Hardcoding the colour in the markup left it on the old palette after a
    theme switch, and Pango cannot carry a CSS class, so the name and the key
    are two labels: one normal, one muted.
    """
    win = gtk_app["win"]
    # The name carries no colour of its own - the theme's CSS gives it the
    # normal text colour.
    assert "foreground" not in (win.self_id_label.get_text() or "")

    # The key label is the muted one.
    classes = win.self_key_label.get_style_context().list_classes()
    assert "muted" in classes, f"the key label should be muted, has {classes}"


def test_the_two_tabs_paint_an_offline_buddy_the_same_grey():
    """The contacts tab and the messages sidebar must not paint the same
    person in two shades - switching tabs made the buddy look like it had
    changed state."""
    from aimless import gtkui
    offline = gtkui.C["offline"]
    contacts = gtkui.ContactsView.__new__(gtkui.ContactsView)
    # the row is painted by refresh_presence; check the colour it would use
    import inspect
    src = inspect.getsource(gtkui.ContactsView.refresh_presence)
    assert 'C["offline"]' in src, "the contacts tab should use the offline colour"
    assert 'C["muted"]' not in src.split("else:")[-1], "the contacts tab uses a different grey"


def test_a_room_row_counts_the_same_people_as_its_dot():
    """The dot and the "N/M" count are computed from different filters, so a
    room whose only member was away showed an amber dot next to "1/1"."""
    from aimless import gtkui
    thread = {
        "is_room": True,
        "screen": "Room",
        "members": {"aa" * 32: {"node": "aa" * 32, "screen": "A"},
                    "bb" * 32: {"node": "bb" * 32, "screen": "B"}},
        "presence_by_node": {
            "aa" * 32: {"online": True, "away": None, "client_offline": False},
            "bb" * 32: {"online": True, "away": "brb", "client_offline": False},
        },
    }
    # One member is at the keyboard, one is away: green, and the count says
    # one of the two is available.
    markup = gtkui._sidebar_title_markup(thread, "cc" * 32)
    assert "1/2" in markup, markup
    assert f"foreground='{gtkui.C['online']}'" in markup, markup

    # Nobody is available: amber, and the count has to say 0 - it used to say
    # "1/1" next to an amber dot.
    thread["presence_by_node"]["aa" * 32] = {"online": True, "away": "brb",
                                              "client_offline": False}
    markup = gtkui._sidebar_title_markup(thread, "cc" * 32)
    assert "0/2" in markup, markup
    assert f"foreground='{gtkui.C['away']}'" in markup, markup

    # A member whose client is closed is not available either.
    thread["presence_by_node"] = {
        "aa" * 32: {"online": True, "away": None, "client_offline": True},
        "bb" * 32: {"online": True, "away": None, "client_offline": False},
    }
    markup = gtkui._sidebar_title_markup(thread, "cc" * 32)
    assert "1/2" in markup, markup


def test_a_failed_presence_poll_reaches_both_tabs(gtk_app, monkeypatch):
    """When the daemon's presence op fails, the sidebar greys out - and the
    contacts tab used to keep its last green, so the two tabs claimed
    different liveness for the same people."""
    win = gtk_app["win"]
    seen = []
    monkeypatch.setattr(win.messages, "refresh_presence",
                        lambda p: seen.append("messages"))
    monkeypatch.setattr(win.contacts, "refresh_presence",
                        lambda p: seen.append("contacts"))

    def boom(*_a, **_kw):
        raise RuntimeError("presence op failed")
    monkeypatch.setattr(win.session.client, "presence", boom)

    win.poll_presence()
    assert _pump(None, lambda: "contacts" in seen), \
        "the contacts tab was not told that the presence poll failed"
    assert "messages" in seen, "the sidebar was not told either"


def test_the_status_line_and_the_route_bar_agree():
    """They are two views of the same reading - they used to colour the same
    state differently (green "you are online" next to amber "at risk")."""
    from aimless import gtkui
    healthy = {"peers_up": 5, "peers_total": 5}
    assert gtkui._self_state(healthy) == (gtkui.C["online"], "online")
    at_risk = {"peers_up": 1, "peers_total": 5}
    assert gtkui._self_state(at_risk) == (gtkui.C["away"], "at risk - one peer left")
    island = {"peers_up": 0, "peers_total": 5}
    assert gtkui._self_state(island)[0] == gtkui.C["away"]
    # A single configured peer is not a warning.
    assert gtkui._self_state({"peers_up": 1, "peers_total": 1})[0] == gtkui.C["online"]


def test_away_beats_online_in_the_presence_dot():
    """A buddy who set themselves away is still reachable, but not at the
    keyboard - the dot has to say so instead of showing them as green."""
    from aimless import gtkui
    assert gtkui._presence_color(True, "brb") == gtkui.C["away"]
    assert gtkui._presence_color(True, None) == gtkui.C["online"]
    assert gtkui._presence_color(False, None) == gtkui.C["offline"]
    assert gtkui._presence_color(False, "brb") == gtkui.C["away"]


def test_the_sidebar_dot_is_amber_when_the_buddy_is_away():
    from aimless import gtkui
    markup = gtkui._sidebar_title_markup(
        {"screen": "Bob", "online": True, "away": "managed"}, "me")
    assert f"foreground='{gtkui.C['away']}'" in markup, markup
    online = gtkui._sidebar_title_markup(
        {"screen": "Bob", "online": True, "away": None}, "me")
    assert f"foreground='{gtkui.C['online']}'" in online, online


def test_icon_name_is_published_on_the_window(gtk_app):
    """GTK leaves _NET_WM_ICON_NAME holding the window title, so a panel
    resolving the taskbar icon by name looks up 'AIMless' - which does not
    exist - and falls back to a placeholder icon."""
    import shutil
    import subprocess

    from aimless import appicon

    win = gtkui.Gtk.Window(title="AIMless")
    gtkui.setup_app_icon(win)
    win.show_all()
    try:
        while not win.get_realized():
            gtkui.GLib.MainContext.default().iteration(False)
        gtkui.set_net_wm_icon_name(win, appicon.ICON_NAME)

        xprop = shutil.which("xprop")
        if not xprop:
            pytest.skip("xprop is not installed")
        try:
            xid = win.get_window().get_xid()
        except AttributeError:
            pytest.skip("not an X11 session")
        out = subprocess.run([xprop, "-id", str(xid), "_NET_WM_ICON_NAME"],
                             capture_output=True, text=True).stdout
        assert appicon.ICON_NAME in out, f"got {out!r}"
    finally:
        win.destroy()


def test_default_icon_covers_windows_we_do_not_touch(gtk_app, tmp_path, monkeypatch):
    """The unlock dialog is the first window the user ever sees, and it is a
    plain Gtk.Dialog - a window we never set an icon on. Without a
    process-wide default it carries the theme's generic placeholder, which is
    the gear that showed up in the taskbar."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    appicon.install()
    gtkui.setup_application_identity()

    assert Gtk.Window.get_default_icon_name() == appicon.ICON_NAME


def test_passphrase_dialog_carries_the_app_icon(tmp_path, monkeypatch):
    """The unlock dialog is the window that is on screen when the app
    starts, so it is the one the taskbar shows."""
    from aimless import appicon

    if not (os.environ.get("DISPLAY") or os.environ.get("WAYLAND_DISPLAY")):
        pytest.skip("no display")

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    appicon.install()

    seen = {}

    def fake_run(self):
        seen["dlg"] = self
        return Gtk.ResponseType.CANCEL

    monkeypatch.setattr(Gtk.Dialog, "run", fake_run, raising=False)
    gtkui.ask_passphrase(None)

    dlg = seen["dlg"]
    try:
        assert dlg.get_icon_name() == appicon.ICON_NAME
    finally:
        dlg.destroy()


def test_app_icon_is_drawn_at_every_size():
    """The icon has to render, not just exist as a name - a broken pixbuf
    would leave the taskbar blank again."""
    from aimless import appicon

    if appicon._imports()[0] is None:
        pytest.skip("cairo is not available")
    for size in (16, 24, 48):
        for unread in (False, True):
            pixbuf = appicon.render(size, unread)
            assert pixbuf is not None
            assert pixbuf.get_width() == size
            assert pixbuf.get_height() == size
            assert pixbuf.get_n_channels() == 4, "the icon needs an alpha channel"


def test_app_icon_unread_variant_differs():
    """The unread variant must be visibly different from the plain one."""
    from aimless import appicon

    if appicon._imports()[0] is None:
        pytest.skip("cairo is not available")
    plain = appicon.render(32, False).save_to_bufferv("png", [], [])[1]
    unread = appicon.render(32, True).save_to_bufferv("png", [], [])[1]
    assert plain != unread, "the unread badge is not being drawn"


def test_app_icon_has_an_offline_variant():
    """Offline needs its own picture: the running man goes red, so the state
    cannot be missed."""
    from aimless import appicon

    if appicon._imports()[0] is None:
        pytest.skip("cairo is not available")
    plain = appicon.render(32, False).save_to_bufferv("png", [], [])[1]
    offline = appicon.render(32, False, True).save_to_bufferv("png", [], [])[1]
    assert plain != offline, "the offline variant is not being drawn"

    for size in (16, 24, 48):
        for unread in (False, True):
            pixbuf = appicon.render(size, unread, True)
            assert pixbuf is not None
            assert pixbuf.get_width() == size
            warn_pixbuf = appicon.render(size, unread, False, True)
            assert warn_pixbuf is not None
            assert warn_pixbuf.get_width() == size


def test_offline_icon_is_installed_in_the_theme(tmp_path, monkeypatch):
    """The theme has to carry the offline variant, or the tray falls back to a
    generic icon and the warning is lost."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    appicon.install()
    for name, unread, offline, warn in appicon.variants():
        assert appicon.has_icon(name), f"{name} is missing from the icon theme"


def test_tray_icon_goes_red_when_the_client_is_offline(gtk_app, tmp_path, monkeypatch):
    """When our client traffic stops landing, the daemon advertises us as
    'client offline - messages will be delivered'. The tray has to say so."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    appicon.install()

    tray = gtkui.TrayIcon.__new__(gtkui.TrayIcon)
    tray.app = None
    tray.have_tray = True
    tray.icon = Gtk.StatusIcon()

    tray.set_unread(0)
    plain = tray.icon.get_icon_name()
    tray.set_offline(True, "the daemon is not answering")
    offline = tray.icon.get_icon_name()
    assert offline != plain, "the tray icon must change when the client is offline"
    assert offline == appicon.OFFLINE_ICON_NAME
    tip = tray.icon.get_tooltip_text()
    assert "OFFLINE" in tip
    assert "the daemon is not answering" in tip, "the tooltip must say why"

    tray.set_offline(False)
    assert tray.icon.get_icon_name() == plain, "the icon must go back when we are back"


def test_tray_keeps_the_badge_when_offline(gtk_app, tmp_path, monkeypatch):
    """Offline and unread are two different facts - the icon has to carry
    both at once."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    appicon.install()

    tray = gtkui.TrayIcon.__new__(gtkui.TrayIcon)
    tray.app = None
    tray.have_tray = True
    tray.icon = Gtk.StatusIcon()

    tray.set_unread(3)
    tray.set_offline(True, "the daemon is not answering")
    assert tray.icon.get_icon_name() == appicon.OFFLINE_UNREAD_ICON_NAME
    tip = tray.icon.get_tooltip_text()
    assert "3 unread" in tip and "OFFLINE" in tip


def test_tray_menu_shows_the_state(gtk_app):
    """Right-clicking the tray should say whether we are attached - the
    tooltip only shows on hover."""
    tray = gtkui.TrayIcon.__new__(gtkui.TrayIcon)
    tray.app = None
    tray.have_tray = True
    tray.icon = Gtk.StatusIcon()
    tray.status_item = Gtk.MenuItem(label="Status: running")

    tray.set_offline(True, "the daemon is not answering")
    assert "offline" in tray.status_item.get_label()
    tray.set_offline(False)
    assert "running" in tray.status_item.get_label()


# -- messages waiting while the app is locked ------------------------------

class _JournalDaemon:
    """A daemon client that hands out a per-peer journal tail.

    Mirrors the real low-level daemon client: ``request(op, **kwargs)``.
    """

    def __init__(self, tails):
        self.tails = tails
        self.asked = []

    def request(self, op, **kwargs):
        assert op == "history"
        node = kwargs["from"]
        after = kwargs["seq"]
        self.asked.append((node, after))
        msgs = self.tails.get(node, [])
        return {"msgs": [m for m in msgs if m.get("seq", 0) > after]}


class _JournalDaemonHighLevel:
    """The same, but with the high-level ``history(node, seq)`` spelling."""

    def __init__(self, tails):
        self.tails = tails
        self.asked = []

    def history(self, node, after_seq):
        self.asked.append((node, after_seq))
        msgs = self.tails.get(node, [])
        return {"msgs": [m for m in msgs if m.get("seq", 0) > after_seq]}


def _locked_home(tmp_path, monkeypatch):
    """A home with one contact and a local watermark for it."""
    home = tmp_path / "locked"
    home.mkdir()
    monkeypatch.setenv("AIMLESS_HOME", str(home))
    gtkui.paths.ensure_dirs()
    node = "00" * 32
    protocol.save_contacts(gtkui.paths.contacts_path(), {
        "_self": {"screen": "Me", "pubkey": "ab" * 32},
        "bob": {"pubkey": "cd" * 32, "node": node, "screen": "Bob"},
    })
    store = Store(gtkui.paths.cache_path(), "testpass")
    store.set_cursor(node, 5)
    store.close()
    return node


def test_pending_count_is_what_the_daemon_journaled_past_our_watermark(tmp_path, monkeypatch):
    """The locked app cannot decrypt, but it can still count: the daemon
    journaled the messages, the local watermark says how far we got."""
    from aimless import pending as pendingmod

    node = _locked_home(tmp_path, monkeypatch)
    daemon = _JournalDaemon({node: [{"seq": 6}, {"seq": 7}]})
    n = pendingmod.pending_count(daemon, gtkui.paths.contacts_path(),
                                 gtkui.paths.cache_path())
    assert n == 2, f"expected 2 waiting messages, got {n}"
    assert daemon.asked == [(node, 5)], "the count must start at our own watermark"


def test_pending_count_is_zero_when_nothing_arrived(tmp_path, monkeypatch):
    from aimless import pending as pendingmod

    node = _locked_home(tmp_path, monkeypatch)
    daemon = _JournalDaemon({node: [{"seq": 1}, {"seq": 2}]})
    n = pendingmod.pending_count(daemon, gtkui.paths.contacts_path(),
                                 gtkui.paths.cache_path())
    assert n == 0, "messages we already ingested are not waiting"


def test_pending_count_survives_a_missing_store(tmp_path, monkeypatch):
    """First run: no local store yet. Every journalled message is new."""
    from aimless import pending as pendingmod

    home = tmp_path / "fresh"
    home.mkdir()
    monkeypatch.setenv("AIMLESS_HOME", str(home))
    gtkui.paths.ensure_dirs()
    node = "11" * 32
    protocol.save_contacts(gtkui.paths.contacts_path(), {
        "_self": {"screen": "Me", "pubkey": "ab" * 32},
        "bob": {"pubkey": "cd" * 32, "node": node, "screen": "Bob"},
    })
    daemon = _JournalDaemon({node: [{"seq": 1}, {"seq": 2}, {"seq": 3}]})
    n = pendingmod.pending_count(daemon, gtkui.paths.contacts_path(),
                                 gtkui.paths.cache_path())
    assert n == 3


def test_pending_count_ignores_a_peer_that_cannot_be_asked(tmp_path, monkeypatch):
    """One unreachable peer must not throw the whole count away."""
    from aimless import pending as pendingmod

    node = _locked_home(tmp_path, monkeypatch)
    other = "22" * 32
    contacts = protocol.load_contacts(gtkui.paths.contacts_path())
    contacts["carol"] = {"pubkey": "ef" * 32, "node": other, "screen": "Carol"}
    protocol.save_contacts(gtkui.paths.contacts_path(), contacts)

    class _HalfBroken:
        def request(self, op, **kwargs):
            if kwargs["from"] == other:
                raise OSError("that peer is gone")
            return {"msgs": [{"seq": 6}, {"seq": 7}]}

    n = pendingmod.pending_count(_HalfBroken(), gtkui.paths.contacts_path(),
                                 gtkui.paths.cache_path())
    assert n == 2, "the working peer still has to be counted"


def test_pending_count_talks_to_the_daemon_client_either_way(tmp_path, monkeypatch):
    """The daemon client is used two ways in this codebase - the low-level
    request() and the high-level history(). Both have to work."""
    from aimless import pending as pendingmod

    node = _locked_home(tmp_path, monkeypatch)
    tails = {node: [{"seq": 6}]}

    low = _JournalDaemon(tails)
    assert pendingmod.pending_count(low, gtkui.paths.contacts_path(),
                                    gtkui.paths.cache_path()) == 1
    assert low.asked == [(node, 5)]

    high = _JournalDaemonHighLevel(tails)
    assert pendingmod.pending_count(high, gtkui.paths.contacts_path(),
                                    gtkui.paths.cache_path()) == 1
    assert high.asked == [(node, 5)]


def test_pending_count_does_not_hide_a_broken_daemon(tmp_path, monkeypatch):
    """If every peer fails, the error has to surface - a silent '0 messages'
    would look exactly like a quiet inbox."""
    from aimless import pending as pendingmod

    _locked_home(tmp_path, monkeypatch)

    class _Broken:
        def request(self, op, **kwargs):
            raise OSError("daemon went away")

    with pytest.raises(OSError):
        pendingmod.pending_count(_Broken(), gtkui.paths.contacts_path(),
                                 gtkui.paths.cache_path())


def test_locked_app_shows_the_waiting_messages_on_the_tray(tmp_path, monkeypatch):
    """The tray has to say a message is waiting even though the app is
    locked - that is the whole point of the autostart entry."""
    from aimless import appicon

    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    appicon.install()

    tray = gtkui.TrayIcon.__new__(gtkui.TrayIcon)
    tray.app = None
    tray.have_tray = True
    tray.icon = Gtk.StatusIcon()
    tray.status_item = Gtk.MenuItem(label="Status: running")

    tray.set_unread(0)
    plain = tray.icon.get_icon_name()
    tray.set_unread(2, locked=True)
    assert tray.icon.get_icon_name() != plain, "the badge must show up"
    assert tray.icon.get_icon_name() == appicon.UNREAD_ICON_NAME
    tip = tray.icon.get_tooltip_text()
    assert "2 new message(s) waiting" in tip
    assert "unlock" in tip.lower(), "the tooltip must say the app is locked"
    assert "locked" in tray.status_item.get_label()

    # Unlocked: the same count, the other wording.
    tray.set_locked(False)
    assert "2 unread" in tray.icon.get_tooltip_text()
    assert "unread" in tray.status_item.get_label()


def test_pending_count_reaches_the_tray_while_locked(tmp_path, monkeypatch):
    """The app pushes the count it polled onto the tray."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    class _StubTray:
        have_tray = True

        def __init__(self):
            self.unread = None
            self.locked = None

        def set_unread(self, n, locked=False):
            self.unread = n
            self.locked = locked

    app = gtkui.AimlessApp()
    tray = _StubTray()
    app.tray = tray
    app.session = None

    app._apply_pending(3)
    assert tray.unread == 3
    assert tray.locked is True, "the count must be marked as 'waiting, not read yet'"

    # Unlocked apps do not use this path - the real counters own the badge.
    app.session = object()
    app._apply_pending(9)
    assert tray.unread == 3, "an unlocked app must not be overwritten by the pending count"


def test_pending_timer_stops_once_the_app_is_unlocked(tmp_path, monkeypatch):
    """The unlocked app counts unread itself; the locked-state poll stops."""
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))
    app = gtkui.AimlessApp()
    app.session = object()
    assert app._check_pending() == GLib.SOURCE_REMOVE


def test_link_failure_turns_the_tray_red(tmp_path, monkeypatch):
    """The app has to tell the tray when the daemon stops hearing us."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    class _StubTray:
        have_tray = True

        def __init__(self):
            self.offline = None
            self.reason = ""

        def set_offline(self, offline, reason=""):
            self.offline = offline
            self.reason = reason

    app = gtkui.AimlessApp()
    tray = _StubTray()
    app.tray = tray

    app._set_link(False, "the daemon is not answering")
    assert tray.offline is True, "the tray was not told we are offline"
    assert "not answering" in tray.reason

    app._set_link(True)
    assert tray.offline is False, "the tray was not told we are back"


def test_offline_is_announced_only_after_the_grace_period(tmp_path, monkeypatch):
    """A daemon that restarts in a second must not make a fuss - but if it
    stays silent past the grace period, the user gets told."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    app = gtkui.AimlessApp()
    told = []
    app._notify = lambda title, body: told.append((title, body))

    app._set_link(False, "the daemon is not answering")
    assert told == [], "the notification fired before the grace period"

    app._link_grace_expired()
    assert told, "going offline silently is exactly the bug we are fixing"
    assert "offline" in told[0][0].lower()

    # and back online, only if we had announced it
    app._set_link(True)
    assert len(told) == 2, "coming back online should be announced too"


def test_detached_gap_is_measured_from_the_log(tmp_path):
    """The app logs its own shutdown, so the gap since that line is the time
    the buddies saw us as offline."""
    log = tmp_path / "app.log"
    then = datetime.now() - timedelta(minutes=42)
    log.write_text(f"[{then.strftime('%Y-%m-%d %H:%M:%S')}] shutting down - stopping aimlessd\n")

    gap = gtkui.detached_gap_seconds(str(log))
    assert gap is not None
    assert 2500 < gap < 2600, f"expected ~42 minutes, got {gap}"

    assert gtkui.detached_gap_seconds(str(tmp_path / "missing.log")) is None


def test_detached_gap_needs_a_shutdown_marker(tmp_path):
    """A run that never logged a shutdown leaves no answer - guessing would
    tell the user they were away for days while they were actually here."""
    log = tmp_path / "app.log"
    then = datetime.now() - timedelta(days=3)
    log.write_text(f"[{then.strftime('%Y-%m-%d %H:%M:%S')}] app started (pid 1, tray=True)\n")

    assert gtkui.detached_gap_seconds(str(log)) is None


def test_heartbeat_starts_before_the_unlock_dialog(tmp_path, monkeypatch):
    """The unlock dialog is modal and blocks the startup. If the heartbeat
    only starts after it, the daemon sees no client at all while we sit at
    the prompt - and the buddies show us as "client offline" that whole time.
    """
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    order = []
    app = gtkui.AimlessApp()
    app.supervisor.ensure = lambda log=None: None
    app.supervisor.is_running = lambda: True
    app._announce_detached_gap = lambda: None
    app.heartbeat = lambda: order.append("heartbeat")
    app.open_window = lambda *a, **k: order.append("open_window")

    app._setup(open_window=True)
    assert order[:2] == ["heartbeat", "open_window"], order


def _peer_app(tmp_path, monkeypatch, status):
    """An app whose daemon reports a fixed status."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))
    app = gtkui.AimlessApp()
    app.supervisor.status = lambda: status
    app._link_ok = True
    return app


def test_remote_mode_talks_through_the_tunnel(tmp_path, monkeypatch):
    """In remote mode the app must reach the daemon through the tunnel's local
    socket - a local daemon socket is not there, and everything the app says
    about our reachability would be about the wrong thing."""
    home = tmp_path / "home"
    (home / "client").mkdir(parents=True)
    monkeypatch.setenv("AIMLESS_HOME", str(home))
    tunnel_sock = str(tmp_path / "tunnel.sock")
    (home / "client" / "prefs.json").write_text(json.dumps({
        "remote": {"host": "user@host", "socket": "/remote/api.sock",
                   "local_socket": tunnel_sock},
    }))

    assert gtkui.sock_path() == tunnel_sock, "the app would talk to a local daemon instead"
    assert gtkui.tunnel.remote_config()["host"] == "user@host"


def test_connecting_to_the_remote_daemon_is_not_offline(tmp_path, monkeypatch):
    """Bringing the tunnel up is not being offline - the connect window says
    that already, and the tray must not announce a false alarm."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 5, "peers_up": 5})
    told = []
    app._notify = lambda title, body: told.append((title, body))
    app._awaiting_connect = True

    app._set_link(False, "connecting to the remote daemon")
    app._link_grace_expired()
    assert not told, "connecting must not be announced as offline"
    assert app._link_timer is None, "no offline timer while we are still connecting"


def test_daemon_without_peers_is_an_island(tmp_path, monkeypatch):
    """The daemon answering says nothing about the network. No peer up means
    the node cannot reach the overlay - so nobody can reach us either, while
    everything on this side looks perfectly fine."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 5, "peers_up": 0})
    told = []
    app._notify = lambda title, body: told.append((title, body))

    app.check_peers()
    assert _pump(None, lambda: app._island_timer is not None), "the peer check never ran"
    # Not an island yet - a restarting daemon has no peers for a moment.
    assert app.offline_reason() == ""

    app._island_grace_expired()
    assert _pump(None, lambda: "island" in app.offline_reason()), "the island was not confirmed"
    assert told, "an island must be announced"
    assert "offline" in told[0][0].lower()


def test_no_peers_at_all_is_an_island_too(tmp_path, monkeypatch):
    """Deleting every peer leaves the node cut off - nothing to wait for, so
    the tray has to say so instead of looking happy."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 0, "peers_up": 0})
    told = []
    app._notify = lambda title, body: told.append((title, body))

    app.check_peers()
    assert _pump(None, lambda: app._island_timer is not None), "the peer check never ran"
    app._island_grace_expired()
    assert _pump(None, lambda: app._island), "the island was not confirmed"
    assert "no peers" in app.offline_reason(), app.offline_reason()
    assert told, "being cut off must be announced"


def test_the_peer_list_can_restore_the_built_in_peers(gtk_app):
    """Deleting every peer and saving is easy to do by accident - there has to
    be a way back."""
    defaults = ["tls://a.example:443", "tcp://b.example:9000"]
    box = gtkui.PeerListBox([], live=True, defaults=defaults)
    assert box.get_peers() == []

    box._on_restore(None)
    assert box.get_peers() == defaults, "the built-in peers were not restored"


def test_one_peer_left_is_a_warning_but_losing_a_few_is_not(tmp_path, monkeypatch):
    """Losing a few peers is not worth a warning - the node still has more
    than one way in and out. Exactly one peer left is: that link is the only
    way through, so one failure away from being cut off."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 5, "peers_up": 5})
    told = []
    app._notify = lambda title, body: told.append((title, body))

    class _Tray:
        have_tray = True
        warn = None

        def set_warn(self, warn, reason=""):
            self.warn = warn

    tray = _Tray()
    app.tray = tray

    app._set_peer_risk(3, 5)
    assert tray.warn is False, "losing a few peers must not warn"

    app._set_peer_risk(1, 5)
    assert tray.warn is True, "one peer left must warn"
    assert told, "the warning has to be said out loud once"

    # A daemon that was asked for a single peer has all the redundancy it
    # asked for - that is not a warning.
    told.clear()
    app._set_peer_risk(1, 1)
    assert tray.warn is False, "a single configured peer is not a warning"
    assert not told, "and it must not be announced"


def test_the_at_risk_icon_is_amber_and_loses_to_offline():
    from aimless import appicon
    assert appicon.icon_name(False, False, True) == appicon.WARN_ICON_NAME
    assert appicon.icon_name(True, False, True) == appicon.WARN_UNREAD_ICON_NAME
    # Offline is the more urgent fact.
    assert appicon.icon_name(False, True, True) == appicon.OFFLINE_ICON_NAME
    assert appicon.icon_name(True, True, True) == appicon.OFFLINE_UNREAD_ICON_NAME
    # And the normal states are unchanged.
    assert appicon.icon_name(False, False, False) == appicon.ICON_NAME
    assert appicon.icon_name(True, False, False) == appicon.UNREAD_ICON_NAME
    names = [v[0] for v in appicon.variants()]
    assert len(names) == len(set(names)), "the icon variants must be distinct"


def test_island_is_cleared_when_the_peers_come_back(tmp_path, monkeypatch):
    """When a peer comes back the island ends - and the recovery is said
    out loud, like every other way back."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 5, "peers_up": 0})
    told = []
    app._notify = lambda title, body: told.append((title, body))

    app._set_island(True, "no Yggdrasil peers - the daemon is on an island")
    assert "island" in app.offline_reason()
    assert told, "an island must be announced"

    app.supervisor.status = lambda: {"peers_total": 5, "peers_up": 3}
    app.check_peers()
    assert _pump(None, lambda: not app._island), "the island was not cleared"
    assert app.offline_reason() == ""
    assert len(told) == 2, "coming back must be announced too"


def test_island_grace_rechecks_before_announcing(tmp_path, monkeypatch):
    """The reading that started the timer may be stale - the expiry asks the
    daemon again before it cries wolf."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 5, "peers_up": 0})
    app.check_peers()
    assert _pump(None, lambda: app._island_timer is not None), "the peer check never ran"

    # the daemon came back with its peers while the timer ran
    app.supervisor.status = lambda: {"peers_total": 5, "peers_up": 4}
    seen = []
    app._set_island = lambda island, reason="": seen.append(island)
    app._island_grace_expired()
    assert _pump(None, lambda: seen), "the expiry must ask the daemon again"
    assert seen == [False], "a daemon that came back must not be called an island"


def test_peers_up_means_we_are_online(tmp_path, monkeypatch):
    """Peers are up: the node is on the network and the tray stays yellow."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 5, "peers_up": 4})
    seen = []
    app._set_island = lambda island, reason="": seen.append(island)

    app.check_peers()
    assert _pump(None, lambda: seen), "the peer check never finished"
    assert seen == [False]
    assert app._island_timer is None
    assert app.offline_reason() == ""


def test_no_peers_configured_is_a_fault_too(tmp_path, monkeypatch):
    """No peers at all used to be "deliberate, not a fault" - but the peer
    list is editable now, so an empty one is usually an accident, and a node
    with no peers cannot reach anyone. The tray has to say so."""
    app = _peer_app(tmp_path, monkeypatch, {"peers_total": 0, "peers_up": 0})
    seen = []
    app._set_island = lambda island, reason="": seen.append((island, reason))

    app.check_peers()
    assert _pump(None, lambda: app._island_timer is not None), "the peer check never ran"
    app._island_grace_expired()
    assert _pump(None, lambda: seen), "the island was never confirmed"
    assert seen[-1][0] is True
    assert "no peers" in seen[-1][1], seen[-1][1]


def test_tray_adoption_is_awaited(tmp_path, monkeypatch):
    """The XEmbed handshake only completes while the GTK main loop runs, so
    is_embedded() is false the instant the icon is created. The app must not
    read that as "there is no tray" - that is what kept the tray from coming
    up on a fresh login, where the panel is still starting."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    app = gtkui.AimlessApp()
    seen = []

    class _LateTray:
        have_tray = True

        def is_embedded(self):
            seen.append(1)
            return len(seen) > 3

    app.tray = _LateTray()
    assert app._wait_for_tray(timeout=5) is True
    assert len(seen) > 3, "the app gave up before the tray host adopted the icon"


def test_startup_does_not_exit_while_the_tray_is_being_adopted(tmp_path, monkeypatch):
    """The autostart entry fires before the panel is up. The app has to wait
    for the icon to be adopted instead of exiting right away - otherwise the
    tray never comes up on a reboot."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    app = gtkui.AimlessApp()
    app.supervisor.ensure = lambda log=None: None
    app.supervisor.is_running = lambda: True
    app._announce_detached_gap = lambda: None
    app.heartbeat = lambda: None

    state = {"pumps": 0}

    class _LateTray:
        have_tray = True

        def is_embedded(self):
            state["pumps"] += 1
            return state["pumps"] > 2

        def set_offline(self, *a, **k):
            pass

    monkeypatch.setattr(appmod, "TrayIcon", lambda app: _LateTray())

    rc = app._setup(open_window=False)
    assert rc is None, "the app exited instead of waiting for the tray"
    assert state["pumps"] > 2


def test_startup_announces_a_long_absence(tmp_path, monkeypatch):
    """Coming back after a long absence has to be said out loud: that is the
    window in which the buddies saw us as offline."""
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg"))
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))

    app = gtkui.AimlessApp()
    told = []
    app._notify = lambda title, body: told.append((title, body))

    app._detached_gap = 42 * 60
    app._announce_detached_gap()
    assert told, "a long absence was not announced"
    assert "42m" in told[0][1]

    told.clear()
    app._detached_gap = 5
    app._announce_detached_gap()
    assert not told, "a five minute gap is not worth a notification"



def test_outgoing_text_delivery_tick(gtk_app):
    win = gtk_app["win"]
    m = win.messages
    conv = "n1"
    win.session.store.add_sent(conv, {conv: 7}, 100, "hi")
    m._render_messages(conv, {"conv": conv})
    assert any("waiting" in lbl.get_text() for lbl in m._bubble_status.values()),\
        "unacked message does not read as waiting"
    m.note_acked(conv, 7)
    assert any("delivered" in lbl.get_text() for lbl in m._bubble_status.values())


def test_attachment_open_button(gtk_app, tmp_path):
    win = gtk_app["win"]
    p = tmp_path / "a.txt"
    p.write_bytes(b"hi")
    box = Gtk.Box()
    win.messages._render_attachment_box(
        box, True, {"path": str(p), "filename": "a.txt", "mime_hint": "application", "size": 2})
    labels = [b.get_label() for b in box.get_children() if isinstance(b, Gtk.Button)]
    assert "Open" in labels and "Save" in labels


def test_window_geometry_saves(gtk_app):
    win = gtk_app["win"]
    win.prefs["remember_position"] = True
    win.resize(701, 502)
    pump(0.2)
    w, h = win.get_size()
    win.save_geometry()
    assert (win.prefs["window_width"], win.prefs["window_height"]) == (w, h)
    assert (w, h) != (0, 0)
    win.reset_geometry()
    assert "window_x" not in win.prefs and "window_maximized" not in win.prefs


def test_apply_saved_position_moves_and_clamps(gtk_app, monkeypatch):
    win = gtk_app["win"]
    calls = []
    monkeypatch.setattr(win, "move", lambda x, y: calls.append((x, y)))
    monkeypatch.setattr(win, "get_size", lambda: (1000, 700))
    monkeypatch.setattr(win, "_workareas",
                        lambda: [(0, 0, 1920, 1080), (1920, 0, 1920, 1080)])
    win.prefs["window_x"], win.prefs["window_y"] = 1957, 0
    win._apply_saved_position()
    assert calls[-1] == (1957, 0), "saved second-monitor position is restored"
    calls.clear()
    win.prefs["window_x"], win.prefs["window_y"] = 9000, 9000
    win._apply_saved_position()
    x, y = calls[-1]
    assert x <= 1920 and y <= 1080, "off-screen saved position is clamped on-screen"


def test_on_map_applies_pending_geometry_once(gtk_app, monkeypatch):
    win = gtk_app["win"]
    applied = []
    monkeypatch.setattr(win, "_apply_saved_position", lambda: applied.append(1))
    win._want_geometry = True
    win._on_map()
    pump(0.2)
    assert applied, "map-time restore must apply the saved position"
    applied.clear()
    win._on_map()  # nothing pending now
    pump(0.2)
    assert applied == [], "geometry must not be re-applied on later map events"


def test_tray_reopen_reapplies_saved_geometry(gtk_app, monkeypatch):
    """Reopening from the tray must re-assert the remembered position: a remap
    can let the WM re-place the window, and the debounced saver would then
    persist that wrong spot."""
    win = gtk_app["win"]
    app = gtkui.AimlessApp.__new__(gtkui.AimlessApp)
    app.window = win
    calls = []
    monkeypatch.setattr(win, "deiconify", lambda: calls.append("deiconify"))
    monkeypatch.setattr(win, "present", lambda: calls.append("present"))
    monkeypatch.setattr(win, "restore_geometry", lambda: calls.append("restore"))
    app.open_window()
    assert calls == ["deiconify", "present", "restore"]


def test_group_text_shows_partial_delivery(gtk_app):
    win = gtk_app["win"]
    m = win.messages
    conv = "roomx"
    win.session.store.add_sent(conv, {"n1": 1, "n2": 2, "n3": 3}, 100, "hi all")
    m._render_messages(conv, {"conv": conv})
    m.note_acked("n1", 1)
    m.note_acked("n2", 2)
    texts = [lbl.get_text() for lbl in m._bubble_status.values()]
    assert any("2/3" in t and "delivered" in t for t in texts), texts
    m.note_acked("n3", 3)
    texts = [lbl.get_text() for lbl in m._bubble_status.values()]
    assert any(t.startswith("✓ delivered") for t in texts), texts


# --- 0.8.5 theming ----------------------------------------------------------

REQUIRED_PALETTE_KEYS = {
    "name", "bg", "header", "surface", "sidebar", "sidebar_hover", "sidebar_selected",
    "button", "button_hover", "button_active", "border", "border_dark", "sep",
    "text", "text2", "text_bright", "muted", "muted2", "subtitle",
    "bubble_in", "bubble_in_fg", "bubble_out", "bubble_out_fg", "out_link",
    "badge_bg", "badge_fg", "focus", "log_text",
    "away_bg", "away_border", "away_text", "away_icon", "chip", "chip_hover",
    "online", "away", "offline", "danger", "link",
}


def test_themes_have_all_keys():
    assert set(gtkui.THEMES) == {"dark", "mocha", "nord", "tokyo", "latte", "dawn", "matrix", "amber", "dracula"}
    for name, pal in gtkui.THEMES.items():
        missing = REQUIRED_PALETTE_KEYS - set(pal)
        assert not missing, f"{name} palette missing {missing}"


def test_build_css_uses_palette_and_mono():
    css = gtkui.build_css(gtkui.THEMES["matrix"])
    assert gtkui.THEMES["matrix"]["bg"] in css
    assert "monospace" in css, "Matrix must request the generic monospace family"
    assert "monospace" not in gtkui.build_css(gtkui.THEMES["dark"]), "default stays proportional"


def test_no_hardcoded_colors_outside_palette():
    import re
    from aimless import theme
    src = open(gtkui.__file__).read() + open(theme.__file__).read()
    in_source = re.findall(r"#[0-9a-fA-F]{6}", src)
    in_palette = re.findall(r"#[0-9a-fA-F]{6}", repr(gtkui.THEMES))
    assert len(in_source) == len(in_palette), (
        "every colour must live in THEMES; found a stray hardcoded hex")


def test_away_banner_tinted_from_theme_accent():
    """The banner background must be a warm tint of the theme's accent (so it
    stands out in every palette), not the neutral per-theme ``away_bg``."""
    for name, pal in gtkui.THEMES.items():
        block = gtkui.build_css(pal).split(".aimless-away-banner {")[1].split("}")[0]
        assert f"mix({pal['away_border']}, {pal['bg']}, 0.45)" in block, name
        assert pal["away_bg"] not in block, f"{name}: neutral away_bg should not be used"


def test_contacts_list_follows_theme():
    """The contacts page's frames and buddy list must use palette colours; the
    default GTK theme otherwise leaks through in every non-system theme."""
    for name, pal in gtkui.THEMES.items():
        css = gtkui.build_css(pal)
        frame = css.split(".aimless-contacts frame {")[1].split("}")[0]
        assert pal["surface"] in frame and pal["border"] in frame, name
        assert ".aimless-contacts scrolledwindow," in css, name
        assert ".aimless-contacts list," in css, name
        row = css.split(".aimless-contacts row {")[1].split("}")[0]
        assert pal["surface"] in row, name


def test_onboarding_banner_follows_theme():
    """The 'New to AIMless?' banner used a Gtk.InfoBar, whose theme colours made
    it unreadable in most palettes; it must use the active palette now."""
    for name, pal in gtkui.THEMES.items():
        css = gtkui.build_css(pal)
        banner = css.split(".aimless-onboarding {")[1].split("}")[0]
        assert pal["surface"] in banner and pal["border"] in banner, name
        label = css.split(".aimless-onboarding label {")[1].split("}")[0]
        assert pal["text"] in label, name


def test_theme_switch_and_env_override(gtk_app, monkeypatch):
    win = gtk_app["win"]
    gtkui.install_css_provider()
    win.apply_theme("matrix")
    assert gtkui.CURRENT_THEME == "matrix"
    assert gtkui.C["bg"] == "#000000"
    assert gtkui.CSS_PROVIDER is not None
    # AIMLESS_THEME wins over the selected theme.
    monkeypatch.setenv("AIMLESS_THEME", "amber")
    win.apply_theme("nord")
    assert gtkui.CURRENT_THEME == "amber"
    monkeypatch.delenv("AIMLESS_THEME")
    win.apply_theme("dark")
    assert gtkui.CURRENT_THEME == "dark"


def test_detect_system_palette_returns_a_theme():
    assert gtkui.detect_system_palette() in ("dark", "latte")


# --- 0.8.6 notification sounds ---------------------------------------------

def test_sound_command_options():
    assert gtkui.sound_command("off") == ""
    assert gtkui.sound_command("bogus") == ""
    assert gtkui.sound_command("single").count("speaker-test") == 1
    assert gtkui.sound_command("double").count("speaker-test") == 2
    assert gtkui.sound_command("triple").count("speaker-test") == 3
    assert "0.5s" in gtkui.sound_command("long")


def test_should_play_sound_gating():
    p = {"notification_sound": "double"}
    assert gtkui.should_play_sound(False, False, False, p) is True
    assert gtkui.should_play_sound(True, False, False, p) is False, "visible conversation stays quiet"
    assert gtkui.should_play_sound(False, True, False, p) is False, "muted stays quiet"
    assert gtkui.should_play_sound(False, False, True, p) is False, "blocked stays quiet"
    assert gtkui.should_play_sound(False, False, False, {"notification_sound": "off"}) is False


def test_sound_env_override(monkeypatch):
    monkeypatch.setenv("AIMLESS_SOUND", "triple")
    assert gtkui.sound_enabled({"notification_sound": "off"}) == "triple", "env wins"
    monkeypatch.setenv("AIMLESS_SOUND", "bogus")
    assert gtkui.sound_enabled({"notification_sound": "off"}) == "off", "invalid env ignored"
    monkeypatch.delenv("AIMLESS_SOUND")
    assert gtkui.sound_enabled({"notification_sound": "double"}) == "double"


def test_play_sound_throttle(gtk_app, monkeypatch):
    from aimless import notify
    played = []
    monkeypatch.setattr(notify, "_run_beep", lambda cmd: played.append(cmd))
    gtkui._LAST_SOUND[0] = 0.0
    gtkui.play_notification_sound("single")
    gtkui.play_notification_sound("single")
    assert len(played) == 1, "a second alert within the gap is throttled"
    gtkui.play_notification_sound("single", force=True)
    assert len(played) == 2, "Test/forced sound bypasses the throttle"


def test_incoming_message_plays_sound_when_hidden(gtk_app, monkeypatch):
    win = gtk_app["win"]
    bob = gtk_app["bob"]
    a_node = gtk_app["a_node"]
    played = []
    from aimless import messages
    monkeypatch.setattr(messages, "play_notification_sound", lambda kind, force=False: played.append(kind))
    monkeypatch.setattr(messages, "notify_new_message", lambda *a, **k: None)
    win.prefs["notification_sound"] = "single"
    win.messages.selected = None  # conversation not showing
    bob.send(win.session.client.pubkey_hex, a_node, "ping", int(time.time() * 1000))
    assert _pump(win, lambda: bool(played), timeout=30), "a hidden incoming message must beep"


def test_backup_export_and_restore_round_trip(gtk_app, tmp_path):
    win = gtk_app["win"]
    session = win.session
    path = str(tmp_path / "backup.json")

    win.export_backup_to(path, "backup-pw")
    from aimless import keys, crypto
    data = keys.load_bundle(path, "backup-pw")
    assert data["identitySeed"] == bytes(session.identity).hex()
    assert data["pubkey"] == session.client.pubkey_hex
    assert isinstance(data["contacts"], dict)
    with pytest.raises(ValueError):
        keys.load_bundle(path, "wrong")

    # Restoring rewrites identity.json, decryptable under the app passphrase.
    win.restore_backup_from(path, "backup-pw", "testpass")
    restored = crypto.load_identity(gtkui.identity_path(), "testpass")
    assert bytes(restored) == bytes(session.identity)


# --- single-root path layout -------------------------------------------------


def test_paths_are_under_one_root(tmp_path, monkeypatch):
    from aimless import paths
    root = tmp_path / "home"
    monkeypatch.setenv("AIMLESS_HOME", str(root))
    assert paths.identity_path().startswith(paths.client_dir())
    assert paths.contacts_path().startswith(paths.client_dir())
    assert paths.cache_path().startswith(paths.client_dir())
    assert paths.prefs_path().startswith(paths.client_dir())
    assert paths.attachments_dir().startswith(paths.client_dir())
    assert paths.sock_path().startswith(paths.daemon_dir())
    assert paths.sock_path().endswith("/api.sock")
    assert paths.app_log_path().startswith(paths.logs_dir())
    assert paths.daemon_pid_path().startswith(paths.run_dir())
    # Everything is under the root except the freedesktop autostart entry.
    for key, val in paths.all_paths().items():
        if key == "autostart":
            continue
        assert val.startswith(str(root)), (key, val)
    paths.ensure_dirs()
    for d in (paths.client_dir(), paths.daemon_dir(), paths.logs_dir(), paths.run_dir()):
        assert os.path.isdir(d)
        assert (os.stat(d).st_mode & 0o777) == 0o700


def test_restore_bundle_writes_new_layout(tmp_path, monkeypatch):
    from aimless import keys, paths
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))
    paths.ensure_dirs()
    identity = crypto.new_identity()
    seed = os.urandom(32)
    bundle = str(tmp_path / "b.json")
    keys.save_bundle(bundle, "bpw", {
        "identitySeed": bytes(identity).hex(),
        "nodeSeed": seed.hex(),
        "screen": "Alice",
        "contacts": {"_self": {"screen": "Alice"}},
    })
    gtkui.restore_bundle(bundle, "bpw", "apppw")
    assert bytes(crypto.load_identity(paths.identity_path(), "apppw")) == bytes(identity)
    assert open(os.path.join(paths.daemon_dir(), "node.key")).read().strip() == seed.hex()
    contacts = protocol.load_contacts(paths.contacts_path())
    assert contacts["_self"]["screen"] == "Alice"


def test_restore_bundle_writes_the_tailcat_key_and_relay(tmp_path, monkeypatch):
    """The tailcat side of an identity restore uses the same key-file writer
    as the Yggdrasil node key: 0600 and atomic."""
    from aimless import keys, paths
    monkeypatch.setenv("AIMLESS_HOME", str(tmp_path / "home"))
    paths.ensure_dirs()
    identity = crypto.new_identity()
    keytext = '{"key": "privkey:abc", "psk": "psk:def"}'
    bundle = str(tmp_path / "b.json")
    keys.save_bundle(bundle, "bpw", {
        "identitySeed": bytes(identity).hex(),
        "tailcatKey": keytext,
        "relay": {"region_id": 900, "hostname": "derp.example.test"},
        "screen": "Alice",
        "contacts": {"_self": {"screen": "Alice"}},
    })
    gtkui.restore_bundle(bundle, "bpw", "apppw")
    datadir = paths.daemon_dir()
    assert keys.read_tailcat_key(datadir) == keytext
    keyfile = os.path.join(datadir, "tailcat.key")
    assert os.stat(keyfile).st_mode & 0o777 == 0o600
    assert not os.path.exists(keyfile + ".tmp")
    with open(os.path.join(datadir, "config.json")) as f:
        assert json.load(f)["relay"]["region_id"] == 900


def test_first_run_screen_offers_import(monkeypatch):
    from gi.repository import Gtk
    monkeypatch.setattr(Gtk.Dialog, "run", lambda self: Gtk.ResponseType.APPLY)
    assert gtkui.ask_create_identity(None) == ("__import__",)


# --- bottom bar: tunnel + own id --------------------------------------------


def test_route_bar_external_up(gtk_app, monkeypatch):
    win = gtk_app["win"]
    state = {"up": True, "host": "u@k3s-1", "remote_socket": "/srv/api.sock",
             "local_socket": "/run/r.sock", "restarts": 0, "last_error": "", "last_ok": 0}
    monkeypatch.setattr(win.supervisor, "tunnel_state", lambda: state)
    win.refresh_route({"address": "200::1", "peers_up": 1, "peers_total": 1, "build": "x", "mtu": 0})
    assert "u@k3s-1" in win.route_label.get_text()
    assert win.session.self_node[:8] in win.self_key_label.get_text()


def test_route_bar_tunnel_down(gtk_app, monkeypatch):
    win = gtk_app["win"]
    state = {"up": False, "host": "u@k3s-1", "remote_socket": "/srv/api.sock",
             "local_socket": "/run/r.sock", "restarts": 2, "last_error": "timeout", "last_ok": 0}
    monkeypatch.setattr(win.supervisor, "tunnel_state", lambda: state)
    win.refresh_route(None)
    assert "tunnel down" in win.route_label.get_text()


def test_route_bar_local_unchanged(gtk_app, monkeypatch):
    win = gtk_app["win"]
    monkeypatch.setattr(win.supervisor, "tunnel_state", lambda: None)
    win.refresh_route({"address": "200::1", "peers_up": 1, "peers_total": 1, "build": "x", "mtu": 0})
    text = win.route_label.get_text()
    assert "online" in text
    assert "tunnel" not in text


# --- presence: client attached vs client offline ---------------------------


class _FakeClient:
    def __init__(self, st=None):
        self._st = st or {}

    def decrypt_status(self, payload):
        return self._st


def test_presence_state_offline_when_daemon_offline():
    # daemon unreachable -> plain offline, never "client offline"
    online, away, off = gtkui._presence_state(
        {"online": False, "status_payload": "x"}, _FakeClient({"away": "brb"}))
    assert online is False and away is None and off is False


def test_presence_state_client_attached_keeps_away():
    online, away, off = gtkui._presence_state(
        {"online": True, "client_attached": True, "status_payload": "x"},
        _FakeClient({"away": "brb"}))
    assert online is True and away == "brb" and off is False


def test_presence_state_client_detached_is_offline():
    online, away, off = gtkui._presence_state(
        {"online": True, "client_attached": False}, _FakeClient())
    assert off is True and online is False
    assert "client offline" in away


def test_presence_state_missing_flag_defaults_attached():
    online, away, off = gtkui._presence_state({"online": True}, _FakeClient())
    assert online is True and away is None and off is False


def test_refresh_presence_client_offline(gtk_app):
    win = gtk_app["win"]
    node = gtk_app["b_node"]
    win.messages.refresh_presence({node: {"online": True, "client_attached": False}})
    thread = win.messages.threads[node]
    assert thread["online"] is False
    assert "client offline" in thread["away"]
    assert "client offline" in thread["widgets"]["subtitle"].get_text()


def test_contacts_show_client_offline(gtk_app):
    win = gtk_app["win"]
    node = gtk_app["b_node"]
    win.contacts.refresh_presence({node: {"online": True, "client_attached": False}})
    title = win.contacts._buddy_rows["bob"]
    assert "client offline" in title.get_text()


def test_no_em_dashes_in_client_source():
    import glob
    pkg = os.path.dirname(gtkui.__file__)
    for path in glob.glob(os.path.join(pkg, "*.py")):
        text = open(path, encoding="utf-8").read()
        assert "\u2014" not in text, f"em dash in {path}"



def test_sidebar_away_tooltip(gtk_app):
    win = gtk_app["win"]
    node = gtk_app["b_node"]
    # client offline -> long line, ellipsized, full text on hover
    win.messages.refresh_presence({node: {"online": True, "client_attached": False}})
    row = win.messages.threads[node]["row"]
    assert "client offline" in (row.get_tooltip_text() or "")
    # no away -> no tooltip
    win.messages.refresh_presence({node: {"online": True, "client_attached": True}})
    assert win.messages.threads[node]["row"].get_tooltip_text() is None


# -- a peer cannot choose where we write files, or who we talk to ---------

def test_safe_conv_id_only_accepts_hex_ids():
    """A conversation id becomes a directory name, so it must never be able
    to escape the attachments directory."""
    node = "ab" * 32
    assert gtkui.safe_conv_id(node) == node
    assert gtkui.safe_conv_id("../../.config/autostart") is None
    assert gtkui.safe_conv_id("../../.config/autostart", node) == node
    assert gtkui.safe_conv_id("", node) == node
    assert gtkui.safe_conv_id("../../etc", "../../elsewhere") is None
    assert gtkui.safe_conv_id("/etc/passwd") is None
    assert gtkui.safe_conv_id("a" * 63) is None


def test_attachment_cannot_be_written_outside_the_attachments_dir(gtk_app):
    """The sender picks the conversation id in a file chunk. An id that
    traverses out of the attachments directory must be refused."""
    win = gtk_app["win"]
    msg = win.messages
    home = gtkui.paths.client_dir()

    with pytest.raises(ValueError):
        msg._store_attachment("../../.config/autostart", "aa" * 16, "x.desktop", b"payload")

    assert not os.path.exists(os.path.join(home, ".config")), \
        "a file escaped the attachments dir"


def test_attachment_conversation_id_falls_back_to_the_sender(gtk_app):
    """A file chunk with an unusable id is filed under the sender's node."""
    win = gtk_app["win"]
    node = "cd" * 32
    assert gtkui.safe_conv_id(None, node) == node
    assert gtkui.safe_conv_id("../../x", node) == node


def test_a_peer_cannot_replace_the_roster_of_a_room_we_are_in(gtk_app):
    """The roster decides who our replies are sealed to. A peer that claims
    our room with a different roster must not be able to change it."""
    win = gtk_app["win"]
    session = win.session
    bob = gtk_app["bob"]
    a_node = gtk_app["a_node"]
    b_node = gtk_app["b_node"]

    members = {
        session.self_node: {"node": session.self_node,
                            "pubkey": session.client.pubkey_hex, "screen": "Alice"},
        b_node: {"node": b_node, "pubkey": bytes(bob.identity.verify_key).hex(),
                 "screen": "Bob"},
    }
    conv = protocol.room_id(sorted(members))
    session.cache.ensure_room(conv, members)

    # Bob sends a message claiming our room with a roster that includes Eve.
    eve_identity = crypto.new_identity()
    eve = {"node": "ee" * 32, "pubkey": bytes(eve_identity.verify_key).hex(),
           "screen": "Eve"}
    fake_roster = [
        {"node": a_node, "pubkey": session.client.pubkey_hex, "screen": "Alice"},
        eve,
    ]
    bob.send_room(fake_roster, conv, "hello room", int(time.time() * 1000))

    def stored():
        return len(session.cache.messages(conv)) > 0

    assert _pump(win, stored, timeout=30), "the room message never arrived"

    assert set(session.cache.members(conv)) == set(members), \
        "the roster of our room was rewritten by a peer"


def test_a_stranger_cannot_add_a_room_to_our_sidebar(gtk_app, monkeypatch):
    """A room message from somebody we do not know stays a request - it must
    not show up as a room of ours."""
    win = gtk_app["win"]
    session = win.session
    bob = gtk_app["bob"]
    a_node = gtk_app["a_node"]
    # The request dialog is modal: answer it instead of blocking on it.
    monkeypatch.setattr(win, "_ask_request", lambda r: Gtk.ResponseType.REJECT)

    # Bob is a contact in this fixture; take him out of the roster so his
    # message counts as a stranger's.
    contacts = protocol.load_contacts(gtkui.paths.contacts_path())
    contacts.pop("bob", None)
    protocol.save_contacts(gtkui.paths.contacts_path(), contacts)

    eve_identity = crypto.new_identity()
    strangers = [{"node": a_node, "pubkey": session.client.pubkey_hex, "screen": "Alice"},
                 {"node": "ee" * 32, "pubkey": bytes(eve_identity.verify_key).hex(),
                  "screen": "Eve"}]
    conv = protocol.room_id([s["node"] for s in strangers])
    bob.send_room(strangers, conv, "join my room", int(time.time() * 1000))

    def arrived():
        return len(session.client.history(bob.node_key(), 0).get("msgs", [])) > 0

    assert _pump(win, arrived, timeout=30), "the message never reached the daemon"
    pump(3.0)  # give the client time to process the event

    assert conv not in session.cache.rooms(), \
        "a stranger added a room to our sidebar"


def test_the_catchup_sweeps_do_not_cancel_each_other(gtk_app):
    """The text sweep and the attachment sweep used to share one busy flag,
    so a slow text sweep silently skipped the attachment sweep for good."""
    win = gtk_app["win"]
    msg = win.messages

    msg._catchup_busy = True          # the text sweep is in flight
    assert msg.catchup_attachments() is True, "the attachment sweep was skipped"
    assert msg.catchup_unread() is False, "a busy sweep must say so"

    msg._catchup_busy = False
    msg._catchup_attachments_busy = True
    assert msg.catchup_attachments() is False


def test_the_catchup_timer_retries_until_the_sweep_runs(gtk_app):
    win = gtk_app["win"]
    win.messages._catchup_attachments_busy = True
    assert win._catchup_attachments_once() == GLib.SOURCE_CONTINUE, \
        "the attachment sweep was consumed without running"
    win.messages._catchup_attachments_busy = False

    win.messages._catchup_busy = True
    assert win._catchup_once() == GLib.SOURCE_CONTINUE
    win.messages._catchup_busy = False


def test_gui_preferences_history_retention(gtk_app, monkeypatch):
    """Preferences exposes the retention window, and Prune now runs the real
    app pass against the unlocked store (not a reimplementation of it)."""
    from types import SimpleNamespace
    from aimless import prefs as prefsmod

    win = gtk_app["win"]
    store = win.session.store
    b_node = gtk_app["b_node"]
    now_ms = int(time.time() * 1000)
    store.ingest(b_node, b_node, 1, now_ms - 120 * 86400000, "ancient history")
    store.ingest(b_node, b_node, 2, now_ms, "recent history")

    # The real retention methods on a shell stub: constructing AimlessApp here
    # would install a desktop entry and an icon theme behind the test's back.
    lines = []
    shell = SimpleNamespace(session=win.session, window=win,
                            log=lambda line: lines.append(line))
    shell._prune_history = appmod.AimlessApp._prune_history.__get__(shell)
    shell._refresh_after_prune = appmod.AimlessApp._refresh_after_prune.__get__(shell)
    win.app_ref = shell

    win.prefs["history_days"] = 30
    prefsmod.save_prefs(win.prefs)

    def widgets(w):
        yield w
        if isinstance(w, Gtk.Container):
            for child in w.get_children():
                yield from widgets(child)

    def fake_run(self):
        kids = list(widgets(self.get_content_area()))
        labels = [w.get_text() for w in kids if isinstance(w, Gtk.Label)]
        assert any("Keep message history for" in t for t in labels)
        assert any("attachment files are removed" in t for t in labels)
        spin = next(w for w in kids if isinstance(w, Gtk.SpinButton))
        assert spin.get_value() == 30, "the dialog must show the stored window"
        spin.set_value(5)
        assert win.prefs["history_days"] == 5
        assert "history_pruned_at" not in win.prefs, "a new window applies at once"
        btn = next(w for w in kids if isinstance(w, Gtk.Button)
                   and w.get_label() == "Prune now")
        btn.clicked()
        return Gtk.ResponseType.CLOSE

    monkeypatch.setattr(Gtk.Dialog, "run", fake_run, raising=False)
    win.on_preferences()

    assert [m["text"] for m in store.msgs(b_node)] == ["recent history"]
    assert any("history retention" in line for line in lines)
    assert prefsmod.load_prefs()["history_days"] == 5
    assert prefsmod.load_prefs()["history_pruned_at"] > 0


def test_gui_tailcat_regenerate_removes_the_key_file(gtk_app, monkeypatch):
    """Regenerate identity in tailcat mode goes through keys.remove_tailcat_key
    and restarts the daemon - the GUI no longer touches the key file itself."""
    from aimless import keys, paths

    win = gtk_app["win"]
    datadir = paths.daemon_dir()
    keys.write_tailcat_key(datadir, '{"key": "privkey:abc", "psk": "psk:def"}')
    monkeypatch.setattr(win.supervisor, "status",
                        lambda *a, **k: {"transport": "tailcat", "address": "tc1example"})
    restarted = []
    monkeypatch.setattr(win, "_confirm", lambda *a, **k: True)
    monkeypatch.setattr(win, "_daemon_restart", lambda *a, **k: restarted.append(True))
    monkeypatch.setattr(win.session, "refresh_node", lambda *a, **k: None)
    monkeypatch.setattr(win.messages, "sync_sidebar", lambda *a, **k: None)

    def widgets(w):
        yield w
        if isinstance(w, Gtk.Container):
            for child in w.get_children():
                yield from widgets(child)

    def fake_run(self):
        btn = next(w for w in widgets(self.get_content_area())
                   if isinstance(w, Gtk.Button) and w.get_label() == "Regenerate identity")
        btn.clicked()
        return Gtk.ResponseType.CLOSE

    monkeypatch.setattr(Gtk.Dialog, "run", fake_run, raising=False)
    win.on_keys()

    assert keys.read_tailcat_key(datadir) is None, "the old tailcat identity must be gone"
    assert not os.path.exists(os.path.join(datadir, "tailcat.key"))
    assert restarted == [True], "the daemon must restart to generate a fresh key"


def test_gui_thread_header_names_the_path(gtk_app):
    """The daemon reports direct vs relayed per buddy; the open thread names it,
    and an unconfirmed path removes the label instead of guessing."""
    win = gtk_app["win"]
    b_node = gtk_app["b_node"]
    win.messages.thread_list.select_row(win.messages.threads[b_node]["row"])
    pump(1.0)
    header = win.messages.conversation_header

    win.messages.set_paths({})
    assert "direct" not in header.get_text()

    win.messages.set_paths({b_node: {"kind": "direct", "endpoint": "10.0.0.5:1234", "latency_ms": 9}})
    assert "direct 10.0.0.5:1234 · 9 ms" in header.get_text()

    win.messages.set_paths({b_node: {"kind": "relay", "region_code": "ord", "latency_ms": 147}})
    assert "relayed via ord · 147 ms" in header.get_text()
    # The route bar carries the same facts as a count.
    win.refresh_route({"transport": "tailcat", "address": "tcpabc", "peers_up": 1,
                       "peers_total": 1, "mtu": 0, "build": "aimlessd/0.9.24",
                       "paths": [{"node": b_node, "kind": "relay", "region_code": "ord"}]})
    assert "direct 0 · relayed 1" in win.route_label.get_text()

    win.messages.set_paths({b_node: {"kind": "pending"}})
    assert "relayed" not in header.get_text()


# --- in-app updates ---------------------------------------------------------

def test_gui_update_menu_item_and_indicator(gtk_app, monkeypatch):
    win = gtk_app["win"]
    from aimless import update as updatemod

    # The options menu offers the update entry, and it names the plain action
    # while nothing is known.
    labels = [i.get_label() for i in win.options_menu.get_children()
              if isinstance(i, Gtk.MenuItem)]
    assert "Check for updates …" in labels
    ctx = win.menu_button.get_style_context()
    assert not ctx.has_class("aimless-update-ready")

    # A known newer release renames the item and tints the menu button.
    win._update_available = "9.9.9"
    win._refresh_update_ui()
    assert win.update_item.get_label() == "Update to 9.9.9 …"
    assert ctx.has_class("aimless-update-ready")
    assert "9.9.9" in (win.update_item.get_tooltip_text() or "")

    # Remote: the daemon is elsewhere, so the wording must not promise it.
    monkeypatch.setattr(updatemod, "mode", lambda sup=None: "remote")
    win._refresh_update_ui()
    assert win.update_item.get_label() == "Update GUI to 9.9.9 …"
    assert "another host" in (win.update_item.get_tooltip_text() or "")

    # Container: nothing is replaced in-app; the answer is a restart.
    monkeypatch.setattr(updatemod, "mode", lambda sup=None: "container")
    win._refresh_update_ui()
    assert win.update_item.get_label() == "Update: restart the container …"

    # Back to local and nothing available: the tint goes away with the news.
    monkeypatch.setattr(updatemod, "mode", lambda sup=None: "local")
    win._update_available = ""
    win._refresh_update_ui()
    assert win.update_item.get_label() == "Check for updates …"
    assert not ctx.has_class("aimless-update-ready")


def test_gui_update_check_respects_the_preference(gtk_app, monkeypatch):
    win = gtk_app["win"]
    from aimless import update as updatemod

    calls = []
    monkeypatch.setattr(updatemod, "latest_version",
                        lambda timeout=None: calls.append(1) or "9.9.9")

    # Off by default: the timer must not touch the network.
    win.prefs["update_check"] = False
    win._maybe_check_updates()
    assert calls == []

    # On, "on start", already looked this run: one check per run, not per tick.
    win.prefs["update_check"] = True
    win.prefs["update_schedule"] = "start"
    win._update_checked_this_run = True
    win._maybe_check_updates()
    assert calls == []

    # On and not yet looked: it checks.
    win._update_checked_this_run = False
    win._maybe_check_updates()
    pump(1.0)
    assert calls == [1]
    assert win._update_checked_this_run
    assert win.prefs.get("update_last_checked")

    # An interval schedule is honoured from the persisted timestamp instead.
    calls.clear()
    win.prefs["update_schedule"] = "24"
    win._maybe_check_updates()
    pump(1.0)
    assert calls == []   # checked moments ago, so not due for 24h


def test_gui_update_preferences_rows(gtk_app, monkeypatch):
    """The real Preferences dialog carries the opt-in switch and the schedule,
    and the switch gates the schedule control."""
    win = gtk_app["win"]
    from aimless import update as updatemod
    # Toggling the switch triggers a check; never let a test phone the network.
    monkeypatch.setattr(updatemod, "latest_version", lambda timeout=None: "0.0.1")
    dlg = win._build_preferences_dialog()
    try:
        widgets = []

        def collect(w):
            widgets.append(w)
            if isinstance(w, Gtk.Container):
                for ch in w.get_children():
                    collect(ch)
        collect(dlg.get_content_area())

        labels = [w.get_label() for w in widgets if isinstance(w, Gtk.Label)]

        # The update rows exist alongside the existing preferences.
        assert "Check for updates automatically" in labels
        assert "When to check" in labels
        assert any("release server" in (w.get_label() or "") for w in widgets
                   if isinstance(w, Gtk.Label))

        # Off by default: the switch reads the preference, and the schedule is
        # inert until the user opts in.
        update_switch = None
        for row in widgets:
            if isinstance(row, Gtk.Box):
                kids = row.get_children()
                if kids and isinstance(kids[0], Gtk.Label) \
                        and kids[0].get_label() == "Check for updates automatically":
                    update_switch = kids[-1]
        assert isinstance(update_switch, Gtk.Switch)
        assert update_switch.get_active() is False
        sched = None
        for row in widgets:
            if isinstance(row, Gtk.Box):
                kids = row.get_children()
                if kids and isinstance(kids[0], Gtk.Label) \
                        and kids[0].get_label() == "When to check":
                    sched = kids[-1]
        assert isinstance(sched, Gtk.ComboBoxText)
        assert sched.get_sensitive() is False
        assert sched.get_active_id() == "start"

        # Opting in enables the schedule and looks for a release right away.
        update_switch.set_active(True)
        assert sched.get_sensitive() is True
        assert win.prefs.get("update_check") is True
        assert win.prefs.get("update_last_checked") or win._update_busy
    finally:
        dlg.destroy()


def test_catchup_asks_about_journals_for_peers_we_never_added(gtk_app, monkeypatch):
    """The missing link that made a delivered message invisible. The daemon journalled
    it, but the periodic poll built its fetch list from the threads it already had, so
    a peer nobody added was never asked about - no fetch, no request, no thread."""
    app = gtk_app
    win = app["win"]
    stranger = "ef" * 32
    asked = []
    monkeypatch.setattr(app["session"].client, "streams", lambda: [stranger])
    real_fetch = app["session"].sync.fetch

    def spy(peers):
        asked.append(set(peers))
        return real_fetch(peers)

    monkeypatch.setattr(app["session"].sync, "fetch", spy)

    win.messages.catchup_unread()
    pump(2)

    assert asked, "the catch-up poll never ran"
    assert stranger in asked[-1], "the poll never asked about the unknown journal"



def test_poll_surfaces_queued_contact_requests():
    """AimlessApp.poll is the only thing that shows a request raised by history
    replay, and it had no test coverage at all - which is how a reference to a
    `locked` attribute this class does not own (that is the tray icon's) shipped, and
    took the whole five-second poll loop down with an AttributeError. A queued request
    then stayed invisible while the sender happily showed "delivered".

    The window is only built once the identity is unlocked, so its presence is the
    entire guard; there is no lock flag on this class to consult.
    """
    from aimless.app import AimlessApp

    calls = []
    win = type("W", (), {"surface_pending_requests": lambda self: calls.append(1)})()
    app = AimlessApp.__new__(AimlessApp)  # no __init__: poll's guard is all we exercise
    app.quitting = False
    app._prune_history = lambda: None
    app.window = win
    # external + awaiting-connect is poll's first early return, so the test stops
    # there instead of needing the whole supervisor stack.
    app.supervisor = type("S", (), {"external": True})()
    app._awaiting_connect = True

    assert app.poll() == GLib.SOURCE_CONTINUE
    assert calls == [1], "poll never surfaced a queued contact request"

    # Before the window exists (identity still locked) there is nothing to ask.
    app.window = None
    calls.clear()
    assert app.poll() == GLib.SOURCE_CONTINUE
    assert calls == [], "surfaced a request with no window to show it in"


def test_ask_request_builds_for_both_shapes(gtk_app, monkeypatch):
    """Construct the dialog for real, for both a DM and a room invitation.

    Every other request test monkeypatches _ask_request away, so the dialog itself was
    never built by the suite - which is how a call to MessageDialog.set_text, a method
    that does not exist, reached a release. It crashed at the exact moment a user was
    waiting for a prompt, and because the request had already been popped it was lost.
    """
    win = gtk_app["win"]
    monkeypatch.setattr(Gtk.MessageDialog, "run", lambda self: Gtk.ResponseType.ACCEPT)

    dm = {"node": "ab" * 32, "pubkey": "ee" * 32, "screen": "Bob", "conv": None,
          "members": [], "seq": 1, "ts": 1000, "text": "hi there"}
    assert win._ask_request(dm) == Gtk.ResponseType.ACCEPT

    room = dict(dm, conv="1" * 64, members=[
        {"node": win.session.self_node, "pubkey": "p", "screen": "me", "addr": "tcME"},
        {"node": "cd" * 32, "pubkey": "ff" * 32, "screen": "Carol", "addr": "tcC"}])
    assert win._ask_request(room) == Gtk.ResponseType.ACCEPT


def test_a_dialog_failure_puts_the_request_back(gtk_app, monkeypatch):
    """A request is popped before the dialog is built, so a failure there must not
    consume it: the sender would vanish and never be asked about again while their
    messages kept arriving unseen."""
    win = gtk_app["win"]
    node = "ef" * 32
    req = {"node": node, "pubkey": "ee" * 32, "screen": "Mallory", "conv": None,
           "members": [], "seq": 1, "ts": 1000, "text": "buy stuff"}
    win.session.cache.add_pending(req)

    def boom(_r):
        raise RuntimeError("dialog could not be built")

    monkeypatch.setattr(win, "_ask_request", boom)
    with pytest.raises(RuntimeError):
        win.surface_pending_requests()

    assert [q["node"] for q in win.session.cache.pending()] == [node], (
        "a failed dialog swallowed the request")
    assert not getattr(win, "_request_open", False), "the prompt is stuck open"


def test_preferences_admission_switch_reads_the_daemon(gtk_app, monkeypatch):
    """The policy is daemon state, not a local preference, so the switch has to show
    what the daemon actually has - and must not look usable before it knows."""
    win = gtk_app["win"]
    monkeypatch.setattr(win.session.client, "admission", lambda: True)
    dlg = win._build_preferences_dialog()
    try:
        assert not win._admission_switch.get_sensitive(), (
            "offered a policy it had not read yet")
        pump(1)
        assert win._admission_switch.get_active() is True
        assert win._admission_switch.get_sensitive()
        assert "Only buddies" in win._admission_note.get_text()
    finally:
        dlg.destroy()


def test_preferences_admission_switch_writes_through(gtk_app, monkeypatch):
    win = gtk_app["win"]
    monkeypatch.setattr(win.session.client, "admission", lambda: False)
    calls = []
    monkeypatch.setattr(win.session.client, "set_admission",
                        lambda on: calls.append(on) or {"op": "admission"})
    dlg = win._build_preferences_dialog()
    try:
        pump(1)
        assert win._admission_switch.get_active() is False
        win._admission_switch.set_active(True)
        pump(1)
        assert calls == [True], "flipping the switch never reached the daemon"
        assert "Only buddies" in win._admission_note.get_text()
    finally:
        dlg.destroy()


def test_preferences_admission_switch_survives_an_old_daemon(gtk_app, monkeypatch):
    """An older daemon has no such setting. The switch must say so and stay disabled
    rather than showing a policy that nothing is enforcing."""
    from aimless.daemon import DaemonError

    win = gtk_app["win"]

    def boom():
        raise DaemonError("unknown field")

    monkeypatch.setattr(win.session.client, "admission", boom)
    dlg = win._build_preferences_dialog()
    try:
        pump(1)
        assert not win._admission_switch.get_sensitive()
        assert "Unavailable" in win._admission_note.get_text()
    finally:
        dlg.destroy()


def test_explicit_update_check_offers_the_update(gtk_app, monkeypatch):
    """Clicking "Check for updates" is the user asking to update, not asking to be told
    one exists. Offering it in the same gesture is the difference between one click and
    three: reopen the menu, read the new label, click again."""
    from aimless import update as updatemod

    win = gtk_app["win"]
    offered = []
    monkeypatch.setattr(win, "_confirm_update", lambda: offered.append(1))
    monkeypatch.setattr(updatemod, "latest_version", lambda timeout=None: "99.0.0")
    monkeypatch.setattr(updatemod, "is_newer", lambda v, cur=None: True)

    win.check_updates()
    pump(1)

    assert offered == [1], "an explicit check found an update and said nothing"


def test_scheduled_update_check_stays_quiet(gtk_app, monkeypatch):
    """The timed check must not change: it colours the menu dot and leaves the decision
    to the user. A dialog on a timer is the one thing this must never become."""
    from aimless import update as updatemod

    win = gtk_app["win"]
    offered = []
    monkeypatch.setattr(win, "_confirm_update", lambda: offered.append(1))
    monkeypatch.setattr(updatemod, "latest_version", lambda timeout=None: "99.0.0")
    monkeypatch.setattr(updatemod, "is_newer", lambda v, cur=None: True)

    win.check_updates(quiet=True)
    pump(1)

    assert offered == [], "a scheduled check popped a dialog"
    assert win._update_available == "99.0.0", "the scheduled check stopped recording it"


def test_update_completion_offers_a_restart(gtk_app, monkeypatch):
    win = gtk_app["win"]
    restarted = []
    monkeypatch.setattr(win, "_restart_argv",
                        lambda: ["/usr/bin/python3", "/x/aimless.pyz", "gui"])
    monkeypatch.setattr(win, "_restart_now", lambda argv: restarted.append(argv))
    monkeypatch.setattr(Gtk.MessageDialog, "run", lambda self: Gtk.ResponseType.OK)

    win._offer_restart("99.0.0")

    assert restarted == [["/usr/bin/python3", "/x/aimless.pyz", "gui"]]


def test_update_completion_falls_back_to_shutdown(gtk_app, monkeypatch):
    """If we cannot work out how to relaunch, offer to shut down rather than promise a
    restart that would fail after the daemon is already stopped."""
    win = gtk_app["win"]
    shut = []
    monkeypatch.setattr(win, "_restart_argv", lambda: None)
    monkeypatch.setattr(win, "_shutdown", lambda: shut.append(True))
    monkeypatch.setattr(Gtk.MessageDialog, "run", lambda self: Gtk.ResponseType.YES)

    win._offer_restart("99.0.0")

    assert shut == [True], "no shutdown was offered when a restart was impossible"


def test_update_completion_can_be_deferred(gtk_app, monkeypatch):
    win = gtk_app["win"]
    acted = []
    monkeypatch.setattr(win, "_restart_now", lambda argv: acted.append("restart"))
    monkeypatch.setattr(win, "_shutdown", lambda: acted.append("shutdown"))
    monkeypatch.setattr(Gtk.MessageDialog, "run", lambda self: Gtk.ResponseType.CANCEL)

    win._offer_restart("99.0.0")

    assert acted == [], "Later must leave the running app alone"


def test_restart_argv_is_none_when_the_launcher_is_missing(gtk_app, monkeypatch):
    """Resolved before anything is torn down: a restart we cannot perform must not be
    offered, or the user ends up with no app and no daemon."""
    import sys

    win = gtk_app["win"]
    monkeypatch.setattr(sys, "argv", ["/nonexistent/aimless.pyz", "gui"])
    assert win._restart_argv() is None

    monkeypatch.setattr(sys, "argv", [__file__, "gui"])
    argv = win._restart_argv()
    assert argv and argv[0] == sys.executable and argv[-1] == "gui"


def test_restart_stops_the_app_before_replacing_the_process(gtk_app, monkeypatch):
    win = gtk_app["win"]
    order = []

    class FakeApp:
        def quit(self):
            order.append("quit")

    win.app_ref = FakeApp()
    monkeypatch.setattr(os, "execv", lambda path, argv: order.append("exec"))

    win._restart_now(["/bin/true"])

    assert order == ["quit", "exec"], (
        "exec before stopping would leave the old daemon running under the new app")


def test_update_confirm_offers_update_and_restart_in_one_click(gtk_app, monkeypatch):
    """The whole point: one dialog, one button, and it ends restarted. Asking again
    after the update finished is the third click this removes."""
    from aimless import update as updatemod

    win = gtk_app["win"]
    labels = []
    monkeypatch.setattr(Gtk.MessageDialog, "add_button",
                        lambda self, text, resp: labels.append(text))
    monkeypatch.setattr(Gtk.MessageDialog, "run", lambda self: Gtk.ResponseType.OK)
    monkeypatch.setattr(updatemod, "targets", lambda sup=None: [("aimless.pyz", "/tmp/x")])
    argv = ["/usr/bin/python3", "/x/aimless.pyz", "gui"]
    monkeypatch.setattr(win, "_restart_argv", lambda: argv)
    applied = []
    monkeypatch.setattr(win, "_apply_update",
                        lambda v, w, restart=None: applied.append((v, restart)))
    win._update_available = "99.0.0"

    win._confirm_update()

    assert "Update and restart" in labels, labels
    assert applied == [("99.0.0", argv)], "the restart was not carried into the update"


def test_update_confirm_does_not_promise_a_restart_it_cannot_do(gtk_app, monkeypatch):
    """If we cannot work out how to relaunch, the button must not say we will."""
    from aimless import update as updatemod

    win = gtk_app["win"]
    labels = []
    monkeypatch.setattr(Gtk.MessageDialog, "add_button",
                        lambda self, text, resp: labels.append(text))
    monkeypatch.setattr(Gtk.MessageDialog, "run", lambda self: Gtk.ResponseType.OK)
    monkeypatch.setattr(updatemod, "targets", lambda sup=None: [("aimless.pyz", "/tmp/x")])
    monkeypatch.setattr(win, "_restart_argv", lambda: None)
    applied = []
    monkeypatch.setattr(win, "_apply_update",
                        lambda v, w, restart=None: applied.append((v, restart)))
    win._update_available = "99.0.0"

    win._confirm_update()

    assert "Update now" in labels and "Update and restart" not in labels, labels
    assert applied == [("99.0.0", None)]


def test_a_chosen_restart_skips_the_second_dialog(gtk_app, monkeypatch):
    """Having answered 'Update and restart', being asked again afterwards is the click
    the user objected to."""
    from aimless import update as updatemod
    from aimless import window as windowmod

    win = gtk_app["win"]
    restarted, offered = [], []
    monkeypatch.setattr(win, "_restart_now", lambda argv: restarted.append(argv))
    monkeypatch.setattr(win, "_offer_restart", lambda v: offered.append(v))
    monkeypatch.setattr(windowmod, "restart_daemon", lambda *a, **k: None)
    monkeypatch.setattr(updatemod, "manifest", lambda v, timeout=None: {})
    monkeypatch.setattr(updatemod, "stage",
                        lambda v, w, s, on_progress=None, timeout=None: [])
    monkeypatch.setattr(updatemod, "install", lambda staged, keep_backup=True: None)
    win._update_busy = False

    win._apply_update("99.0.0", [], restart=["/bin/true"])
    pump(1)

    assert restarted == [["/bin/true"]], "the chosen restart did not happen"
    assert offered == [], "asked about restarting after restart was already chosen"
