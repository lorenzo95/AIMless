"""Relay/transport display helpers for the AIMless client.

Extracted from gtkui.py. Pure status formatting (transport label, short
address, relay tooltip) plus the country-sorted DERP region picker widget.
Kept separate so the transport wording lives in one place and can be tested
without building a window.
"""
import gi
import time

gi.require_version("Gtk", "3.0")
from gi.repository import Gtk

# How old a path reading may get before the label has to admit it.
PATH_AGE_STALE_S = 60


def _ago(seconds):
    """Compact age for a path label: 3m, 2h, 4d."""
    if seconds < 3600:
        return f"{max(1, int(seconds // 60))}m"
    if seconds < 86400:
        return f"{int(seconds // 3600)}h"
    return f"{int(seconds // 86400)}d"


def is_tailcat(st):
    """True when the daemon runs the tailcat transport (vs Yggdrasil)."""
    return bool(st) and st.get("transport") == "tailcat"


def net_label(st, known=None):
    """Short network label for the status/route bars. Yggdrasil counts peers;
    tailcat has no peer count, so it summarises how the buddy connections are
    actually travelling (direct vs relayed).

    ``known`` limits the tailcat count to peers we have a relationship with: the
    daemon reports a path for anyone who completed a handshake, which under the open
    admission policy includes strangers holding our address.
    """
    if not st:
        return "peers 0/0"
    if is_tailcat(st):
        return path_summary(st, known)

    return f"peers {st.get('peers_up', 0)}/{st.get('peers_total', 0)}"


def paths_of(st):
    """node hex -> path entry from the status reply.

    Empty for Yggdrasil (the transport cannot tell) and for an older daemon that
    does not report paths, so callers treat "no entry" as unknown rather than as
    a claim about the connection.
    """
    out = {}
    for p in (st or {}).get("paths") or []:
        node = p.get("node")
        if node:
            out[node] = p
    return out


def path_text(path, now=None):
    """One-line description of how traffic to one peer travelled.

    The daemon stamps every reading with the time it was taken, and a reading
    deliberately outlives the tunnel it came from, so past PATH_AGE_STALE_S the
    label says so too: it describes the last transfer we actually made rather than
    claiming a path that may no longer exist.
    """
    if not path:
        return ""
    kind = path.get("kind")
    ms = path.get("latency_ms")
    stamp = f" · {ms} ms" if ms else ""
    if kind == "direct":
        text = f"direct {path.get('endpoint') or 'peer'}{stamp}"
    elif kind == "relay":
        where = path.get("region_code") or path.get("region_name") or path.get("region") or "relay"
        text = f"relayed via {where}{stamp}"
    else:
        return ""
    at = path.get("at") or 0
    if at:
        age = ((now if now is not None else time.time() * 1000) - at) / 1000.0
        if age >= PATH_AGE_STALE_S:
            text += f" · {_ago(age)} ago"
    return text


def path_summary(st, known=None):
    """`direct 2 · relayed 1` for the route bar; '' while nothing is confirmed.

    ``known`` restricts the count to peers we actually have a relationship with. The
    daemon reports a path for anyone who has completed a handshake, which under the
    open admission policy includes any stranger holding our address - so without this
    the bar disagrees with the buddy list sitting next to it.
    """
    entries = list(paths_of(st).values())
    if known is not None:
        entries = [p for p in entries if p.get("node") in known]
    direct = sum(1 for p in entries if p.get("kind") == "direct")
    relayed = sum(1 for p in entries if p.get("kind") == "relay")
    if not direct and not relayed:
        return ""
    return f"direct {direct} · relayed {relayed}"



def short_address(addr, n=28):
    """A tailcat address is ~217 chars; show a readable prefix. The full value
    lives in the tooltip and the invite."""
    if not addr:
        return ""
    return addr if len(addr) <= n else addr[:n] + "…"


def relay_tooltip(st):
    """Hover text for the tailcat route bar: the relay region, not the long
    address (which lives in the invite)."""
    region = st.get("region") or {}
    name = region.get("name") or region.get("code")
    base = f"Relay region: {name}" if name else "tailcat relay"
    nodes = region.get("nodes") or []
    if nodes:
        base += "\nRelay servers: " + ", ".join(nodes[:3])
        if len(nodes) > 3:
            base += f" (+{len(nodes) - 3} more)"
    for p in st.get("peer_details") or []:
        if p.get("error"):
            base += "\nRelay problem: " + p["error"]
            break
    return base + "\nYour full address is in your invite (Contacts -> Copy)."


# Country labels for the official DERP regions so the picker can sort by country
# and type-ahead jumps (c -> Canada, g -> Germany). Unknown/custom regions fall
# back to their own name.
REGION_COUNTRY = {
    "nyc": "United States", "sfo": "United States", "dfw": "United States",
    "sea": "United States", "ord": "United States", "den": "United States",
    "mia": "United States", "lax": "United States", "hnl": "United States",
    "iad": "United States",
    "tor": "Canada", "sao": "Brazil", "lhr": "United Kingdom", "fra": "Germany",
    "nue": "Germany", "par": "France", "mad": "Spain", "ams": "Netherlands",
    "waw": "Poland", "hel": "Finland", "sin": "Singapore", "tok": "Japan",
    "hkg": "Hong Kong", "bom": "India", "syd": "Australia", "jnb": "South Africa",
    "nai": "Kenya", "dbi": "United Arab Emirates",
}


def region_label(r):
    name = r.get("name") or r.get("code", "")
    code = r.get("code", "")
    country = REGION_COUNTRY.get(code)
    if country:
        return f"{country} - {name} ({code})"
    return f"{name} ({code})"


def make_region_list(regions, current_id):
    """A scrollable, country-sorted region list with type-ahead search. Returns
    (scrolled_window, treeview)."""
    ordered = sorted(regions, key=lambda r: region_label(r).lower())
    store = Gtk.ListStore(str, int)  # label, region id
    for r in ordered:
        store.append([region_label(r), r.get("id", 0)])
    view = Gtk.TreeView(model=store)
    view.set_headers_visible(False)
    view.set_enable_search(True)
    view.set_search_column(0)
    view.append_column(Gtk.TreeViewColumn("Region", Gtk.CellRendererText(), text=0))
    if ordered:
        sel = view.get_selection()
        for i, r in enumerate(ordered):
            if r.get("id") == current_id:
                it = store.iter_nth_child(None, i)
                sel.select_iter(it)
                view.scroll_to_cell(store.get_path(it), None, False, 0, 0)
                break
    scroll = Gtk.ScrolledWindow()
    scroll.set_policy(Gtk.PolicyType.AUTOMATIC, Gtk.PolicyType.AUTOMATIC)
    scroll.set_min_content_height(180)
    scroll.set_shadow_type(Gtk.ShadowType.IN)
    scroll.add(view)
    return scroll, view
