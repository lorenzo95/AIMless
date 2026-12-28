"""In-app updates: discovery, verification and staging. No GTK, no app state.

Releases are git tags, so an update target is immutable: `v0.9.26/dist/...`
always serves the same bytes, which is what makes verifying a download and
rolling back meaningful. `main/dist/LATEST` names the newest released version
(a plain file, so no GitHub API rate limit), and `dist/SHA256SUMS` at the tag
carries the checksums the client checks before running anything.

Trust model, stated plainly: the checksums come from the same repository over
TLS, so this detects a corrupted or truncated download and a half-published
release. It does not defend against a compromised repository - that would need
a detached signature verified against a key pinned in the shipped client.

Nothing here downloads unless asked. Automatic checking is off by default: this
is a privacy tool, and phoning a third party on a timer leaks the user's address
and activity timing to it.
"""
import hashlib
import os
import platform
import sys
import tempfile
import urllib.request

from . import __version__

RAW = "https://raw.githubusercontent.com/lorenzo95/Aimless"
PYZ = "aimless.pyz"
DAEMON_YGG = "aimlessd-linux-amd64"
DAEMON_TAILCAT = "aimlessd-tailcat-linux-amd64"
FETCH_TIMEOUT = 20
# A release artifact is ~24 MB; cap the read so a hostile or broken endpoint
# cannot make the client allocate without bound.
MAX_ARTIFACT_BYTES = 128 * 1024 * 1024


class UpdateError(Exception):
    """Anything that stops an update: unreachable, malformed, or a bad checksum."""


def parse_version(text):
    """'0.9.25' -> (0, 9, 25); anything else -> None."""
    if not text:
        return None
    parts = str(text).strip().lstrip("v").split(".")
    if not parts or len(parts) > 4:
        return None
    try:
        nums = tuple(int(p) for p in parts)
    except ValueError:
        return None
    return nums if all(n >= 0 for n in nums) else None


def is_newer(candidate, current=None):
    """True only when candidate parses and is strictly newer than current."""
    a = parse_version(candidate)
    b = parse_version(current if current is not None else __version__)
    if a is None or b is None:
        return False
    return a > b


def supported_platform():
    """The published daemons are static linux/amd64 builds and nothing else."""
    return sys.platform.startswith("linux") and platform.machine().lower() in ("x86_64", "amd64")


def in_container():
    """The webtop/daemon image fetches its own artifacts on start, so an in-app
    update there would be overwritten at the next restart. The entrypoint marks
    itself; AIMLESS_DAEMON_BIN under /data/bin is the fallback for older images."""
    if os.environ.get("AIMLESS_CONTAINER"):
        return True
    return (os.environ.get("AIMLESS_DAEMON_BIN") or "").startswith("/data/bin/")


def mode(supervisor=None):
    """'container', 'remote' (daemon on another host over SSH) or 'local'."""
    if in_container():
        return "container"
    if supervisor is not None and getattr(supervisor, "external", False):
        return "remote"
    return "local"


def client_path():
    """The zipapp this process is running, which is what an update must replace."""
    return os.path.abspath(sys.argv[0])


def daemon_artifact(binary):
    """Which published daemon a resolved binary corresponds to. Model A keeps one
    binary per transport, so updating the other one would be wrong."""
    return DAEMON_TAILCAT if "tailcat" in os.path.basename(binary or "") else DAEMON_YGG


def targets(supervisor=None):
    """[(artifact name, destination path)] this installation would update.

    A remote daemon lives on another host: we can replace the GUI but not it, so
    only the client is offered and the caller must say the daemon needs matching
    by hand. In a container nothing is offered at all.
    """
    m = mode(supervisor)
    if m == "container" or not supported_platform():
        return []
    out = [(PYZ, client_path())]
    if m == "local" and supervisor is not None:
        binary = supervisor.binary()
        if binary:
            out.append((daemon_artifact(binary), os.path.abspath(binary)))
    return out


def _get(url, timeout=FETCH_TIMEOUT, limit=MAX_ARTIFACT_BYTES):
    req = urllib.request.Request(url, headers={"User-Agent": f"aimless/{__version__}"})
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        data = resp.read(limit + 1)
    if len(data) > limit:
        raise UpdateError(f"{url} is larger than {limit} bytes")
    return data


def latest_version(timeout=FETCH_TIMEOUT):
    """Newest released version, from the plain LATEST file on main."""
    try:
        text = _get(f"{RAW}/main/dist/LATEST", timeout=timeout, limit=4096).decode()
    except UpdateError:
        raise
    except Exception as exc:
        raise UpdateError(f"could not reach the release list: {exc}") from exc
    version = text.strip()
    if parse_version(version) is None:
        raise UpdateError(f"release list returned {version!r}, not a version")
    return version


def manifest(version, timeout=FETCH_TIMEOUT):
    """artifact name -> sha256, read at the immutable tag for that release."""
    url = f"{RAW}/v{version}/dist/SHA256SUMS"
    try:
        text = _get(url, timeout=timeout, limit=64 * 1024).decode()
    except UpdateError:
        raise
    except Exception as exc:
        raise UpdateError(f"could not fetch the checksums for {version}: {exc}") from exc
    sums = {}
    for line in text.splitlines():
        parts = line.split()
        if len(parts) == 2 and len(parts[0]) == 64:
            sums[parts[1]] = parts[0].lower()
    if not sums:
        raise UpdateError(f"no usable checksums for {version}")
    return sums


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1024 * 1024), b""):
            h.update(block)
    return h.hexdigest()


def verify(path, expected):
    """True when the file's digest matches. A missing expectation is a failure,
    never a pass: an unverifiable download must not be installed."""
    if not expected:
        return False
    try:
        return sha256_file(path) == expected.lower()
    except OSError:
        return False


def stage(version, wanted, sums, on_progress=None, timeout=FETCH_TIMEOUT):
    """Download and verify each (name, dest) into a temp dir beside its target.

    Returns [(staged path, dest)]. Nothing is installed here, so a failed or
    mismatched download leaves the running installation untouched.
    """
    staged = []
    for name, dest in wanted:
        expected = sums.get(name)
        if not expected:
            raise UpdateError(f"{version} published no checksum for {name}")
        url = f"{RAW}/v{version}/dist/{name}"
        if on_progress:
            on_progress(name)
        try:
            data = _get(url, timeout=timeout)
        except UpdateError:
            raise
        except Exception as exc:
            raise UpdateError(f"downloading {name} failed: {exc}") from exc
        # Same directory as the destination so the later rename is atomic (a
        # cross-filesystem move would copy and could leave a partial file).
        parent = os.path.dirname(dest) or "."
        fd, tmp = tempfile.mkstemp(prefix=".aimless-update-", dir=parent)
        try:
            with os.fdopen(fd, "wb") as f:
                f.write(data)
                f.flush()
                os.fsync(f.fileno())
        except Exception:
            os.unlink(tmp)
            raise
        if not verify(tmp, expected):
            os.unlink(tmp)
            raise UpdateError(f"{name} failed its checksum - not installing it")
        staged.append((tmp, dest))
    return staged


def install(staged, keep_backup=True):
    """Atomically put staged files in place, keeping the previous ones as .prev.

    os.replace is a rename, so the running zipapp keeps its old inode: Python
    imports modules lazily out of the zip, and overwriting it in place could
    break the live process mid-import.
    """
    for tmp, dest in staged:
        if keep_backup and os.path.exists(dest):
            backup = dest + ".prev"
            try:
                os.replace(dest, backup)
            except OSError:
                # A read-only or foreign-owned destination: leave it alone rather
                # than half-installing. The staged file is cleaned up by caller.
                raise UpdateError(f"cannot replace {dest} (permission?)")
        os.chmod(tmp, 0o755)
        os.replace(tmp, dest)


def cleanup(staged):
    for tmp, _dest in staged:
        try:
            os.unlink(tmp)
        except OSError:
            pass


def rollback(path):
    """Restore the .prev copy of an installed artifact, if there is one."""
    backup = path + ".prev"
    if not os.path.exists(backup):
        return False
    os.replace(backup, path)
    return True


def schedule_hours(value):
    """'start' -> 0 (check once at startup); '6'/'12'/'24'/'48' -> that many hours."""
    text = str(value or "start").strip().lower()
    if text in ("start", "startup", "0", ""):
        return 0
    try:
        hours = int(text.rstrip("h"))
    except ValueError:
        return 0
    return hours if 1 <= hours <= 168 else 0


def due(last_checked_ms, now_ms, hours):
    """Whether a periodic check is due. hours=0 means startup-only, which the
    caller does once, so nothing is ever due on a timer afterwards."""
    if hours <= 0:
        return False
    if not last_checked_ms:
        return True
    return (now_ms - last_checked_ms) >= hours * 3600 * 1000
