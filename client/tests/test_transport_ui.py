"""Transport-aware UI helpers (Phase 5): the status/route bars and tray must
describe tailcat's relay model, not Yggdrasil's peer count, and keep the long
tailcat address readable."""
import json

from aimless import gtkui
from aimless import keys
from aimless import relayctl


def test_is_tailcat():
    assert gtkui.is_tailcat({"transport": "tailcat"})
    assert not gtkui.is_tailcat({"transport": "yggdrasil"})
    assert not gtkui.is_tailcat({})
    assert not gtkui.is_tailcat(None)


def test_net_label():
    # tailcat's relay state is shown by the status dot; no redundant label.
    assert gtkui.net_label({"transport": "tailcat", "peers_up": 1}) == ""
    assert gtkui.net_label({"transport": "tailcat", "peers_up": 0}) == ""
    assert gtkui.net_label({"transport": "yggdrasil", "peers_up": 3, "peers_total": 5}) == "peers 3/5"
    assert gtkui.net_label(None) == "peers 0/0"


def test_short_address():
    assert gtkui.short_address("abc") == "abc"
    assert gtkui.short_address("") == ""
    long = "tc" + "x" * 200
    short = gtkui.short_address(long)
    assert short.endswith("…")
    assert len(short) <= 29


def test_self_state_tailcat():
    _, text = gtkui._self_state({"transport": "tailcat", "peers_up": 1, "peers_total": 1})
    assert text == "online"
    _, text = gtkui._self_state({"transport": "tailcat", "peers_up": 0, "peers_total": 1})
    assert "relay" in text


def test_self_state_ygg_redundancy():
    # One peer left of several is "at risk" for Yggdrasil...
    _, text = gtkui._self_state({"transport": "yggdrasil", "peers_up": 1, "peers_total": 3})
    assert text == "at risk - one peer left"
    # ...but a single relay is normal for tailcat (no false amber).
    _, text = gtkui._self_state({"transport": "tailcat", "peers_up": 1, "peers_total": 1})
    assert text == "online"


def test_relay_tooltip_shows_region_not_long_address():
    long = "tc" + "x" * 200
    st = {"region": {"name": "Toronto", "code": "tor"}, "address": long}
    tip = gtkui.relay_tooltip(st)
    assert "Toronto" in tip
    assert long not in tip  # the long address belongs in the invite, not the hover
    # No region known yet -> still no long address.
    assert long not in gtkui.relay_tooltip({"address": long})


class _FakeSupervisor:
    def __init__(self, external=False, status=None, running=True):
        self.external = external
        self.sock = "/tmp/fake.sock"
        self._status = status
        self._running = running

    def status(self):
        return self._status

    def is_running(self):
        return self._running


def _patch_relay_io(monkeypatch, reply):
    """Stub DaemonClient + restart_daemon; record what apply_relay does."""
    rec = {"setrelay": [], "restart": 0}

    class _DC:
        def __init__(self, sock):
            pass

        def request(self, op, timeout=None, **fields):
            rec["setrelay"].append((op, fields))
            return reply

        def close(self):
            pass

    def _restart(supervisor, log=None):
        rec["restart"] += 1

    monkeypatch.setattr(relayctl, "DaemonClient", _DC)
    monkeypatch.setattr(relayctl, "restart_daemon", _restart)
    return rec


def test_apply_relay_local_restarts_and_reports_region(monkeypatch):
    new = {"address": "tcNEW", "region": {"id": 21, "name": "Toronto", "code": "tor"},
           "relay": {"region_id": 21}}
    sup = _FakeSupervisor(external=False, status=new, running=True)
    rec = _patch_relay_io(monkeypatch, {"op": "relay", "address": "tcOLD"})
    msg, got = gtkui.apply_relay(sup, {"hostname": "", "region_id": 21}, {})
    assert "Toronto" in msg
    assert got is new                     # refreshed status (new address) returned
    assert rec["restart"] == 1            # local daemon restarted to apply
    assert rec["setrelay"][0][0] == "setrelay"
    assert rec["setrelay"][0][1]["relay"] == {"hostname": "", "region_id": 21}


def test_apply_relay_noop_skips_restart(monkeypatch):
    sup = _FakeSupervisor(external=False, status={}, running=True)
    rec = _patch_relay_io(monkeypatch, {"op": "relay", "address": "tcOLD"})
    msg, got = gtkui.apply_relay(sup, {"hostname": "", "region_id": 21}, {"region_id": 21})
    assert msg == "No change."
    assert got is None
    assert rec["restart"] == 0            # don't drop connections for a no-op save


def test_apply_relay_remote_does_not_restart(monkeypatch):
    sup = _FakeSupervisor(external=True, status={}, running=True)
    rec = _patch_relay_io(monkeypatch, {"op": "relay", "address": "tcOLD"})
    msg, got = gtkui.apply_relay(sup, {"hostname": "", "region_id": 21}, {})
    assert "remote daemon" in msg
    assert got is None
    assert rec["restart"] == 0            # client can't restart a remote daemon


def test_apply_relay_error_reply(monkeypatch):
    sup = _FakeSupervisor(external=False, status={}, running=True)
    rec = _patch_relay_io(monkeypatch, {"op": "error", "error": "boom"})
    msg, got = gtkui.apply_relay(sup, {"region_id": 21}, {})
    assert msg.startswith("error:") and "boom" in msg
    assert got is None
    assert rec["restart"] == 0


def test_apply_relay_restart_failed(monkeypatch):
    sup = _FakeSupervisor(external=False, status=None, running=False)
    rec = _patch_relay_io(monkeypatch, {"op": "relay", "address": "tcOLD"})
    msg, got = gtkui.apply_relay(sup, {"region_id": 21}, {})
    assert "did not restart" in msg
    assert got is None
    assert rec["restart"] == 1


def test_update_peers_label_targets_the_window_item():
    # Regression: the menu item lives on the window, not the app. The old code
    # read self.peers_item on the app (always None), so the label never changed
    # from "Peers …" even on tailcat.
    class FakeItem:
        def __init__(self):
            self.label = None

        def set_label(self, label):
            self.label = label

    class FakeWin:
        def __init__(self):
            self.peers_item = FakeItem()

    win = FakeWin()
    gtkui.AimlessWindow._update_peers_label(win, {"transport": "tailcat"})
    assert win.peers_item.label == "Relay …"
    gtkui.AimlessWindow._update_peers_label(win, {"transport": "yggdrasil"})
    assert win.peers_item.label == "Peers …"
    # A window without the item yet must not raise.
    win.peers_item = None
    gtkui.AimlessWindow._update_peers_label(win, {"transport": "tailcat"})


def test_daemon_binary_finds_tailcat_without_env(tmp_path, monkeypatch):
    monkeypatch.delenv("AIMLESS_DAEMON_BIN", raising=False)
    binpath = tmp_path / "aimlessd-tailcat-linux-amd64"
    binpath.write_text("#!/bin/sh\n")
    monkeypatch.setattr(gtkui.sys, "argv", [str(tmp_path / "aimless.pyz")])
    assert gtkui.daemon_binary() == str(binpath)


def test_daemon_binary_prefers_yggdrasil_when_both_present(tmp_path, monkeypatch):
    monkeypatch.delenv("AIMLESS_DAEMON_BIN", raising=False)
    (tmp_path / "aimlessd").write_text("x")
    (tmp_path / "aimlessd-tailcat").write_text("x")
    monkeypatch.setattr(gtkui.sys, "argv", [str(tmp_path / "aimless.pyz")])
    assert gtkui.daemon_binary() == str(tmp_path / "aimlessd")


def test_reset_relay_config_keeps_other_settings(tmp_path, monkeypatch):
    monkeypatch.setattr(gtkui.paths, "daemon_dir", lambda: str(tmp_path))
    (tmp_path / "config.json").write_text(
        json.dumps({"peers": ["x"], "relay": {"region_id": 21}}))
    assert gtkui.reset_relay_config() is True
    after = json.loads((tmp_path / "config.json").read_text())
    assert "relay" not in after and after["peers"] == ["x"]
    assert gtkui.reset_relay_config() is False  # nothing left to reset


def test_apply_relay_rejects_bad_map_url(monkeypatch):
    sup = _FakeSupervisor(external=False, status={}, running=True)
    rec = _patch_relay_io(monkeypatch, {"op": "relay", "address": "tcOLD"})
    monkeypatch.setattr(relayctl, "_derp_map_error", lambda url: "could not fetch")
    msg, got = gtkui.apply_relay(sup, {"derpmap_url": "http://bad.example/map"}, {})
    assert msg.startswith("error:") and "DERP map URL" in msg
    assert got is None and rec["restart"] == 0 and rec["setrelay"] == []


def test_derp_map_error_validates_regions(monkeypatch):
    import urllib.request

    class FakeResp:
        def __init__(self, body):
            self._body = body

        def __enter__(self):
            return self

        def __exit__(self, *a):
            return False

        def read(self):
            return self._body

    monkeypatch.setattr(urllib.request, "urlopen",
                        lambda *a, **k: FakeResp(b'{"hello": 1}'))
    assert gtkui._derp_map_error("http://x/map") is not None
    monkeypatch.setattr(urllib.request, "urlopen",
                        lambda *a, **k: FakeResp(b'{"Regions": {"1": {}}}'))
    assert gtkui._derp_map_error("http://x/map") is None


def test_write_tailcat_key_and_relay_restore(tmp_path):
    keytext = '{"key": "privkey:abc", "psk": "psk:def"}'
    keys.write_tailcat_key(str(tmp_path), keytext)
    written = (tmp_path / "tailcat.key").read_text()
    assert written.strip() == keytext
    assert (tmp_path / "tailcat.key").stat().st_mode & 0o777 == 0o600
    # Relay merge preserves unrelated config keys.
    (tmp_path / "config.json").write_text(json.dumps({"peers": ["p"]}))
    gtkui._write_relay_config(str(tmp_path), {"region_id": 21})
    cfg = json.loads((tmp_path / "config.json").read_text())
    assert cfg["relay"] == {"region_id": 21} and cfg["peers"] == ["p"]


def test_region_label_country_and_fallback():
    assert gtkui.region_label({"name": "Toronto", "code": "tor"}) == "Canada - Toronto (tor)"
    assert gtkui.region_label({"name": "Frankfurt", "code": "fra"}) == "Germany - Frankfurt (fra)"
    assert gtkui.region_label({"name": "Nuremberg", "code": "nue"}) == "Germany - Nuremberg (nue)"
    # Unknown/custom region falls back to its own name.
    assert gtkui.region_label({"name": "My Relay", "code": "xyz"}) == "My Relay (xyz)"


def test_relay_tooltip_shows_region_and_servers():
    st = {"region": {"name": "Toronto", "code": "tor",
                     "nodes": ["derp21b.tailscale.com", "derp21c.tailscale.com"]}}
    tip = gtkui.relay_tooltip(st)
    assert "Toronto" in tip
    assert "derp21b.tailscale.com" in tip
    # Many nodes are truncated with a count.
    st["region"]["nodes"] = [f"derp{i}.example.com" for i in range(6)]
    assert "+3 more" in gtkui.relay_tooltip(st)


def test_make_region_list_sorts_and_preselects():
    regions = [{"id": 4, "code": "fra", "name": "Frankfurt"},
               {"id": 21, "code": "tor", "name": "Toronto"},
               {"id": 26, "code": "nue", "name": "Nuremberg"}]
    scroll, view = gtkui.make_region_list(regions, 21)
    model = view.get_model()
    labels = [model[i][0] for i in range(len(model))]
    assert labels == ["Canada - Toronto (tor)", "Germany - Frankfurt (fra)",
                      "Germany - Nuremberg (nue)"]
    sel_model, it = view.get_selection().get_selected()
    assert it is not None and sel_model.get_value(it, 1) == 21
    assert view.get_enable_search()


def test_first_run_region_prompt_new_vs_import():
    # Regression: a brand-new identity must be offered the region picker even
    # though the daemon already auto-picked + persisted a region; only a backup
    # import (region restored) skips the prompt.
    calls = []

    class FakeApp:
        def log(self, *a):
            pass

        def _relay_dialog(self, parent, st, first_run=False):
            calls.append(first_run)

    class FakeSup:
        def status(self):
            return {"transport": "tailcat", "relay": {"region_id": 21},
                    "region": {"id": 21}}

    app = FakeApp()
    app.supervisor = FakeSup()
    gtkui.AimlessApp._first_run_peers(app, imported=False)
    assert calls == [True]      # new identity -> region picker shown
    calls.clear()
    gtkui.AimlessApp._first_run_peers(app, imported=True)
    assert calls == []          # import with region restored -> skipped


def test_relay_cfg_equal():
    assert gtkui.relay_cfg_equal({"region_id": 21}, {"region_id": 21})
    assert gtkui.relay_cfg_equal({"hostname": ""}, {})
    assert not gtkui.relay_cfg_equal({"region_id": 21}, {"region_id": 4})
    assert not gtkui.relay_cfg_equal({"region_id": 21}, {})
    assert not gtkui.relay_cfg_equal({"hostname": "a.example"}, {"region_id": 21})
    assert gtkui.relay_cfg_equal({"hostname": "a.example", "derpmap_url": ""},
                                 {"hostname": "a.example"})
    assert not gtkui.relay_cfg_equal({"derpmap_url": "http://x/m"}, {})


def test_relay_tooltip_surfaces_relay_error():
    st = {"region": {"name": "Self-hosted relay", "code": "custom"},
          "peer_details": [{"up": False, "error": "no such host"}]}
    assert "Relay problem: no such host" in gtkui.relay_tooltip(st)


def test_self_state_tailcat_relay_down():
    _, text = gtkui._self_state({"transport": "tailcat", "peers_up": 0, "peers_total": 1})
    assert text == "relay not reachable"


# --- path reporting (direct vs relayed) ------------------------------------

def test_net_label_reports_paths_on_tailcat():
    st = {"transport": "tailcat", "paths": [
        {"node": "a" * 64, "kind": "direct", "endpoint": "10.0.0.5:1234", "latency_ms": 9},
        {"node": "b" * 64, "kind": "relay", "region": 12, "region_code": "ord", "latency_ms": 147},
        {"node": "c" * 64, "kind": "pending"},
    ]}
    assert gtkui.net_label(st) == "direct 1 · relayed 1"



def test_net_label_counts_only_peers_we_know():
    """The bar describes our connections, but the daemon reports a path for anyone who
    completed a handshake - which under the open admission policy includes a stranger
    holding our address. Counting those makes the bar disagree with the buddy list
    beside it, which is the "direct 2 with one buddy" report."""
    st = {"transport": "tailcat", "paths": [
        {"node": "a" * 64, "kind": "direct"},
        {"node": "b" * 64, "kind": "relay"},
    ]}
    assert gtkui.net_label(st) == "direct 1 · relayed 1", "unfiltered behaviour changed"
    assert gtkui.net_label(st, {"a" * 64}) == "direct 1 · relayed 0"
    assert gtkui.net_label(st, set()) == "", "strangers alone must not fill the bar"
    assert gtkui.net_label(st, {"a" * 64, "b" * 64}) == "direct 1 · relayed 1"


def test_known_nodes_covers_buddies_and_joined_rooms_only(tmp_path, monkeypatch):
    """A member of a room we joined is a relationship, so their path belongs in the
    count. A member of a room we were merely invited to is not - we have not agreed to
    anything yet."""
    from aimless.session import Session
    from aimless.store import ROOM_INVITED, Store

    store = Store(str(tmp_path / "s.db"), "pw")
    buddy, roommate, stranger = "aa" * 32, "bb" * 32, "cc" * 32
    store.ensure_room("joined", {buddy: {"node": buddy}, roommate: {"node": roommate}})
    store.ensure_room("invited", {stranger: {"node": stranger}}, state=ROOM_INVITED)

    sess = Session.__new__(Session)  # no __init__: only known_nodes is exercised
    sess.store = store
    monkeypatch.setattr(sess, "contacts", lambda: {"Bob": {"node": buddy}})

    known = sess.known_nodes()
    assert buddy in known, "a buddy must count"
    assert roommate in known, "a non-buddy member of a joined room must count"
    assert stranger not in known, "an unanswered invitation is not a relationship"


def test_net_label_stays_quiet_until_a_path_is_confirmed():
    assert gtkui.net_label({"transport": "tailcat"}) == ""
    assert gtkui.net_label(
        {"transport": "tailcat", "paths": [{"node": "x", "kind": "pending"}]}) == ""


def test_net_label_still_counts_yggdrasil_peers():
    st = {"transport": "yggdrasil", "peers_up": 2, "peers_total": 5}
    assert gtkui.net_label(st) == "peers 2/5"


def test_path_text_wording_per_kind():
    assert gtkui.path_text(
        {"kind": "direct", "endpoint": "10.0.0.5:1234", "latency_ms": 9}) == "direct 10.0.0.5:1234 · 9 ms"
    assert gtkui.path_text(
        {"kind": "relay", "region_code": "ord", "latency_ms": 147}) == "relayed via ord · 147 ms"
    # No code yet (self-hosted region): fall back to the region id, no latency.
    assert gtkui.path_text({"kind": "relay", "region": 900}) == "relayed via 900"
    # Unknown must read as nothing rather than as a claim about the connection.
    assert gtkui.path_text({"kind": "pending"}) == ""
    assert gtkui.path_text(None) == ""


def test_paths_of_indexes_by_node_and_survives_gaps():
    st = {"paths": [{"node": "aa", "kind": "direct"}, {"kind": "direct"}, {}]}
    assert gtkui.paths_of(st) == {"aa": {"node": "aa", "kind": "direct"}}
    assert gtkui.paths_of(None) == {}
    assert gtkui.paths_of({"transport": "yggdrasil"}) == {}


def test_path_text_ages_a_stale_reading():
    """Readings outlive the tunnel they came from, so an old one must say so."""
    now = 1_700_000_000_000
    fresh = {"kind": "direct", "endpoint": "10.0.0.5:1234", "at": now - 5_000}
    assert gtkui.path_text(fresh, now=now) == "direct 10.0.0.5:1234"

    stale = {"kind": "relay", "region_code": "ord", "at": now - 180_000}
    assert gtkui.path_text(stale, now=now) == "relayed via ord · 3m ago"

    # Past a day the age is hours, then days: the label stays one short line.
    assert gtkui.path_text({"kind": "relay", "region": 900, "at": now - 5 * 3600_000},
                           now=now) == "relayed via 900 · 5h ago"
    assert gtkui.path_text({"kind": "relay", "region": 900, "at": now - 3 * 86400_000},
                           now=now) == "relayed via 900 · 3d ago"

    # An unreadable timestamp (older daemon that did not stamp) renders as before
    # rather than inventing an age.
    assert gtkui.path_text({"kind": "direct", "endpoint": "1.2.3.4:5"}) == "direct 1.2.3.4:5"


def test_paths_of_carries_the_reading_time():
    node = "ab" * 32
    st = {"transport": "tailcat", "paths": [{"node": node, "kind": "relay",
                                             "region": 900, "at": 123}]}
    assert gtkui.paths_of(st)[node]["at"] == 123
    assert gtkui.paths_of({"transport": "yggdrasil"}) == {}


def test_supervisor_status_passes_paths_through(monkeypatch):
    """The status dict the GUI reads is a field allowlist, so a new daemon field
    has to be listed there or the interface never sees it. `paths` was missed:
    the daemon reported direct/relayed for every buddy and the header stayed
    blank. This pins the handover at the seam rather than in the helper."""
    from aimless import session as sessionmod

    node = "aa" * 32
    entry = {"node": node, "kind": "direct", "endpoint": "10.0.0.5:1234",
             "latency_ms": 7}

    class _DC:
        def __init__(self, sock):
            pass

        def request(self, op, timeout=None):
            if op == "whoami":
                return {"address": "tcADDR", "key": "nodekey"}
            return {"peers": [], "transport": "tailcat", "paths": [entry]}

        def close(self):
            pass

    monkeypatch.setattr(sessionmod, "DaemonClient", _DC)
    sup = object.__new__(sessionmod.DaemonSupervisor)
    sup.sock = "/tmp/fake.sock"
    sup.tunnel = None
    assert gtkui.paths_of(sup.status()) == {node: entry}