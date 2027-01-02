//go:build tailcat

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
// admission that Mail would have published. It pins the allowlist policy explicitly
// and admits exactly the one peer named, which is what the harness always wanted;
// it can no longer get that for free, since strict admission is now opt-in and the
// default (open) would admit any key, including the strangers the tests below are
// about. Admitting is still not implied by knowing an address.
// Tests that exercise blocking use tcBuddy, which persists the policy the way
// production does.
func tcLink(a, b *TailcatNode) {
	a.AddPeerAddr(b.Pub(), b.Address())
	b.AddPeerAddr(a.Pub(), a.Address())
	a.SetAdmissionPolicy(true, []PeerID{b.Pub()}, nil)
	b.SetAdmissionPolicy(true, []PeerID{a.Pub()}, nil)
}

// tcAllowlist switches a Mail (and the transport it publishes to) to the opt-in
// allowlist policy. The suite was written when strict admission was the only
// behaviour there was, so every test that asserts a peer is shut out - a stranger
// refused, an approval needed, a revoke visible at the handshake - has to ask for
// the policy it is describing. It goes through Mail rather than the transport so the
// persisted config and the published lists are what production's are, and it runs
// before the peers are linked so the whole test lives under that policy.
func tcAllowlist(t *testing.T, mails ...*Mail) {
	t.Helper()
	for _, m := range mails {
		if err := m.SetAllowlistOnly(true); err != nil {
			t.Fatalf("SetAllowlistOnly: %v", err)
		}
	}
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

// TestTailcatAdmissionRefusesStrangers guards the v0.8 admission-hook migration under the
// opt-in allowlist policy. tailcat v0.8 replaced Server.AddAllowedClient with the
// Server.AllowClient hook, and the two ways to get that wrong are silent and opposite: a nil
// hook admits every caller, while an empty KeySet admits none. Under the allowlist policy a
// stranger must be refused before anybody is added, so the hook has to be wired to the sets
// instead of left nil - and since strict admission is no longer the only behaviour there is,
// the test publishes that policy first. What the default does instead is
// TestTailcatOpenPolicyAdmitsUnaddedPeers. Publishing the admitted set must then admit exactly
// that key, and revoking it must refuse that key again.
func TestTailcatAdmissionRefusesStrangers(t *testing.T) {
	reg := tcRegion(t)
	node, err := newTailcatNode(t.TempDir(), reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode: %v", err)
	}
	t.Cleanup(node.Stop)

	// The policy is now a choice, so the test makes it: allowlist mode, nobody on the list.
	node.SetAdmissionPolicy(true, nil, nil)
	if node.server.AllowClient == nil {
		t.Fatal("AllowClient is nil, so every stranger would be admitted")
	}
	stranger := key.NewNode().Public()
	if node.server.AllowClient(stranger) {
		t.Fatal("the empty allow list admitted a stranger")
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
	node.SetAdmissionPolicy(true, []PeerID{buddy.Pub()}, nil)
	if !node.server.AllowClient(buddyKey) {
		t.Fatal("the allow list did not admit the buddy's key")
	}
	if node.server.AllowClient(stranger) {
		t.Fatal("admitting one buddy also admitted strangers")
	}

	// And dropping the peer from the set refuses it again - the half that blocking
	// depends on, which v0.7 could not express at all.
	node.SetAdmissionPolicy(true, nil, nil)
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
	// B is the node under test and it has to be the strict kind: under the open default A
	// would simply be admitted for holding B's address, so the refusal this test is about
	// would never happen. A is included because that is how the pair was linked before the
	// policy became a choice.
	tcAllowlist(t, mailA, mailB)

	delivered := make(chan []byte, 16)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })

	// A knows how to reach B, but B never added A, so B's empty allow list must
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
	// Revoking admission at the handshake is the allowlist policy; the open one admits
	// this peer for holding our address whatever the contacts file says.
	tcAllowlist(t, mailA)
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
	// The distinction is only visible under the allowlist policy: on the open one a
	// forgotten peer is admitted either way, so nothing would tell forget from block.
	tcAllowlist(t, mailA)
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
	// Removal has to show up at the handshake too, which is allowlist behaviour; the
	// open policy would keep admitting a peer whose record we just erased.
	tcAllowlist(t, mailA)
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
	// Forgetting has to show up at the handshake, and only the allowlist policy refuses a
	// peer that is simply no longer listed.
	tcAllowlist(t, mailA)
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

// --- refused handshakes and approval without an address ---
//
// One-sided pairing was a silent dead end: a peer that has added us but whom we have not
// added is refused by AllowClient, which happens before OnTCP runs. So no envelope arrived,
// no contact prompt fired, and nothing anywhere recorded that anyone had even tried. These
// tests pin both halves of the fix: the refusal has to be recorded, and an approval has to
// be enough on its own.

// tcRefusedHas reports whether the transport currently lists peerHex among its refusals.
func tcRefusedHas(n *TailcatNode, peerHex string) bool {
	for _, r := range n.RefusedPeers() {
		if r.Node == peerHex {
			return true
		}
	}
	return false
}

// tcWaitRefused blocks until the transport records a refusal for peerHex and returns it. The
// record is written on tailcat's handshake path, in a goroutine the test does not own, so it
// is polled rather than assumed.
func tcWaitRefused(t *testing.T, n *TailcatNode, peerHex string, timeout time.Duration) refusedPeer {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, r := range n.RefusedPeers() {
			if r.Node == peerHex {
				return r
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no refused entry for %s after %s (refused: %+v)", shortHex(peerHex), timeout, n.RefusedPeers())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// tcApproved reads back the persisted approvals. Approval has to be policy, like the roster
// and the addresses are, or a restart silently un-approves the peer the user said yes to.
func tcApproved(t *testing.T, dir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "contacts.json"))
	if err != nil {
		t.Fatalf("read contacts.json: %v", err)
	}
	var cf contactsFile
	if err := json.Unmarshal(data, &cf); err != nil {
		t.Fatalf("parse contacts.json %s: %v", data, err)
	}
	return cf.Approved
}

// tcCountApproved is how many times a peer appears in the approval list: once, or the
// idempotence claim is false and the file grows on every click.
func tcCountApproved(list []string, peerHex string) int {
	n := 0
	for _, a := range list {
		if a == peerHex {
			n++
		}
	}
	return n
}

// TestTailcatRefusedHandshakesAreRecorded is the observer half of the fix. The attempt is
// made the way production makes it - the peer's own client dialling our server through the
// relay, not a call into the hook - so a hook that recorded only when poked by hand would
// still fail here.
func TestTailcatRefusedHandshakesAreRecorded(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	// A refusal only exists as a concept under the allowlist policy: on the open default
	// this one-sided peer would simply be admitted and there would be nothing to record.
	tcAllowlist(t, mailA)
	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	if got := nodeA.RefusedPeers(); len(got) != 0 {
		t.Fatalf("a node nobody tried to reach already reported refusals: %+v", got)
	}

	// One-sided: B added A, so B holds A's address and dials it. A holds nothing at all,
	// which is the state that used to be invisible.
	if err := mailB.RememberAddr(nodeA.Pub(), nodeA.Address()); err != nil {
		t.Fatalf("RememberAddr B: %v", err)
	}
	delivered := make(chan []byte, 8)
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("hello?")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	select {
	case p := <-delivered:
		t.Fatalf("a peer we never admitted delivered %q", p)
	case <-time.After(2 * time.Second):
	}

	refused := tcWaitRefused(t, nodeA, bHex, 20*time.Second)
	if refused.Last <= 0 || refused.Last > time.Now().UnixMilli() {
		t.Fatalf("the refusal carries a timestamp that is not a recent time: %d", refused.Last)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("the peer recorded as refused is admitted")
	}

	// Admitting them settles the question the refusal was asking, so the entry leaves the
	// list: a client still offering to approve a peer that already connects is lying.
	nodeA.SetAdmissionPolicy(true, []PeerID{nodeB.Pub()}, nil)
	if tcRefusedHas(nodeA, bHex) {
		t.Fatal("an admitted peer is still listed as refused")
	}
	// And the message that was stuck behind the refusal lands, which is what the record was
	// for in the first place.
	tcWaitPayload(t, delivered, "hello?", 30*time.Second)
}

// TestTailcatApproveAdmitsWithoutAnAddress is the core of what one-sided pairing needs:
// Approve must admit a peer on its node key alone. A peer that never got past the handshake
// never published a dial address, so an approval that needed one could never be honoured -
// which is exactly how an Addrs-only projection stranded the sender.
func TestTailcatApproveAdmitsWithoutAnAddress(t *testing.T) {
	reg := tcRegion(t)
	dirA := t.TempDir()
	nodeA, mailA := tcMail(t, dirA, reg)
	nodeB, _ := tcMail(t, t.TempDir(), reg)
	// The whole test is about a peer that has to be refused first and admitted by an
	// approval after, which is the allowlist policy's behaviour. Under the open default
	// there would be nothing to approve.
	tcAllowlist(t, mailA)
	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	if nodeA.server.AllowClient(bKey) {
		t.Fatal("a stranger was admitted before anyone approved it")
	}
	if err := mailA.Approve(nodeB.Pub()); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("Approve did not admit the peer, so one-sided pairing is still a dead end")
	}
	// Approval is by key: no address appeared, because there is none to be had.
	if addr := nodeA.addrFor(bHex); addr != "" {
		t.Fatalf("Approve invented a dial address %q for a peer that never sent one", addr)
	}
	// It is policy, so it is persisted...
	if got := tcCountApproved(tcApproved(t, dirA), bHex); got != 1 {
		t.Fatalf("approval entries for the peer = %d, want 1", got)
	}
	// ...idempotent, so a client that sends the same yes twice does not grow the file...
	if err := mailA.Approve(nodeB.Pub()); err != nil {
		t.Fatalf("repeat Approve: %v", err)
	}
	if got := tcCountApproved(tcApproved(t, dirA), bHex); got != 1 {
		t.Fatalf("approval entries after a repeat Approve = %d, want 1", got)
	}
	// ...and it survives a restart, because Attach republishes the policy from the file.
	nodeA.Stop()
	mailA.Close()
	nodeA2, _ := tcMail(t, dirA, reg)
	if !nodeA2.server.AllowClient(bKey) {
		t.Fatal("the approval was lost across a restart")
	}
}

// TestTailcatApproveDoesNotOverrideBlock pins the veto order. Blocking is the stronger
// statement about a peer, so approving must never undo it - and a block that is later lifted
// must not have cost the user the approval they gave before it.
func TestTailcatApproveDoesNotOverrideBlock(t *testing.T) {
	reg := tcRegion(t)
	dirA := t.TempDir()
	nodeA, mailA := tcMail(t, dirA, reg)
	nodeB, _ := tcMail(t, t.TempDir(), reg)
	// Approval and blocking are decisions about who may knock. On the open policy this
	// peer is admitted for holding our address, and every assertion below about being
	// shut out would be vacuous - so the test asks for the allowlist policy it describes.
	tcAllowlist(t, mailA)
	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	// Blocked first: the approval is refused with an error the user can read, rather than
	// recorded and then overruled in silence.
	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block: %v", err)
	}
	if err := mailA.Approve(nodeB.Pub()); err == nil {
		t.Fatal("Approve accepted a blocked peer, so approving quietly undoes a block")
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("Approve admitted a blocked peer")
	}

	// Lifting the block does not hand out admission by itself: the peer is still a stranger
	// nobody approved.
	if err := mailA.Unblock(nodeB.Pub()); err != nil {
		t.Fatalf("Unblock: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("unblocking admitted a peer nobody approved")
	}
	if err := mailA.Approve(nodeB.Pub()); err != nil {
		t.Fatalf("Approve after Unblock: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("an approved peer stayed refused after the block was lifted")
	}

	// The order that actually happens: approve, block to shut them out, unblock to let them
	// back. The approval was the user's decision and the block was temporary, so unblocking
	// has to restore admission with no second approval.
	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block after Approve: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("blocking left an approved peer admitted")
	}
	if got := tcCountApproved(tcApproved(t, dirA), bHex); got != 1 {
		t.Fatalf("blocking deleted the approval entry (count %d), so unblocking cannot restore it", got)
	}
	if err := mailA.Unblock(nodeB.Pub()); err != nil {
		t.Fatalf("Unblock after Approve: %v", err)
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("unblocking did not restore an approved peer, so the approval was lost to the block")
	}

	// Forget is a stronger revocation than a block and must stay one: the approval goes with
	// the rest of the record, or a declined peer quietly keeps reachability.
	if err := mailA.Forget(nodeB.Pub()); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("Forget left an approved peer admitted")
	}
	if got := tcCountApproved(tcApproved(t, dirA), bHex); got != 0 {
		t.Fatalf("Forget left %d approval entries behind, so the next sync re-admits them", got)
	}
}

// TestTailcatRefusedPeersAgeOutAndAreCapped pins the read contract the status op depends on -
// newest first, nothing past the window, at most refusedMax entries - and the write bound that
// stops the map growing under a storm of retries. No relay is involved, so the timestamps are
// set by hand: 24 hours of wall clock is not a test budget.
func TestTailcatRefusedPeersAgeOutAndAreCapped(t *testing.T) {
	now := time.Now().UnixMilli()
	fresh := strings.Repeat("ab", 32)
	aged := strings.Repeat("cd", 32)

	// The window, on its own. It has to be a separate case: in the flood below the aged
	// entry is also the oldest one, so the cap alone would drop it and the read would look
	// correct with the window check removed entirely.
	w := tcWatchNode()
	w.mu.Lock()
	w.refused = map[string]int64{
		fresh: now,
		aged:  now - refusedWindow.Milliseconds() - 1, // one millisecond past the window
	}
	w.mu.Unlock()
	if got := w.RefusedPeers(); len(got) != 1 || got[0].Node != fresh || got[0].Last != now {
		t.Fatalf("refused list = %+v, want only the entry inside the %s window", got, refusedWindow)
	}

	// Sorting and the cap, over a flood of fresh refusals.
	n := tcWatchNode()
	n.mu.Lock()
	n.refused = map[string]int64{
		"bb": now,
		"aa": now - 1000,
	}
	for i := 0; i < 200; i++ {
		raw := make([]byte, 32)
		binary.BigEndian.PutUint64(raw[24:], uint64(1000+i))
		n.refused[hex.EncodeToString(raw)] = now - 2000 - int64(i)
	}
	n.mu.Unlock()

	got := n.RefusedPeers()
	if len(got) != refusedMax {
		t.Fatalf("refused list length = %d, want the cap %d", len(got), refusedMax)
	}
	if got[0].Node != "bb" || got[1].Node != "aa" {
		t.Fatalf("newest refusals are not first: %+v", got[:2])
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Last < got[i].Last {
			t.Fatalf("refused list is not newest-first at %d: %d before %d", i, got[i-1].Last, got[i].Last)
		}
	}

	// Any node that can reach our relay can knock as often and under as many keys as it
	// likes, so the record of being refused has to be bounded where it is written.
	m := tcWatchNode()
	for i := 0; i <= refusedMapMax; i++ {
		var raw [32]byte
		binary.BigEndian.PutUint64(raw[24:], uint64(i))
		m.noteRefused(key.NodePublicFromRaw32(mem.B(raw[:])))
	}
	m.mu.Lock()
	size := len(m.refused)
	m.mu.Unlock()
	if size > refusedMapMax {
		t.Fatalf("the refusal map grew to %d entries, past its bound of %d", size, refusedMapMax)
	}
	if len(m.RefusedPeers()) == 0 {
		t.Fatal("pruning refusals threw away every entry, including the newest")
	}
}

// --- dropping a tunnel: the decline that revokes nothing ---

// TestTailcatDropTunnelKeepsAdmission is the point of the third verb. A declined request
// has to stop the conversation in front of the user without putting the sender beyond
// reach: if the decline also withdrew admission (or the dial address), the peer's next
// message would die at the handshake and the user would never be asked again - which is
// block, a decision they did not make.
func TestTailcatDropTunnelKeepsAdmission(t *testing.T) {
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
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("no live tunnel before the drop, so the drop would prove nothing")
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("the buddy was not admitted before the drop")
	}

	if err := mailA.DropTunnel(nodeB.Pub()); err != nil {
		t.Fatalf("DropTunnel: %v", err)
	}
	if tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("drop tunnel left the live session up")
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("drop tunnel revoked the peer's admission, which is block's job")
	}
	if nodeA.addrFor(bHex) == "" {
		t.Fatal("drop tunnel discarded the dial address, so we could never dial them again")
	}
	if mailA.IsBlocked(nodeB.Pub()) {
		t.Fatal("drop tunnel added the peer to the block list")
	}

	// The whole point: the next message still arrives, over a tunnel that had to be
	// built again. A decline that silenced the peer for good would fail here.
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("after")); err != nil {
		t.Fatalf("SendMsg after the drop: %v", err)
	}
	tcWaitPayload(t, delivered, "after", 30*time.Second)
}

// TestTailcatDropTunnelIsNotForget separates the two revocations on the only question that
// matters to the peer: whether their next handshake gets through. The session dropped here is
// one the peer dialled, so it is their inbound tunnel we tear down - the case a
// DisconnectClient-less implementation would leave running.
func TestTailcatDropTunnelIsNotForget(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	// The forget half of this test has to refuse a handshake, and only the allowlist
	// policy does that to a peer that is simply no longer listed.
	tcAllowlist(t, mailA)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	bHex := hex.EncodeToString(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	// B dials us, so the tunnel under test is an inbound one on our side.
	aDelivered := make(chan []byte, 8)
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { aDelivered <- p })
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("knock")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, aDelivered, "knock", 20*time.Second)
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("no inbound tunnel before the drop, so the drop would prove nothing")
	}

	if err := mailA.DropTunnel(nodeB.Pub()); err != nil {
		t.Fatalf("DropTunnel: %v", err)
	}
	if tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("drop tunnel left the inbound session up")
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("drop tunnel revoked admission, which is block's job")
	}
	if tcRefusedHas(nodeA, bHex) {
		t.Fatal("drop tunnel left the peer listed as refused at the handshake")
	}
	// The roster and the address are untouched: dropping a tunnel is not a contacts edit.
	cf, err := mailA.loadContactsFile()
	if err != nil {
		t.Fatalf("loadContactsFile: %v", err)
	}
	inRoster := false
	for _, c := range cf.Contacts {
		if c == bHex {
			inRoster = true
		}
	}
	if !inRoster {
		t.Fatal("drop tunnel removed the peer from the contacts roster")
	}
	if cf.Addrs[bHex] == "" {
		t.Fatal("drop tunnel discarded the persisted dial address")
	}

	// Still admitted, so dialling again works and the message lands. This is the
	// behaviour a decline depends on: the peer can knock a second time.
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("again")); err != nil {
		t.Fatalf("SendMsg after the drop: %v", err)
	}
	tcWaitPayload(t, aDelivered, "again", 30*time.Second)

	// Forget is the other verb, and the contrast has to be visible on the wire: the same
	// peer, dialling the same way, is now refused before any packet reaches us.
	if err := mailA.Forget(nodeB.Pub()); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("forget left the peer admitted")
	}
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("locked out")); err != nil {
		t.Logf("B's send returned an error, which is also an answer: %v", err)
	}
	tcWaitRefused(t, nodeA, bHex, 20*time.Second)
	select {
	case p := <-aDelivered:
		t.Fatalf("a forgotten peer delivered %q", p)
	case <-time.After(2 * time.Second):
	}
}

// TestTailcatDropTunnelUnknownPeerIsHarmless pins the guard on the primitive. A decline can
// arrive for a peer the daemon has never met, and reaching for a session that does not exist
// must not panic (the transport may not even have a server), must not invent per-peer state
// for it, and must not disturb the tunnel of a buddy it was never aimed at.
func TestTailcatDropTunnelUnknownPeerIsHarmless(t *testing.T) {
	// The nil-server case first: an unguarded DisconnectClient panics on this receiver.
	bare := tcWatchNode()
	var raw [32]byte
	binary.BigEndian.PutUint64(raw[24:], 0xdeadbeefcafe0001)
	strangerHex := hex.EncodeToString(raw[:])
	bare.DropTunnel(PeerID(raw[:]))
	if left := tcPeerMapsLeft(bare, strangerHex); len(left) != 0 {
		t.Fatalf("dropping an unknown peer created state in %v", left)
	}

	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)
	tcBuddy(t, nodeA, mailA, nodeB, mailB)

	delivered := make(chan []byte, 8)
	mailB.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { delivered <- p })
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("steady")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, delivered, "steady", 20*time.Second)
	bHex := hex.EncodeToString(nodeB.Pub())
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("no live tunnel before the harmless drop")
	}

	if err := mailA.DropTunnel(PeerID(raw[:])); err != nil {
		t.Fatalf("DropTunnel for an unknown peer: %v", err)
	}
	if left := tcPeerMapsLeft(nodeA, strangerHex); len(left) != 0 {
		t.Fatalf("dropping an unknown peer left %v behind", left)
	}
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("dropping an unknown peer tore down a buddy's tunnel")
	}
	// And the next message to the untouched buddy still arrives.
	if _, err := mailA.SendMsg(nodeB.Pub(), []byte("still here")); err != nil {
		t.Fatalf("SendMsg after the harmless drop: %v", err)
	}
	tcWaitPayload(t, delivered, "still here", 30*time.Second)
}

// --- the admission policy: open by default, allowlist on request ---
//
// Strict admission used to be the only behaviour there was, which made the contact-request
// popup unreachable for anyone the user had not added first: the popup lives downstream of a
// delivered message, and the message was refused at the handshake. It is now a policy the user
// opts into. These tests pin both policies and, because a switch is a thing that happens to
// live tunnels, what switching does.

// tcSeedPeer builds a distinct 32-byte peer id from a small seed. On this transport a peer id
// IS the node key's raw bytes, so a test can name a peer - and ask the admission hook about it
// - without booting a node to hold the key.
func tcSeedPeer(seed byte) PeerID {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i) ^ seed
	}
	return PeerID(raw)
}

// tcStranger is a node key that was never added and never blocked, in both forms the transport
// uses: the peer id and the key the hook is asked about.
func tcStranger() (PeerID, key.NodePublic) {
	np := key.NewNode().Public()
	raw := np.Raw32()
	return PeerID(raw[:]), np
}

func tcPeerHex(id PeerID) string { return hex.EncodeToString(id) }

// tcAdmittedHas and tcDeniedHas read back the two mirrors, because under the open policy
// "on the allow list" and "admitted" are different claims for the first time.
func tcAdmittedHas(n *TailcatNode, peerHex string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.admitted[peerHex]
	return ok
}

func tcDeniedHas(n *TailcatNode, peerHex string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.deniedMirror[peerHex]
	return ok
}

// TestTailcatOpenPolicyAdmitsUnaddedPeers is the default, and the reason the policy exists: a
// peer that completes a handshake holds our address - the address carries the pre-shared key,
// which is upstream's unguessable part - so it gets through without ever having been added, and
// its message can reach the prompt that is the real consent gate. The block list is then the
// only thing that refuses anybody, and a peer the policy admits must never be reported as
// refused.
func TestTailcatOpenPolicyAdmitsUnaddedPeers(t *testing.T) {
	reg := tcRegion(t)
	node, err := newTailcatNode(t.TempDir(), reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode: %v", err)
	}
	t.Cleanup(node.Stop)

	// The hook has to stay installed under the open policy too: a nil AllowClient admits
	// everybody, which would sail a blocked peer straight through.
	if node.server.AllowClient == nil {
		t.Fatal("AllowClient is nil, so the deny list could not be enforced either")
	}
	// Nothing was ever published, so what follows is the compiled-in default and not a
	// policy this test asked for.
	stranger, strangerKey := tcStranger()
	if !node.server.AllowClient(strangerKey) {
		t.Fatal("the default policy refused a peer that was never added and never blocked")
	}
	// Admitted without being listed: the open policy does not need the allow list to let
	// this peer in, which is the whole difference between the two modes.
	if tcAdmittedHas(node, tcPeerHex(stranger)) {
		t.Fatal("the open policy put a peer it had never added on the allow list")
	}
	if got := node.RefusedPeers(); len(got) != 0 {
		t.Fatalf("a peer the open policy admitted was recorded as refused: %+v", got)
	}

	// Blocking refuses exactly that peer and nobody else.
	blocked, blockedKey := tcStranger()
	node.SetAdmissionPolicy(false, nil, []PeerID{blocked})
	if node.server.AllowClient(blockedKey) {
		t.Fatal("the deny list did not refuse a blocked peer under the open policy")
	}
	if !node.server.AllowClient(strangerKey) {
		t.Fatal("denying one peer denied everyone, which is the allowlist policy")
	}
	if got := node.RefusedPeers(); len(got) != 1 || got[0].Node != tcPeerHex(blocked) {
		t.Fatalf("refused = %+v, want exactly the blocked peer", got)
	}

	// Clearing the block restores them with nothing re-added: no address, no approval, no
	// fresh invite. And the refusal it caused is a record of a question now answered.
	node.SetAdmissionPolicy(false, nil, nil)
	if !node.server.AllowClient(blockedKey) {
		t.Fatal("clearing the deny list did not restore a peer the open policy admits")
	}
	if got := node.RefusedPeers(); len(got) != 0 {
		t.Fatalf("refusals of peers the policy now admits were left on the list: %+v", got)
	}

	// The allow list stays inert while the open policy is in force: publishing one must not
	// narrow anything, or the two modes would not be separable at all.
	node.SetAdmissionPolicy(false, []PeerID{blocked}, nil)
	if !node.server.AllowClient(strangerKey) {
		t.Fatal("publishing an allow list narrowed the open policy")
	}
}

// TestTailcatOpenPolicyBlockDropsAnUnaddedPeer is the open policy on a real tunnel: a peer we
// never added connects (which is the whole point of the default), and blocking it still takes
// the tunnel down at once rather than at the next restart - with unblocking putting it back
// without an invite being exchanged in either direction.
func TestTailcatOpenPolicyBlockDropsAnUnaddedPeer(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg)

	// B added A. A has never heard of B, and nobody chose a policy, so the default is in
	// force - pinned here, because the test is about what the default does.
	if mailA.AllowlistOnly() {
		t.Fatal("the default policy is allowlist-only, so a peer we never added could never reach the prompt")
	}
	if err := mailB.RememberAddr(nodeA.Pub(), nodeA.Address()); err != nil {
		t.Fatalf("RememberAddr B: %v", err)
	}
	bHex := tcPeerHex(nodeB.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if tcAdmittedHas(nodeA, bHex) {
		t.Fatal("an unadded peer was on the allow list before anyone added it")
	}

	aDelivered := make(chan []byte, 8)
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { aDelivered <- p })
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("knock")); err != nil {
		t.Fatalf("SendMsg: %v", err)
	}
	tcWaitPayload(t, aDelivered, "knock", 30*time.Second)
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("the unadded peer had no tunnel up, so blocking it below would prove nothing")
	}

	if err := mailA.Block(nodeB.Pub()); err != nil {
		t.Fatalf("Block: %v", err)
	}
	if !tcDeniedHas(nodeA, bHex) {
		t.Fatal("blocking under the open policy did not push the peer onto the deny list")
	}
	if nodeA.server.AllowClient(bKey) {
		t.Fatal("block left an unadded peer admitted to dial us")
	}
	if tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("block kept the live tunnel of an unadded peer open")
	}
	// It cannot put the tunnel back by redialling: the handshake itself is refused, and that
	// is the only reason the refused list still means anything here.
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("after")); err != nil {
		t.Logf("B's send returned an error, which is also an answer: %v", err)
	}
	tcWaitRefused(t, nodeA, bHex, 20*time.Second)

	// Unblocking is the whole restore: A holds no address for B and needs none to let it back
	// in, which is precisely what made removing a buddy indistinguishable from blocking it.
	if err := mailA.Unblock(nodeB.Pub()); err != nil {
		t.Fatalf("Unblock: %v", err)
	}
	if tcDeniedHas(nodeA, bHex) {
		t.Fatal("unblock left the peer on the transport's deny list")
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("unblock did not restore an unadded peer's admission")
	}
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("again")); err != nil {
		t.Fatalf("SendMsg after unblock: %v", err)
	}
	tcWaitPayload(t, aDelivered, "again", 30*time.Second)
	if nodeA.addrFor(bHex) != "" {
		t.Fatal("A invented a dial address for a peer it never added")
	}
}

// TestTailcatAdmissionSwitchTearsDownByEffectivePolicy pins which sessions a policy switch
// takes with it. It cannot be expressed as "who left the allow list", because under the open
// policy a peer is admitted without ever being listed: the transport has to ask the effective
// policy, for every peer it holds state or a session for. No relay is involved - the question is
// what the transport drops, and a pair of net.Pipes answers it without a timing budget.
func TestTailcatAdmissionSwitchTearsDownByEffectivePolicy(t *testing.T) {
	n := tcWatchNode() // no server: the teardown path must survive having no session to drop
	listed := tcSeedPeer(1)
	unlisted := tcSeedPeer(2)
	lk, err := nodePublicFromPeerID(listed)
	if err != nil {
		t.Fatalf("nodePublicFromPeerID listed: %v", err)
	}
	uk, err := nodePublicFromPeerID(unlisted)
	if err != nil {
		t.Fatalf("nodePublicFromPeerID unlisted: %v", err)
	}
	listedHex, unlistedHex := tcPeerHex(listed), tcPeerHex(unlisted)

	connListed, _ := net.Pipe()
	connUnlisted, _ := net.Pipe()
	defer connListed.Close()
	defer connUnlisted.Close()

	// The open policy with one peer on the allow list and one merely connected - the state a
	// node running the default is actually in.
	n.SetAdmissionPolicy(false, []PeerID{listed}, nil)
	n.mu.Lock()
	n.conns[listedHex] = connListed
	n.conns[unlistedHex] = connUnlisted
	n.mu.Unlock()
	if !n.allowClient(lk) || !n.allowClient(uk) {
		t.Fatalf("the open policy refused one of the two peers (listed=%v unlisted=%v)", n.allowClient(lk), n.allowClient(uk))
	}

	// Turning allowlist mode on drops the peer it excludes and nothing else.
	n.SetAdmissionPolicy(true, []PeerID{listed}, nil)
	if n.allowClient(uk) {
		t.Fatal("allowlist mode still admitted a peer that is not on the list")
	}
	if tcTunnelUp(t, n, unlistedHex) {
		t.Fatal("switching to allowlist mode left the excluded peer's tunnel up")
	}
	if !n.allowClient(lk) {
		t.Fatal("switching policies revoked a peer the new policy admits")
	}
	if !tcTunnelUp(t, n, listedHex) {
		t.Fatal("switching policies dropped a tunnel the new policy still stands behind")
	}

	// Turning it back off admits the excluded peer again, and dropping nobody is the point:
	// the listed peer's session survives the round trip.
	n.SetAdmissionPolicy(false, []PeerID{listed}, nil)
	if !n.allowClient(uk) {
		t.Fatal("switching back to the open policy did not readmit the peer it admits")
	}
	if !tcTunnelUp(t, n, listedHex) {
		t.Fatal("the round trip dropped a peer that was never excluded by either policy")
	}

	// In open mode the deny list is the only thing that can drop a session, and it drops just
	// that peer.
	connUnlisted2, _ := net.Pipe()
	defer connUnlisted2.Close()
	n.mu.Lock()
	n.conns[unlistedHex] = connUnlisted2
	n.mu.Unlock()
	n.SetAdmissionPolicy(false, nil, []PeerID{unlisted})
	if n.allowClient(uk) {
		t.Fatal("the open policy admitted a peer on the deny list")
	}
	if tcTunnelUp(t, n, unlistedHex) {
		t.Fatal("blocking a connected peer under the open policy left its tunnel up")
	}
	if !tcTunnelUp(t, n, listedHex) {
		t.Fatal("denying one peer dropped the session of a peer nobody denied")
	}
	// The record of that refusal goes when the denial does.
	if !tcRefusedHas(n, unlistedHex) {
		t.Fatal("a peer refused at the handshake was not recorded as refused")
	}
	n.SetAdmissionPolicy(false, nil, nil)
	if tcRefusedHas(n, unlistedHex) {
		t.Fatal("an admitted peer was still listed as refused")
	}
	if !tcTunnelUp(t, n, listedHex) {
		t.Fatal("clearing the deny list dropped sessions it never named")
	}
}

// TestTailcatAdmissionSwitchAtRuntimeDropsWhoItExcludes is the same switch on live tunnels: a
// peer we never added is connected because the default let it in, a buddy we did add is
// connected too, and narrowing the policy has to take the first one's tunnel down while the
// second keeps talking. Widening it again lets the first one back in with nothing re-exchanged.
func TestTailcatAdmissionSwitchAtRuntimeDropsWhoItExcludes(t *testing.T) {
	reg := tcRegion(t)
	nodeA, mailA := tcMail(t, t.TempDir(), reg)
	nodeB, mailB := tcMail(t, t.TempDir(), reg) // added buddy of A
	nodeC, mailC := tcMail(t, t.TempDir(), reg) // never added by A

	// A adds B only. C has A's address, which is all the open policy needs.
	if err := mailA.RememberAddr(nodeB.Pub(), nodeB.Address()); err != nil {
		t.Fatalf("RememberAddr A: %v", err)
	}
	if err := mailB.RememberAddr(nodeA.Pub(), nodeA.Address()); err != nil {
		t.Fatalf("RememberAddr B: %v", err)
	}
	if err := mailC.RememberAddr(nodeA.Pub(), nodeA.Address()); err != nil {
		t.Fatalf("RememberAddr C: %v", err)
	}
	if mailA.AllowlistOnly() {
		t.Fatal("expected the open default to be in force before the switch")
	}

	aDelivered := make(chan []byte, 16)
	mailA.SetOnDeliver(func(from PeerID, seq uint64, ts int64, p []byte) { aDelivered <- p })
	bHex, cHex := tcPeerHex(nodeB.Pub()), tcPeerHex(nodeC.Pub())
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	cKey, err := nodePublicFromPeerID(nodeC.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("buddy")); err != nil {
		t.Fatalf("SendMsg B: %v", err)
	}
	tcWaitPayload(t, aDelivered, "buddy", 30*time.Second)
	if _, err := mailC.SendMsg(nodeA.Pub(), []byte("stranger")); err != nil {
		t.Fatalf("SendMsg C: %v", err)
	}
	tcWaitPayload(t, aDelivered, "stranger", 30*time.Second)
	if !tcTunnelUp(t, nodeA, bHex) || !tcTunnelUp(t, nodeA, cHex) {
		t.Fatalf("both peers had delivered, but A holds tunnels %v/%v", tcTunnelUp(t, nodeA, bHex), tcTunnelUp(t, nodeA, cHex))
	}

	// Narrow the policy. The buddy stays; the peer that was only ever let in by the default
	// goes, at the handshake and not merely in the mail layer.
	if err := mailA.SetAllowlistOnly(true); err != nil {
		t.Fatalf("SetAllowlistOnly(true): %v", err)
	}
	if !mailA.AllowlistOnly() {
		t.Fatal("the policy did not take")
	}
	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("allowlist mode revoked the peer that is on the list")
	}
	if nodeA.server.AllowClient(cKey) {
		t.Fatal("allowlist mode still admitted the peer it does not list")
	}
	if tcTunnelUp(t, nodeA, cHex) {
		t.Fatal("switching to allowlist mode left the excluded peer's tunnel up")
	}
	if !tcTunnelUp(t, nodeA, bHex) {
		t.Fatal("switching to allowlist mode dropped the buddy's tunnel too")
	}
	// The buddy keeps talking on the session it already had.
	if _, err := mailB.SendMsg(nodeA.Pub(), []byte("still here")); err != nil {
		t.Fatalf("SendMsg B after the switch: %v", err)
	}
	tcWaitPayload(t, aDelivered, "still here", 30*time.Second)

	// Widen it again: the excluded peer is admitted on its key alone and its next message
	// lands, with no invite exchanged and nothing added to the contacts file.
	if err := mailA.SetAllowlistOnly(false); err != nil {
		t.Fatalf("SetAllowlistOnly(false): %v", err)
	}
	if !nodeA.server.AllowClient(cKey) {
		t.Fatal("switching back to the open policy did not readmit the unadded peer")
	}
	if _, err := mailC.SendMsg(nodeA.Pub(), []byte("back in")); err != nil {
		t.Fatalf("SendMsg C after the switch back: %v", err)
	}
	tcWaitPayload(t, aDelivered, "back in", 30*time.Second)
}

// TestTailcatAdmissionPolicySurvivesARestart pins the persisted half. The choice is written to
// the daemon's config.json and read back both by the transport, which has to know the policy
// before the first handshake after a restart, and by the contacts layer, which publishes it.
func TestTailcatAdmissionPolicySurvivesARestart(t *testing.T) {
	reg := tcRegion(t)
	dir := t.TempDir()
	nodeA, mailA := tcMail(t, dir, reg)
	nodeB, _ := tcMail(t, t.TempDir(), reg)
	bKey, err := nodePublicFromPeerID(nodeB.Pub())
	if err != nil {
		t.Fatalf("nodePublicFromPeerID: %v", err)
	}

	if !nodeA.server.AllowClient(bKey) {
		t.Fatal("a fresh node refused a peer under the default policy")
	}
	if err := mailA.SetAllowlistOnly(true); err != nil {
		t.Fatalf("SetAllowlistOnly: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	// The exact key, in the file the relay choice already lives in: json.MarshalIndent
	// puts a space after the colon, and the field name is the on-disk contract.
	if !strings.Contains(string(raw), `"allowlist_only": true`) {
		t.Fatalf("the policy was not persisted where the relay config lives: %s", raw)
	}

	// Same datadir, fresh node and mail: exactly what a daemon restart does.
	mailA.Close()
	nodeA.Stop()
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

	if !rmail.AllowlistOnly() {
		t.Fatal("the mail layer forgot the policy across a restart")
	}
	if !loadAllowlistOnly(dir) {
		t.Fatal("loadAllowlistOnly does not read back what was saved")
	}
	// The transport loaded it itself, before any publish from Mail: the window between the
	// node starting and Attach running is exactly where a peer can knock first.
	if reborn.server.AllowClient(bKey) {
		t.Fatal("a restart came back on the open policy after the user chose allowlist")
	}
	// And switching back to the default is just as durable.
	if err := rmail.SetAllowlistOnly(false); err != nil {
		t.Fatalf("SetAllowlistOnly(false): %v", err)
	}
	if !reborn.server.AllowClient(bKey) {
		t.Fatal("returning to the open policy did not readmit the peer")
	}
}

// TestTailcatAdmissionPolicyDefaultsToOpenOnAnOldConfig is the upgrade case: an install whose
// config.json predates the field must come back on the policy it always had - the open one,
// which is what 9.27 did not have and every existing install expects now - and reading the new
// field must not disturb the relay block stored in the same file.
func TestTailcatAdmissionPolicyDefaultsToOpenOnAnOldConfig(t *testing.T) {
	reg := tcRegion(t)
	dir := t.TempDir()
	old := []byte(`{"peers":[],"listen":["tcp://0.0.0.0:0"],"relay":{"hostname":"derp.example.com"}}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), old, 0o600); err != nil {
		t.Fatalf("write an old config.json: %v", err)
	}
	if loadAllowlistOnly(dir) {
		t.Fatal("a config file with no allowlist_only key read back as allowlist-only")
	}

	node, err := newTailcatNode(dir, reg, &aimlessLogger{})
	if err != nil {
		t.Fatalf("newTailcatNode: %v", err)
	}
	t.Cleanup(node.Stop)
	mail, err := NewMail(dir, 50, 1<<20, 250*time.Millisecond)
	if err != nil {
		t.Fatalf("NewMail: %v", err)
	}
	t.Cleanup(func() { mail.Close() })
	node.SetHandlers(mail.HandlePacket, mail.PathUp)
	mail.Attach(node)

	if mail.AllowlistOnly() {
		t.Fatal("a Mail built on an old config came up in allowlist mode")
	}
	strangerID, strangerKey := tcStranger()
	if !node.server.AllowClient(strangerKey) {
		t.Fatal("an upgraded install refused a peer that holds our address")
	}
	// Admitted, and admitted without being listed anywhere: the old install's contacts
	// file has no entry for it and the new default does not need one.
	if tcAdmittedHas(node, tcPeerHex(strangerID)) {
		t.Fatal("an upgraded install put a peer it had never added on the allow list")
	}
	// The relay block survived the shared file: the policy writer must not lose it.
	if node.RelayConfig().Hostname != "derp.example.com" {
		t.Fatalf("the relay was lost from config.json: %+v", node.RelayConfig())
	}
	// And a switch still round-trips through that file.
	if err := mail.SetAllowlistOnly(true); err != nil {
		t.Fatalf("SetAllowlistOnly: %v", err)
	}
	if node.RelayConfig().Hostname != "derp.example.com" {
		t.Fatalf("saving the policy clobbered the relay: %+v", node.RelayConfig())
	}
	if loadRelayConfig(dir).Hostname != "derp.example.com" {
		t.Fatal("saving the policy clobbered the persisted relay")
	}
	if node.server.AllowClient(strangerKey) {
		t.Fatal("the switch did not reach the transport")
	}
}
