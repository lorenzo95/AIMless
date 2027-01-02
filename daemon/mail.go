package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

func osReadDir(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range files {
		if !f.IsDir() {
			names = append(names, f.Name())
		}
	}
	return names, nil
}

func base64Decode(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}

type Mailbox struct {
	journal  *OutboxJournal
	inbox    *InboxStore
	attach   *AttachmentStore
	flushing int32 // CAS guard: one outbound flush per peer at a time
}

type Mail struct {
	mu            sync.Mutex
	datadir       string
	db            *DB
	inboxCapacity int
	attachCap     int64
	retryInterval time.Duration
	boxes         map[string]*Mailbox
	blocked       map[string]struct{}
	// allowlistOnly mirrors the admission policy persisted in config.json, so publishing
	// it never has to read a file. Its default is false: complete the handshake, get in,
	// unless you are on the block list. Guarded by mu like the rest of the maps here.
	allowlistOnly bool
	probeSeq      uint64

	// Shared with the node's read loop: the node is already running when
	// these are installed, so they are read under a lock. Without it the
	// race detector flags every packet that arrives during startup.
	shared        sync.RWMutex
	node          Transport
	presence      *Presence
	onDeliver     func(from ed25519.PublicKey, seq uint64, ts int64, payload []byte)
	onDeliverFile func(from ed25519.PublicKey, seq uint64, ts int64, payload []byte)
	onAcked       func(to ed25519.PublicKey, seq uint64)
}

// SetNode attaches the node the daemon sends through.
func (m *Mail) SetNode(node Transport) {
	m.shared.Lock()
	m.node = node
	m.shared.Unlock()
}

// SetPresence installs the presence tracker.
func (m *Mail) SetPresence(p *Presence) {
	m.shared.Lock()
	m.presence = p
	m.shared.Unlock()
}

// SetOnDeliver installs the callback for a delivered text message.
func (m *Mail) SetOnDeliver(f func(from ed25519.PublicKey, seq uint64, ts int64, payload []byte)) {
	m.shared.Lock()
	m.onDeliver = f
	m.shared.Unlock()
}

// SetOnDeliverFile installs the callback for a delivered file chunk.
func (m *Mail) SetOnDeliverFile(f func(from ed25519.PublicKey, seq uint64, ts int64, payload []byte)) {
	m.shared.Lock()
	m.onDeliverFile = f
	m.shared.Unlock()
}

// SetOnAcked installs the callback for an acknowledged message.
func (m *Mail) SetOnAcked(f func(to ed25519.PublicKey, seq uint64)) {
	m.shared.Lock()
	m.onAcked = f
	m.shared.Unlock()
}

func (m *Mail) nodeRef() Transport {
	m.shared.RLock()
	defer m.shared.RUnlock()
	return m.node
}

func (m *Mail) presenceRef() *Presence {
	m.shared.RLock()
	defer m.shared.RUnlock()
	return m.presence
}

func (m *Mail) deliverHandler() func(ed25519.PublicKey, uint64, int64, []byte) {
	m.shared.RLock()
	defer m.shared.RUnlock()
	return m.onDeliver
}

func (m *Mail) deliverFileHandler() func(ed25519.PublicKey, uint64, int64, []byte) {
	m.shared.RLock()
	defer m.shared.RUnlock()
	return m.onDeliverFile
}

func (m *Mail) ackedHandler() func(ed25519.PublicKey, uint64) {
	m.shared.RLock()
	defer m.shared.RUnlock()
	return m.onAcked
}

func NewMail(datadir string, inboxCapacity int, attachCap int64, retryInterval time.Duration) (*Mail, error) {
	m := &Mail{
		datadir:       datadir,
		inboxCapacity: inboxCapacity,
		attachCap:     attachCap,
		retryInterval: retryInterval,
		boxes:         make(map[string]*Mailbox),
	}
	blocked, err := m.loadBlocked()
	if err != nil {
		return nil, err
	}
	m.blocked = blocked
	// The admission policy is read with the rest of the persisted state: it lives in
	// config.json next to the relay choice, and a restart has to come back under the
	// policy the user chose, not under the compiled-in default.
	m.allowlistOnly = loadAllowlistOnly(datadir)
	db, err := OpenDB(datadir)
	if err != nil {
		return nil, err
	}
	m.db = db
	// Recreate mailbox state for every peer with an undelivered outbox row so
	// the retry loop resumes after a restart.
	rows, err := db.sql.Query(`SELECT DISTINCT peer FROM outbox`)
	if err != nil {
		return nil, err
	}
	var peers []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		peers = append(peers, p)
	}
	rows.Close()
	for _, peerHex := range peers {
		if _, err := m.boxFor(peerHex); err != nil {
			return nil, err
		}
	}
	contacts, err := m.loadContacts()
	if err != nil {
		return nil, err
	}
	for _, peerHex := range contacts {
		if _, err := m.boxFor(peerHex); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *Mail) Close() error {
	if m.db != nil {
		return m.db.Close()
	}
	return nil
}

type contactsFile struct {
	Contacts []string          `json:"contacts"`
	Addrs    map[string]string `json:"addrs,omitempty"`
	// Approved is the peers the user let reach us by node key alone, with no dial
	// address ever exchanged. It exists for one-sided pairing: a peer that has added us
	// is refused at the handshake, so we never get an address for it, and a projection
	// built from Addrs alone could never admit it no matter how often the user said yes.
	// Like the roster and the addresses it is policy, so it is persisted and so it
	// survives a restart; the transport's admitted set stays a projection of it.
	Approved []string `json:"approved,omitempty"`
}

func (m *Mail) contactsPath() string {
	return filepath.Join(m.datadir, "contacts.json")
}

func (m *Mail) loadContacts() ([]string, error) {
	cf, err := m.loadContactsFile()
	return cf.Contacts, err
}

func (m *Mail) loadContactsFile() (contactsFile, error) {
	data, err := os.ReadFile(m.contactsPath())
	if os.IsNotExist(err) {
		return contactsFile{}, nil
	}
	if err != nil {
		return contactsFile{}, err
	}
	var cf contactsFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return contactsFile{}, fmt.Errorf("parse %s: %w", m.contactsPath(), err)
	}
	return cf, nil
}

func (m *Mail) persistContacts(cf contactsFile) error {
	data, err := json.Marshal(cf)
	if err != nil {
		return err
	}
	tmp := m.contactsPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.contactsPath())
}

// RememberAddr stores a buddy's dial address (tailcat) so we can dial it, then
// republishes the admission policy so it can dial us. Persisted in
// contacts.json so it survives a restart.
func (m *Mail) RememberAddr(pub ed25519.PublicKey, addr string) error {
	peerHex := hex.EncodeToString(pub)
	cf, err := m.loadContactsFile()
	if err != nil {
		return err
	}
	if cf.Addrs == nil {
		cf.Addrs = make(map[string]string)
	}
	cf.Addrs[peerHex] = addr
	found := false
	for _, c := range cf.Contacts {
		if c == peerHex {
			found = true
			break
		}
	}
	if !found {
		cf.Contacts = append(cf.Contacts, peerHex)
	}
	if err := m.persistContacts(cf); err != nil {
		return err
	}
	if n := m.nodeRef(); n != nil {
		n.AddPeerAddr(pub, addr)
	}
	// Knowing the address no longer admits anyone, so publish the changed policy and
	// let the buddy we just learned reach us.
	m.syncAdmission()
	return nil
}

// Forget drops a peer from the daemon's registry: no dial address, no admission.
// It is the revoke half of a declined request, so that saying no to someone
// leaves them unreachable rather than merely unmessaged.
//
// Deliberately not Block, and deliberately not RemovePeer. Nothing touches the block
// list, so a later invite that the user actually consented to admits them again with
// no unblocking step. Their mail rows stay, too: deciding who may connect is a
// different question from deleting what they once sent.
func (m *Mail) Forget(pub ed25519.PublicKey) error {
	_, err := m.revokePeer(pub)
	return err
}

// RemovePeer is what the user means by removing a buddy: everything Forget revokes,
// plus the record that they were ever here. Their stored journals and attachment
// chunks are deleted, and the presence entry and the in-memory mailbox go with them.
//
// The two stay apart because they answer different questions. A decline is a
// correction - re-inviting brings the peer back along with the messages that were
// already exchanged - while removing is a severance, and keeping their words
// afterwards would leave the daemon holding someone's history for a peer the user has
// erased.
//
// Blocking is not consulted either way: removing someone does not add them to the deny
// list, so a later re-add needs no unblocking step.
//
// Every step runs even when an earlier one fails and the first error is returned, so a
// partial removal is reported rather than looking like success.
func (m *Mail) RemovePeer(pub ed25519.PublicKey) error {
	peerHex := hex.EncodeToString(pub)
	_, revokeErr := m.revokePeer(pub)
	var purgeErr error
	if m.db != nil {
		purgeErr = m.db.PurgePeer(peerHex)
	}
	// Only once the rows are gone: dropping the mailbox earlier would let a flush in
	// flight rebuild it over a journal that is about to be purged. boxFor recreates a
	// mailbox on demand, so nothing here is permanent - which is exactly why removing
	// must clear it, since Buddies() is built from this map and the presence loop
	// probes everything in it.
	m.dropBox(peerHex)
	if p := m.presenceRef(); p != nil {
		p.ForgetPeer(peerHex)
	}
	if revokeErr != nil {
		return revokeErr
	}
	return purgeErr
}

// revokePeer is the shared half of Forget and RemovePeer: it drops the peer from
// contacts.json (the roster entry, the dial address and any approval), tells the transport to
// forget them outright, and republishes the admitted set - which is what revokes their
// admission and drops a live tunnel.
//
// It reports whether there was anything to revoke. A peer the daemon never knew leaves
// nothing to do, and that is not an error: RemovePeer still has to clear rows that
// outlived the roster entry.
func (m *Mail) revokePeer(pub ed25519.PublicKey) (bool, error) {
	peerHex := hex.EncodeToString(pub)
	cf, err := m.loadContactsFile()
	if err != nil {
		return false, err
	}
	_, hadAddr := cf.Addrs[peerHex]
	kept := make([]string, 0, len(cf.Contacts))
	removed := false
	for _, c := range cf.Contacts {
		if c == peerHex {
			removed = true
			continue
		}
		kept = append(kept, c)
	}
	// An approval is part of what a revoke means. Forget is the user saying this peer gets
	// nothing, and an entry left in Approved would be re-admitted by the projection a few
	// lines below - the one bug that would make a declined request unreachable-proof.
	keptApproved := make([]string, 0, len(cf.Approved))
	hadApproval := false
	for _, a := range cf.Approved {
		if a == peerHex {
			hadApproval = true
			continue
		}
		keptApproved = append(keptApproved, a)
	}
	if !hadAddr && !removed && !hadApproval {
		return false, nil // never known: nothing to revoke
	}
	cf.Contacts = kept
	cf.Approved = keptApproved
	delete(cf.Addrs, peerHex)
	if err := m.persistContacts(cf); err != nil {
		return false, err
	}
	// The transport forgets the peer outright - address, admission and session -
	// which is more than a block does: a declined peer must not stay dialable. Then
	// the projection republishes the admitted set without them.
	if n := m.nodeRef(); n != nil {
		n.ForgetPeer(pub)
	}
	m.syncAdmission()
	return true, nil
}

// DropTunnel tears down a peer's live tunnel and touches nothing else: no contact is
// dropped, no address is discarded, no approval is cleared, nothing is blocked, and the
// admitted set is not republished. That is exactly what separates it from Forget, which
// revokes the address and the admission along with the session.
//
// It is the right verb for a declined request. Saying no to a message in front of you
// should stop that conversation now; it should not put the sender beyond reach, because
// then a second thought - or the same person's genuine, consented invite - could never
// reach us again without the user undoing something they never did. Block is the verb
// that closes the door; this one only hangs up.
//
// The error result is for symmetry with Forget: no transport can fail here, and a peer
// the daemon never heard of is not an error.
func (m *Mail) DropTunnel(pub ed25519.PublicKey) error {
	if n := m.nodeRef(); n != nil {
		n.DropTunnel(pub)
	}
	return nil
}

type blockedFile struct {
	Blocked []string `json:"blocked"`
}

func (m *Mail) blockedPath() string {
	return filepath.Join(m.datadir, "blocked.json")
}

func (m *Mail) loadBlocked() (map[string]struct{}, error) {
	data, err := os.ReadFile(m.blockedPath())
	if os.IsNotExist(err) {
		return make(map[string]struct{}), nil
	}
	if err != nil {
		return nil, err
	}
	var bf blockedFile
	if err := json.Unmarshal(data, &bf); err != nil {
		return nil, fmt.Errorf("parse %s: %w", m.blockedPath(), err)
	}
	out := make(map[string]struct{}, len(bf.Blocked))
	for _, b := range bf.Blocked {
		out[b] = struct{}{}
	}
	return out, nil
}

func (m *Mail) IsBlocked(pub ed25519.PublicKey) bool {
	return m.IsBlockedHex(hex.EncodeToString(pub))
}

func (m *Mail) IsBlockedHex(peerHex string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.blocked[peerHex]
	return ok
}

func (m *Mail) Block(pub ed25519.PublicKey) error {
	peerHex := hex.EncodeToString(pub)
	m.mu.Lock()
	if _, ok := m.blocked[peerHex]; ok {
		m.mu.Unlock()
		return nil
	}
	m.blocked[peerHex] = struct{}{}
	blocked := m.sortedBlockedLocked()
	m.mu.Unlock()
	if err := m.persistBlocked(blocked); err != nil {
		return err
	}
	// Blocking now reaches the network: the peer's admission is revoked and its live
	// tunnel dropped, instead of its traffic merely being refused one layer up.
	m.syncAdmission()
	return nil
}

func (m *Mail) Unblock(pub ed25519.PublicKey) error {
	peerHex := hex.EncodeToString(pub)
	m.mu.Lock()
	if _, ok := m.blocked[peerHex]; !ok {
		m.mu.Unlock()
		return nil
	}
	delete(m.blocked, peerHex)
	blocked := m.sortedBlockedLocked()
	m.mu.Unlock()
	if err := m.persistBlocked(blocked); err != nil {
		return err
	}
	// Unblocking restores whatever else the policy supports: the dial address that
	// blocking kept on purpose, and an approval the peer held before it was blocked. A
	// restored relationship should need no fresh invite exchange.
	m.syncAdmission()
	return nil
}

// Approve admits a peer by node key alone, with no dial address known for it. It is the
// "yes, I want to hear from that stranger" half of one-sided pairing: the peer has added
// us, we refused its handshake, it appears in the status op's refused list, and approving
// it here is enough to let it through - after which its messages, and the contact request
// they carry, can actually reach us.
//
// It persists and it is idempotent. An approval that evaporated on restart would put the
// peer back to being refused with no explanation, and the client has no way to tell the
// user which of its earlier yeses the daemon forgot.
//
// A blocked peer cannot be approved, and that is an error rather than a silent no-op: the
// two are opposite decisions about the same peer, and recording an approval that the block
// then overrules would leave the user looking at a peer in the approved list that still
// never connects. Unblock first, then decide again.
func (m *Mail) Approve(pub ed25519.PublicKey) error {
	peerHex := hex.EncodeToString(pub)
	if m.IsBlockedHex(peerHex) {
		return fmt.Errorf("peer is blocked")
	}
	cf, err := m.loadContactsFile()
	if err != nil {
		return err
	}
	found := false
	for _, a := range cf.Approved {
		if a == peerHex {
			found = true
			break
		}
	}
	if !found {
		cf.Approved = append(cf.Approved, peerHex)
	}
	if err := m.persistContacts(cf); err != nil {
		return err
	}
	// Republished even when the entry was already there: an unchanged policy is a no-op
	// for the transport, and it heals the case where the file says approved but the
	// running admission list does not.
	m.syncAdmission()
	return nil
}

// syncAdmission republishes the whole admission policy - the mode plus both lists behind it -
// from the contacts layer: the allow list is every peer we hold a dial address for plus every
// peer the user approved by key alone, minus the blocked list, and the deny list is the
// blocked list itself. It is the only path by which admission changes, and every write to that
// policy ends with it, which is what keeps the transport's sets a projection of a single source
// of truth rather than two lists that have to be kept in step by hand.
//
// Which of the two lists decides admission is the persisted policy, and it defaults to the open
// one: anyone who completes a tailcat handshake gets in, because the address carries the
// pre-shared key and holding it is the consent, and the contact-request popup downstream of a
// delivered message is the real gate. Only the block list refuses anyone then, which is what
// keeps blocking, unblocking and the refused list meaningful without giving up the default. In
// allowlist mode the same derivation narrows admission to exactly the peers we added or approved
// - today's behaviour, now opt-in.
//
// The allow list is published under both modes and the deny list is loaded under both, so
// switching policies is a change of decision rule and not a change of who is on either side of
// it: a peer blocked while the node ran open stays blocked after the switch to allowlist mode,
// and a peer added while it ran strict is still admitted after the switch back.
//
// Approved is what makes one-sided pairing possible at all. A peer that has added us but
// whom we have not added is refused during the handshake, so we never learn a dial address
// for it, and an Addrs-only projection could never admit it however often the user said
// yes. Approval is by node key - which on tailcat IS the PeerID - so nothing has to be
// exchanged first: letting them reach us needs only their key, while us reaching them
// still needs an address, which is exactly what a refused handshake prevents.
//
// Blocked is subtracted last, so it beats both lists. Approving a blocked peer must not
// quietly undo a block (and re-adding an address must not either); blocking is the veto.
//
// It is idempotent by construction, so it is equally safe to call at startup and from a
// block: republishing an unchanged policy changes nothing.
//
// A failed contacts read must not publish an empty set, which would lock out every buddy
// because a file could not be read. The last published policy is kept instead, mirroring how
// Attach already treats a failed read.
func (m *Mail) syncAdmission() {
	n := m.nodeRef()
	if n == nil {
		return
	}
	cf, err := m.loadContactsFile()
	if err != nil {
		return
	}
	seen := make(map[string]struct{}, len(cf.Addrs)+len(cf.Approved))
	ids := make([]PeerID, 0, len(cf.Addrs)+len(cf.Approved))
	admit := func(peerHex string) {
		if _, done := seen[peerHex]; done {
			return // in both lists: one decision, one publish
		}
		seen[peerHex] = struct{}{}
		if m.IsBlockedHex(peerHex) {
			return
		}
		if b, err := hex.DecodeString(peerHex); err == nil && len(b) == ed25519.PublicKeySize {
			ids = append(ids, PeerID(b))
		}
	}
	for peerHex := range cf.Addrs {
		admit(peerHex)
	}
	for _, peerHex := range cf.Approved {
		admit(peerHex)
	}
	// The deny list is the block list as it stands, with no contacts filter on it: a
	// blocked peer who is not in the allow list either is still someone the user said no
	// to, and in the open policy that refusal is the only thing standing between them and
	// a tunnel.
	var denied []PeerID
	for _, peerHex := range m.Blocked() {
		if b, err := hex.DecodeString(peerHex); err == nil && len(b) == ed25519.PublicKeySize {
			denied = append(denied, PeerID(b))
		}
	}
	n.SetAdmissionPolicy(m.AllowlistOnly(), ids, denied)
}

// AllowlistOnly reports the admission policy in force: true means the transport admits only
// the peers the contacts layer lists, false (the default) means it admits anyone who can
// complete a handshake except the blocked ones.
func (m *Mail) AllowlistOnly() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.allowlistOnly
}

// SetAllowlistOnly changes that policy and makes it take effect now. It is persisted to
// config.json - the file the relay choice lives in - before anything else, so a daemon that
// dies mid-switch comes back with the choice the user last made rather than the default.
//
// Publishing it is not optional bookkeeping: the switch itself is what takes access away.
// Turning allowlist mode on drops everyone the contacts layer does not list, who were
// admitted a moment earlier, and turning it off drops nobody except the block list. Both are
// the transport's job, from the effective policy it was just given.
func (m *Mail) SetAllowlistOnly(on bool) error {
	if err := saveAllowlistOnly(m.datadir, on); err != nil {
		return err
	}
	m.mu.Lock()
	m.allowlistOnly = on
	m.mu.Unlock()
	m.syncAdmission()
	return nil
}

func (m *Mail) sortedBlockedLocked() []string {
	out := make([]string, 0, len(m.blocked))
	for k := range m.blocked {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (m *Mail) persistBlocked(blocked []string) error {
	data, err := json.Marshal(blockedFile{Blocked: blocked})
	if err != nil {
		return err
	}
	tmp := m.blockedPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.blockedPath())
}

func (m *Mail) Watch(pub ed25519.PublicKey) error {
	if m.IsBlocked(pub) {
		return fmt.Errorf("peer is blocked")
	}
	peerHex := hex.EncodeToString(pub)
	if _, err := m.boxFor(peerHex); err != nil {
		return err
	}
	cf, err := m.loadContactsFile()
	if err != nil {
		return err
	}
	for _, c := range cf.Contacts {
		if c == peerHex {
			if p := m.presenceRef(); p != nil {
				p.Watch(pub)
			}
			return nil
		}
	}
	cf.Contacts = append(cf.Contacts, peerHex)
	if err := m.persistContacts(cf); err != nil {
		return err
	}
	if p := m.presenceRef(); p != nil {
		p.Watch(pub)
	}
	return nil
}

// Attach wires the transport in and publishes the admission policy for peers we
// already know.
//
// This is where a restart used to undo a block silently: it re-registered every
// persisted address, and admitting a key was a side effect of knowing an address.
// Now the loop only records how to dial, and the single reconcile below decides
// who may dial us, so a blocked peer stays out across a restart.
func (m *Mail) Attach(node Transport) {
	m.SetNode(node)
	// Re-register persisted dial addresses (tailcat) so buddies are reachable
	// after a restart. The Yggdrasil transport ignores these.
	if cf, err := m.loadContactsFile(); err == nil {
		for peerHex, addr := range cf.Addrs {
			if b, err := hex.DecodeString(peerHex); err == nil && len(b) == ed25519.PublicKeySize {
				node.AddPeerAddr(ed25519.PublicKey(b), addr)
			}
		}
	}
	m.syncAdmission()
	go m.retryLoop()
}

func (m *Mail) boxFor(peerHex string) (*Mailbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if box, ok := m.boxes[peerHex]; ok {
		return box, nil
	}
	journal, err := NewOutboxJournal(m.db, peerHex)
	if err != nil {
		return nil, err
	}
	inbox, err := NewInboxStore(m.db, peerHex, m.inboxCapacity)
	if err != nil {
		return nil, err
	}
	attach, err := NewAttachmentStore(m.db, peerHex, m.attachCap)
	if err != nil {
		return nil, err
	}
	box := &Mailbox{journal: journal, inbox: inbox, attach: attach}
	m.boxes[peerHex] = box
	return box, nil
}

// dropBox throws away a peer's in-memory mailbox. The stores it holds are thin
// wrappers over rows that PurgePeer has already deleted, but the map entry is state
// on its own: Buddies() is built from it and the presence loop probes everything that
// function returns, so a removed buddy left in the map keeps being probed and their
// presence entry comes straight back. boxFor rebuilds a mailbox on demand, so this is
// never destructive.
func (m *Mail) dropBox(peerHex string) {
	m.mu.Lock()
	delete(m.boxes, peerHex)
	m.mu.Unlock()
}

func (m *Mail) SendMsg(to ed25519.PublicKey, payload []byte) (uint64, error) {
	if m.IsBlocked(to) {
		return 0, fmt.Errorf("peer is blocked")
	}
	peerHex := hex.EncodeToString(to)
	box, err := m.boxFor(peerHex)
	if err != nil {
		return 0, err
	}
	seq, err := box.journal.NextSeq()
	if err != nil {
		return 0, err
	}
	env := &Envelope{Version: envelopeVersion, Type: TypeMsg, Seq: seq, Ts: time.Now().UnixMilli(), Payload: payload}
	if err := box.journal.Queue(seq, env.Ts, payload); err != nil {
		return 0, err
	}
	// Flush off the request path: node.Send blocks on session flow control, and
	// blocking here would stall every later request on this API connection.
	go m.flushPub(to)
	return seq, nil
}

func (m *Mail) SendFile(to ed25519.PublicKey, payload []byte) (uint64, error) {
	if m.IsBlocked(to) {
		return 0, fmt.Errorf("peer is blocked")
	}
	peerHex := hex.EncodeToString(to)
	box, err := m.boxFor(peerHex)
	if err != nil {
		return 0, err
	}
	seq, err := box.journal.NextSeq()
	if err != nil {
		return 0, err
	}
	env := &Envelope{Version: envelopeVersion, Type: TypeFile, Seq: seq, Ts: time.Now().UnixMilli(), Payload: payload}
	if err := box.journal.QueueAs(seq, env.Ts, payload, TypeFile); err != nil {
		return 0, err
	}
	go m.flushPub(to)
	return seq, nil
}

func (m *Mail) HandlePacket(from ed25519.PublicKey, payload []byte) {
	if m.IsBlocked(from) {
		return
	}
	env, err := DecodeEnvelope(payload)
	if err != nil {
		return
	}
	// Liveness comes only from presence packets (probe/status), not from
	// message/ACK traffic: a clientless always-on daemon must be able to age
	// out of buddies' presence even while it is relaying and ACKing messages.
	peerHex := hex.EncodeToString(from)
	box, err := m.boxFor(peerHex)
	if err != nil {
		return
	}
	switch env.Type {
	case TypeFile:
		tid, index, total, ok := parseFileHeader(env.Payload)
		if !ok {
			return
		}
		isNew, err := box.attach.Add(tid, index, total, env.Seq, env.Ts, env.Payload)
		if err != nil {
			return
		}
		if ackBytes, err := encodeAck(env.Seq); err == nil {
			if n := m.nodeRef(); n != nil {
				_, _ = n.Send(from, ackBytes)
			}
		}
		if isNew {
			if h := m.deliverFileHandler(); h != nil {
				h(from, env.Seq, env.Ts, env.Payload)
			}
		}
	case TypeMsg:
		isNew, err := box.inbox.Add(env.Seq, env.Ts, env.Payload)
		if err != nil {
			return
		}
		if ackBytes, err := encodeAck(env.Seq); err == nil {
			if n := m.nodeRef(); n != nil {
				_, _ = n.Send(from, ackBytes)
			}
		}
		if isNew {
			if h := m.deliverHandler(); h != nil {
				h(from, env.Seq, env.Ts, env.Payload)
			}
		}
	case TypeAck:
		removed, err := box.journal.Ack(env.Seq)
		if err == nil && removed {
			if h := m.ackedHandler(); h != nil {
				h(from, env.Seq)
			}
		}
	case TypeProbe:
		if p := m.presenceRef(); p != nil {
			p.OnProbe(from, env.Seq)
		}
	case TypeStatus:
		if p := m.presenceRef(); p != nil {
			p.OnStatus(from, env.Seq, env.Ts, env.Payload)
		}
	}
}

func (m *Mail) PathUp(key ed25519.PublicKey) {
	m.flushPub(key)
	if p := m.presenceRef(); p != nil {
		p.PathUp(key)
	}
}

func (m *Mail) Buddies() []ed25519.PublicKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ed25519.PublicKey, 0, len(m.boxes))
	for peerHex := range m.boxes {
		if keyBytes, err := hex.DecodeString(peerHex); err == nil && len(keyBytes) == ed25519.PublicKeySize {
			out = append(out, ed25519.PublicKey(keyBytes))
		}
	}
	return out
}

func (m *Mail) Blocked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sortedBlockedLocked()
}

// StreamPeers lists every peer this daemon holds a journal for, whether or not the
// user ever added them. A stranger's message is journalled on arrival, and a client
// that asks only about its own contacts never learns it exists: the mail sits there
// unread forever. Reporting the streams is what lets the app drain one it did not know
// about and raise a contact request for it.
func (m *Mail) StreamPeers() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.boxes))
	for peerHex := range m.boxes {
		out = append(out, peerHex)
	}
	sort.Strings(out)
	return out
}

func (m *Mail) SendProbe(to ed25519.PublicKey) error {
	m.mu.Lock()
	m.probeSeq++
	seq := m.probeSeq
	m.mu.Unlock()
	env := &Envelope{Version: envelopeVersion, Type: TypeProbe, Seq: seq, Ts: time.Now().UnixMilli()}
	data, err := env.Encode()
	if err != nil {
		return err
	}
	n := m.nodeRef()
	if n == nil {
		return fmt.Errorf("daemon has no node")
	}
	_, err = n.Send(to, data)
	return err
}

func (m *Mail) SendStatus(to ed25519.PublicKey, seq uint64, payload []byte) error {
	env := &Envelope{Version: envelopeVersion, Type: TypeStatus, Seq: seq, Ts: time.Now().UnixMilli(), Payload: payload}
	data, err := env.Encode()
	if err != nil {
		return err
	}
	n := m.nodeRef()
	if n == nil {
		return fmt.Errorf("daemon has no node")
	}
	_, err = n.Send(to, data)
	return err
}

func (m *Mail) flushPub(pub ed25519.PublicKey) {
	m.flushPeer(hex.EncodeToString(pub))
}

func (m *Mail) flushPeer(peerHex string) {
	if m.IsBlockedHex(peerHex) {
		return
	}
	m.mu.Lock()
	box, ok := m.boxes[peerHex]
	m.mu.Unlock()
	node := m.nodeRef()
	if !ok || node == nil {
		return
	}
	// node.Send blocks on session flow control; coalesce concurrent flushes so a
	// backed-up send can't pile up goroutines or duplicate traffic.
	if !atomic.CompareAndSwapInt32(&box.flushing, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&box.flushing, 0)
	pubBytes, err := hex.DecodeString(peerHex)
	if err != nil {
		return
	}
	pub := ed25519.PublicKey(pubBytes)
	now := time.Now().UnixMilli()
	staleMs := m.retryInterval.Milliseconds()
	for _, entry := range box.journal.Pending() {
		// Windowed retry: never re-send a chunk still in flight from a recent
		// attempt - a full-journal re-flood every tick saturates the link and
		// starves ACKs, probes and status sends sharing the same wire.
		if entry.SentAt > 0 && now-entry.SentAt < staleMs {
			continue
		}
		payload, err := base64Decode(entry.Payload)
		if err != nil {
			continue
		}
		env := &Envelope{Version: envelopeVersion, Type: entry.Type, Seq: entry.Seq, Ts: entry.Ts, Payload: payload}
		data, err := env.Encode()
		if err != nil {
			continue
		}
		var sendErr error
		if entry.Type == TypeFile {
			_, sendErr = node.SendBulk(pub, data)
		} else {
			_, sendErr = node.Send(pub, data)
		}
		// SentAt means "last successfully enqueued" - a chunk that bounced off a
		// full queue must stay eligible for the very next tick instead of being
		// falsely parked for a whole retry window it never used.
		if sendErr == nil {
			box.journal.MarkSent(entry.Seq, time.Now().UnixMilli())
		}
	}
}

func (m *Mail) retryLoop() {
	ticker := time.NewTicker(m.retryInterval)
	defer ticker.Stop()
	for range ticker.C {
		m.mu.Lock()
		peers := make([]string, 0, len(m.boxes))
		for peerHex := range m.boxes {
			peers = append(peers, peerHex)
		}
		m.mu.Unlock()
		for _, peerHex := range peers {
			m.mu.Lock()
			pending := len(m.boxes[peerHex].journal.Pending())
			m.mu.Unlock()
			if pending > 0 {
				m.flushPeer(peerHex)
			}
		}
	}
}

func (m *Mail) History(peerHex string, afterSeq uint64) ([]journalEntry, uint64, uint64, error) {
	box, err := m.boxFor(peerHex)
	if err != nil {
		return nil, 0, 0, err
	}
	msgs := box.inbox.After(afterSeq)
	return msgs, box.inbox.Oldest(), box.inbox.Latest(), nil
}

func (m *Mail) PendingAttachments(peerHex string) ([]AttachPending, error) {
	box, err := m.boxFor(peerHex)
	if err != nil {
		return nil, err
	}
	return box.attach.Pending(), nil
}

func (m *Mail) FetchAttachment(peerHex, tid string) ([]attachEntry, error) {
	box, err := m.boxFor(peerHex)
	if err != nil {
		return nil, err
	}
	return box.attach.FetchTid(tid), nil
}

func (m *Mail) AckAttachment(peerHex, tid string) error {
	box, err := m.boxFor(peerHex)
	if err != nil {
		return err
	}
	return box.attach.AckTid(tid)
}
