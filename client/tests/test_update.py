"""In-app update logic: version ordering, which artifacts apply to which
installation, and the download/verify/install cycle.

The network is a local http.server serving a fake release tree, so these run
offline and still exercise the real fetch, checksum and rename paths.
"""
import functools
import hashlib
import http.server
import os
import threading

import pytest

from aimless import update


@pytest.fixture
def release_tree(tmp_path, monkeypatch):
    """Serve tmp_path as the repo root and point update.RAW at it."""
    root = tmp_path / "repo"
    (root / "main" / "dist").mkdir(parents=True)
    handler = functools.partial(http.server.SimpleHTTPRequestHandler, directory=str(root))
    httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
    thread = threading.Thread(target=httpd.serve_forever, daemon=True)
    thread.start()
    monkeypatch.setattr(update, "RAW", f"http://127.0.0.1:{httpd.server_port}")
    yield root
    httpd.shutdown()
    httpd.server_close()


def publish(root, version, artifacts):
    """Write a tagged release with a real SHA256SUMS, plus main/dist/LATEST."""
    tag = root / f"v{version}" / "dist"
    tag.mkdir(parents=True, exist_ok=True)
    lines = []
    for name, data in sorted(artifacts.items()):
        (tag / name).write_bytes(data)
        lines.append(f"{hashlib.sha256(data).hexdigest()}  {name}")
    (tag / "SHA256SUMS").write_text("\n".join(lines) + "\n")
    (root / "main" / "dist" / "LATEST").write_text(version + "\n")


# --- version ordering -------------------------------------------------------

def test_parse_version_accepts_releases_and_rejects_junk():
    assert update.parse_version("0.9.25") == (0, 9, 25)
    assert update.parse_version("v1.2.3") == (1, 2, 3)
    assert update.parse_version(" 0.10.0 ") == (0, 10, 0)
    for junk in ("", None, "main", "0.9.x", "1.2.3.4.5", "-1.0", "latest"):
        assert update.parse_version(junk) is None, junk


def test_is_newer_compares_numerically_not_lexically():
    # The trap a string compare falls into: 0.10.0 is newer than 0.9.25.
    assert update.is_newer("0.10.0", "0.9.25")
    assert not update.is_newer("0.9.25", "0.10.0")
    assert not update.is_newer("0.9.25", "0.9.25")
    assert update.is_newer("0.9.26", "0.9.25")
    # Unparseable input must never look like an available update.
    assert not update.is_newer("main", "0.9.25")
    assert not update.is_newer("0.9.26", "garbage")


# --- what applies to this installation --------------------------------------

class _Sup:
    def __init__(self, external=False, binary="/usr/local/bin/aimlessd-tailcat"):
        self.external = external
        self._binary = binary

    def binary(self):
        return self._binary


def test_mode_and_targets_per_installation(monkeypatch):
    monkeypatch.delenv("AIMLESS_CONTAINER", raising=False)
    monkeypatch.delenv("AIMLESS_DAEMON_BIN", raising=False)
    monkeypatch.setattr(update, "supported_platform", lambda: True)
    monkeypatch.setattr(update, "client_path", lambda: "/home/u/.local/bin/aimless.pyz")

    local = _Sup(external=False, binary="/home/u/.local/bin/aimlessd-tailcat-linux-amd64")
    assert update.mode(local) == "local"
    assert update.targets(local) == [
        (update.PYZ, "/home/u/.local/bin/aimless.pyz"),
        (update.DAEMON_TAILCAT, "/home/u/.local/bin/aimlessd-tailcat-linux-amd64"),
    ]

    # Remote: the daemon is on another host, so only the GUI can be replaced.
    remote = _Sup(external=True)
    assert update.mode(remote) == "remote"
    assert update.targets(remote) == [(update.PYZ, "/home/u/.local/bin/aimless.pyz")]

    # Container: the entrypoint owns the artifacts; an in-app update would be
    # clobbered on restart, so nothing is offered.
    monkeypatch.setenv("AIMLESS_CONTAINER", "1")
    assert update.mode(local) == "container"
    assert update.targets(local) == []


def test_daemon_artifact_follows_the_transport_binary(monkeypatch):
    # Model A: never update the transport the user is not running.
    assert update.daemon_artifact("/x/aimlessd-tailcat-linux-amd64") == update.DAEMON_TAILCAT
    assert update.daemon_artifact("/x/aimlessd-tailcat") == update.DAEMON_TAILCAT
    assert update.daemon_artifact("/x/aimlessd-linux-amd64") == update.DAEMON_YGG
    assert update.daemon_artifact("/x/aimlessd") == update.DAEMON_YGG
    assert update.daemon_artifact("") == update.DAEMON_YGG


def test_container_detected_from_the_entrypoint_daemon_path(monkeypatch):
    monkeypatch.delenv("AIMLESS_CONTAINER", raising=False)
    monkeypatch.setenv("AIMLESS_DAEMON_BIN", "/data/bin/aimlessd-tailcat-linux-amd64")
    assert update.in_container()
    assert update.mode(_Sup()) == "container"
    monkeypatch.setenv("AIMLESS_DAEMON_BIN", "/home/u/.local/bin/aimlessd")
    assert not update.in_container()


def test_unsupported_platform_offers_nothing(monkeypatch):
    monkeypatch.delenv("AIMLESS_CONTAINER", raising=False)
    monkeypatch.setattr(update, "supported_platform", lambda: False)
    assert update.targets(_Sup()) == []


# --- schedule ---------------------------------------------------------------

def test_schedule_hours_and_due():
    assert update.schedule_hours("start") == 0
    assert update.schedule_hours("24") == 24
    assert update.schedule_hours("6h") == 6
    assert update.schedule_hours("nonsense") == 0
    assert update.schedule_hours("9999") == 0

    hour = 3600 * 1000
    # Startup-only never becomes due on a timer.
    assert not update.due(0, 10 ** 12, 0)
    assert not update.due(1, 10 ** 12, 0)
    # Never checked yet: due immediately.
    assert update.due(0, 10 ** 12, 24)
    assert not update.due(1000, 1000 + 23 * hour, 24)
    assert update.due(1000, 1000 + 24 * hour, 24)


# --- fetch, verify, install -------------------------------------------------

def test_latest_version_reads_the_release_file(release_tree):
    publish(release_tree, "0.9.99", {update.PYZ: b"client"})
    assert update.latest_version() == "0.9.99"


def test_latest_version_rejects_a_non_version(release_tree):
    (release_tree / "main" / "dist" / "LATEST").write_text("<html>404</html>\n")
    with pytest.raises(update.UpdateError):
        update.latest_version()


def test_manifest_is_read_at_the_immutable_tag(release_tree):
    publish(release_tree, "0.9.99", {update.PYZ: b"client", update.DAEMON_TAILCAT: b"daemon"})
    sums = update.manifest("0.9.99")
    assert sums[update.PYZ] == hashlib.sha256(b"client").hexdigest()
    assert sums[update.DAEMON_TAILCAT] == hashlib.sha256(b"daemon").hexdigest()


def test_stage_verifies_and_install_keeps_a_backup(release_tree, tmp_path):
    payload = b"new client bytes"
    publish(release_tree, "0.9.99", {update.PYZ: payload})
    dest = tmp_path / "bin" / "aimless.pyz"
    dest.parent.mkdir()
    dest.write_bytes(b"old client bytes")

    staged = update.stage("0.9.99", [(update.PYZ, str(dest))], update.manifest("0.9.99"))
    # Nothing is installed until install() runs.
    assert dest.read_bytes() == b"old client bytes"
    update.install(staged)
    assert dest.read_bytes() == payload
    assert (dest.parent / "aimless.pyz.prev").read_bytes() == b"old client bytes"
    assert os.access(dest, os.X_OK)

    # And the previous release can be put back without the network.
    assert update.rollback(str(dest))
    assert dest.read_bytes() == b"old client bytes"
    assert not update.rollback(str(dest))


def test_a_corrupted_download_is_never_installed(release_tree, tmp_path):
    publish(release_tree, "0.9.99", {update.PYZ: b"the real client"})
    # Rewrite the artifact after the manifest was generated: a truncated or
    # tampered download must fail its checksum and leave the install alone.
    (release_tree / "v0.9.99" / "dist" / update.PYZ).write_bytes(b"tampered")
    dest = tmp_path / "aimless.pyz"
    dest.write_bytes(b"installed client")

    with pytest.raises(update.UpdateError, match="checksum"):
        update.stage("0.9.99", [(update.PYZ, str(dest))], update.manifest("0.9.99"))
    assert dest.read_bytes() == b"installed client"
    # No leftover temp files beside the destination.
    leftovers = [p.name for p in tmp_path.iterdir() if p.name.startswith(".aimless-update-")]
    assert leftovers == []


def test_an_artifact_without_a_checksum_is_refused(release_tree, tmp_path):
    publish(release_tree, "0.9.99", {update.PYZ: b"client"})
    dest = tmp_path / "aimlessd-tailcat-linux-amd64"
    with pytest.raises(update.UpdateError, match="no checksum"):
        update.stage("0.9.99", [(update.DAEMON_TAILCAT, str(dest))],
                     update.manifest("0.9.99"))
    assert not dest.exists()


def test_verify_refuses_when_there_is_nothing_to_check_against(tmp_path):
    f = tmp_path / "x"
    f.write_bytes(b"data")
    assert update.verify(str(f), hashlib.sha256(b"data").hexdigest())
    assert not update.verify(str(f), "")
    assert not update.verify(str(f), None)
    assert not update.verify(str(tmp_path / "missing"), "0" * 64)


def test_a_partial_multi_artifact_update_installs_nothing(release_tree, tmp_path):
    """The client and daemon must move together (PROTOCOL_VERSION is a clean
    break), so a failure on the second artifact must not leave the first one
    installed."""
    publish(release_tree, "0.9.99", {update.PYZ: b"client", update.DAEMON_TAILCAT: b"daemon"})
    (release_tree / "v0.9.99" / "dist" / update.DAEMON_TAILCAT).write_bytes(b"corrupt")
    pyz = tmp_path / "aimless.pyz"
    daemon = tmp_path / "aimlessd-tailcat-linux-amd64"
    pyz.write_bytes(b"old client")
    daemon.write_bytes(b"old daemon")
    wanted = [(update.PYZ, str(pyz)), (update.DAEMON_TAILCAT, str(daemon))]

    staged = []
    with pytest.raises(update.UpdateError):
        staged = update.stage("0.9.99", wanted, update.manifest("0.9.99"))
    update.cleanup(staged)
    assert pyz.read_bytes() == b"old client"
    assert daemon.read_bytes() == b"old daemon"
