# The tailcat transport (default)

AIMless's **default transport** is [tailcat](https://github.com/tailscale/tailcat):
Tailscale's data plane (WireGuard + magicsock + DERP) without the control plane -
pairwise, NAT-traversing, end-to-end encrypted tunnels addressed by public key.
It hole-punches a direct path when the network allows and relays through DERP
when it does not. [Yggdrasil](networking.md) is the alternative transport: same
client, same encryption, a different daemon binary.

This page describes how tailcat works, how to select it, and how it differs from
Yggdrasil.

> Status: alpha. tailcat v0.7.0 makes no API/wire stability promises, so the
> version is pinned. See `docs/tailcat-spike.md` for the Phase 0 measurements
> that gated the work.

## Why

Yggdrasil is a mesh with spanning-tree routing and **no NAT traversal**: two
nodes behind NAT talk via the overlay tree, through public peers, and a route to
a never-before-seen peer can take minutes to converge. tailcat instead:

- hole-punches a **direct UDP path** between peers when the network allows
  (magicsock/disco), falling back to a DERP relay only when it cannot;
- rendezvous through DERP in ~a second, not minutes;
- carries the AIMless envelope over TCP (gVisor netstack), so there is **no
  datagram MTU ceiling** — 32 KiB file chunks fit unchanged.

The E2E layer is untouched: the client still makes per-recipient NaCl sealed
boxes and Ed25519 signatures. tailcat adds a second encrypted transport layer
underneath; it never sees plaintext.

## Architecture

The daemon's network boundary is the `Transport` interface (`daemon/transport.go`):

| Implementation | Build tag | File |
|---|---|---|
| `YggNode` (wraps the Yggdrasil `*Node`) | `!tailcat` (default) | `daemon/transport_ygg.go`, `daemon/node.go` |
| `TailcatNode` | `tailcat` | `daemon/tailcat.go` |

Everything above the interface — journals, retry/ACK, attachments, presence,
the local NDJSON API, and the whole Python client — is transport-independent.

`TailcatNode` runs one persistent `tailcat.Server` (the node identity) and a
cache of `tailcat.Client`s (one per buddy). A connection is **bidirectional**:
both ends read and write envelopes, so one TCP connection per peer pair carries
MSG/ACK/STATUS/PROBE both ways. The wire frame **is** the AIMless envelope
(20-byte header, little-endian payload length at bytes 18:20).

### Identity vs address

The two transports diverge on addressing:

- **Stable node ID** — the WireGuard public key (32 bytes, hex). Used for the
  conversation/room id, presence, blocklist and journals. Stable across restarts.
- **Dial address** — the full tailcat address (`tc…`): the node key plus a
  path-discovery key, a pre-shared key, and the DERP region. Needed to connect.

The daemon stores `pubkey → address` in `daemon/contacts.json` (an `addrs` map).
The `watch` op carries the address; `Mail.Attach` re-registers persisted
addresses on startup so buddies are reachable after a restart without re-adding.

### Reconnect

A restarted peer has an empty peer list and the old session's cached direct path
is dead; re-pinging alone does not revive it. On any connection error
`TailcatNode` **evicts the peer's Client and connection and recreates a fresh
Client with the same persistent key**. Dials use a short timeout (offline peers
block to the deadline — DERP is a live relay, not a mailbox); the mail retry loop
provides the backoff cadence and durable queueing.

## Who can connect

Two policies, switched in **Preferences → “Only people I add may message me”** (the
daemon op is `setadmission`, persisted as `allowlist_only` in the daemon’s
`config.json`, and reported by `status`):

- **Open (default).** Any peer that completes a handshake may deliver a message, and
  the app asks before they become a buddy. Completing a handshake needs the address,
  which carries the pre-shared key — upstream calls `ServerPublic` “the unguessable
  part of the server’s tailcat address” and says to treat the whole address as a
  secret. So “open” means *anyone holding your address*, not anyone on the internet.
  Blocked peers are refused.
- **Allowlist only.** Only peers you added may connect; everyone else is refused at
  the handshake. Stricter, and it costs the request prompt: a peer who cannot
  handshake can never deliver a message, and the prompt lives downstream of one. So
  someone you removed cannot ask to come back — you have to add them yourself.

Removing a buddy **resets** the relationship rather than ending it: their address,
admission and journal go, so under the open policy they are a stranger again and
their next message asks. **Block** is the permanent verb, and the only one that shows
up somewhere you can undo it from. **Deny** drops the tunnel and nothing else, so the
next message asks again — “not now”, not “never”.

Switching policy at runtime tears down the tunnels of whoever the new policy excludes;
it does not merely stop accepting new ones.

## Switching transports (model A)

There is **no runtime toggle and no dual-homing**: you run one transport at a
time, selected by which daemon binary the client spawns.

1. Build the tailcat daemon:
   ```sh
   cd daemon && go build -tags tailcat -o aimlessd-tailcat .
   ```
2. Point the client at it with `AIMLESS_DAEMON_BIN`, and use a **separate
   `AIMLESS_HOME` per transport** so keys, contacts and addresses stay distinct:
   ```sh
   AIMLESS_DAEMON_BIN=/path/to/aimlessd-tailcat AIMLESS_HOME=~/.local/share/aimless-tc aimless
   ```
   `daemon_binary()` honors `AIMLESS_DAEMON_BIN`; without it the default
   Yggdrasil binary is used.

Both binaries share the `<datadir>/lock` flock, so only one daemon runs per
datadir. Switching transport on the *same* home changes your address and makes
old invites stale — separate homes avoid that. To talk to a buddy over tailcat,
both of you must be on tailcat and exchange tailcat invites.

## Invites (v2)

A tailcat invite carries the dial address:

```
aimless2:<client-pk-base58>:<node-pubkey-hex>:<tailcat-address>:<screen-name>
```

Yggdrasil keeps the v1 form (`aimless1:<client-pk>:<node-pk>:<screen>`).
`protocol.parse_invite` reads both and keeps its 3-tuple return;
`protocol.invite_addr` extracts the v2 dial address. `make_invite` emits v2
automatically when the daemon's address is a tailcat address (`tc…`).

The tailcat address is a **bearer capability** (it contains the pre-shared key):
treat the invite as a secret, like a key. Rotating the PSK changes the address
and stales old invites.

## Relays (DERP)

By default the daemon uses the full official Tailscale DERP map
(`https://login.tailscale.com/derpmap/default`, ~28 regions). These are free,
best-effort relays - no SLA, and access can be revoked. Text is tiny and sails
through; large files are slow when the path stays relayed. When hole-punching
succeeds the relay leaves the data path entirely. (tailcat's own
`https://tailcat.dev/derpmap.json` default is only a 4-region subset; the official
relays accept tailcat connections too, so we default to the full map.)

**Seeing which path is in use.** A buddy's thread header names the path its traffic
actually took - `direct 203.0.113.9:51234` when hole-punching worked, or
`relayed via sea` when it rode the DERP region - and the route bar counts both
(`direct 3 · relayed 1`). A room lists one path per member in the header tooltip.
The daemon samples a peer's path when traffic crosses that peer's tunnel rather than
on a timer: tailcat exposes no path-change hook, and a path-discovery ping is not
passive (it triggers the endpoint exchange that creates the very direct path it would
report), so pinging on a beat manufactures the answer it reads. The last reading is
kept after the tunnel drops and gains an age (`· 1m ago`), so an idle buddy shows what
was last true instead of a stale claim. Yggdrasil routes by node key across the mesh
with no per-peer relay-vs-direct notion, so nothing is shown there.

**Regions.** Your DERP region is part of your tailcat address, so pick it once
before sharing invites. On first run the nearest region is picked automatically
and remembered, so your address stays the same across restarts. Choose a
different one in the GUI relay panel (the "Relay …" menu item), which lists every
region in the map and pre-selects the one you are on; or set `relay.region_id` in
`config.json` (e.g. 21 = Toronto). Saving in the GUI applies right away by
restarting the daemon; a hand-edited `config.json` needs a restart. The route bar
shows your current region on hover. Verified: a node on the official Toronto
relay (region 21) connects fine.

The address uses the short region-ID form (like the `tailcat` CLI): it names the
region by number, and the dialing peer looks up that region's relays in the DERP
map. A self-hosted relay instead embeds its relay details, so its address is
longer but self-contained.

Two region facts worth knowing:
- You and a buddy can be on *different* regions and it works: each invite carries
  that node's own region, and the other side connects to it.
- *Changing your own region* changes your address (the region is part of it).
  Active buddies pick up the new address automatically: every status ("hello")
  carries your current dial address, and the receiver re-registers it when it
  changes (within ~60s). A buddy you haven't talked to in a while may still need
  your new invite.

To run your own relay (no rate limit, no revocability risk), use the reference
compose in [`derper/`](../derper/README.md): `derper` with automatic Let's Encrypt
TLS, plus `probe.py` to check STUN, the DERP probe endpoints and the TLS upgrade
from any machine. Point the daemon at it with the relay panel or the `relay` block
(`{"hostname": "derp.example.com"}`) - AIMless builds region 900 from the hostname
itself, so no tailnet and no DERP map URL are needed. A self-hosted relay on a
static IP also avoids the public-relay region-staleness issue.

## Building and testing

```sh
cd daemon
go build .                      # default Yggdrasil daemon
go build -tags tailcat .        # tailcat daemon
go test ./...                   # Yggdrasil + transport-agnostic tests
go test -tags tailcat ./...     # tailcat integration + transport-agnostic tests
```

The tailcat integration tests (`daemon/tailcat_test.go`) drive the real Mail
layer over an **in-process local DERP+STUN** (`tailscale.com/tstest/integration`):
delivery + ACK, bidirectional flow, 32 KiB file chunks, persistent identity,
offline→online reconnect, and address persistence across restart. The
Yggdrasil-coupled test files are build-tagged `!tailcat`; the transport-agnostic
unit tests run under both tags.

The `tailcat` build pulls in `tailscale.com` (gVisor netstack, wireguard-go,
magicsock), so the tailcat binary is larger (~36 MB vs ~14 MB). The default
Yggdrasil binary stays lean — the tailcat code is excluded by build tag.

## Group rooms

Rooms are client-side fan-out: one sealed copy per member. The roster carried in
each room message includes each member's dial address (`addr`) alongside
`node`/`pubkey`/`screen`, so a recipient can dial the other members over tailcat.
The room id is still the hash of the member **node ids** (not addresses), so it
stays stable. `send_room`/`send_file_room` register member addresses with the
daemon before fanning out. Yggdrasil rosters carry an empty `addr` and are
unaffected. Verified end-to-end over public DERP by
`deploy/smoke_tailcat_room.py` (three nodes, bidirectional room delivery).

## Limitations / remaining work

- No runtime transport toggle, no dual-homing, no per-contact delivery switching
  (that would require re-keying conversations/rooms on the client E2E key).
- Relay configuration is via the `setrelay` op, the `config.json` `relay` block
  (`region_id`, `hostname`, and/or `derpmap_url`), or the GUI relay panel (region
  picker + self-hosted hostname). The relay is embedded in the address, so applying
  a change needs a daemon restart: the GUI does this automatically for the local
  daemon; a remote (tunnel) daemon must be restarted by hand.
- The GUI is transport-aware (relay panel, relay-based tray/status, v2 invite
  add-buddy); `gtkui.py` is still a monolith and would benefit from extraction.
- tailcat v0.7.0 makes no API/wire stability promises; the version is pinned.
- Sender identity uses `Server.PeerEnv` (`TAILCAT_PEER_KEY`); v0.7.0 has no
  exported `PeerKey`. Allowlist removal for blocking is via connection close.

## Setup & identity notes

- **Backup scope.** The encrypted backup carries your E2E identity, the tailcat
  node key, your relay/region, and contacts - so importing keeps your address.
  Groups/rooms and message history live in the local store and are *not* backed up.
- **Regenerate identity.** Keys & Identity -> "Regenerate identity" (tailcat) makes
  a fresh node key + address; old invites stop working, but contacts/messages (E2E
  key) are kept.
- **`wgengine` / `magicsock` logs are tailcat, not Yggdrasil.** tailcat is WireGuard
  + magicsock + DERP, so those log lines are its own engine; the daemon is not
  connecting to Yggdrasil.
- **Self-hosted relays** use region 900 and embed their hostname(s) in the address
  (comma-separated for several). A bad relay config can't lock you out: the app
  offers "Reset relay & retry" if the daemon won't start.
- **Relay status is real.** The daemon probes the configured relay (a short TCP
  dial to port 443) every ~20s, so a self-hosted host that doesn't resolve or a
  dead relay shows as "relay not reachable" (with the reason on hover) instead of
  a false "online". tailcat itself doesn't expose its DERP connection state.
- **Buddy addresses track region changes.** Each periodic status carries the
  sender's current dial address (signed + E2E-encrypted). On receipt, a changed
  address is re-registered for that contact, so a buddy that switches DERP region
  stays reachable without re-sharing an invite. Backward compatible: older
  clients simply omit the field.