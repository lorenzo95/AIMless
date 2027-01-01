//go:build tailcat

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tailscale/tailcat"
	"go4.org/mem"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration"
	"tailscale.com/types/key"
)

// These tests exercise the tailcat Transport through the real Mail layer
// (journal/retry/ACK/attachments) over an in-process local DERP+STUN, mirroring
// the Yggdrasil integration tests that are build-tagged !tailcat.

func tcRegion(t *testing.T) *tailcfg.DERPRegion {
	t.Helper()
	dm := integration.RunDERPAndSTUN(t, func(string, ...any) {}, "127.0.0.1")
	reg := dm.Regions[1]
	if reg == nil {
		t.Fatal("no region 1 in derpmap")
	}
	return reg
}

func tcMail(t *testing.T, dir string, reg *tailcfg.DERPRegion) (*TailcatNode, *Mail) {
	t.Helper()
	node, err := newTailcatNode(dir, reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode: %v", err)
	}
	t.Cleanup(node.Stop)
	mail, err := NewMail(dir, 50, 1<<20, 250*time.Millisecond)
	if err != nil {
		t.Fatalf("NewMail: %v", err)
	}
	node.SetHandlers(mail.HandlePacket, mail.PathUp)
	mail.Attach(node)
	t.Cleanup(func() { mail.Close() })
	return node, mail
}

// tcLink wires two nodes at the transport level only: dial addresses plus the
// admission that Mail would have published. Admitting is no longer implied by
// knowing an address, so a harness that wants a working tunnel has to say so.
// Tests that exercise blocking use tcBuddy, which persists the policy the way
// production does.
func tcLink(a, b *TailcatNode) {
	a.AddPeerAddr(b.Pub(), b.Address())
	b.AddPeerAddr(a.Pub(), a.Address())
	a.SetAdmittedPeers([]PeerID{b.Pub()})
	b.SetAdmittedPeers([]PeerID{a.Pub()})
}

// tcBuddy links two nodes the way the invite path does: the dial address is
// persisted and admission is published from it. Block and unblock answer from
// that persisted policy, so a harness that only poked the transport would be
// testing something production never does.
func tcBuddy(t *testing.T, a *TailcatNode, ma *Mail, b *TailcatNode, mb *Mail) {
	t.Helper()
	if err := ma.RememberAddr(b.Pub(), b.Address()); err != nil {
		t.Fatalf("RememberAddr a->b: %v", err)
	}
	if err := mb.RememberAddr(a.Pub(), a.Address()); err != nil {
		t.Fatalf("RememberAddr b->a: %v", err)
	}
}

func tcWaitPayload(t *testing.T, ch chan []byte, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case p := <-ch:
			if string(p) == want {
				return
			}
		case <-deadline:
			t.Fatalf("timeout waiting for payload %q", want)
		}
	}
}

func TestTailcatDeliveryAndAck(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcLink(nodeA, nodeB)

	delivered := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, payload []byte) { delivered <- payload })
	acked := make(chan uint64, 8)
	mailA.SetOnAcked(func(to PeerID, seq uint64) { acked <- seq })

	seq, err := mailA.SendMsg(nodeB.Pub(), []byte("hello tailcat"))
	if err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, delivered, "hello tailcat", 20*time.Second)
	select {
	case s := <-acked:
		if s != seq {
			t.Fatalf("acked seq %d != sent %d", s, seq)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for ACK")
	}
}

func TestTailcatBidirectional(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcLink(nodeA, nodeB)

	toB := make(chan []byte, 8)
	toA := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { toB <- p })
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { toA <- p })

	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("a->b")); err != nil {
		t.Fatalf("SendMsg a->b: %v", err)
	}
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("b->a")); err != nil {
		t.Fatalf("SendMsg b->a: %v", err)
	}
	tcWaitPayload(t, toB, "a->b", 20*time.Second)
	tcWaitPayload(t, toA, "b->a", 20*time.Second)
}

func TestTailcatFileChunk(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcLink(nodeA, nodeB)

	got := make(chan []byte, 8)
	mailB.SetOnDeliverFile(func(from PeerID, seq uint64, ts int64, p []byte) { got <- p })

	// A valid FILE chunk: 20-byte routing header (tid + index/total) + a 32KiB
	// body, under the 65535 envelope payload cap — no MTU ceiling.
	big := make([]byte, 20+32*1024)
	for i := 0; i < 16; i++ {
		big[i] = 0x01
	}
	binary.LittleEndian.PutUint16(big[16:18], 0) // index
	binary.LittleEndian.PutUint16(big[18:20], 1) // total
	for i := 20; i < len(big); i++ {
		big[i] = 0xAB
	}
	if _, err := mailA.SendFile(nodeB.Pub(), big); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	select {
	case p := <-got:
		if !bytes.Equal(p, big) {
			t.Fatalf("file chunk mismatch: len %d want %d", len(p), len(big))
		}
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for file chunk")
	}
}

func TestTailcatPersistentIdentity(t *testing.T) {
	reg := tcRegion(t)
	dir := t.TempDir()
	n1, err := newTailcatNode(dir, reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("first node: %v", err)
	}
	pub1, addr1 := n1.Pub(), n1.Address()
	n1.Stop()

	n2, err := newTailcatNode(dir, reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("second node: %v", err)
	}
	t.Cleanup(n2.Stop)
	if !bytes.Equal(n2.Pub(), pub1) {
		t.Fatal("node id changed across restart")
	}
	if n2.Address() != addr1 {
		t.Fatalf("address changed across restart:\n %s\n %s", addr1, n2.Address())
	}
}

func TestTailcatReconnect(t *testing.T) {
	reg := tcRegion(t)
	dirA, dirB := t.TempDir(), t.TempDir()
	nodeA, mailA := tcMail(t, dirA, reg)
	nodeB, mailB := tcMail(t, dirB, reg)
	tcLink(nodeA, nodeB)

	delivered := make(chan []byte, 16)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })

	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("first")); err != nil {
		t.Fatalf("SendMsg first: %v", err)
	}
	tcWaitPayload(t, delivered, "first", 20*time.Second)

	// B goes offline; A's next message must queue durably.
	nodeB.Stop()
	mailB.Close()
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("second")); err != nil {
		t.Logf("SendMsg while offline returned %v (expected; journal retains)", err)
	}

	// B returns on the same identity. A must evict its stale session, recreate
	// a fresh Client, and deliver the queued message via the retry loop.
	nodeB2, mailB2 := tcMail(t, dirB, reg)
	tcLink(nodeA, nodeB2)
	mailB2.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })

	tcWaitPayload(t, delivered, "second", 30*time.Second)
}

// TestTailcatReconnectHealsWithoutTheWatchdog guards reconnect latency. A message
// queued while a buddy was offline must flow promptly once the buddy returns on
// the same identity, and must not depend on the silence watchdog evicting the
// dead path: the budget sits well below tailcatSilenceTimeout and well above the
// observed heal time, so passing means the stale session was replaced by
// detection rather than by timeout.
func TestTailcatReconnectHealsWithoutTheWatchdog(t *testing.T) {
	reg := tcRegion(t)
	dirA, dirB := t.TempDir(), t.TempDir()
	nodeA, mailA := tcMail(t, dirA, reg)
	nodeB, mailB := tcMail(t, dirB, reg)
	tcLink(nodeA, nodeB)

	delivered := make(chan []byte, 16)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })

	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("first")); err != nil {
		t.Fatalf("SendMsg first: %v", err)
	}
	tcWaitPayload(t, delivered, "first", 20*time.Second)

	// B disappears completely, so A holds both a dead conn and a stale client.
	nodeB.Stop()
	mailB.Close()
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("second")); err != nil {
		t.Logf("SendMsg while offline returned %v (expected; journal retains)", err)
	}

	// B returns on the same identity; the queued message must not wait for the
	// watchdog to notice the dead path.
	nodeB2, mailB2 := tcMail(t, dirB, reg)
	tcLink(nodeA, nodeB2)
	mailB2.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })

	start := time.Now()
	tcWaitPayload(t, delivered, "second", 6*time.Second)
	t.Logf("second delivered after %s (watchdog would allow %s)",
		time.Since(start).Round(10*time.Millisecond), tailcatSilenceTimeout)
}

// TestTailcatAdmissionRefusesStrangers guards the v0.8 admission-hook migration.
// tailcat v0.8 replaced Server.AddAllowedClient with the Server.AllowClient hook,
// and the two ways to get that wrong are silent and opposite: a nil hook admits
// every caller, while an empty KeySet admits none. Before any buddy is added
// AIMless must refuse everyone, so the hook has to be wired to the KeySet instead
// of left nil. Publishing the admitted set must then admit exactly that key, and
// revoking it must refuse that key again.
func TestTailcatAdmissionRefusesStrangers(t *testing.T) {
	reg := tcRegion(t)
	node, err := newTailcatNode(t.TempDir(), reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode: %v", err)
	}
	t.Cleanup(node.Stop)

	if node.server.AllowClient == nil {
		t.Fatal("AllowClient is nil, so every stranger would be admitted")
	}
	stranger := key.NewNode().Public()
	if node.server.AllowClient(stranger) {
		t.Fatal("the empty KeySet admitted a stranger")
	}

	buddy, err := newTailcatNode(t.TempDir(), reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("buddy node: %v", err)
	}
	t.Cleanup(buddy.Stop)
	buddyKey, err := nodePublicFromPeerID(buddy.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	// Knowing an address is a different decision from admitting its key: the
	// address alone must leave the buddy refused, which is what makes admission
	// revocable enough for block to mean anything.
	node.AddPeerAddr(buddy.Pub(), buddy.Address())
	if node.server.AllowClient(buddyKey) {
		t.Fatal("AddPeerAddr still granted admission, so it could never be revoked")
	}

	// Publishing the policy then admits exactly that key.
	node.SetAdmittedPeers([]PeerID{buddy.Pub()})
	if !node.server.AllowClient(buddyKey) {
		t.Fatal("SetAdmittedPeers did not admit the buddy's key")
	}
	if node.server.AllowClient(stranger) {
		t.Fatal("admitting one buddy also admitted strangers")
	}

	// And dropping the peer from the set refuses it again - the half that blocking
	// depends on, which v0.7 could not express at all.
	node.SetAdmittedPeers(nil)
	if node.server.AllowClient(buddyKey) {
		t.Fatal("removing the peer from the admitted set did not revoke it")
	}

}

// tcTunnelUp reports whether the node still holds a live tunnel to a peer in
// either direction. It reads the transport maps directly on purpose: the
// question is what the tunnel layer believes, not what the mail layer allows.
func tcTunnelUp(t *testing.T, n *TailcatNode, peerHex string) bool {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	_, conn := n.conns[peerHex]
	_, client := n.clients[peerHex]
	return conn || client
}

// TestTailcatBlockDropsTheTunnel is the transport half of blocking. Mail-layer
// refusal already stops messages, but until block also revoked admission and
// dropped the session, a blocked peer kept a live tunnel to us and could
// redial whenever it liked.
func TestTailcatBlockDropsTheTunnel(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	delivered := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("before")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, delivered, "before", 20*time.Second)

	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("the buddy was not admitted before the block")
	}
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("no live tunnel to the buddy before the block")
	}

	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("block left the peer admitted to dial us")
	}
	if tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("block kept the live tunnel open")
	}

	// A blocked peer must not be able to put the tunnel back by redialling: the
	// handshake itself has to be refused, before any mail-layer gate is reached.
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("after")); err != nil {
		t.Logf("B's send returned an error, which is also fine: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tcTunnelUp(t, nodeA, bHex) {
			t.Fatal("a blocked peer re-established a tunnel by redialling")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestTailcatUnblockRestoresAdmission pins the invariant that makes revoking
// admission affordable at all: blocking must never destroy the stored dial
// address, or unblocking would require a fresh invite exchange.
func TestTailcatUnblockRestoresAdmission(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("block left the peer admitted to dial us")
	}
	if err := mailA.Unblock(nodeB.Pub()); err != nil {
		t.Fatalf("Unblock: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("unblock did not restore admission")
	}

	// The relationship works again with no new invite handed over.
	delivered := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("again")); err != nil {
		t.Fatalf("SendMsg after unblock: %v", err)
	}
	tcWaitPayload(t, delivered, "again", 20*time.Second)
}

// TestTailcatBlockSurvivesARestart closes the Attach asymmetry: restarting
// re-registers every persisted address, so admission has to be reconciled
// against the block list at attach time instead of replayed blindly.
func TestTailcatBlockSurvivesARestart(t *testing.T) {
	reg := tcRegion(t)
	dir := t.TempDir()
	nodeA, mailA := tcMail(t, dir, reg)
	nodeB, _ := tcMail(t, t.TempDir(), reg)
	nodeC, _ := tcMail(t, t.TempDir(), reg)
	// RememberAddr, not tcLink: a restart can only re-register what was actually
	// persisted to contacts.json, or the blocked peer would stay out for the wrong
	// reason and this test would prove nothing.
	for _, b := range []*TailcatNode{nodeB, nodeC} {
		if err := mailA.RememberAddr(b.Pub(), b.Address()); err != nil {
			t.Fatalf("RememberAddr: %v", err)
		}
	}

	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block: %v", err)
	}
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	cKey, err := nodePublicFromPeerID(nodeC.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	mailA.Close()
	nodeA.Stop()

	// Same datadir, fresh node and mail: exactly what a daemon restart does.
	reborn, err := newTailcatNode(dir, reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode after restart: %v", err)
	}
	rmail, err := NewMail(dir, 50, 1<<20, 250*time.Millisecond)
	if err != nil {
		t.Fatalf("NewMail after restart: %v", err)
	}
	reborn.SetHandlers(rmail.HandlePacket, rmail.PathUp)
	rmail.Attach(reborn)
	t.Cleanup(func() { rmail.Close(); reborn.Stop() })

	if reborn.server.AllowClient(bKey) {
		t.Fatal("a restart re-admitted the blocked peer")
	}
	if !reborn.server.AllowClient(cKey) {
		t.Fatal("a restart dropped the peer that was never blocked")
	}
}

// TestTailcatReinviteWhileBlockedDoesNotReopen pins that the blocked party cannot
// undo a block on its own. Handing us a fresh invite stores a new address, but
// the published policy is still derived from the block list, so only an explicit
// unblock lets them back in.
func TestTailcatReinviteWhileBlockedDoesNotReopen(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block: %v", err)
	}
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("block left the peer admitted to dial us")
	}

	// The blocked peer supplies a new invite. Importing it must succeed - we do
	// learn the address - without silently reversing the user's decision.
	if err := mailA.RememberAddr(nodeB.Pub(), nodeB.Address()); err != nil {
		t.Fatalf("RememberAddr while blocked: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("re-importing a blocked peer's invite restored its admission")
	}

	// An explicit unblock is the only way back, and it needs no new invite.
	if err := mailA.Unblock(nodeB.Pub()); err != nil {
		t.Fatalf("Unblock: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("unblock did not restore admission after a re-import")
	}
}

// TestTailcatUnlinkedPeerCannotDeliver is the same guarantee on a real tunnel: a
// peer that has our address but has not added us must not be able to push a
// message in, and the queued send must still flow once it does. A nil or
// always-true AllowClient would let the stranger through during the refusal
// window, and an admission check that never re-reads the KeySet would leave the
// message stuck after the link.
func TestTailcatUnlinkedPeerCannotDeliver(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)

	delivered := make(chan []byte, 16)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })

	// A knows how to reach B, but B never added A, so B's empty KeySet must
	// refuse the meow and the payload must never reach B's Mail.
	nodeA.AddPeerAddr(nodeB.Pub(), nodeB.Address())
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("unsolicited")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	select {
	case p := <-delivered:
		t.Fatalf("a stranger delivered %q without being admitted", p)
	case <-time.After(8 * time.Second):
	}

	// B now adds A through the contacts layer, which is what publishes admission
	// under the new contract. The send is still journaled, so the retry loop must
	// land it without A needing a fresh invitation.
	if err := mailB.RememberAddr(nodeA.Pub(), nodeA.Address()); err != nil {
		t.Fatalf("RememberAddr B: %v", err)
	}
	tcWaitPayload(t, delivered, "unsolicited", 30*time.Second)
}

func TestTailcatAddrPersistence(t *testing.T) {
	reg := tcRegion(t)
	dirA, dirB := t.TempDir(), t.TempDir()
	nodeA, mailA := tcMail(t, dirA, reg)
	nodeB, mailB := tcMail(t, dirB, reg)

	// Register through the contacts layer (persists addrs to contacts.json),
	// not AddPeerAddr directly — this is the path the watch op uses.
	if err := mailA.RememberAddr(nodeB.Pub(), nodeB.Address()); err != nil {
		t.Fatalf("RememberAddr A: %v", err)
	}
	if err := mailB.RememberAddr(nodeA.Pub(), nodeA.Address()); err != nil {
		t.Fatalf("RememberAddr B: %v", err)
	}
	delivered := make(chan []byte, 16)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("first")); err != nil {
		t.Fatalf("SendMsg first: %v", err)
	}
	tcWaitPayload(t, delivered, "first", 20*time.Second)

	// Restart A's daemon on the same datadir. A fresh Mail must reload the
	// persisted addresses via Attach and dial B without re-watching.
	nodeA.Stop()
	mailA.Close()
	nodeA2, mailA2 := tcMail(t, dirA, reg)
	_ = nodeA2
	if _, err := mailA2.SendMsg(nodeB.Pub(), []byte("second")); err != nil {
		t.Fatalf("SendMsg after restart: %v", err)
	}
	tcWaitPayload(t, delivered, "second", 20*time.Second)
}

func TestTailcatAddrForNormalisesLegacyAddress(t *testing.T) {
	// Before the server key was derived, a published address carried the
	// identity as the server key. Such stored addresses must keep working: the
	// dialer recomputes the current server key from the PSK the address holds,
	// so nobody has to re-exchange invites.
	reg := tcRegion(t)
	nodeA, _ := tcMail(t, t.TempDir(), reg)
	nodeB, _ := tcMail(t, t.TempDir(), reg)

	current := nodeB.Address()
	ci, err := tailcat.ParseAddr(tailcat.Addr(current))
	if err != nil {
		t.Fatalf("ParseAddr: %v", err)
	}
	np, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if ci.ServerPublic.NodePublic == np {
		t.Fatal("server key must differ from the identity key")
	}
	ci.ServerPublic = tailcat.NodePublic{NodePublic: np}
	legacy := string(ci.Addr())

	nodeA.AddPeerAddr(nodeB.Pub(), legacy)
	if got := nodeA.addrFor(hex.EncodeToString(nodeB.Pub())); got != current {
		t.Errorf("legacy address not normalised:\n got %s\nwant %s", got, current)
	}
	nodeA.AddPeerAddr(nodeB.Pub(), current)
	if got := nodeA.addrFor(hex.EncodeToString(nodeB.Pub())); got != current {
		t.Errorf("current address changed:\n got %s\nwant %s", got, current)
	}
}

func TestTailcatRelayConfig(t *testing.T) {
	reg := tcRegion(t)
	dir := t.TempDir()
	node, err := newTailcatNode(dir, reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode: %v", err)
	}
	t.Cleanup(node.Stop)

	if node.RelayConfig() != (RelayConfig{}) {
		t.Fatal("expected empty relay config by default")
	}
	if _, err := node.SetRelay(RelayConfig{Hostname: "derp.example.com"}); err != nil {
		t.Fatalf("SetRelay: %v", err)
	}
	if node.RelayConfig().Hostname != "derp.example.com" {
		t.Fatal("relay not stored in memory")
	}
	if rc := loadRelayConfig(dir); rc.Hostname != "derp.example.com" {
		t.Fatalf("relay not persisted to config.json: %+v", rc)
	}
	r := regionForRelay(RelayConfig{Hostname: "derp.example.com, derp2.example.com"})
	if r == nil || len(r.Nodes) != 2 || r.Nodes[0].HostName != "derp.example.com" {
		t.Fatalf("regionForRelay built wrong region: %+v", r)
	}
	// Clearing removes the relay (back to default public relays).
	if _, err := node.SetRelay(RelayConfig{}); err != nil {
		t.Fatalf("SetRelay clear: %v", err)
	}
	if loadRelayConfig(dir) != (RelayConfig{}) {
		t.Fatal("relay not cleared from config.json")
	}
	if regionForRelay(RelayConfig{}) != nil {
		t.Fatal("empty relay should yield no custom region")
	}
}

// --- silent-path watchdog ---
//
// Regression for the DERP-only reconnect stall: a tunnel can stop delivering
// without ever erroring (the peer restarted and there is no direct UDP path to
// roam to), so readLoop blocks forever and mail keeps writing into a dead
// session. TestTailcatReconnect covers the end-to-end case, but it only fails
// when UDP is unavailable - these pin the mechanism on any host.

func tcWatchNode() *TailcatNode {
	return &TailcatNode{
		logger:     &aimlessLogger{},
		conns:      map[string]net.Conn{},
		clients:    map[string]*tailcat.Client{},
		awaitReply: map[string]int64{},
		stopCh:     make(chan struct{}),
	}
}

func tcEnvelope(t *testing.T, kind EnvelopeType) []byte {
	t.Helper()
	e := &Envelope{Version: envelopeVersion, Type: kind, Seq: 1, Ts: 1, Payload: []byte("x")}
	b, err := e.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return b
}

func TestTailcatWatchdogArmsOnlyOnReliableSends(t *testing.T) {
	n := tcWatchNode()
	peer := strings.Repeat("ab", 32)
	for _, kind := range []EnvelopeType{TypeStatus, TypeProbe, TypeAck} {
		n.noteReliableSend(peer, tcEnvelope(t, kind))
	}
	if len(n.awaitReply) != 0 {
		t.Fatal("one-way traffic must not arm the watchdog: a quiet peer never replies")
	}
	n.noteReliableSend(peer, tcEnvelope(t, TypeMsg))
	first := n.awaitReply[peer]
	if first == 0 {
		t.Fatal("MSG must arm the watchdog")
	}
	n.noteReliableSend(peer, tcEnvelope(t, TypeFile))
	if n.awaitReply[peer] != first {
		t.Fatal("the oldest unanswered send must be kept, not reset by later sends")
	}
	n.noteInbound(peer)
	if len(n.awaitReply) != 0 {
		t.Fatal("any inbound packet is proof of life")
	}
}

func TestTailcatWatchdogRebuildsASilentPath(t *testing.T) {
	n := tcWatchNode()
	peer := strings.Repeat("cd", 32)
	c, other := net.Pipe()
	defer other.Close()
	n.conns[peer] = c
	n.noteReliableSend(peer, tcEnvelope(t, TypeMsg))
	since := n.awaitReply[peer]

	n.reapSilentPeers(since + tailcatSilenceTimeout.Milliseconds() - 1)
	if n.conns[peer] == nil {
		t.Fatal("evicted before the silence timeout elapsed")
	}

	n.reapSilentPeers(since + tailcatSilenceTimeout.Milliseconds())
	if n.conns[peer] != nil {
		t.Fatal("a silent path must be evicted so the next send rebuilds the client")
	}
	if len(n.awaitReply) != 0 {
		t.Fatal("the wait must be cleared once the path is torn down")
	}
	if _, err := c.Write([]byte("x")); err == nil {
		t.Fatal("the evicted connection must be closed")
	}
}

func TestTailcatWatchdogLeavesAReplyingPeerAlone(t *testing.T) {
	n := tcWatchNode()
	peer := strings.Repeat("ef", 32)
	c, other := net.Pipe()
	defer other.Close()
	n.conns[peer] = c
	n.noteReliableSend(peer, tcEnvelope(t, TypeMsg))
	n.noteInbound(peer) // the ACK came back
	n.reapSilentPeers(time.Now().UnixMilli() + 60000)
	if n.conns[peer] == nil {
		t.Fatal("a peer that replied must keep its connection")
	}
}

func TestTailcatWatchdogClearsWhenThePeerDialsUs(t *testing.T) {
	n := tcWatchNode()
	peer := strings.Repeat("12", 32)
	n.noteReliableSend(peer, tcEnvelope(t, TypeMsg))
	c, other := net.Pipe()
	defer other.Close()
	n.registerConn(peer, c)
	if len(n.awaitReply) != 0 {
		t.Fatal("an inbound connection proves the path works")
	}
	n.reapSilentPeers(time.Now().UnixMilli() + 60000)
	if n.conns[peer] != c {
		t.Fatal("the inbound connection must survive")
	}
}

func TestTailcatWatchdogToleratesAnAlreadyTornDownPeer(t *testing.T) {
	n := tcWatchNode()
	peer := strings.Repeat("34", 32)
	n.awaitReply[peer] = time.Now().Add(-time.Minute).UnixMilli()
	n.reapSilentPeers(time.Now().UnixMilli()) // no conn: a read error already evicted it
	if len(n.awaitReply) != 0 {
		t.Fatal("the stale wait must be cleared without a connection to close")
	}
}

// tcDERPMap is a three-region DERP map with four hostnames total.
const tcDERPMap = `{"Regions":{` +
	`"1":{"RegionID":1,"RegionCode":"aa","RegionName":"Alpha","Nodes":[{"Name":"1a","RegionID":1,"HostName":"aa.example.net","DERPPort":443}]},` +
	`"2":{"RegionID":2,"RegionCode":"bb","RegionName":"Bravo","Nodes":[{"Name":"2a","RegionID":2,"HostName":"bb.example.net","DERPPort":443},{"Name":"2b","RegionID":2,"HostName":"bb2.example.net","DERPPort":443}]},` +
	`"3":{"RegionID":3,"RegionCode":"cc","RegionName":"Charlie","Nodes":[{"Name":"3a","RegionID":3,"HostName":"cc.example.net","DERPPort":443}]}}}`

func tcMapServer(body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}))
}

// Regression: the cached region list must be replaced on refresh, never
// appended to. Appending added a whole extra copy of the DERP map every
// regionCacheTTL, so the relay picker showed each region once per hour of
// uptime until the daemon restarted.
func TestTailcatRegionsDoNotAccumulateAcrossRefresh(t *testing.T) {
	srv := tcMapServer(tcDERPMap)
	defer srv.Close()

	n := &TailcatNode{
		logger:     &aimlessLogger{},
		derpMapURL: srv.URL,
		relay:      RelayConfig{Hostname: "derp.example.test"},
	}

	for i := 0; i < 3; i++ {
		n.regionsCacheAt = time.Time{} // force our cache to look stale
		cur, regions := n.Regions()

		if len(regions) != 3 {
			t.Fatalf("refresh %d: got %d regions, want 3 (list accumulating)", i+1, len(regions))
		}
		seen := map[int]bool{}
		for _, r := range regions {
			if seen[r.ID] {
				t.Fatalf("refresh %d: duplicate region id %d", i+1, r.ID)
			}
			seen[r.ID] = true
		}
		for _, id := range []int{1, 2, 3} {
			if !seen[id] {
				t.Fatalf("refresh %d: region %d missing", i+1, id)
			}
		}

		// The hostname index is replaced too: four hostnames, not 4 per refresh.
		if got := len(n.regionByHost); got != 4 {
			t.Fatalf("refresh %d: regionByHost has %d entries, want 4", i+1, got)
		}

		// The self-hosted early return must keep reporting region 900.
		if cur.ID != int(selfHostedRegionID) || cur.Code != "custom" ||
			cur.Name != "Self-hosted relay" ||
			len(cur.Nodes) != 1 || cur.Nodes[0] != "derp.example.test" {
			t.Fatalf("refresh %d: unexpected current region %+v", i+1, cur)
		}
	}
}

// A successful fetch that yields no regions must not wipe a good cache: the
// picker would otherwise go empty for a whole TTL.
func TestTailcatEmptyDERPMapKeepsCachedRegions(t *testing.T) {
	good := tcMapServer(tcDERPMap)
	defer good.Close()
	empty := tcMapServer(`{"Regions":{}}`)
	defer empty.Close()

	n := &TailcatNode{
		logger:     &aimlessLogger{},
		derpMapURL: good.URL,
		relay:      RelayConfig{Hostname: "derp.example.test"},
	}
	if _, regions := n.Regions(); len(regions) != 3 {
		t.Fatalf("initial fetch: got %d regions, want 3", len(regions))
	}

	n.derpMapURL = empty.URL
	n.regionsCacheAt = time.Time{}
	if _, regions := n.Regions(); len(regions) != 3 {
		t.Fatalf("after an empty map: got %d regions, want the 3 cached ones", len(regions))
	}
	// The hostname index backs current-region detection: an empty refresh must
	// not leave it empty while the list still looks populated.
	if got := len(n.regionByHost); got != 4 {
		t.Fatalf("after an empty map: regionByHost has %d entries, want the 4 cached ones", got)
	}
}

func TestClassifyPathMapsDiscoPongToPathKind(t *testing.T) {
	hex := strings.Repeat("aa", 32)

	if got := classifyPath(hex, nil, errors.New("no route")); got.Kind != "pending" {
		t.Fatalf("failed probe: kind %q, want pending", got.Kind)
	}

	direct := classifyPath(hex, &ipnstate.PingResult{
		Endpoint: "203.0.113.9:41112", LatencySeconds: 0.018}, nil)
	if direct.Kind != "direct" || direct.Endpoint != "203.0.113.9:41112" || direct.LatencyMs != 18 {
		t.Fatalf("direct pong classified as %+v", direct)
	}
	if direct.Region != 0 {
		t.Fatal("a direct path must not report a relay region")
	}

	relay := classifyPath(hex, &ipnstate.PingResult{
		DERPRegionID: 900, DERPRegionCode: "custom", LatencySeconds: 0.147}, nil)
	if relay.Kind != "relay" || relay.Region != 900 || relay.RegionCode != "custom" || relay.LatencyMs != 147 {
		t.Fatalf("relay pong classified as %+v", relay)
	}
	if relay.Endpoint != "" {
		t.Fatal("a relayed path must not report an endpoint")
	}

	// A pong naming neither an endpoint nor a region proves nothing: report
	// pending rather than guessing, and carry no latency with it.
	unknown := classifyPath(hex, &ipnstate.PingResult{LatencySeconds: 0.5}, nil)
	if unknown.Kind != "pending" || unknown.LatencyMs != 0 {
		t.Fatalf("ambiguous pong classified as %+v", unknown)
	}

	if classifyPath(hex, &ipnstate.PingResult{}, nil).Node != hex {
		t.Fatal("the peer hex must be carried through for the status list")
	}
}

// A path is a property of a transfer, so a reading is published the moment it is
// taken and the next reading of either kind replaces it. A pending reading (a
// failed or unanswered probe) is the one exception: it must not erase what we
// already know.
func TestRecordPathPublishesImmediately(t *testing.T) {
	n := &TailcatNode{}
	hexKey := strings.Repeat("bb", 32)
	relay := peerPath{Node: hexKey, Kind: "relay", Region: 900, At: 1}
	direct := peerPath{Node: hexKey, Kind: "direct", Endpoint: "1.2.3.4:1", At: 2}

	n.recordPath(hexKey, relay)
	got := n.PeerPaths()
	if len(got) != 1 || got[0].Kind != "relay" || got[0].At != 1 {
		t.Fatalf("first reading: %+v, want it published with its timestamp", got)
	}

	n.recordPath(hexKey, direct)
	if got = n.PeerPaths(); len(got) != 1 || got[0].Kind != "direct" || got[0].At != 2 {
		t.Fatalf("after a differing reading: %+v, want it replaced at once", got)
	}

	// A failed probe keeps the last real answer rather than blanking it.
	n.recordPath(hexKey, peerPath{Node: hexKey, Kind: "pending", At: 3})
	if got = n.PeerPaths(); got[0].Kind != "direct" || got[0].At != 2 {
		t.Fatalf("pending overwrote a known path: %+v", got[0])
	}

	// With nothing recorded yet, pending is still an honest "we do not know",
	// which the UI renders as no label at all.
	m := &TailcatNode{}
	m.recordPath(hexKey, peerPath{Node: hexKey, Kind: "pending", At: 4})
	if got = m.PeerPaths(); len(got) != 1 || got[0].Kind != "pending" {
		t.Fatalf("pending on a fresh peer: %+v, want one pending entry", got)
	}
}

// The connection dying says nothing about how the last transfer travelled, so the
// reading must outlive it. Otherwise an idle buddy loses its label entirely.
func TestPathReadingSurvivesConnectionEviction(t *testing.T) {
	hexKey := strings.Repeat("cc", 32)
	n := &TailcatNode{
		conns:   map[string]net.Conn{},
		clients: map[string]*tailcat.Client{},
	}
	n.conns[hexKey] = &net.TCPConn{}
	n.recordPath(hexKey, peerPath{Node: hexKey, Kind: "direct", Endpoint: "1.2.3.4:1", At: 7})

	n.evictConn(hexKey, n.conns[hexKey])

	got := n.PeerPaths()
	if len(got) != 1 || got[0].Kind != "direct" || got[0].At != 7 {
		t.Fatalf("paths after evict: %+v, want the last reading kept", got)
	}
	if len(n.conns) != 0 || len(n.clients) != 0 {
		t.Fatalf("evict left conns=%d clients=%d, want both cleared", len(n.conns), len(n.clients))
	}
}

// stampPath takes the free reading from an accepted tunnel and needs no dialling.
func TestStampPathUsesAcceptedTunnelWithoutDialling(t *testing.T) {
	hexKey := strings.Repeat("dd", 32)
	other := strings.Repeat("ee", 32)
	var calls int
	n := &TailcatNode{
		conns:     map[string]net.Conn{},
		clients:   map[string]*tailcat.Client{},
		pathStamp: map[string]int64{},
		pathAsked: map[string]int64{},
		pathSource: func() []peerPath {
			calls++
			return []peerPath{
				{Node: other, Kind: "direct", Endpoint: "10.0.0.9:1"},
				{Node: hexKey, Kind: "relay", Region: 900, RegionName: "derp.example"},
			}
		},
	}
	n.stampPath(hexKey)

	got := n.PeerPaths()
	if len(got) != 1 {
		t.Fatalf("paths after stamp: %+v, want only the peer we sampled", got)
	}
	if got[0].Kind != "relay" || got[0].At == 0 {
		t.Fatalf("stamped entry: %+v, want the relay reading with a timestamp", got[0])
	}
	if len(n.pathAsked) != 0 {
		t.Fatalf("an accepted tunnel still triggered a ping: %v", n.pathAsked)
	}

	// Back to back samples of the same peer collapse to one, so a burst of
	// messages does not rebuild the status snapshot per packet.
	for i := 0; i < 5; i++ {
		n.stampPath(hexKey)
	}
	if calls != 1 {
		t.Fatalf("accepted-tunnel lookups = %d, want 1 inside the rate limit", calls)
	}
}

// A disco ping costs real traffic, so it is only taken for a peer we hold a live
// client and connection for, once per refresh interval, and never twice at once.
func TestClaimPathPingGating(t *testing.T) {
	hexKey := strings.Repeat("ff", 32)
	now := time.Now().UnixMilli()
	n := &TailcatNode{
		conns:       map[string]net.Conn{},
		clients:     map[string]*tailcat.Client{},
		pathAsked:   map[string]int64{},
		pathPinging: map[string]bool{},
	}
	if cl := n.claimPathPing(hexKey, now); cl != nil {
		t.Fatal("claimed a ping for a peer we have no client for")
	}

	// Client but no live connection: nothing to describe, so nothing to ask.
	n.clients[hexKey] = &tailcat.Client{}
	if cl := n.claimPathPing(hexKey, now); cl != nil {
		t.Fatal("claimed a ping with no live connection")
	}

	n.conns[hexKey] = &net.TCPConn{}
	if cl := n.claimPathPing(hexKey, now); cl == nil {
		t.Fatal("refused the first ping for a live dialled peer")
	}
	if !n.pathPinging[hexKey] {
		t.Fatal("the in-flight slot was not reserved")
	}
	// While one is in flight, no second ping stacks up however old the last ask.
	if cl := n.claimPathPing(hexKey, now+int64(2*pathRefreshInterval/time.Millisecond)); cl != nil {
		t.Fatal("two pings in flight for one peer")
	}
	n.pathPinging[hexKey] = false
	if cl := n.claimPathPing(hexKey, now+int64(pathRefreshInterval/2/time.Millisecond)); cl != nil {
		t.Fatal("pinged again before the refresh interval had passed")
	}
	if cl := n.claimPathPing(hexKey, now+int64(2*pathRefreshInterval/time.Millisecond)); cl == nil {
		t.Fatal("refused a refresh once the interval had passed")
	}
}

func TestPeerPathsSortedAndEmptyByDefault(t *testing.T) {
	n := &TailcatNode{}
	if got := n.PeerPaths(); len(got) != 0 {
		t.Fatalf("fresh node reports %+v", got)
	}
	for _, hex := range []string{strings.Repeat("cc", 32), strings.Repeat("11", 32), strings.Repeat("bb", 32)} {
		p := peerPath{Node: hex, Kind: "direct"}
		// One reading each is enough to publish a first label.
		n.recordPath(hex, p)
	}
	got := n.PeerPaths()
	if len(got) != 3 {
		t.Fatalf("got %d paths, want 3", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Node >= got[i].Node {
			t.Fatalf("paths not sorted by node: %v", got)
		}
	}
}

func TestPathsFromStatusDistinguishesDirectAndRelay(t *testing.T) {
	var rawA, rawB [32]byte
	for i := range rawA {
		rawA[i] = byte(0x10 + i)
	}
	for i := range rawB {
		rawB[i] = byte(0x80 + i)
	}
	ka := key.NodePublicFromRaw32(mem.B(rawA[:]))
	kb := key.NodePublicFromRaw32(mem.B(rawB[:]))

	got := pathsFromStatus(&ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
		ka: {CurAddr: "192.0.2.5:41641", Relay: "Seattle"},
		kb: {Relay: "Seattle"},
		{}: {CurAddr: "192.0.2.9:1", Relay: "Seattle"}, // zero key: unattributable
	}})

	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2 (unattributable dropped): %+v", len(got), got)
	}
	byNode := map[string]peerPath{}
	for _, p := range got {
		byNode[p.Node] = p
	}
	directPeer := byNode[hex.EncodeToString(rawA[:])]
	relayPeer := byNode[hex.EncodeToString(rawB[:])]
	if directPeer.Kind != "direct" || directPeer.Endpoint != "192.0.2.5:41641" || directPeer.RegionName != "" {
		t.Fatalf("direct peer = %+v, want an endpoint and no relay name", directPeer)
	}
	if relayPeer.Kind != "relay" || relayPeer.RegionName != "Seattle" || relayPeer.Endpoint != "" {
		t.Fatalf("relayed peer = %+v, want relayed via Seattle", relayPeer)
	}
	for i, p := range got {
		if len(p.Node) != 64 || strings.Trim(p.Node, "0") == "" {
			t.Fatalf("entry %d carries an unusable node id %q", i, p.Node)
		}
	}
	if pathsFromStatus(nil) != nil {
		t.Fatal("a nil status must report no paths")
	}
	if len(pathsFromStatus(&ipnstate.Status{})) != 0 {
		t.Fatal("an empty status must report no paths")
	}
}

// TestTailcatForgetRevokesAdmission is the revoke half of a declined request.
// Denying someone used to leave them able to reach us, because the roster had
// already registered them before the dialog ever appeared. Forget removes the
// address and the admission and drops the session, so "deny" finally means
// unreachable rather than merely unread.
func TestTailcatForgetRevokesAdmission(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	delivered := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("before")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, delivered, "before", 20*time.Second)

	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) || !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("the buddy was not reachable before the forget")
	}

	if err := mailA.Forget(nodeB.Pub()); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("forget left the peer admitted to dial us")
	}
	if tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("forget left the live tunnel open")
	}
	if nodeA.addrFor(bHex) != "" {
		t.Fatal("forget left the dial address behind")
	}
	// Idempotent: a repeat decline must not error.
	if err := mailA.Forget(nodeB.Pub()); err != nil {
		t.Fatalf("second Forget: %v", err)
	}
}

// TestTailcatForgetIsNotBlock keeps the distinction that makes Forget usable as a
// decline: it must not enter the deny list, or changing your mind would require an
// unblock the user never asked for.
func TestTailcatForgetIsNotBlock(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	if err := mailA.Forget(nodeB.Pub()); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if mailA.IsBlocked(nodeB.Pub()) {
		t.Fatal("forget added the peer to the block list")
	}
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("forget left the peer admitted")
	}
	// A properly consented invite brings them straight back, no unblock needed.
	if err := mailA.RememberAddr(nodeB.Pub(), nodeB.Address()); err != nil {
		t.Fatalf("RememberAddr after forget: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("a re-invite after forget did not restore admission")
	}
	delivered := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("welcome back")); err != nil {
		t.Fatalf("SendMsg after re-invite: %v", err)
	}
	tcWaitPayload(t, delivered, "welcome back", 20*time.Second)
}

// tcPeerMapsLeft names every per-peer map on the transport that still holds an
// entry for peerHex. Removing a buddy has to clear all of them: the path readings
// and ping bookkeeping describe a relationship that no longer exists, and a held
// address or dial slot would keep the daemon reaching for someone it forgot.
func tcPeerMapsLeft(n *TailcatNode, peerHex string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	var left []string
	if _, ok := n.addrs[peerHex]; ok {
		left = append(left, "addrs")
	}
	if _, ok := n.admitted[peerHex]; ok {
		left = append(left, "admitted")
	}
	if _, ok := n.conns[peerHex]; ok {
		left = append(left, "conns")
	}
	if _, ok := n.clients[peerHex]; ok {
		left = append(left, "clients")
	}
	if _, ok := n.connects[peerHex]; ok {
		left = append(left, "connects")
	}
	if _, ok := n.awaitReply[peerHex]; ok {
		left = append(left, "awaitReply")
	}
	if _, ok := n.paths[peerHex]; ok {
		left = append(left, "paths")
	}
	if _, ok := n.pathStamp[peerHex]; ok {
		left = append(left, "pathStamp")
	}
	if _, ok := n.pathAsked[peerHex]; ok {
		left = append(left, "pathAsked")
	}
	if _, ok := n.pathPinging[peerHex]; ok {
		left = append(left, "pathPinging")
	}
	return left
}

// tcWaitPathReading blocks until the transport holds a settled path reading for
// peerHex. The reading is recorded by a background disco ping, so a test that
// removes the peer while that ping is in flight leaves a goroutine free to write
// the entry back after the purge - a flake, not a defect.
func tcWaitPathReading(t *testing.T, n *TailcatNode, peerHex string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		n.mu.Lock()
		_, read := n.paths[peerHex]
		pinging := n.pathPinging[peerHex]
		n.mu.Unlock()
		if read && !pinging {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no settled path reading for %s after %s (reading=%v pinging=%v)",
				shortHex(peerHex), timeout, read, pinging)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestTailcatRemovePurgesEverything is the remove-a-buddy promise, and the reason
// remove is not forget: everything the daemon holds about the peer goes, including
// their history, while their admission is revoked exactly as a decline does it.
func TestTailcatRemovePurgesEverything(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)
	// A Presence whose loop never runs: the question is only whether removing a
	// buddy takes their entry with it, not whether the probe loop reaches them.
	pres := NewPresence(mailA, time.Hour)

	deliveredB := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { deliveredB <- p })
	acked := make(chan uint64, 8)
	mailA.SetOnAcked(func(to PeerID, seq uint64) { acked <- seq })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("before")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, deliveredB, "before", 20*time.Second)
	select {
	case <-acked:
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for ACK")
	}

	// And one message the other way, so there is received history to erase as well.
	deliveredA := make(chan []byte, 8)
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { deliveredA <- p })
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("reply")); err != nil {
		t.Fatalf("SendMsg b->a: %v", err)
	}
	tcWaitPayload(t, deliveredA, "reply", 20*time.Second)

	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	// A queued outbox entry no ACK will ever clear: only the purge can remove it.
	box, err := mailA.boxFor(bHex)
	if err != nil {
		t.Fatalf("boxFor: %v", err)
	}
	qseq, err := box.journal.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	if err := box.journal.Queue(qseq, time.Now().UnixMilli(), []byte("queued, never sent")); err != nil {
		t.Fatalf("Queue: %v", err)
	}

	tcWaitPathReading(t, nodeA, bHex, 10*time.Second)
	pres.Touch(nodeB.Pub())

	// Everything the removal has to undo must exist first, or the assertions
	// below would prove nothing.
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("the buddy was not admitted before the removal")
	}
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("no live tunnel before the removal")
	}
	if nodeA.addrFor(bHex) == "" {
		t.Fatal("no dial address before the removal")
	}
	if msgs, _, _, err := mailA.History(bHex, 0); err != nil || len(msgs) != 1 {
		t.Fatalf("history before removal = %d msgs, err %v", len(msgs), err)
	}
	if pending := box.journal.Pending(); len(pending) == 0 {
		t.Fatal("no queued outbox entry before the removal")
	}
	if left := tcPeerMapsLeft(nodeA, bHex); len(left) == 0 {
		t.Fatal("the transport holds no per-peer state before the removal")
	}
	if len(pres.Snapshot()) == 0 {
		t.Fatal("presence holds no entry for the buddy before the removal")
	}

	if err := mailA.RemovePeer(nodeB.Pub()); err != nil {
		t.Fatalf("RemovePeer: %v", err)
	}

	// Revoked exactly as a decline revokes: admission out, tunnel down, address gone.
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("remove left the peer admitted to dial us")
	}
	if tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("remove left the live tunnel open")
	}
	if left := tcPeerMapsLeft(nodeA, bHex); len(left) != 0 {
		t.Fatalf("remove left transport state behind: %s", strings.Join(left, ", "))
	}
	// Presence and the mailbox are checked before anything that reads the peer's
	// history: boxFor is lazy, so asking for history re-creates an empty mailbox for a
	// peer who now holds no rows. The claim here is that the removal itself left
	// nothing behind.
	for _, e := range pres.Snapshot() {
		if e.Key == bHex {
			t.Fatal("remove left the presence entry behind")
		}
	}
	// Buddies() is built from the mailbox map and is what the presence loop probes, so
	// a mailbox left behind would put the pruned entry straight back.
	for _, pub := range mailA.Buddies() {
		if hex.EncodeToString(pub) == bHex {
			t.Fatal("remove left the peer's mailbox in place")
		}
	}
	// The history, journals and attachment chunks go too - that is the difference from
	// forget.
	if msgs, oldest, latest, err := mailA.History(bHex, 0); err != nil || len(msgs) != 0 {
		t.Fatalf("history after removal = %d msgs (oldest %d latest %d), err %v", len(msgs), oldest, latest, err)
	}
	if pending := box.journal.Pending(); len(pending) != 0 {
		t.Fatalf("queued journal entries survived the removal: %+v", pending)
	}
	for _, table := range peerKeyedTables {
		if n := peerRowCount(t, mailA.db, table, bHex); n != 0 {
			t.Fatalf("%s still holds %d rows for the removed peer", table, n)
		}
	}
	// Removing is not blocking: nobody lands on the deny list.
	if mailA.IsBlocked(nodeB.Pub()) {
		t.Fatal("remove put the peer on the block list")
	}
	for _, b := range mailA.Blocked() {
		if b == bHex {
			t.Fatalf("remove put the peer on the block list: %v", mailA.Blocked())
		}
	}
	cf, err := mailA.loadContactsFile()
	if err != nil {
		t.Fatalf("loadContactsFile: %v", err)
	}
	for _, c := range cf.Contacts {
		if c == bHex {
			t.Fatal("remove left the peer in the contact roster")
		}
	}
	if _, ok := cf.Addrs[bHex]; ok {
		t.Fatal("remove left the peer's dial address in contacts.json")
	}
	// Idempotent: a repeat removal must not error.
	if err := mailA.RemovePeer(nodeB.Pub()); err != nil {
		t.Fatalf("second RemovePeer: %v", err)
	}
}

// TestTailcatForgetKeepsHistory pins the half that must NOT change: a decline
// revokes access, it does not delete what was said. Only remove purges.
func TestTailcatForgetKeepsHistory(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	delivered := make(chan []byte, 8)
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("remembered")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, delivered, "remembered", 20*time.Second)

	bHex := hex.EncodeToString(nodeB.Pub())
	msgs, _, _, err := mailA.History(bHex, 0)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("history before forget = %d msgs, err %v", len(msgs), err)
	}
	before := make(map[string]int, len(peerKeyedTables))
	for _, table := range peerKeyedTables {
		before[table] = peerRowCount(t, mailA.db, table, bHex)
	}
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	if err := mailA.Forget(nodeB.Pub()); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("forget stopped revoking the peer's admission")
	}
	kept, _, _, err := mailA.History(bHex, 0)
	if err != nil {
		t.Fatalf("History after Forget: %v", err)
	}
	if len(kept) != 1 || kept[0].Payload != base64.StdEncoding.EncodeToString([]byte("remembered")) {
		t.Fatalf("forget changed the stored history: %+v", kept)
	}
	for _, table := range peerKeyedTables {
		if got := peerRowCount(t, mailA.db, table, bHex); got != before[table] {
			t.Fatalf("forget purged %s rows: %d -> %d (only RemovePeer may delete)", table, before[table], got)
		}
	}
}
