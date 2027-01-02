//go:build tailcat

package main

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"go4.org/mem"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// TailcatNode is the tailcat implementation of Transport. Unlike Yggdrasil's
// single datagram PacketConn, tailcat is pairwise: each daemon runs one
// tailcat.Server (its persistent identity) and dials buddies as tailcat.Clients.
// A connection is bidirectional — both ends read and write envelopes — so one
// TCP connection per peer pair carries MSG/ACK/STATUS/PROBE both ways.
//
// The wire frame IS the AIMless envelope: a 20-byte header whose last two bytes
// are the little-endian payload length, followed by the payload. TCP/netstack
// removes Yggdrasil's MTU ceiling, so 32KiB FILE chunks fit unchanged.
//
// Reconnect follows the Phase 0 spike finding: a stale session cannot be revived
// by re-Ping alone, so on any connection error we evict the peer's Client and
// connection; the next Send recreates a fresh Client with the same persistent
// key. The meow handshake and dial run in the background so Send never blocks
// on them: the handshake gets its own budget (tailcat resends the meow every
// second because DERP drops packets sent to a key whose relay connection is
// still coming up), while the dial stays short and mail's retryLoop provides
// the retry cadence.
//
// Our Server and our outbound Clients share one node key, and a DERP relay
// delivers to only the most recently active connection for a key, so on a
// single self-hosted relay the server and a client can shadow each other.
// Tearing the handshake down early (the old 2s budget) restarted that shadowing
// on every attempt, which made a custom relay look permanently offline.

const tailcatKeyFile = "tailcat.key"

// tailcatPort is the TCP port AIMless speaks inside the tunnel.
const tailcatPort = 1

// tailcatDialTimeout bounds the TCP dial inside an already-handshaked tunnel.
// It must outlast WireGuard's 5s handshake retransmit: after a peer restarts,
// the first initiation can go unanswered because the peer still holds our old
// session, and WireGuard retries at 5s. A 2s budget gave up and destroyed the
// client before that retransmit could land, so the path never recovered. That
// is what broke on IPv4-only hosts (CI runners, containers), where magicsock
// cannot roam to a fresh direct endpoint and has to wait for the retransmit.
// Mail's retryLoop and presence provide the outer cadence, so the longer inner
// budget costs nothing on a healthy path.
const tailcatDialTimeout = 6 * time.Second

// tailcatDialAttempts is how many times a warm client is re-dialled before the
// whole client is rebuilt. Each dial sends a fresh WireGuard initiation, so a
// second attempt covers a peer that only answers the next one.
const tailcatDialAttempts = 2

// tailcatPingTimeout bounds the meow handshake, separately from the dial.
// tailcat resends the meow every second because DERP drops packets sent to a
// key whose relay connection is still coming up, so the handshake needs more
// than the old 2s all-in-one deadline: cutting it short tore the client down
// just as it became usable, and the peer never came online on a custom relay.
const tailcatPingTimeout = 6 * time.Second

// tailcatSilenceTimeout is how long we wait for *any* reply after sending
// reliable data (MSG/FILE) before declaring the path dead and rebuilding it.
// A tunnel can go silent without ever erroring: the peer restarted, and with no
// direct UDP path to roam to - DERP-only, the normal case inside a container or
// on a network that blocks UDP - WireGuard keeps retransmitting into a dead
// session indefinitely. readLoop would block forever, the dead connection would
// stay registered, and mail would keep writing into the void. When a direct path
// exists magicsock roams and recovers on its own, which is why this only bites
// DERP-only.
const tailcatSilenceTimeout = 10 * time.Second

// tailcatLivenessInterval is how often the watchdog looks for silent paths.
const tailcatLivenessInterval = 2 * time.Second

// tailcatEscalateAfter is how long a reliable send may go unanswered before the
// watchdog actively probes the path instead of merely waiting out
// tailcatSilenceTimeout. The probe dials a port the peer deliberately refuses,
// so a live tunnel answers with a RST in milliseconds while a dead DERP-only
// session never answers at all. That distinction lets us rebuild a dead path
// seconds earlier without tearing down a healthy-but-slow peer, which the long
// silence timeout alone cannot tell apart.
const tailcatEscalateAfter = 1 * time.Second

// tailcatProbeTimeout bounds the escalation probe. A live peer refuses the
// probe port almost instantly (measured under 10ms even over DERP); a dead
// session burns the whole budget. The budget is therefore how long we wait
// before concluding the path is gone, and it is kept short so escalation plus
// rebuild lands well inside tailcatSilenceTimeout.
const tailcatProbeTimeout = 1500 * time.Millisecond

// tailcatProbePort is a port no AIMless node listens on: the peer's OnTCP
// returns a nil handler for it, so netstack refuses the connection with a RST
// without ever registering it. Probing there tests the WireGuard session
// without disturbing the peer's view of the real connection.
const tailcatProbePort = uint16(9999)

// defaultDERPMapURL is the official Tailscale DERP map (~28 regions). The
// tailcat.dev default is only a 4-region subset; the official relays accept
// tailcat connections too, so we default to the full map.
const defaultDERPMapURL = "https://login.tailscale.com/derpmap/default"

// selfHostedRegionID is the DERP region ID used for a self-hosted relay. It is
// deliberately outside the public ranges (official 1-28, tailcat.dev 301-304).
const selfHostedRegionID tailcfg.DERPRegionID = 900

// regionCacheTTL is how long the DERP region list is cached before a refresh,
// so the picker stays current without a fetch on every open.
const regionCacheTTL = time.Hour

// pathStampMinInterval bounds how often one peer's path is re-sampled, so a
// burst of messages does not rebuild the status snapshot per packet.
const pathStampMinInterval = 2 * time.Second

// pathRefreshInterval is how often we are willing to disco-ping a peer we
// dialled but never accepted a tunnel from. The ping is not passive: it triggers
// the endpoint exchange that builds the very direct path it would report, so this
// is deliberately slow. An aged label is honest; spending relay traffic to paint a
// fresh one is not.
const pathRefreshInterval = 30 * time.Second

// pathPingTimeout bounds a background disco ping.
const pathPingTimeout = 8 * time.Second

// tailcatKeyset is the persisted identity: node key + pre-shared key + an
// optional fixed DERP region. The address is stable across restarts only when
// all three are restored together (the PSK is part of the address capability).
type tailcatKeyset struct {
	Key    string              `json:"key"`
	PSK    string              `json:"psk"`
	Region *tailcfg.DERPRegion `json:"region,omitempty"`
}

type TailcatNode struct {
	datadir string
	priv    key.NodePrivate
	psk     tailcat.PresharedKey
	server  *tailcat.Server
	// allowed is the set of node keys admitted when the policy is allowlist-only.
	// tailcat v0.8 replaced Server.AddAllowedClient with the AllowClient hook, so the
	// sets live here and the hook reads them. The hook must be non-nil under either
	// policy: a nil AllowClient admits everybody, which on the open policy would be
	// almost right but would let a blocked peer through, while an empty set admits
	// nobody, which is what allowlist mode wants before any buddy is added.
	allowed tailcat.KeySet
	// denied is the veto the open policy is made of: everyone is admitted except the
	// keys in here. It stays loaded in both modes so that switching policies cannot
	// quietly un-block anyone, and it is what makes blocking mean something when there
	// is no allow list to revoke them from.
	denied tailcat.KeySet
	// admitted and deniedMirror mirror what was last published into each KeySet, so
	// SetAdmissionPolicy can diff against it. They exist because a KeySet has no list
	// accessor and cannot be replaced wholesale: it holds a mutex that the server keeps
	// a pointer into via the Contains hook. Guarded by mu. They are bookkeeping, never
	// policy - Mail decides who belongs in each one.
	admitted     map[string]key.NodePublic
	deniedMirror map[string]key.NodePublic
	// allowlistOnly is the admission policy in force: false (the default) admits any
	// peer that can complete a handshake, true admits only the keys in allowed. Loaded
	// from config.json at startup and republished by SetAdmissionPolicy. Guarded by mu.
	allowlistOnly bool
	// refused records peers that tried to dial our server and were turned away by the
	// AllowClient hook: node key hex -> unix ms of the last attempt. It exists because a
	// refused handshake is otherwise silent - OnTCP never runs, so no message arrives, no
	// contact prompt fires, and the sender sits on "sending..." while the receiver has no
	// idea anyone tried. That is one-sided pairing. It is bookkeeping for the status op,
	// never policy: it admits nobody. Guarded by mu, bounded by noteRefused.
	refused        map[string]int64
	logger         *aimlessLogger
	relay          RelayConfig
	derpMapURL     string
	regionsCache   []RegionInfo
	regionByHost   map[string]RegionInfo // DERP node hostname -> region (current-region lookup)
	regionsCacheAt time.Time

	mu         sync.Mutex
	addrs      map[string]string          // peer hex -> tailcat address (dial target)
	clients    map[string]*tailcat.Client // peer hex -> our outbound client
	conns      map[string]net.Conn        // peer hex -> live bidirectional connection
	connects   map[string]chan struct{}   // peer hex -> in-flight/last connection attempt
	awaitReply map[string]int64           // peer hex -> ms of the oldest reliable send still unanswered
	// paths is the status op's per-peer path list: the last reading we took for
	// each peer. Readings survive an evicted connection (see evictConn) and carry
	// the time they were taken, so the UI can age them instead of implying they
	// are live.
	paths       map[string]peerPath
	pathStamp   map[string]int64 // peer hex -> ms of the last path sample
	pathAsked   map[string]int64 // peer hex -> ms of the last background ping
	pathPinging map[string]bool  // peer hex -> a ping is in flight
	// pathSource overrides the accepted-tunnel lookup. Tests inject it so the
	// stamping decision can be exercised without a live server or relay.
	pathSource func() []peerPath
	hmu        sync.RWMutex
	onPacket   func(from PeerID, payload []byte)
	onPathUp   func(PeerID)
	closeOnce  sync.Once
	probeMu    sync.Mutex
	probeUp    bool
	probeErr   string
	stopCh     chan struct{}
}

// NewTransport constructs the tailcat transport. peers/listenURLs are Yggdrasil
// concepts and are ignored; the relay region comes from the keyset or config.
func NewTransport(datadir string, peers, listenURLs []string, log *aimlessLogger) (Transport, error) {
	return newTailcatNode(datadir, nil, log)
}

// newTailcatNode builds a TailcatNode. region overrides the keyset's region
// (tests inject an in-process local DERP); nil means use the keyset's region or
// let tailcat pick the nearest public relay.
func newTailcatNode(datadir string, region *tailcfg.DERPRegion, log *aimlessLogger) (*TailcatNode, error) {
	if err := os.MkdirAll(datadir, 0o700); err != nil {
		return nil, fmt.Errorf("create datadir: %w", err)
	}
	ks, err := loadOrCreateTailcatKey(datadir)
	if err != nil {
		return nil, err
	}
	var priv key.NodePrivate
	if err := priv.UnmarshalText([]byte(ks.Key)); err != nil {
		return nil, fmt.Errorf("parse tailcat key: %w", err)
	}
	var psk tailcat.PresharedKey
	if err := psk.UnmarshalText([]byte(ks.PSK)); err != nil {
		return nil, fmt.Errorf("parse tailcat psk: %w", err)
	}
	relay := loadRelayConfig(datadir)
	derpMapURL := relay.DERPMapURL
	if derpMapURL == "" {
		derpMapURL = defaultDERPMapURL
	}
	regionID := relay.RegionID
	if region == nil {
		if r := regionForRelay(relay); r != nil {
			region = r // self-hosted relay
			regionID = 0
		} else {
			region = ks.Region
		}
	} else {
		derpMapURL = "" // injected region (tests): no DERP map fetch
	}
	// The admission policy is read with the rest of the persisted config, before the
	// server starts: the hook installed by startServer reads it, so the first
	// handshake after a restart must already see the mode the user chose. Absent from
	// config.json (every install predating the field) means the open default.
	t := &TailcatNode{
		datadir:       datadir,
		priv:          priv,
		psk:           psk,
		logger:        log,
		relay:         relay,
		derpMapURL:    derpMapURL,
		addrs:         make(map[string]string),
		admitted:      make(map[string]key.NodePublic),
		deniedMirror:  make(map[string]key.NodePublic),
		refused:       make(map[string]int64),
		allowlistOnly: loadAllowlistOnly(datadir),
		clients:       make(map[string]*tailcat.Client),
		conns:         make(map[string]net.Conn),
		connects:      make(map[string]chan struct{}),
		awaitReply:    make(map[string]int64),
		pathStamp:     make(map[string]int64),
		pathAsked:     make(map[string]int64),
		pathPinging:   make(map[string]bool),
	}
	if err := t.startServer(region, regionID, derpMapURL); err != nil {
		return nil, err
	}
	// If the region was auto-picked (no explicit region or self-hosted relay),
	// persist it so the address is stable across restarts and can use the short
	// RegionID form. Injected regions (tests) and self-hosted relays are skipped.
	if region == nil && relay.RegionID == 0 {
		t.persistAutoRegion()
	}
	t.stopCh = make(chan struct{})
	t.probeUp = true // optimistic until the first probe completes
	go t.probeRelayLoop()
	go t.livenessLoop()
	return t, nil
}

// startServer creates and starts the tailcat.Server with the given relay. The
// OnTCP handler closes over t, so it survives a server swap.
func (t *TailcatNode) startServer(region *tailcfg.DERPRegion, regionID int, derpMapURL string) error {
	logf := func(format string, args ...any) { t.logger.Printf(format, args...) }
	t.server = &tailcat.Server{
		AllowClient:  t.allowClient, // must stay non-nil; see allowClient
		Key:          t.serverKey(),
		PresharedKey: t.psk,
		Region:       region,
		RegionID:     tailcfg.DERPRegionID(regionID),
		DERPMapURL:   derpMapURL,
		Logf:         logf,
		OnTCP: func(port uint16) func(net.Conn) {
			if port != tailcatPort {
				return nil
			}
			return func(c net.Conn) {
				peerHex := t.peerKeyHex(c)
				if peerHex == "" {
					c.Close()
					return
				}
				t.registerConn(peerHex, c)
				t.readLoop(peerHex, c) // blocks until the connection closes
			}
		},
	}
	if err := t.server.Start(); err != nil {
		return fmt.Errorf("start tailcat server: %w", err)
	}
	return nil
}

func loadOrCreateTailcatKey(datadir string) (*tailcatKeyset, error) {
	path := filepath.Join(datadir, tailcatKeyFile)
	data, err := os.ReadFile(path)
	if err == nil {
		var ks tailcatKeyset
		if jerr := json.Unmarshal(data, &ks); jerr != nil || ks.Key == "" || ks.PSK == "" {
			return nil, fmt.Errorf("corrupt %s", path)
		}
		return &ks, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	priv := key.NewNode()
	psk := tailcat.NewPresharedKey()
	kt, err := priv.MarshalText()
	if err != nil {
		return nil, err
	}
	pt, err := psk.MarshalText()
	if err != nil {
		return nil, err
	}
	ks := &tailcatKeyset{Key: string(kt), PSK: string(pt)}
	blob, err := json.MarshalIndent(ks, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(blob, '\n'), 0o600); err != nil {
		return nil, fmt.Errorf("write key file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, fmt.Errorf("rename key file: %w", err)
	}
	return ks, nil
}

// --- identity ---

func (t *TailcatNode) Pub() PeerID {
	raw := t.priv.Public().Raw32()
	return PeerID(raw[:])
}

// Address returns the tailcat address. For a public DERP region it uses the
// short RegionID-only form (like the tailcat CLI): the dialing peer resolves the
// region from the DERP map once. A self-hosted relay embeds its custom region
// instead (it is not in the public map) - longer, but self-contained.
func (t *TailcatNode) Address() string {
	long := t.server.TailcatAddr()
	t.mu.Lock()
	rc := t.relay
	t.mu.Unlock()
	if rc.Hostname == "" && rc.RegionID != 0 {
		if ci, err := tailcat.ParseAddr(long); err == nil {
			ci.Region = nil
			ci.RegionID = tailcfg.DERPRegionID(rc.RegionID)
			return string(ci.Addr())
		}
	}
	return string(long)
}

// persistAutoRegion records the region the server auto-picked (nearest by
// netcheck) so it is stable across restarts: otherwise a restart could pick a
// different region and change the address, staling invites. It also lets Address
// use the short RegionID form.
func (t *TailcatNode) persistAutoRegion() {
	cur, _ := t.Regions()
	if cur.ID == 0 {
		return // offline or unidentified: keep the long form, retry next start
	}
	t.mu.Lock()
	t.relay.RegionID = cur.ID
	rc := t.relay
	t.mu.Unlock()
	if err := saveRelayConfig(t.datadir, rc); err != nil {
		t.logger.Printf("persist auto region: %v", err)
	}
}

func (t *TailcatNode) Stop() {
	t.closeOnce.Do(func() {
		if t.stopCh != nil {
			close(t.stopCh)
		}
		t.mu.Lock()
		for _, c := range t.conns {
			c.Close()
		}
		for _, cl := range t.clients {
			cl.Close()
		}
		t.conns = map[string]net.Conn{}
		t.clients = map[string]*tailcat.Client{}
		t.mu.Unlock()
		t.server.Close()
	})
}

// --- handlers ---

func (t *TailcatNode) SetHandlers(onPacket func(from PeerID, payload []byte), onPathUp func(PeerID)) {
	t.hmu.Lock()
	t.onPacket = onPacket
	t.onPathUp = onPathUp
	t.hmu.Unlock()
}

func (t *TailcatNode) packetHandler() func(from PeerID, payload []byte) {
	t.hmu.RLock()
	defer t.hmu.RUnlock()
	return t.onPacket
}

func (t *TailcatNode) firePathUp(peerHex string) {
	t.hmu.RLock()
	h := t.onPathUp
	t.hmu.RUnlock()
	if h != nil {
		if pid, err := peerIDFromHex(peerHex); err == nil {
			h(pid)
		}
	}
}

// --- peer address registry / admission ---

// AddPeerAddr registers a buddy's dial address so we can dial it. It no longer
// admits the peer's key: knowing how to reach someone is not the same decision
// as letting them reach us, and admission has to stay revocable. Who may dial us
// is published by SetAdmissionPolicy, which Mail calls whenever the policy behind
// it changes.
func (t *TailcatNode) AddPeerAddr(id PeerID, addr string) {
	peerHex := hex.EncodeToString(id)
	t.mu.Lock()
	t.addrs[peerHex] = addr
	t.mu.Unlock()
}

// SetAdmissionPolicy publishes the admission policy - the mode plus both complete lists
// behind it - and drops every peer who loses access as a result.
//
// With allowlistOnly true the admitted set is exactly `allowed`. With it false everybody
// is admitted except the keys in `denied`. Both lists are whole sets, never deltas, so the
// call reconciles: anyone who no longer passes the policy now in force is revoked, whether
// they left a list or the mode changed underneath them.
//
// Teardown therefore follows the EFFECTIVE policy rather than either list on its own, and
// that is the only reading that survives a switch. Turning allowlist mode on must drop the
// peers it has just excluded, who were connected a moment earlier under the open policy;
// turning it off must drop nobody except the deny list, which is exactly what blocking was
// always meant to do.
//
// It is a diff rather than a rebuild because a KeySet cannot be replaced (it holds a mutex
// the server keeps a pointer into) and has no list accessor, so the two mirrors are what
// make "who is in there now" knowable.
//
// Revoking admission is only half of it: tailcat consults AllowClient when a client
// connects, so a peer that is already connected keeps its tunnel until DisconnectClient
// says otherwise. Both halves are what turn block from "denied at the next restart" into
// "unreachable now". Our own outbound side is torn down too, otherwise we would hold a
// client to a peer we have just banned.
//
// The stored dial address is deliberately left alone. Blocking has to stay reversible
// without a fresh invite exchange, so only admission and the live session are withdrawn.
func (t *TailcatNode) SetAdmissionPolicy(allowlistOnly bool, allowed []PeerID, denied []PeerID) {
	wantAllowed := admissionSet(allowed)
	wantDenied := admissionSet(denied)

	type revoked struct {
		peerHex string
		np      key.NodePublic
		conn    net.Conn
	}
	var gone []revoked

	t.mu.Lock()
	oldAdmitted, oldDenied := t.admitted, t.deniedMirror
	t.allowlistOnly = allowlistOnly
	// Both KeySets are kept in step in both modes. Publishing the allow list while the
	// open policy is in force costs nothing and means a switch to allowlist mode is
	// decided by the mode alone, not by whatever happened to be in the set last.
	for peerHex, np := range oldAdmitted {
		if _, ok := wantAllowed[peerHex]; !ok {
			t.allowed.Remove(np)
		}
	}
	for peerHex, np := range wantAllowed {
		if _, ok := oldAdmitted[peerHex]; !ok {
			t.allowed.Add(np)
		}
	}
	for peerHex, np := range oldDenied {
		if _, ok := wantDenied[peerHex]; !ok {
			t.denied.Remove(np)
		}
	}
	for peerHex, np := range wantDenied {
		if _, ok := oldDenied[peerHex]; !ok {
			t.denied.Add(np)
		}
	}
	t.admitted, t.deniedMirror = wantAllowed, wantDenied

	// The candidates for teardown are everyone either mirror believed had a right to be
	// here, plus everyone actually holding a session. The second half is what the open
	// policy needs: a peer we never added is in neither mirror, and blocking or narrowing
	// the policy has to reach them anyway.
	candidates := make(map[string]key.NodePublic, len(oldAdmitted)+len(oldDenied)+len(t.conns)+len(t.clients))
	for peerHex, np := range oldAdmitted {
		candidates[peerHex] = np
	}
	for peerHex, np := range oldDenied {
		candidates[peerHex] = np
	}
	for peerHex := range t.conns {
		if np, err := nodePublicFromPeerHex(peerHex); err == nil {
			candidates[peerHex] = np
		}
	}
	for peerHex := range t.clients {
		if np, err := nodePublicFromPeerHex(peerHex); err == nil {
			candidates[peerHex] = np
		}
	}
	for peerHex, np := range candidates {
		if t.admitsLocked(np) {
			continue
		}
		_, wasAdmitted := oldAdmitted[peerHex]
		conn, client := t.conns[peerHex], t.clients[peerHex]
		if !wasAdmitted && conn == nil && client == nil {
			continue // never admitted and not connected: nothing to drop, nothing honest to log
		}
		gone = append(gone, revoked{peerHex: peerHex, np: np, conn: conn})
	}

	// A refusal the new policy no longer stands behind is the record of a question that
	// has been answered. Leaving it in place would keep offering the user a peer to
	// approve that already connects, and a record whose subject has changed status is not
	// an audit trail. Doing it from the effective decision rather than from the add loop
	// is what clears the refusals a switch to the open policy made obsolete.
	for peerHex := range t.refused {
		np, err := nodePublicFromPeerHex(peerHex)
		if err != nil {
			continue
		}
		if t.admitsLocked(np) {
			delete(t.refused, peerHex)
		}
	}
	t.mu.Unlock()

	// Outside the lock: DisconnectClient takes a tailcat lock, and closing a conn
	// wakes readLoop, which returns through evictConn and wants mu.
	for _, r := range gone {
		if t.server != nil {
			t.server.DisconnectClient(r.np)
		}
		t.evictConn(r.peerHex, r.conn)
		t.logger.Printf("tailcat: admission revoked for %s - dropped the tunnel", shortHex(r.peerHex))
	}
}

// admissionSet turns a published peer list into the keyed form the mirrors use: peer hex -
// which on this transport is the node key - to node public key. An id that is not 32 bytes
// cannot name a node key, so it is dropped rather than guessed at.
func admissionSet(ids []PeerID) map[string]key.NodePublic {
	want := make(map[string]key.NodePublic, len(ids))
	for _, id := range ids {
		np, err := nodePublicFromPeerID(id)
		if err != nil {
			continue
		}
		want[hex.EncodeToString(id)] = np
	}
	return want
}

// nodePublicFromPeerHex reads a per-peer map key back into the node key it is.
func nodePublicFromPeerHex(peerHex string) (key.NodePublic, error) {
	id, err := peerIDFromHex(peerHex)
	if err != nil {
		return key.NodePublic{}, err
	}
	return nodePublicFromPeerID(id)
}

// admitsLocked is the decision the policy in force makes, with no bookkeeping. Callers
// hold mu; a KeySet's own lock is taken inside it, never the other way round.
func (t *TailcatNode) admitsLocked(k key.NodePublic) bool {
	if t.allowlistOnly {
		return t.allowed.Contains(k)
	}
	return !t.denied.Contains(k)
}

// refusedWindow is how long a refused handshake stays reportable. One-sided pairing
// needs the attempt to outlive the moment it happened - the user may not open the client
// for hours - but a permanent record of every stranger that knocked is a history nobody
// asked for and a map nobody shrinks.
const refusedWindow = 24 * time.Hour

// refusedMax is how many refusals RefusedPeers reports, newest attempt first. It bounds
// the status reply; the write path bounds the map.
const refusedMax = 64

// refusedMapMax is how far the refused map may grow before a write prunes it. It is
// looser than refusedMax on purpose: pruning on every insert would be an O(n) walk on the
// handshake path, and the read already reports only the newest refusedMax.
const refusedMapMax = 4 * refusedMax

// allowClient is the server's admission hook. It reports exactly what the policy in force
// says and, when it says no, records the attempt - so a refusal shows up in status instead
// of vanishing into the relay.
//
// The decision is t.admitsLocked and nothing else: on the open policy a peer that is not on
// the deny list gets through without ever appearing in any list we published, and nothing
// here can admit a peer the policy has not published. Because the record is only written on
// the false path, a peer admitted under the open policy can never show up as refused.
//
// The hook must stay installed under the open policy too, even though "admit everyone" looks
// like a job for no hook at all: a nil AllowClient admits everybody, which would sail a
// blocked peer straight through. An empty allowed set admits nobody, which is what allowlist
// mode wants before any buddy is added.
//
// Recording takes mu for a single map store. tailcat calls this during the handshake, so the
// hook must stay cheap and must never call back into the transport under the lock.
func (t *TailcatNode) allowClient(k key.NodePublic) bool {
	t.mu.Lock()
	admit := t.admitsLocked(k)
	t.mu.Unlock()
	if admit {
		return true
	}
	t.noteRefused(k)
	return false
}

// noteRefused records that a peer was turned away at the handshake.
func (t *TailcatNode) noteRefused(k key.NodePublic) {
	raw := k.Raw32()
	peerHex := hex.EncodeToString(raw[:])
	now := time.Now().UnixMilli()
	t.mu.Lock()
	if t.refused == nil {
		t.refused = make(map[string]int64)
	}
	t.refused[peerHex] = now
	if len(t.refused) > refusedMapMax {
		t.pruneRefusedLocked(now)
	}
	t.mu.Unlock()
}

// pruneRefusedLocked drops refusals that aged out of the window and, if the map is still
// over the report cap, the oldest ones. Any node that can reach our relay can knock as
// often and under as many keys as it likes, so without a bound the record of being refused
// becomes a way to grow our memory. Callers hold mu.
func (t *TailcatNode) pruneRefusedLocked(now int64) {
	cutoff := now - refusedWindow.Milliseconds()
	for peerHex, last := range t.refused {
		if last < cutoff {
			delete(t.refused, peerHex)
		}
	}
	for len(t.refused) > refusedMax {
		oldest, oldestAt := "", int64(0)
		for peerHex, last := range t.refused {
			if oldest == "" || last < oldestAt {
				oldest, oldestAt = peerHex, last
			}
		}
		delete(t.refused, oldest)
	}
}

// RefusedPeers is the status op's "refused" list: peers we turned away at the handshake,
// newest attempt first. Entries past refusedWindow are skipped here rather than deleted, so
// reading status stays a read, and the result is capped at refusedMax so a client never has
// to render a flood of retries.
//
// The hex is the node key, which on this transport IS the PeerID, so an entry can be passed
// straight to the approve op. That is the point: approval by key alone, with no dial address
// ever exchanged, which is all one-sided pairing has to work with.
func (t *TailcatNode) RefusedPeers() []refusedPeer {
	now := time.Now().UnixMilli()
	cutoff := now - refusedWindow.Milliseconds()
	t.mu.Lock()
	out := make([]refusedPeer, 0, len(t.refused))
	for peerHex, last := range t.refused {
		if last < cutoff {
			continue
		}
		out = append(out, refusedPeer{Node: peerHex, Last: last})
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Last != out[j].Last {
			return out[i].Last > out[j].Last
		}
		return out[i].Node < out[j].Node
	})
	if len(out) > refusedMax {
		out = out[:refusedMax]
	}
	return out
}

// ForgetPeer removes the peer from every transport registry: dial address, admitted
// set, live session, and the per-peer path readings and bookkeeping behind them.
// Mail calls it when a relationship is severed, where leaving anything behind would
// mean either dialling someone the user just removed or showing a path label for a
// peer the daemon no longer knows.
//
// Forgetting is total; evicting is not. evictConn keeps the path reading on purpose,
// because a dropped tunnel says nothing about the relationship - the last transfer is
// still the best answer the UI has, and it ages honestly via its timestamp. A
// forgotten peer has no relationship to describe, so the reading goes with it, along
// with the ping slots and the dial attempt slot that only make sense for a peer we
// still intend to reach.
func (t *TailcatNode) ForgetPeer(id PeerID) {
	peerHex := hex.EncodeToString(id)
	t.mu.Lock()
	np, wasAdmitted := t.admitted[peerHex]
	conn := t.conns[peerHex]
	delete(t.addrs, peerHex)
	delete(t.admitted, peerHex)
	delete(t.connects, peerHex)
	delete(t.awaitReply, peerHex)
	delete(t.paths, peerHex)
	delete(t.pathStamp, peerHex)
	delete(t.pathAsked, peerHex)
	delete(t.pathPinging, peerHex)
	t.mu.Unlock()
	// Outside the lock, exactly as in SetAdmissionPolicy: DisconnectClient takes a
	// tailcat lock, and closing the conn re-enters through evictConn.
	if wasAdmitted {
		t.allowed.Remove(np)
		if t.server != nil {
			t.server.DisconnectClient(np)
		}
	}
	t.evictConn(peerHex, conn)
	t.logger.Printf("tailcat: forgot %s - address, admission, session and path state dropped", shortHex(peerHex))
}

// DropTunnel tears a peer's live session down and changes nothing else: the dial
// address, the admitted set and the path readings all stay exactly as they were.
// That is what a declined contact request needs. The peer stays able to dial us, so
// their next message establishes a fresh tunnel, arrives, and asks the user again;
// and we keep their address, so we can still reach them in the meantime. Withdrawing
// admission is block, which answers a different question - and a peer refused at the
// handshake never reaches the prompt at all, so a decline that revoked admission
// would be indistinguishable from a ban.
//
// This is an eviction, not a forgetting. Like evictConn it deliberately keeps the
// path reading, because the relationship that reading describes survives the dropped
// session; contrast ForgetPeer, where there is no relationship left to describe.
//
// The lock order is SetAdmissionPolicy's and ForgetPeer's: the state is read under mu,
// which is then released, and only after that do DisconnectClient and the close run -
// DisconnectClient takes a tailcat lock, and closing a conn wakes readLoop, which
// returns through evictConn and wants mu.
//
// A peer we never heard of is a no-op: there is no admitted key to disconnect, no conn
// and no client to close, and no log line claiming a tunnel that was never there. The
// same early return covers a transport with no server at all, where DisconnectClient
// would panic on the nil receiver.
func (t *TailcatNode) DropTunnel(id PeerID) {
	peerHex := hex.EncodeToString(id)
	t.mu.Lock()
	np, wasAdmitted := t.admitted[peerHex]
	conn := t.conns[peerHex]
	client := t.clients[peerHex]
	t.mu.Unlock()
	if !wasAdmitted && conn == nil && client == nil {
		return // unknown peer: no session to drop, and nothing honest to log
	}
	dropped := conn != nil || client != nil
	if wasAdmitted && t.server != nil {
		// Outside the lock, exactly as in SetAdmissionPolicy and ForgetPeer.
		if t.server.DisconnectClient(np) {
			dropped = true
		}
	}
	t.evictConn(peerHex, conn)
	if dropped {
		t.logger.Printf("tailcat: dropped the tunnel to %s - admission and address kept", shortHex(peerHex))
	}
}

func (t *TailcatNode) addrFor(peerHex string) string {
	t.mu.Lock()
	addr := t.addrs[peerHex]
	t.mu.Unlock()
	if addr == "" {
		return ""
	}
	// Addresses published before the server key was derived carry the peer's
	// identity as the server key. Recompute the current form from the PSK the
	// address already carries, so old stored addresses keep working without
	// re-exchanging invites.
	ci, err := tailcat.ParseAddr(tailcat.Addr(addr))
	if err != nil {
		return addr
	}
	pid, err := peerIDFromHex(peerHex)
	if err != nil {
		return addr
	}
	np, err := nodePublicFromPeerID(pid)
	if err != nil || ci.ServerPublic.NodePublic != np {
		return addr
	}
	sk := deriveKey(ci.PresharedKey, serverKeyLabel)
	if sk.IsZero() {
		return addr
	}
	ci.ServerPublic = tailcat.NodePublic{NodePublic: sk.Public()}
	return string(ci.Addr())
}

// peerKeyHex extracts the authenticated peer node key from an accepted conn.
// v0.7.0 exposes this via PeerEnv (TAILCAT_PEER_KEY), not an exported PeerKey.
func (t *TailcatNode) peerKeyHex(c net.Conn) string {
	for _, kv := range t.server.PeerEnv(c.LocalAddr(), c.RemoteAddr()) {
		if strings.HasPrefix(kv, "TAILCAT_PEER_KEY=") {
			s := strings.TrimPrefix(kv, "TAILCAT_PEER_KEY=")
			s = strings.TrimPrefix(s, "nodekey:")
			if raw, err := hex.DecodeString(s); err == nil && len(raw) == 32 {
				return s
			}
		}
	}
	return ""
}

// --- connection lifecycle ---

func (t *TailcatNode) registerConn(peerHex string, c net.Conn) {
	t.mu.Lock()
	old := t.conns[peerHex]
	t.conns[peerHex] = c
	delete(t.awaitReply, peerHex) // the peer dialled us, so the path is alive
	t.mu.Unlock()
	if old != nil && old != c {
		old.Close()
	}
	t.firePathUp(peerHex)
	// A freshly accepted tunnel is the best moment to learn its path: the
	// handshake is what discovered the endpoint, so the answer is current.
	t.stampPath(peerHex)
}

// evictConn drops a peer's connection and client. When c is a specific conn
// that is no longer the current one, only that stale conn is closed: its death
// says nothing about the client we have since rebuilt, and closing that would
// kill a freshly completed handshake (the reconnect case).
func (t *TailcatNode) evictConn(peerHex string, c net.Conn) {
	t.mu.Lock()
	stale := c != nil && t.conns[peerHex] != c
	var cl *tailcat.Client
	if !stale {
		delete(t.conns, peerHex)
		delete(t.awaitReply, peerHex)
		// The path reading is deliberately kept: it describes the last transfer we
		// really made, which remains the best answer the UI has. It carries the
		// time it was taken, so the label ages instead of lying about being live.
		cl = t.clients[peerHex]
		delete(t.clients, peerHex)
	}
	t.mu.Unlock()
	if c != nil {
		c.Close()
	}
	if cl != nil {
		cl.Close()
	}
}

func (t *TailcatNode) readLoop(peerHex string, c net.Conn) {
	pid, err := peerIDFromHex(peerHex)
	if err != nil {
		c.Close()
		return
	}
	for {
		env, err := readEnvelope(c)
		if err != nil {
			t.evictConn(peerHex, c)
			return
		}
		t.noteInbound(peerHex)
		if h := t.packetHandler(); h != nil {
			h(pid, env)
		}
	}
}

// noteInbound records proof of life and samples the path. Anything arriving from
// the peer means the path works, so whatever reliable send we were waiting on is
// answered, and the tunnel carrying it is exactly what the UI should describe.
func (t *TailcatNode) noteInbound(peerHex string) {
	t.mu.Lock()
	delete(t.awaitReply, peerHex)
	t.mu.Unlock()
	t.stampPath(peerHex)
}

// noteReliableSend arms the silence watchdog for MSG/FILE only. One-way traffic
// (STATUS, PROBE) must not arm it: a quiet peer legitimately never replies, and
// tearing down a healthy connection every few seconds would churn the relay.
func (t *TailcatNode) noteReliableSend(peerHex string, payload []byte) {
	if len(payload) < 2 {
		return
	}
	switch EnvelopeType(payload[1]) {
	case TypeMsg, TypeFile:
	default:
		return
	}
	now := time.Now().UnixMilli()
	t.mu.Lock()
	if _, waiting := t.awaitReply[peerHex]; !waiting {
		t.awaitReply[peerHex] = now // keep the oldest unanswered send
	}
	t.mu.Unlock()
}

// livenessLoop rebuilds paths that went silent. Evicting the connection also
// closes the client, so the next send builds a fresh one and re-handshakes
// instead of reusing a session the peer no longer knows about.
func (t *TailcatNode) livenessLoop() {
	tick := time.NewTicker(tailcatLivenessInterval)
	defer tick.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-tick.C:
		}
		t.reapSilentPeers(time.Now().UnixMilli())
	}
}

// reapSilentPeers evicts peers whose reliable send has gone unanswered for
// tailcatSilenceTimeout, and - sooner - peers whose path fails an active probe.
// Split out so it is testable without a real tunnel.
//
// Two tiers. A send silent for the full tailcatSilenceTimeout is evicted
// unconditionally: the backstop for a dead DERP-only tunnel that never errors.
// A send silent only since tailcatEscalateAfter is probed first: a dial to a
// port the peer refuses returns a RST in milliseconds on a live path but times
// out on a dead one, so a dead path is rebuilt seconds earlier without churning
// a healthy peer that is merely slow to answer.
func (t *TailcatNode) reapSilentPeers(nowMs int64) {
	hardMs := tailcatSilenceTimeout.Milliseconds()
	escMs := tailcatEscalateAfter.Milliseconds()

	t.mu.Lock()
	var dead []string
	deadConns := make(map[string]net.Conn)
	type suspect struct {
		peer string
		cl   *tailcat.Client
		c    net.Conn
	}
	var suspects []suspect
	for peer, since := range t.awaitReply {
		age := nowMs - since
		switch {
		case age >= hardMs:
			dead = append(dead, peer)
			if c := t.conns[peer]; c != nil {
				deadConns[peer] = c
			}
		case age >= escMs:
			// Only an outbound client can be probed; a peer that dialled in
			// has no warm client of ours, so it falls back to the hard tier.
			if cl := t.clients[peer]; cl != nil {
				suspects = append(suspects, suspect{peer: peer, cl: cl, c: t.conns[peer]})
			}
		}
	}
	for _, peer := range dead {
		delete(t.awaitReply, peer)
	}
	t.mu.Unlock()

	for _, peer := range dead {
		c := deadConns[peer]
		if c == nil {
			continue // already torn down by a read error
		}
		t.logger.Printf("tailcat: no reply from %s for %s - rebuilding the path",
			shortHex(peer), tailcatSilenceTimeout)
		t.evictConn(peer, c)
	}

	// Probes run concurrently. Each costs up to tailcatProbeTimeout and the
	// liveness loop ticks every tailcatLivenessInterval, so probing silent
	// peers one after another would let the first few push later ones past
	// their turn at the hard tier.
	early := make([]string, 0, len(suspects))
	earlyConns := make(map[string]net.Conn, len(suspects))
	var wg sync.WaitGroup
	var found sync.Mutex
	for _, s := range suspects {
		wg.Add(1)
		go func(s suspect) {
			defer wg.Done()
			if !t.probePathDead(s.cl) {
				return // live path: the reply is merely slow, so keep waiting
			}
			// The probe spent tailcatProbeTimeout; a reply may have
			// landed or the conn may have been rebuilt meanwhile.
			// Evict only if we are still waiting on the very
			// connection we probed. A nil cur also matches, and
			// evictConn takes that: a send awaiting a reply with no
			// connection behind it is exactly the stale client this
			// tier exists to clear.
			t.mu.Lock()
			_, waiting := t.awaitReply[s.peer]
			cur := t.conns[s.peer]
			t.mu.Unlock()
			if !waiting || cur != s.c {
				return
			}
			found.Lock()
			early = append(early, s.peer)
			earlyConns[s.peer] = cur
			found.Unlock()
		}(s)
	}
	wg.Wait()

	for _, peer := range early {
		t.logger.Printf("tailcat: path to %s failed the liveness probe - rebuilding early",
			shortHex(peer))
		t.evictConn(peer, earlyConns[peer])
	}
}

// shortHex truncates a peer hex to a loggable prefix.
func shortHex(peerHex string) string {
	if len(peerHex) > 8 {
		return peerHex[:8]
	}
	return peerHex
}

// probePathDead reports whether the peer's warm client can no longer reach it.
// It dials tailcatProbePort, which a live peer refuses with a RST, so any
// prompt answer - even a refusal - means the path works; only running the clock
// out (context deadline) means the session is dead. The probe is
// non-destructive: the peer refuses it at the netstack layer, so the real
// connection is never registered or torn down.
func (t *TailcatNode) probePathDead(cl *tailcat.Client) bool {
	ctx, cancel := context.WithTimeout(context.Background(), tailcatProbeTimeout)
	defer cancel()
	if c, err := cl.DialTCPPort(ctx, tailcatProbePort); err == nil && c != nil {
		c.Close()
	}
	return ctx.Err() != nil
}

// errConnectPending is the transport's transient "not yet": callers keep their
// short deadlines and the next attempt finds a live connection. API handlers
// recognise it via errTransportPending and must not report it as a failure.
var errConnectPending = errTransportPending

// connFor returns a live connection to a peer, dialing in the background if
// necessary. At most one attempt per peer is in flight, so two clients cannot
// coexist and shadow each other on the relay.
//
// The meow handshake and the dial run back-to-back in the same goroutine. That
// ordering matters: our server and our client share one node key, and a DERP
// relay delivers only to the most recently active connection for a key. The
// client is the last writer right after its meow, so dialling immediately keeps
// the handshake response addressed to it; splitting the two lets our server ack
// a meow in between and steal delivery. A failed attempt is torn down and
// rebuilt, which is what breaks the shadowing on a single self-hosted relay.
func (t *TailcatNode) connFor(peerHex string) (net.Conn, error) {
	t.mu.Lock()
	c := t.conns[peerHex]
	done := t.connects[peerHex]
	t.mu.Unlock()
	if c != nil {
		return c, nil
	}
	if done != nil {
		select {
		case <-done:
			// Attempt finished; fall through and retry if still no conn.
		default:
			return nil, errConnectPending
		}
	}
	addr := t.addrFor(peerHex)
	if addr == "" {
		return nil, fmt.Errorf("no tailcat address for peer %s", peerHex)
	}
	done = make(chan struct{})
	t.mu.Lock()
	if cur := t.connects[peerHex]; cur != nil {
		select {
		case <-cur:
		default:
			t.mu.Unlock()
			return nil, errConnectPending
		}
	}
	if c := t.conns[peerHex]; c != nil {
		t.mu.Unlock()
		return c, nil
	}
	t.connects[peerHex] = done
	t.mu.Unlock()
	go t.connectPeer(peerHex, addr, done)
	return nil, errConnectPending
}

// connectPeer performs the meow handshake and the dial as one sequence, then
// publishes the connection. On failure it drops the client so the next attempt
// rebuilds it: a stale session cannot be revived by re-Ping alone (Phase 0).
func (t *TailcatNode) connectPeer(peerHex, addr string, done chan struct{}) {
	defer close(done)
	if t.stopped() {
		return
	}
	t.mu.Lock()
	cl := t.clients[peerHex]
	t.mu.Unlock()
	if cl == nil {
		cl = t.newClient(addr, t.priv)
	}
	pctx, pcancel := context.WithTimeout(context.Background(), tailcatPingTimeout)
	_, err := cl.Ping(pctx)
	pcancel()
	var c net.Conn
	if err == nil {
		// Re-dial the warm client rather than rebuilding: each dial sends a
		// fresh WireGuard initiation, so we retry at our own cadence instead
		// of waiting for WireGuard's 5s retransmit.
		for attempt := 0; attempt < tailcatDialAttempts; attempt++ {
			dctx, dcancel := context.WithTimeout(context.Background(), tailcatDialTimeout)
			c, err = cl.DialTCPPort(dctx, tailcatPort)
			dcancel()
			if err == nil {
				break
			}
		}
	}
	if err != nil {
		t.logger.Printf("tailcat: connect to %s failed: %v", peerHex[:8], err)
		// A failed dial can return a non-nil interface wrapping a typed-nil
		// conn, so only the client is closed here.
		cl.Close()
		t.mu.Lock()
		if t.clients[peerHex] == cl {
			delete(t.clients, peerHex)
		}
		t.mu.Unlock()
		return
	}
	if t.stopped() {
		cl.Close()
		c.Close()
		return
	}
	t.mu.Lock()
	if t.conns[peerHex] != nil {
		// The peer dialled us while we were connecting; that connection already
		// carries both directions, so keep it. Retain our handshaked client too
		// (its key no longer collides with the server's) so we can dial at once
		// if that connection dies, instead of redoing the handshake.
		old := t.clients[peerHex]
		t.clients[peerHex] = cl
		t.mu.Unlock()
		if old != nil && old != cl {
			old.Close()
		}
		c.Close()
		return
	}
	old := t.clients[peerHex]
	t.clients[peerHex] = cl
	t.mu.Unlock()
	if old != nil && old != cl {
		old.Close()
	}
	t.registerConn(peerHex, c)
	go t.readLoop(peerHex, c)
}

// stopped reports whether Stop has been called.
func (t *TailcatNode) stopped() bool {
	select {
	case <-t.stopCh:
		return true
	default:
		return false
	}
}

// --- Transport send surface ---

func (t *TailcatNode) Send(to PeerID, payload []byte) (int, error) {
	return t.send(to, payload)
}

func (t *TailcatNode) SendBulk(to PeerID, payload []byte) (int, error) {
	// TCP orders and segments; bulk shares the connection (no separate queue).
	return t.send(to, payload)
}

func (t *TailcatNode) send(to PeerID, payload []byte) (int, error) {
	if len(to) != 32 {
		return 0, fmt.Errorf("bad public key size: %d", len(to))
	}
	peerHex := hex.EncodeToString(to)
	c, err := t.connFor(peerHex)
	if err != nil {
		return 0, err
	}
	if _, err := c.Write(payload); err != nil {
		t.evictConn(peerHex, c)
		return 0, err
	}
	t.noteReliableSend(peerHex, payload)
	// Traffic just crossed this tunnel, so this is when its path is worth knowing.
	t.stampPath(peerHex)
	return len(payload), nil
}

// --- peer/relay management surface (relay-shaped; refined in Phase 3) ---

func (t *TailcatNode) PeerState() ([]string, map[string]string) {
	return []string{t.relayLabel()}, map[string]string{}
}

func (t *TailcatNode) ConfiguredPeers() []string { return []string{t.relayLabel()} }

func (t *TailcatNode) SetPeers(peers []string) ([]string, []string, map[string]string) {
	// Relay reconfiguration is handled by the setrelay op (Phase 3).
	return nil, nil, map[string]string{}
}

func (t *TailcatNode) PeerStatuses() []peerStatus {
	t.probeMu.Lock()
	up, errStr := t.probeUp, t.probeErr
	t.probeMu.Unlock()
	ps := peerStatus{URI: t.relayLabel(), Up: up}
	if !up && errStr != "" {
		ps.Error = errStr
	}
	return []peerStatus{ps}
}

// probeRelayLoop periodically checks whether the configured DERP relay is
// reachable, so the UI can show a dead relay instead of a false "online".
func (t *TailcatNode) probeRelayLoop() {
	t.probeRelay()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			t.probeRelay()
		}
	}
}

func (t *TailcatNode) probeRelay() {
	up, errStr := t.relayReachable()
	t.probeMu.Lock()
	t.probeUp = up
	t.probeErr = errStr
	t.probeMu.Unlock()
}

// stampPath records how traffic to peerHex is travelling, from the connection we
// are already using.
//
// Path type is a property of a transfer, not a background state: tailcat exposes
// no path-change hook, and a disco ping is not passive - it triggers the endpoint
// exchange that creates the very direct path it reports. So we sample only when
// real traffic gives us a reason to, which also answers what the UI is actually
// asking (did my messages go peer-to-peer) instead of holding a peer-level guess
// warm with probe traffic.
func (t *TailcatNode) stampPath(peerHex string) {
	now := time.Now().UnixMilli()
	t.mu.Lock()
	if t.pathStamp == nil {
		t.pathStamp = map[string]int64{}
	}
	if last, ok := t.pathStamp[peerHex]; ok && now-last < pathStampMinInterval.Milliseconds() {
		t.mu.Unlock()
		return
	}
	t.pathStamp[peerHex] = now
	t.mu.Unlock()
	// The tunnels our own server accepted are authoritative and free. An accepted
	// conn is bidirectional, so the receiving side sees exactly the path the
	// dialler used: CurAddr holds the peer's UDP endpoint when that is direct, and
	// is empty when the traffic rode the relay.
	for _, p := range t.acceptedPaths() {
		if p.Node != peerHex {
			continue
		}
		p.At = now
		t.recordPath(peerHex, p)
		return
	}
	// We dialled this peer and it never dialled us, so nothing was accepted and
	// asking is the only way to learn. Do it in the background: the answer costs a
	// round trip that a send must not wait for.
	cl := t.claimPathPing(peerHex, now)
	if cl == nil {
		return
	}
	go func() {
		defer func() {
			t.mu.Lock()
			t.pathPinging[peerHex] = false
			t.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), pathPingTimeout)
		res, err := cl.DiscoPing(ctx)
		cancel()
		p := classifyPath(peerHex, res, err)
		p.At = now
		t.recordPath(peerHex, p)
	}()
}

// acceptedPaths reports the tunnels our own server accepted, as path entries.
// Split out (with the pathSource seam) so stampPath's branch choice is testable
// without a live relay.
func (t *TailcatNode) acceptedPaths() []peerPath {
	t.mu.Lock()
	server, src := t.server, t.pathSource
	t.mu.Unlock()
	if src != nil {
		return src()
	}
	if server == nil {
		return nil
	}
	return pathsFromStatus(server.Status())
}

// claimPathPing decides whether peerHex is due for a background disco ping and,
// if so, reserves the slot and hands back the client to ping. Only a peer we hold
// a live client and connection for is worth asking, and only once per
// pathRefreshInterval, because a ping is traffic rather than an observation.
func (t *TailcatNode) claimPathPing(peerHex string, now int64) *tailcat.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	cl := t.clients[peerHex]
	if cl == nil || t.conns[peerHex] == nil || t.pathPinging[peerHex] {
		return nil
	}
	if t.pathAsked == nil {
		t.pathAsked = map[string]int64{}
	}
	if now-t.pathAsked[peerHex] < pathRefreshInterval.Milliseconds() {
		return nil
	}
	t.pathAsked[peerHex] = now
	if t.pathPinging == nil {
		t.pathPinging = map[string]bool{}
	}
	t.pathPinging[peerHex] = true
	return cl
}

// pathsFromStatus maps the daemon's accepted tunnels onto path entries.
//
// Status.Peer is keyed by the peer's node key, which is the authoritative
// identity; the value's own PublicKey is used only as a fallback in case a
// future version stops filling the key.
func pathsFromStatus(st *ipnstate.Status) []peerPath {
	if st == nil {
		return nil
	}
	out := make([]peerPath, 0, len(st.Peer))
	for pub, p := range st.Peer {
		if p == nil {
			continue
		}
		hexKey := strings.TrimPrefix(pub.String(), "nodekey:")
		if len(hexKey) != 64 || strings.Trim(hexKey, "0") == "" {
			hexKey = strings.TrimPrefix(p.PublicKey.String(), "nodekey:")
		}
		if len(hexKey) != 64 || strings.Trim(hexKey, "0") == "" {
			continue // unattributable entry: better dropped than mislabelled
		}
		path := peerPath{Node: hexKey, Kind: "relay", RegionName: p.Relay}
		if p.CurAddr != "" {
			path.Kind = "direct"
			path.Endpoint = p.CurAddr
			path.RegionName = ""
		}
		out = append(out, path)
	}
	return out
}

// classifyPath maps a disco pong onto the status vocabulary: Endpoint is set when
// the answer came back over a direct UDP path, otherwise DERPRegionID names the
// relay that carried it. Anything else stays pending - no label is better than a
// wrong one.
func classifyPath(hex string, res *ipnstate.PingResult, err error) peerPath {
	p := peerPath{Node: hex, Kind: "pending"}
	if err != nil || res == nil {
		return p
	}
	if res.Endpoint != "" {
		p.Kind = "direct"
		p.Endpoint = res.Endpoint
	} else if res.DERPRegionID != 0 {
		p.Kind = "relay"
		p.Region = int(res.DERPRegionID)
		p.RegionCode = res.DERPRegionCode
	} else {
		return p
	}
	if res.LatencySeconds > 0 {
		p.LatencyMs = int64(res.LatencySeconds * 1000)
	}
	return p
}

// recordPath publishes a reading immediately. A pending reading (a failed or
// unanswered probe) never replaces a path we already know: no label beats a wrong
// one, and the previous reading is still the best answer we have.
func (t *TailcatNode) recordPath(hex string, p peerPath) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if p.Kind == "pending" {
		if _, seen := t.paths[hex]; seen {
			return
		}
	}
	if t.paths == nil {
		t.paths = map[string]peerPath{}
	}
	t.paths[hex] = p
}

// PeerPaths is the status op's per-peer path list (tailcat only).
func (t *TailcatNode) PeerPaths() []peerPath {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]peerPath, 0, len(t.paths))
	for _, p := range t.paths {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Node < out[j].Node })
	return out
}

// relayReachable probes the configured relay with a short TCP dial (DERP listens
// on 443): the self-hosted hostname(s), or the current public region's nodes.
// tailcat/magicsock does not expose its DERP connection state, so this is how we
// tell a dead relay from a live one.
func (t *TailcatNode) relayReachable() (bool, string) {
	t.mu.Lock()
	hostname := t.relay.Hostname
	t.mu.Unlock()
	var hosts []string
	if hostname != "" {
		for _, h := range strings.Split(hostname, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
	} else {
		cur, _ := t.Regions()
		hosts = cur.Nodes
	}
	if len(hosts) == 0 {
		return true, "" // nothing to probe (e.g. injected region); assume up
	}
	var lastErr string
	for _, h := range hosts {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(h, "443"), 3*time.Second)
		if err == nil {
			conn.Close()
			return true, ""
		}
		lastErr = err.Error()
	}
	return false, lastErr
}

func (t *TailcatNode) MTU() int { return 0 } // TCP: no datagram MTU ceiling

func (t *TailcatNode) DefaultPeers() []string { return nil }

const transportName = "tailcat"

func (t *TailcatNode) relayLabel() string {
	return "tailcat:" + string(t.server.TailcatAddr())
}

// --- helpers ---

// readEnvelope reads one length-delimited AIMless envelope from a stream.
func readEnvelope(r io.Reader) ([]byte, error) {
	var hdr [envelopeHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != envelopeVersion {
		return nil, ErrBadVersion
	}
	n := int(binary.LittleEndian.Uint16(hdr[18:20]))
	buf := make([]byte, envelopeHeaderSize+n)
	copy(buf, hdr[:])
	if _, err := io.ReadFull(r, buf[envelopeHeaderSize:]); err != nil {
		return nil, err
	}
	return buf, nil
}

// newClient builds an outbound client to a peer's address with the given node key.
func (t *TailcatNode) newClient(addr string, k key.NodePrivate) *tailcat.Client {
	return &tailcat.Client{
		Server:     tailcat.Addr(addr),
		Key:        k,
		DERPMapURL: t.derpMapURL, // resolve short RegionID addresses against our map
		Logf:       func(format string, args ...any) { t.logger.Printf(format, args...) },
	}
}

func peerIDFromHex(peerHex string) (PeerID, error) {
	b, err := hex.DecodeString(peerHex)
	if err != nil {
		return nil, err
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("bad peer id length %d", len(b))
	}
	return PeerID(b), nil
}

func nodePublicFromPeerID(id PeerID) (key.NodePublic, error) {
	if len(id) != 32 {
		return key.NodePublic{}, fmt.Errorf("bad peer id length %d", len(id))
	}
	return key.NodePublicFromRaw32(mem.B(id)), nil
}

// serverKeyLabel domain-separates the server's listening key from the identity
// key and from any other use of the pre-shared key.
const serverKeyLabel = "aimless-tc-server-v1"

// deriveKey expands a pre-shared key into a distinct node key. The PSK is
// already a secret carried inside the tailcat address, so this exposes nothing
// new, and it is stable across restarts so the published address stays usable.
func deriveKey(psk tailcat.PresharedKey, label string) key.NodePrivate {
	raw, err := hkdf.Key(sha256.New, psk[:], []byte(label), label, 32)
	if err != nil || len(raw) != 32 {
		return key.NodePrivate{}
	}
	var b [32]byte
	copy(b[:], raw)
	return key.NodePrivateFromRaw32(mem.B(b[:]))
}

// serverKey is the node key our tailcat.Server listens on.
//
// It must differ from the identity key our outbound clients use: a DERP relay
// delivers only to the most recently active connection for a key, so a server
// sharing its key with our clients keeps stealing delivery from the client
// waiting for the meowed reply and the WireGuard handshake response. Listening
// on a derived key leaves the identity key to the clients, and inbound
// connections still carry the peer's identity key, so attribution is unchanged.
func (t *TailcatNode) serverKey() key.NodePrivate {
	if k := deriveKey(t.psk, serverKeyLabel); !k.IsZero() {
		return k
	}
	return t.priv
}

// --- relay configuration ---

func (t *TailcatNode) RelayConfig() RelayConfig {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.relay
}

// SetRelay persists a new relay configuration. It applies on the next daemon
// restart: the relay is embedded in the tailcat address, so changing it changes
// the address (and stales old invites). Returns the current address.
func (t *TailcatNode) SetRelay(cfg RelayConfig) (string, error) {
	if err := saveRelayConfig(t.datadir, cfg); err != nil {
		return "", err
	}
	t.mu.Lock()
	t.relay = cfg
	t.mu.Unlock()
	return t.Address(), nil
}

func loadRelayConfig(datadir string) RelayConfig {
	cfg, err := loadConfig(filepath.Join(datadir, "config.json"))
	if err != nil || cfg.Relay == nil {
		return RelayConfig{}
	}
	return *cfg.Relay
}

func saveRelayConfig(datadir string, rc RelayConfig) error {
	path := filepath.Join(datadir, "config.json")
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	if rc.Hostname == "" && rc.DERPMapURL == "" && rc.RegionID == 0 {
		cfg.Relay = nil
	} else {
		cfg.Relay = &rc
	}
	return saveConfig(path, cfg)
}

// regionForRelay builds a custom DERP region from a self-hosted relay hostname
// (or comma-separated list). Empty hostname means no custom region.
func regionForRelay(cfg RelayConfig) *tailcfg.DERPRegion {
	if strings.TrimSpace(cfg.Hostname) == "" {
		return nil
	}
	reg := &tailcfg.DERPRegion{
		RegionID:   selfHostedRegionID,
		RegionCode: "custom",
		RegionName: "Self-hosted relay",
	}
	for _, host := range strings.Split(cfg.Hostname, ",") {
		if host = strings.TrimSpace(host); host != "" {
			reg.Nodes = append(reg.Nodes, &tailcfg.DERPNode{
				HostName: host,
				Name:     host,
				RegionID: selfHostedRegionID,
			})
		}
	}
	if len(reg.Nodes) == 0 {
		return nil
	}
	return reg
}

// Regions reports the current DERP region and the available regions from the
// DERP map (fetched once and cached). The current region is identified by
// matching the DERP node hostnames embedded in our address against the map:
// tailcat zeroes the numeric region ID when encoding an address, so ParseAddr
// returns a placeholder ID (index+1), not the real DERP region.
func (t *TailcatNode) Regions() (RegionInfo, []RegionInfo) {
	t.mu.Lock()
	cached := t.regionsCache
	cacheAt := t.regionsCacheAt
	byHost := t.regionByHost
	url := t.derpMapURL
	relayRegion := t.relay.RegionID
	hostname := t.relay.Hostname
	t.mu.Unlock()
	if (cached == nil || time.Since(cacheAt) > regionCacheTTL) && url != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		dm, err := tailcat.FetchDERPMap(ctx, tailcat.DERPMapURL(url))
		cancel()
		if err == nil {
			fresh := make([]RegionInfo, 0, len(dm.Regions))
			hosts := make(map[string]RegionInfo)
			for _, r := range dm.Regions {
				ri := RegionInfo{ID: int(r.RegionID), Code: r.RegionCode, Name: r.RegionName}
				for _, n := range r.Nodes {
					if n.HostName != "" {
						ri.Nodes = append(ri.Nodes, n.HostName)
					}
				}
				fresh = append(fresh, ri)
				for _, h := range ri.Nodes {
					hosts[h] = ri
				}
			}
			if len(fresh) > 0 {
				// Replace the cache, never append to it: `cached` was read back
				// out of it above, so appending added a whole extra copy of the
				// DERP map on every refresh and the relay picker grew a set of
				// duplicates per hour of uptime. An empty (but successful) map
				// must not wipe what we already have either.
				sort.Slice(fresh, func(i, j int) bool { return fresh[i].ID < fresh[j].ID })
				t.mu.Lock()
				t.regionsCache = fresh
				t.regionByHost = hosts
				t.regionsCacheAt = time.Now()
				t.mu.Unlock()
				cached, byHost = fresh, hosts
			}
		}
	}
	if hostname != "" {
		// Self-hosted relay: not in the public map; report it directly.
		var nodes []string
		for _, h := range strings.Split(hostname, ",") {
			if h = strings.TrimSpace(h); h != "" {
				nodes = append(nodes, h)
			}
		}
		return RegionInfo{ID: int(selfHostedRegionID), Code: "custom", Name: "Self-hosted relay", Nodes: nodes}, cached
	}
	var current RegionInfo
	if ci, err := tailcat.ParseAddr(t.server.TailcatAddr()); err == nil {
		for _, r := range ci.Region {
			for _, n := range r.Nodes {
				if ri, ok := byHost[n.HostName]; ok {
					current = ri
					break
				}
			}
			if current.ID != 0 {
				break
			}
		}
	}
	// Fall back to the explicitly configured region when the map is unavailable
	// (offline) or the address nodes aren't in the public map (self-hosted relay).
	if current.ID == 0 && relayRegion != 0 {
		current = RegionInfo{ID: relayRegion}
		for _, r := range cached {
			if r.ID == relayRegion {
				current = r
				break
			}
		}
	}
	return current, cached
}
