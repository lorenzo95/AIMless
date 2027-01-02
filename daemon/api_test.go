//go:build !tailcat

package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type apiClient struct {
	conn net.Conn
	r    *bufio.Reader
}

func dialAPI(t *testing.T, path string) *apiClient {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial api: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &apiClient{conn: conn, r: bufio.NewReader(conn)}
}

func (c *apiClient) send(t *testing.T, msg apiMessage) {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.conn.Write(append(data, '\n')); err != nil {
		t.Fatalf("write api: %v", err)
	}
}

func (c *apiClient) read(t *testing.T, timeout time.Duration) apiMessage {
	t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(timeout))
	line, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read api: %v", err)
	}
	var msg apiMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("parse api line %q: %v", line, err)
	}
	return msg
}

func startAPIFixture(t *testing.T) (*Node, *APIServer, *Presence, string) {
	t.Helper()
	dir := t.TempDir()
	node, err := StartNode(dir, nil, nil, quietLogger())
	if err != nil {
		t.Fatalf("start node: %v", err)
	}
	t.Cleanup(node.Stop)
	mail := newTestMail(t, dir, node)
	presence := NewPresence(mail, 250*time.Millisecond)
	presence.Start()
	sock := t.TempDir() + "/api.sock"
	api, err := NewAPIServer(&YggNode{node}, mail, presence, sock, filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("start api: %v", err)
	}
	t.Cleanup(func() { api.Close() })
	return node, api, presence, sock
}

func TestAPIWhoami(t *testing.T) {
	node, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	client.send(t, apiMessage{Op: "whoami"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "whoami" {
		t.Fatalf("op = %s, want whoami", resp.Op)
	}
	if resp.Address != node.Address.String() {
		t.Fatalf("address = %s, want %s", resp.Address, node.Address.String())
	}
	if resp.Key != hex.EncodeToString(node.Pub) {
		t.Fatalf("key mismatch")
	}
	if len(resp.Key) != 2*ed25519.PublicKeySize {
		t.Fatalf("key length = %d, want %d", len(resp.Key), 2*ed25519.PublicKeySize)
	}
}

func TestAPIStatus(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	client.send(t, apiMessage{Op: "status"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "status" {
		t.Fatalf("op = %s, want status", resp.Op)
	}
	if resp.Build != buildVersion {
		t.Fatalf("build = %s, want %s", resp.Build, buildVersion)
	}
	if resp.MTU <= 0 {
		t.Fatalf("mtu = %d, want > 0", resp.MTU)
	}
}
func TestAPISendDeliversPacket(t *testing.T) {
	dirA, dirB := t.TempDir(), t.TempDir()
	nodeA, err := StartNode(dirA, nil, []string{"tcp://127.0.0.1:0"}, quietLogger())
	if err != nil {
		t.Fatalf("start node A: %v", err)
	}
	defer nodeA.Stop()
	var peerURL string
	for _, l := range nodeA.listeners {
		peerURL = "tcp://" + l.Addr().String()
	}
	nodeB, err := StartNode(dirB, []string{peerURL}, nil, quietLogger())
	if err != nil {
		t.Fatalf("start node B: %v", err)
	}
	defer nodeB.Stop()
	waitForPeerUp(t, nodeB.Core, 15*time.Second)

	mailA := newTestMail(t, dirA, nodeA)
	mailB := newTestMail(t, dirB, nodeB)
	delivered := make(chan struct{}, 8)
	var gotFrom ed25519.PublicKey
	var gotPayload []byte
	mailB.SetOnDeliver(func(from ed25519.PublicKey, seq uint64, ts int64, payload []byte) {
		gotFrom = from
		gotPayload = payload
		delivered <- struct{}{}
	})

	sock := t.TempDir() + "/api.sock"
	presenceA := NewPresence(mailA, 250*time.Millisecond)
	presenceA.Start()
	api, err := NewAPIServer(&YggNode{nodeA}, mailA, presenceA, sock, filepath.Join(dirA, "config.json"))
	if err != nil {
		t.Fatalf("start api: %v", err)
	}
	defer api.Close()
	mailA.SetOnDeliver(api.DeliverMsg)
	mailA.SetOnAcked(api.Acked)

	client := dialAPI(t, sock)
	client.send(t, apiMessage{
		Op:      "send",
		To:      hex.EncodeToString(nodeB.Pub),
		Payload: base64.StdEncoding.EncodeToString([]byte("hello b")),
	})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "queued" {
		t.Fatalf("op = %s (%s), want queued", resp.Op, resp.Error)
	}
	if resp.Seq != 1 {
		t.Fatalf("seq = %d, want 1", resp.Seq)
	}

	select {
	case <-delivered:
	case <-time.After(20 * time.Second):
		t.Fatal("no delivery within 20s")
	}
	if string(gotPayload) != "hello b" {
		t.Fatalf("B got %q, want hello b", gotPayload)
	}
	if !gotFrom.Equal(nodeA.Pub) {
		t.Fatal("sender mismatch")
	}

	if _, err := mailB.SendMsg(nodeA.Pub, []byte("hello a")); err != nil {
		t.Fatalf("B reply: %v", err)
	}

	var recvMsg apiMessage
	for {
		msg := client.read(t, 20*time.Second)
		if msg.Op == "recv" {
			recvMsg = msg
			break
		}
	}
	if recvMsg.From != hex.EncodeToString(nodeB.Pub) {
		t.Fatalf("from = %s, want %s", recvMsg.From, hex.EncodeToString(nodeB.Pub))
	}
	payload, err := base64.StdEncoding.DecodeString(recvMsg.Payload)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if string(payload) != "hello a" {
		t.Fatalf("payload = %q, want hello a", payload)
	}
	if recvMsg.Seq != 1 {
		t.Fatalf("recv seq = %d, want 1", recvMsg.Seq)
	}
}

func TestAPISendErrors(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)

	cases := []struct {
		name    string
		to      string
		payload string
		frag    string
	}{
		{"bad hex", "zzzz", "aGk=", "bad key hex"},
		{"short key", "abcd", "aGk=", "hex chars"},
		{"bad base64", hex.EncodeToString(make([]byte, 32)), "!!!", "bad payload base64"},
	}
	for _, tc := range cases {
		client.send(t, apiMessage{Op: "send", To: tc.to, Payload: tc.payload})
		resp := client.read(t, 5*time.Second)
		if resp.Op != "error" {
			t.Fatalf("%s: op = %s, want error", tc.name, resp.Op)
		}
		if !strings.Contains(resp.Error, tc.frag) {
			t.Fatalf("%s: error = %q, want contains %q", tc.name, resp.Error, tc.frag)
		}
	}
}

func TestAPISurvivesGarbage(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	garbage := bytes.Repeat([]byte{0xFF, 0x00, 0x41}, 1000)
	conn.Write(garbage)
	conn.Write([]byte("\n"))
	conn.Write([]byte{0x00, 0x01, 0x02})
	conn.Close()
	time.Sleep(200 * time.Millisecond)

	conn2, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("daemon stopped accepting after garbage: %v", err)
	}
	fmt.Fprintf(conn2, "{\"op\":\"whoami\"}\n")
	buf := make([]byte, 1024)
	conn2.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := conn2.Read(buf)
	if err != nil || !bytes.Contains(buf[:n], []byte("whoami")) {
		t.Fatalf("daemon unresponsive after garbage: n=%d err=%v", n, err)
	}
	conn2.Close()
}

func randomPub(t *testing.T) ed25519.PublicKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return priv.Public().(ed25519.PublicKey)
}

func TestAPIBlockUnblockOps(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)

	client.send(t, apiMessage{Op: "block", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "blocked" {
		t.Fatalf("op = %s, want blocked", resp.Op)
	}
	client.send(t, apiMessage{Op: "block", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "blocked" {
		t.Fatalf("second block op = %s, want blocked (idempotent)", resp.Op)
	}

	client.send(t, apiMessage{Op: "watch", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" {
		t.Fatalf("watch on blocked peer op = %s, want error", resp.Op)
	}
	client.send(t, apiMessage{Op: "send", To: pubHex, Payload: base64.StdEncoding.EncodeToString([]byte("hi"))})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" {
		t.Fatalf("send to blocked peer op = %s, want error", resp.Op)
	}
	client.send(t, apiMessage{Op: "setstatus", To: pubHex, Payload: base64.StdEncoding.EncodeToString([]byte("away"))})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" {
		t.Fatalf("setstatus to blocked peer op = %s, want error", resp.Op)
	}

	client.send(t, apiMessage{Op: "unblock", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "unblocked" {
		t.Fatalf("op = %s, want unblocked", resp.Op)
	}
	client.send(t, apiMessage{Op: "watch", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "watching" {
		t.Fatalf("watch after unblock op = %s, want watching", resp.Op)
	}
}

func TestAPIBlockedSetStatusDoesNotAdvanceOutStatus(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)
	payload := base64.StdEncoding.EncodeToString([]byte("busy"))

	setAndGetSeq := func() uint64 {
		client.send(t, apiMessage{Op: "setstatus", To: pubHex, Payload: payload})
		resp := client.read(t, 5*time.Second)
		if resp.Op != "statusset" {
			t.Fatalf("op = %s, want statusset", resp.Op)
		}
		return resp.Seq
	}

	if seq := setAndGetSeq(); seq != 1 {
		t.Fatalf("first setstatus seq = %d, want 1", seq)
	}

	client.send(t, apiMessage{Op: "block", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "blocked" {
		t.Fatalf("block op = %s", resp.Op)
	}
	for i := 0; i < 2; i++ {
		client.send(t, apiMessage{Op: "setstatus", To: pubHex, Payload: payload})
		if resp := client.read(t, 5*time.Second); resp.Op != "error" {
			t.Fatalf("setstatus while blocked op = %s, want error", resp.Op)
		}
	}

	client.send(t, apiMessage{Op: "unblock", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "unblocked" {
		t.Fatalf("unblock op = %s", resp.Op)
	}
	if seq := setAndGetSeq(); seq != 2 {
		t.Fatalf("setstatus seq after block = %d, want 2 (must not advance while blocked)", seq)
	}
}

func TestBlocklistPersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	pub := randomPub(t)
	m1, err := NewMail(dir, 50, 1<<20, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := m1.Block(pub); err != nil {
		t.Fatal(err)
	}
	m2, err := NewMail(dir, 50, 1<<20, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	blocked := m2.Blocked()
	if len(blocked) != 1 || blocked[0] != hex.EncodeToString(pub) {
		t.Fatalf("blocked after restart = %v, want [%s]", blocked, hex.EncodeToString(pub))
	}
	if !m2.IsBlocked(pub) {
		t.Fatal("blocklist did not survive restart")
	}
	if err := m2.Unblock(pub); err != nil {
		t.Fatal(err)
	}
	m3, err := NewMail(dir, 50, 1<<20, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if m3.IsBlocked(pub) {
		t.Fatal("unblock did not survive restart")
	}
}

func TestAPIIdEcho(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)

	client.send(t, apiMessage{Op: "whoami", Id: "req-42"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "whoami" || resp.Id != "req-42" {
		t.Fatalf("whoami: op=%s id=%q, want whoami/req-42", resp.Op, resp.Id)
	}

	client.send(t, apiMessage{Op: "bogus", Id: "err-7"})
	resp = client.read(t, 5*time.Second)
	if resp.Op != "error" || resp.Id != "err-7" {
		t.Fatalf("error reply: op=%s id=%q, want error/err-7", resp.Op, resp.Id)
	}

	client.send(t, apiMessage{Op: "history", Id: "h-1", From: hex.EncodeToString(randomPub(t))})
	resp = client.read(t, 5*time.Second)
	if resp.Id != "h-1" {
		t.Fatalf("history id = %q, want h-1", resp.Id)
	}
}

func TestAPIBlocklistOp(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub1, pub2 := randomPub(t), randomPub(t)
	hex1, hex2 := hex.EncodeToString(pub1), hex.EncodeToString(pub2)

	client.send(t, apiMessage{Op: "block", To: hex2})
	client.read(t, 5*time.Second)
	client.send(t, apiMessage{Op: "block", To: hex1})
	client.read(t, 5*time.Second)

	client.send(t, apiMessage{Op: "blocklist"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "blocklist" {
		t.Fatalf("op = %s, want blocklist", resp.Op)
	}
	want := []string{hex1, hex2}
	if hex1 > hex2 {
		want = []string{hex2, hex1}
	}
	if len(resp.Blocked) != 2 || resp.Blocked[0] != want[0] || resp.Blocked[1] != want[1] {
		t.Fatalf("blocked = %v, want %v (sorted)", resp.Blocked, want)
	}

	client.send(t, apiMessage{Op: "unblock", To: hex1})
	client.read(t, 5*time.Second)
	client.send(t, apiMessage{Op: "blocklist"})
	resp = client.read(t, 5*time.Second)
	if len(resp.Blocked) != 1 || resp.Blocked[0] != hex2 {
		t.Fatalf("blocked after unblock = %v, want [%s]", resp.Blocked, hex2)
	}
}

// A client that stopped reading must not block the server: the broadcast used
// to write while the server lock was held, so one stuck reader kept new
// clients from being accepted at all.
func TestAPIBroadcastDoesNotBlockNewClients(t *testing.T) {
	_, api, _, sock := startAPIFixture(t)

	// A client that connects and never reads. Its socket buffer fills up
	// after a few broadcasts and the write blocks.
	stuck, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial stuck client: %v", err)
	}
	t.Cleanup(func() { stuck.Close() })
	time.Sleep(200 * time.Millisecond) // let the server accept it

	filler := strings.Repeat("x", 64*1024)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			api.broadcast(apiMessage{Op: "recv", From: "aa", Seq: uint64(i), Payload: filler})
		}
	}()

	// A client that connects while the flood is running must still be served.
	fresh := dialAPI(t, sock)
	fresh.send(t, apiMessage{Op: "whoami"})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp := fresh.read(t, 5*time.Second)
		if resp.Op == "whoami" {
			return
		}
		// queued broadcasts come first - skip them
	}
	t.Fatal("a stuck reader kept new clients from being served")
}

// TestAPIForgetOp pins the dispatch and nothing more - the substance is covered by
// the tailcat admission tests. It exists because a "forget" case that falls through
// to the block handler would silently unblock the peer instead of revoking them,
// which is exactly the kind of typo a switch statement hides.
func TestAPIForgetOp(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)

	client.send(t, apiMessage{Op: "watch", To: pubHex, Addr: "tcFAKE"})
	if resp := client.read(t, 5*time.Second); resp.Op != "watching" {
		t.Fatalf("op = %s, want watching", resp.Op)
	}
	client.send(t, apiMessage{Op: "forget", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "forgotten" {
		t.Fatalf("op = %s, want forgotten (not routed to block/unblock)", resp.Op)
	}
	// Revoking is not blocking: the deny list must stay untouched, or a later
	// invite the user actually accepted would need an unblock they never asked for.
	client.send(t, apiMessage{Op: "blocklist"})
	resp := client.read(t, 5*time.Second)
	for _, b := range resp.Blocked {
		if b == pubHex {
			t.Fatal("forget put the peer on the block list")
		}
	}
	// A decline can arrive for a peer the daemon never admitted; both repeat and
	// unknown-peer forgets must answer rather than error.
	client.send(t, apiMessage{Op: "forget", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "forgotten" {
		t.Fatalf("second forget op = %s, want forgotten", resp.Op)
	}
	client.send(t, apiMessage{Op: "forget", To: hex.EncodeToString(randomPub(t))})
	if resp := client.read(t, 5*time.Second); resp.Op != "forgotten" {
		t.Fatalf("forget unknown peer op = %s, want forgotten", resp.Op)
	}
}

// TestAPIRemoveOp pins the dispatch of the new purge op: "remove" must reach
// Mail.RemovePeer and answer "removed", must not fall through to the block handler,
// and must reject a malformed key exactly as forget does. The substance of the purge
// is covered by the tailcat removal test.
func TestAPIRemoveOp(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)

	client.send(t, apiMessage{Op: "watch", To: pubHex, Addr: "tcFAKE"})
	if resp := client.read(t, 5*time.Second); resp.Op != "watching" {
		t.Fatalf("op = %s, want watching", resp.Op)
	}
	client.send(t, apiMessage{Op: "send", To: pubHex, Payload: base64.StdEncoding.EncodeToString([]byte("last words"))})
	if resp := client.read(t, 5*time.Second); resp.Op != "queued" {
		t.Fatalf("op = %s, want queued", resp.Op)
	}
	client.send(t, apiMessage{Op: "remove", To: pubHex})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "removed" {
		t.Fatalf("op = %s, want removed (not routed to block/unblock)", resp.Op)
	}
	if resp.To != pubHex {
		t.Fatalf("removed reply to = %s, want %s", resp.To, pubHex)
	}
	// The queued journal entry is gone with the peer: that is what remove promises
	// over forget.
	client.send(t, apiMessage{Op: "history", From: pubHex})
	resp = client.read(t, 5*time.Second)
	if resp.Op != "history" {
		t.Fatalf("op = %s, want history", resp.Op)
	}
	if len(resp.Msgs) != 0 || resp.Latest != 0 {
		t.Fatalf("history after remove = %d msgs (latest %d), want empty", len(resp.Msgs), resp.Latest)
	}
	// Removing is not blocking.
	client.send(t, apiMessage{Op: "blocklist"})
	for _, b := range client.read(t, 5*time.Second).Blocked {
		if b == pubHex {
			t.Fatal("remove put the peer on the block list")
		}
	}
	// A repeat removal answers rather than erroring.
	client.send(t, apiMessage{Op: "remove", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "removed" {
		t.Fatalf("second remove op = %s, want removed", resp.Op)
	}
	// Validation is the same as forget's: bad hex and a short key are refused.
	client.send(t, apiMessage{Op: "remove", To: "not-hex"})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "bad key hex") {
		t.Fatalf("bad hex remove = %+v, want a bad key hex error", resp)
	}
	client.send(t, apiMessage{Op: "remove", To: strings.Repeat("ab", 10)})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "key must be 64 hex chars") {
		t.Fatalf("short key remove = %+v, want a key length error", resp)
	}
}

// --- the approve op, and the refused list on status ---

// refusedNode is a Transport that reports a fixed refused list. Only the tailcat transport
// can refuse a handshake for real - Yggdrasil has no admission list to refuse against - so
// the status plumbing is exercised through a stub answering the one method the handler calls.
// An "integration" version on this transport could only ever prove that nil stays empty.
type refusedNode struct {
	Transport
	refused []refusedPeer
}

func (r *refusedNode) RefusedPeers() []refusedPeer { return r.refused }

// apiApproved reads back the approvals persisted by the fixture's Mail.
func apiApproved(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contacts file: %v", err)
	}
	var cf contactsFile
	if err := json.Unmarshal(data, &cf); err != nil {
		t.Fatalf("parse contacts file %s: %v", data, err)
	}
	return cf.Approved
}

// apiCountApproved is how many times a peer appears in the persisted approval list.
func apiCountApproved(list []string, peerHex string) int {
	n := 0
	for _, a := range list {
		if a == peerHex {
			n++
		}
	}
	return n
}

// TestAPIApproveOp pins the dispatch and validation of the new op: "approve" must reach
// Mail.Approve and answer "approved" rather than fall through to another handler, must persist
// the approval as policy, must be idempotent, must refuse to override a block, and must reject
// a malformed key exactly as forget and remove do. What approval does to the network is the
// tailcat transport's own test.
func TestAPIApproveOp(t *testing.T) {
	_, api, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)

	client.send(t, apiMessage{Op: "approve", To: pubHex, Id: "ap1"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "approved" {
		t.Fatalf("op = %s, want approved (routed elsewhere?): %+v", resp.Op, resp)
	}
	if resp.To != pubHex {
		t.Fatalf("approved to = %s, want %s", resp.To, pubHex)
	}
	if resp.Id != "ap1" {
		t.Fatalf("id = %s, want the request id echoed back", resp.Id)
	}
	// Persisted, not just applied: an approval that only lived in the running transport
	// would evaporate on restart and leave the peer refused again, with no explanation.
	if got := apiCountApproved(apiApproved(t, api.mail.contactsPath()), pubHex); got != 1 {
		t.Fatalf("approval entries = %d, want 1", got)
	}
	// Idempotent, so a client that retries the same yes does not grow the file.
	client.send(t, apiMessage{Op: "approve", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "approved" {
		t.Fatalf("second approve op = %s, want approved (idempotent)", resp.Op)
	}
	if got := apiCountApproved(apiApproved(t, api.mail.contactsPath()), pubHex); got != 1 {
		t.Fatalf("approval entries after a repeat approve = %d, want 1", got)
	}

	// A blocked peer cannot be approved. Answering "approved" here would tell the user their
	// yes counted while the block quietly overruled it.
	blocked := randomPub(t)
	blockedHex := hex.EncodeToString(blocked)
	client.send(t, apiMessage{Op: "block", To: blockedHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "blocked" {
		t.Fatalf("block op = %s, want blocked", resp.Op)
	}
	client.send(t, apiMessage{Op: "approve", To: blockedHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "peer is blocked") {
		t.Fatalf("approve on a blocked peer = %+v, want a peer is blocked error", resp)
	}
	if got := apiCountApproved(apiApproved(t, api.mail.contactsPath()), blockedHex); got != 0 {
		t.Fatalf("the rejected approve still recorded %d approval entries", got)
	}

	// Validation is forget's and remove's, unchanged.
	client.send(t, apiMessage{Op: "approve", To: "not-hex"})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "bad key hex") {
		t.Fatalf("bad hex approve = %+v, want a bad key hex error", resp)
	}
	client.send(t, apiMessage{Op: "approve", To: strings.Repeat("ab", 10)})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "key must be 64 hex chars") {
		t.Fatalf("short key approve = %+v, want a key length error", resp)
	}
}

// TestAPIStatusCarriesRefused pins the wire contract the client needs: the refused list
// reaches the status reply, under the field names it reads. The raw JSON is checked as well as
// the struct, because a renamed field is invisible to a test that shares apiMessage with the
// daemon.
func TestAPIStatusCarriesRefused(t *testing.T) {
	dir := t.TempDir()
	node, err := StartNode(dir, nil, nil, quietLogger())
	if err != nil {
		t.Fatalf("start node: %v", err)
	}
	t.Cleanup(node.Stop)
	mail := newTestMail(t, dir, node)
	presence := NewPresence(mail, 250*time.Millisecond)
	presence.Start()
	sock := t.TempDir() + "/api.sock"
	peerHex := strings.Repeat("cd", 32)
	last := time.Now().UnixMilli()
	fake := &refusedNode{Transport: &YggNode{node}, refused: []refusedPeer{{Node: peerHex, Last: last}}}
	api, err := NewAPIServer(fake, mail, presence, sock, filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("start api: %v", err)
	}
	t.Cleanup(func() { api.Close() })

	client := dialAPI(t, sock)
	client.send(t, apiMessage{Op: "status", Id: "st1"})
	client.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := client.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read api: %v", err)
	}
	for _, want := range []string{`"refused"`, `"node":"` + peerHex + `"`, fmt.Sprintf(`"last":%d`, last)} {
		if !strings.Contains(line, want) {
			t.Fatalf("status reply is missing %s: %s", want, line)
		}
	}
	var resp apiMessage
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("parse api line %q: %v", line, err)
	}
	if resp.Op != "status" || resp.Id != "st1" {
		t.Fatalf("status reply = %+v, want status with the request id", resp)
	}
	if len(resp.Refused) != 1 || resp.Refused[0].Node != peerHex || resp.Refused[0].Last != last {
		t.Fatalf("refused = %+v, want the one entry the transport reported", resp.Refused)
	}
}

// TestAPIStatusOmitsRefusedWithoutAny checks the other half of the contract a client has to
// code against: a transport with nobody refused leaves the field out entirely rather than
// sending an empty list, exactly as it does for paths.
func TestAPIStatusOmitsRefusedWithoutAny(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	client.send(t, apiMessage{Op: "status"})
	client.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := client.r.ReadString('\n')
	if err != nil {
		t.Fatalf("read api: %v", err)
	}
	if strings.Contains(line, `"refused"`) {
		t.Fatalf("status carried a refused list with nothing in it: %s", line)
	}
}

// TestAPIStatusListsUnaddedPeersAsStreams pins the fix for a delivered message that
// never appeared anywhere: the mail was journalled, but a client that asks only about
// its own contacts never requested that stream, so it sat there unread forever.
func TestAPIStatusListsUnaddedPeersAsStreams(t *testing.T) {
	_, _, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)

	client.send(t, apiMessage{Op: "status"})
	resp := client.read(t, 5*time.Second)
	for _, s := range resp.Streams {
		if s == pubHex {
			t.Fatal("a peer we never heard from was reported as a stream")
		}
	}

	// Hearing from someone is not the same as adding them: this creates a journal for
	// a peer who is not a contact, which is exactly the invisible-mail case.
	client.send(t, apiMessage{Op: "watch", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "watching" {
		t.Fatalf("watch op = %s, want watching", resp.Op)
	}
	client.send(t, apiMessage{Op: "status"})
	resp = client.read(t, 5*time.Second)
	found := false
	for _, s := range resp.Streams {
		if s == pubHex {
			found = true
		}
	}
	if !found {
		t.Fatalf("status omitted a peer whose journal we hold: %v", resp.Streams)
	}
}

// apiContacts reads back the contacts policy persisted by the fixture's Mail. The file is
// read rather than an accessor on purpose: a decline that rewrote the roster would still leave
// the running daemon looking correct while the damage appeared on the next restart.
func apiContacts(t *testing.T, path string) contactsFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read contacts file: %v", err)
	}
	var cf contactsFile
	if err := json.Unmarshal(data, &cf); err != nil {
		t.Fatalf("parse contacts file %s: %v", data, err)
	}
	return cf
}

// TestAPIDropTunnelOp pins the dispatch and validation of the new op: "droptunnel" must reach
// Mail.DropTunnel and answer "dropped" rather than fall through to forget or block, must be
// idempotent and harmless for a peer we never met, must reject a malformed key exactly as
// forget does, and must leave the peer in the contacts roster and off the block list. What
// dropping a live tunnel does on the wire is the tailcat transport's own test; this transport
// has no per-peer session, which is the honest no-op the interface documents.
func TestAPIDropTunnelOp(t *testing.T) {
	_, api, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	pub := randomPub(t)
	pubHex := hex.EncodeToString(pub)

	client.send(t, apiMessage{Op: "watch", To: pubHex, Addr: "tcFAKE"})
	if resp := client.read(t, 5*time.Second); resp.Op != "watching" {
		t.Fatalf("op = %s, want watching", resp.Op)
	}
	client.send(t, apiMessage{Op: "droptunnel", To: pubHex, Id: "dt1"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "dropped" {
		t.Fatalf("op = %s, want dropped (routed elsewhere?): %+v", resp.Op, resp)
	}
	if resp.To != pubHex {
		t.Fatalf("dropped to = %s, want %s", resp.To, pubHex)
	}
	if resp.Id != "dt1" {
		t.Fatalf("id = %s, want the request id echoed back", resp.Id)
	}
	// Idempotent: a repeat decline answers rather than erroring.
	client.send(t, apiMessage{Op: "droptunnel", To: pubHex})
	if resp := client.read(t, 5*time.Second); resp.Op != "dropped" {
		t.Fatalf("second droptunnel op = %s, want dropped", resp.Op)
	}
	// A decline can arrive for a peer the daemon never admitted; that is not an error.
	client.send(t, apiMessage{Op: "droptunnel", To: hex.EncodeToString(randomPub(t))})
	if resp := client.read(t, 5*time.Second); resp.Op != "dropped" {
		t.Fatalf("droptunnel for an unknown peer op = %s, want dropped", resp.Op)
	}
	// Declining is not blocking: the deny list must stay untouched, or saying no to one
	// message would need an unblock the user never asked for.
	client.send(t, apiMessage{Op: "blocklist"})
	for _, b := range client.read(t, 5*time.Second).Blocked {
		if b == pubHex {
			t.Fatal("droptunnel put the peer on the block list")
		}
	}
	// And it is not forgetting: the roster entry and the dial address survive, so the
	// peer's next message can still reach us and ask again.
	cf := apiContacts(t, api.mail.contactsPath())
	inRoster := false
	for _, c := range cf.Contacts {
		if c == pubHex {
			inRoster = true
		}
	}
	if !inRoster {
		t.Fatalf("droptunnel removed the peer from contacts: %v", cf.Contacts)
	}
	if cf.Addrs[pubHex] == "" {
		t.Fatalf("droptunnel discarded the dial address: %v", cf.Addrs)
	}
	// Validation is forget's and remove's, unchanged.
	client.send(t, apiMessage{Op: "droptunnel", To: "not-hex"})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "bad key hex") {
		t.Fatalf("bad hex droptunnel = %+v, want a bad key hex error", resp)
	}
	client.send(t, apiMessage{Op: "droptunnel", To: strings.Repeat("ab", 10)})
	if resp := client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "key must be 64 hex chars") {
		t.Fatalf("short key droptunnel = %+v, want a key length error", resp)
	}
}

// TestAPISetAdmissionOp pins the policy switch on the wire. "setadmission" must reach
// Mail.SetAllowlistOnly and answer "admission" carrying the value now in force, rather than
// falling through to the unknown-op path; a request that does not say which policy it wants
// must be an error and must leave the policy alone, because answering one with the default
// would quietly widen a node the user had narrowed; it must be idempotent; the choice must be
// persisted in the same config.json the relay lives in, so a restart keeps it; and "status"
// must report the same field - including when it is false - so a client can render the switch
// without remembering what it last set. What the policy does to the network is the tailcat
// transport's own test; this transport has no admission list, which the interface documents.
func TestAPISetAdmissionOp(t *testing.T) {
	_, api, _, sock := startAPIFixture(t)
	client := dialAPI(t, sock)
	dir := api.mail.datadir
	cfgPath := filepath.Join(dir, "config.json")

	// The default is reported, not assumed.
	client.send(t, apiMessage{Op: "status", Id: "st0"})
	resp := client.read(t, 5*time.Second)
	if resp.Op != "status" {
		t.Fatalf("op = %s, want status", resp.Op)
	}
	if resp.AllowlistOnly == nil {
		t.Fatal("status omitted allowlist_only, so a client cannot tell off from unknown")
	}
	if *resp.AllowlistOnly {
		t.Fatal("a fresh daemon came up allowlist-only, which is opt-in")
	}

	on := true
	client.send(t, apiMessage{Op: "setadmission", AllowlistOnly: &on, Id: "ad1"})
	resp = client.read(t, 5*time.Second)
	if resp.Op != "admission" {
		t.Fatalf("op = %s, want admission (routed elsewhere?): %+v", resp.Op, resp)
	}
	if resp.Id != "ad1" {
		t.Fatalf("id = %s, want the request id echoed back", resp.Id)
	}
	if resp.AllowlistOnly == nil || !*resp.AllowlistOnly {
		t.Fatalf("admission reply = %+v, want allowlist_only true", resp)
	}
	if !api.mail.AllowlistOnly() {
		t.Fatal("the op answered without changing the policy")
	}

	// status now agrees, which is how a client redraws the option after the switch.
	client.send(t, apiMessage{Op: "status"})
	if resp = client.read(t, 5*time.Second); resp.AllowlistOnly == nil || !*resp.AllowlistOnly {
		t.Fatalf("status after the switch = %+v, want allowlist_only true", resp.AllowlistOnly)
	}

	// Idempotent: asking for the policy that is already in force answers it rather than
	// erroring, so a client that retries does not have to know what it set last.
	client.send(t, apiMessage{Op: "setadmission", AllowlistOnly: &on})
	if resp = client.read(t, 5*time.Second); resp.Op != "admission" || resp.AllowlistOnly == nil || !*resp.AllowlistOnly {
		t.Fatalf("second setadmission = %+v, want admission with allowlist_only true", resp)
	}

	// Persisted where the relay lives, so the choice outlives the process that made it.
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	if !strings.Contains(string(raw), `"allowlist_only": true`) {
		t.Fatalf("the policy was not persisted: %s", raw)
	}
	restarted, err := NewMail(dir, 50, 1<<20, time.Second)
	if err != nil {
		t.Fatalf("NewMail: %v", err)
	}
	defer restarted.Close()
	if !restarted.AllowlistOnly() {
		t.Fatal("a Mail rebuilt on the same datadir forgot the policy")
	}

	// Turning it back off answers false in the same field rather than dropping it, and the
	// file says so too.
	off := false
	client.send(t, apiMessage{Op: "setadmission", AllowlistOnly: &off})
	if resp = client.read(t, 5*time.Second); resp.Op != "admission" || resp.AllowlistOnly == nil || *resp.AllowlistOnly {
		t.Fatalf("setadmission(false) = %+v, want admission with allowlist_only false", resp)
	}
	// The daemon's own view moved with it. `restarted` above is a different Mail, built
	// while the policy was on and holding that value in memory, so it is not the thing to
	// ask - which is exactly why the file and the live daemon are both checked here.
	if api.mail.AllowlistOnly() {
		t.Fatal("the running policy did not change")
	}
	if loadAllowlistOnly(dir) {
		t.Fatal("the persisted policy still says allowlist-only")
	}

	// A request with no value is a malformed request, not a switch to the default.
	client.send(t, apiMessage{Op: "setadmission"})
	if resp = client.read(t, 5*time.Second); resp.Op != "error" || !strings.Contains(resp.Error, "allowlist_only") {
		t.Fatalf("setadmission with no value = %+v, want an allowlist_only error", resp)
	}
	// Rebuilt from disk: what a restart would come back on.
	after, err := NewMail(dir, 50, 1<<20, time.Second)
	if err != nil {
		t.Fatalf("NewMail: %v", err)
	}
	defer after.Close()
	if after.AllowlistOnly() {
		t.Fatal("the malformed request switched the policy after all")
	}
}
