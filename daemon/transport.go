package main

import (
	"crypto/ed25519"
	"errors"
)

// errTransportPending reports that the transport is still establishing a
// connection in the background. It is a transient "not yet", not a failure:
// the payload is retained and the presence/retry loops send it once the path
// is up, so API handlers must not surface it to the user as an error.
var errTransportPending = errors.New("transport connection in progress")

// PeerID is the 32-byte node identifier used throughout the daemon (mail,
// presence, api, attachments). It is an alias for ed25519.PublicKey so existing
// code keeps compiling unchanged. The Yggdrasil transport uses an Ed25519 node
// key; the tailcat transport maps its Curve25519 WireGuard node key to/from
// these 32 bytes. mail/presence/api use a PeerID purely as a routing/identity
// token — the E2E layer signs with the client's separate identity key.
type PeerID = ed25519.PublicKey

// peerStatus is one entry of the status op's peer/relay list. The shape is
// Yggdrasil's today; the tailcat transport reports relay/path state through the
// same fields (refined when the API ops change).
type peerStatus struct {
	URI     string `json:"uri"`
	Up      bool   `json:"up"`
	Latency int64  `json:"latency_ms"`
	Inbound bool   `json:"inbound"`
	TXBytes uint64 `json:"tx_bytes"`
	RXBytes uint64 `json:"rx_bytes"`
	// Error is why the peer is not usable: the last dial error, or the
	// reason it was refused at startup (an unresolvable hostname).
	Error string `json:"error,omitempty"`
}

// peerPath is one entry of the status op's "paths" list: how traffic to a given
// peer is travelling right now. Only the tailcat transport can report it -
// Yggdrasil routes by node key across the mesh, where the relay-vs-direct notion
// does not exist - so the field is absent there.
type peerPath struct {
	Node string `json:"node"`
	// Kind is "direct" (a hole-punched UDP path), "relay" (traffic riding a DERP
	// region) or "pending" (asked, no answer yet).
	Kind       string `json:"kind"`
	Endpoint   string `json:"endpoint,omitempty"`    // "ip:port", when direct
	Region     int    `json:"region,omitempty"`      // DERP region id, when relayed
	RegionCode string `json:"region_code,omitempty"` // three-letter region code
	RegionName string `json:"region_name,omitempty"` // region name, when that is all we have
	LatencyMs  int64  `json:"latency_ms,omitempty"`  // RTT of the path actually used
	// At is when we observed this, in unix ms. A reading outlives the tunnel it
	// came from, so the UI can say how stale the claim is instead of implying it
	// is current.
	At int64 `json:"at,omitempty"`
}

// refusedPeer is one entry of the status op's "refused" list: a peer that tried to
// dial our tailcat server and was turned away by the AllowClient hook, which happens
// before any packet reaches us. It is how the daemon notices one-sided pairing -
// someone who has added us but whom we have not added is dropped at the handshake, so
// nothing else about them ever surfaces. Only the tailcat transport can report it (the
// Yggdrasil mesh has no admission list to refuse against), so the field is absent there.
type refusedPeer struct {
	// Node is the peer's node key in hex - the same 64-char form the rest of the
	// API uses for a peer id, so the client can pass it straight to approve.
	Node string `json:"node"`
	// Last is unix ms of the most recent refused attempt. Entries older than a day
	// are dropped at read time.
	Last int64 `json:"last"`
}

// Transport is the daemon's network boundary. mail.go sends and receives
// through it, api.go reads identity and peer/relay state from it, and main.go
// constructs it. Two implementations: YggNode (default, build tag !tailcat) and
// TailcatNode (build tag tailcat). Everything above this interface — journals,
// retry/ACK, attachments, presence, the E2E client — is transport-independent.
type Transport interface {
	// Send enqueues a latency-sensitive packet (text, ACK, status, probe).
	Send(to PeerID, payload []byte) (int, error)
	// SendBulk enqueues a large TypeFile chunk.
	SendBulk(to PeerID, payload []byte) (int, error)
	// SetHandlers installs the packet and path-up callbacks. They may be
	// installed after the transport is running, so implementations must
	// guard them against a concurrent first packet.
	SetHandlers(onPacket func(from PeerID, payload []byte), onPathUp func(PeerID))
	// Pub is the stable node identifier.
	Pub() PeerID
	// Address is the display address (a Yggdrasil IPv6, or a tailcat address).
	Address() string
	// Stop shuts the transport down.
	Stop()

	// Peer/relay management surface used by the status and setpeers ops.
	PeerState() (dialed []string, refused map[string]string)
	ConfiguredPeers() []string
	SetPeers(peers []string) (added, removed []string, failed map[string]string)
	PeerStatuses() []peerStatus
	// PeerPaths reports the current per-peer outbound path type (tailcat only).
	// Transports that cannot tell return nil, and the status op omits the field.
	PeerPaths() []peerPath
	MTU() int
	DefaultPeers() []string
	// AddPeerAddr registers a buddy's dial address (tailcat) so we can reach it.
	// Admitting its key is deliberately NOT a side effect of knowing an address:
	// admission is whatever SetAdmissionPolicy last published, and nothing else.
	// The Yggdrasil transport ignores this (routing is by node key, so no address is
	// needed).
	AddPeerAddr(id PeerID, addr string)
	// SetAdmissionPolicy publishes the admission policy in one call, because the two
	// policies are decided from two different lists. Both lists are complete sets,
	// never deltas, and the call is idempotent and reconciling: a peer that loses
	// access under the policy now in force has it revoked and its live tunnel dropped,
	// so calling it is how policy changes reach the network.
	//
	// allowlistOnly selects the policy. When true, the transport admits exactly
	// `allowed` and refuses every other key. When false, the transport admits anyone
	// who completes the tailcat handshake - the address carries a pre-shared key, so
	// finishing the handshake already proves the peer holds our address, which is the
	// consent upstream documents as the unguessable part of it - except the peers in
	// `denied`.
	//
	// `denied` exists because in the open policy there is no enumerable allow list to
	// push: "everyone" is not a set the transport can diff against what it published
	// last, so the only part of that policy it can hold is the exceptions to it. It is
	// also what makes blocking mean something on the open policy - without a deny list
	// the transport could only refuse a peer by switching the whole node into
	// allowlist mode, which is a different decision than the one the user made.
	//
	// Mail owns the policy and is the only caller; the transport never widens or
	// narrows either list on its own. Yggdrasil has no admission concept and ignores
	// it, which is why blocking there stays mail-layer only.
	SetAdmissionPolicy(allowlistOnly bool, allowed []PeerID, denied []PeerID)
	// RefusedPeers reports peers that were turned away at the handshake, newest
	// attempt first (tailcat only). One-sided pairing is otherwise invisible: a peer
	// that has added us is dropped before OnTCP runs, so no message, no prompt and no
	// peer entry ever mentions it. The list is what the user approves from. Under the
	// open policy nobody but a blocked peer is ever refused, so the list is empty there
	// by construction rather than because nobody knocked. A transport with no admission
	// list returns nil and the status op omits the field.
	RefusedPeers() []refusedPeer
	// ForgetPeer removes every trace of a peer from the transport: its dial address,
	// its admission and any live session. This is deliberately separate from
	// SetAdmissionPolicy, because the two revocations mean different things. Blocking
	// withdraws reachability while keeping the record, so unblocking restores a
	// working relationship with no new invite; forgetting is what a declined request
	// does, and it must leave nothing behind, or we would keep dialing someone the
	// user said no to. Under the open policy forgetting revokes nothing at the
	// handshake - only the deny list does - which is exactly the difference between
	// removing a buddy and blocking them. Yggdrasil has no addresses to forget and
	// ignores it.
	ForgetPeer(id PeerID)

	// DropTunnel tears down a peer's live session and changes nothing about who may
	// connect. The three revocation verbs differ exactly here, and the difference is
	// the whole point of having three of them:
	//   - DropTunnel: session only. Admission and the dial address are kept, so the
	//     peer can reconnect immediately and their next message arrives, on a new
	//     tunnel. This is what declining a contact request does - it stops the
	//     conversation in flight without deciding the peer is unwanted.
	//   - SetAdmissionPolicy (and so block): admission withdrawn, by leaving the allow
	//     list in allowlist mode or by entering the deny list in open mode. The live
	//     tunnel goes too, but the address is kept, and their next handshake is refused
	//     until the policy changes. They cannot reconnect on their own.
	//   - ForgetPeer: both gone. Neither side can reach the other again without a
	//     fresh invite exchange.
	// A transport that holds no per-peer session ignores it, which is why declining on
	// Yggdrasil stays a mail-layer decision.
	DropTunnel(id PeerID)

	// SetRelay persists a new DERP relay configuration (tailcat) and returns
	// the current address. The new relay applies on the next daemon restart —
	// changing the relay changes the address, so invites go stale. Yggdrasil
	// ignores it.
	SetRelay(cfg RelayConfig) (string, error)
	// RelayConfig is the persisted DERP relay configuration (tailcat).
	RelayConfig() RelayConfig
	// Regions reports the current DERP region and the available regions
	// (tailcat). Yggdrasil returns zero values.
	Regions() (current RegionInfo, available []RegionInfo)
}

// RelayConfig selects the DERP relay for the tailcat transport. Hostname is a
// self-hosted relay (or comma-separated list); DERPMapURL is an alternate DERP
// map. Both empty means the default public relays (nearest region).
type RelayConfig struct {
	Hostname   string `json:"hostname,omitempty"`
	DERPMapURL string `json:"derpmap_url,omitempty"`
	RegionID   int    `json:"region_id,omitempty"`
}

// RegionInfo describes one DERP region (for the region picker / status).
type RegionInfo struct {
	ID    int      `json:"id"`
	Code  string   `json:"code"`
	Name  string   `json:"name"`
	Nodes []string `json:"nodes,omitempty"`
}
