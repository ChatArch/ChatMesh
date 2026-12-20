// Package mesh is the node core: authenticated links to members, a pool of
// request connections per peer, parked links that make a connection usable in
// both directions, gossip of membership and state, and the join handshake.
//
// Connection model. A wire.Conn carries one request at a time; the side that
// sends requests is its client. A node dials members it can reach and either
// uses the connection itself or "parks" it at the peer: the peer puts a parked
// connection into its own pool and becomes its client. So a node that nobody
// can dial (firewall, no_inbound) still serves and sends requests over the
// links it opened. Every node keeps Links parked connections at each member it
// can dial and re-dials when they drop. Parallel transfers use separate TCP
// connections, so there is no head-of-line blocking between streams.
package mesh

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ChatArch/ChatMesh/internal/identity"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

// Handler serves one request. It may write a reply into c (flushed by the
// caller). Returning a *wire.ReplyError sends an error reply and keeps the
// connection; ErrClose closes it; ErrDetach leaves it open but stops serving.
type Handler func(ctx context.Context, c *wire.Conn, env *wire.Envelope) error

var (
	ErrClose    = errors.New("connection finished")
	ErrDetach   = errors.New("connection detached")
	errShutdown = errors.New("the node is shutting down")
)

const (
	dialTimeout      = 3 * time.Second
	handshakeTimeout = 10 * time.Second
	parkWait         = 5 * time.Second
	dialStagger      = 250 * time.Millisecond // start the next address if this one has not connected
	dialGrace        = 100 * time.Millisecond // after a connect, wait this long for a better address
	addrFailTTL      = time.Minute            // a failed address is tried last for this long
)

// Proto is the node-to-node protocol version, exchanged in HELLO. 0.1.0
// spoke protocol 1 and sent no number; 0.2.0 (signed records, address
// records with speeds) is 2. Nodes refuse peers with a different number.
const Proto = 2

type peerState struct {
	lastDirect   time.Time // last successful exchange on a direct link
	lastDialOK   time.Time // last time we dialed it successfully
	lastRelay    time.Time
	via          string
	lastErr      string
	dialFail     time.Time // negative cache for direct dials
	parkedOut    int       // live links we dialed and parked there
	parkingDials int
	parkedIn     int // live links the peer parked here
	gossiping    bool
	relayPref    string
	probing      bool
	lastProbe    time.Time
	rtt          time.Duration
	rttDial      bool   // rtt is a TCP connect time (else a request round trip)
	protoErr     string // the peer speaks another protocol version
}

// PeerStats are byte counters for one peer. Wire counts every byte on direct
// links (TLS included); Data counts only file payload (blocks, segments).
type PeerStats struct {
	Wire           wire.Counters
	DataRx, DataTx atomicInt
}

// Node is one running member.
type Node struct {
	Paths   Paths
	Cfg     *Config
	Key     *identity.Key
	ID      string
	Members *Members
	Version string
	Log     *log.Logger

	// Hooks; set before Start.
	RelayDial   func(ctx context.Context, target string) (*wire.Conn, error)
	LocalRecord []func(*Record)
	OnGossip    []func()

	serverTLS *tls.Config
	clientTLS *tls.Config
	handlers  map[string]Handler

	ctx        context.Context
	ln         net.Listener
	wg         sync.WaitGroup
	inviteMu   sync.Mutex
	kickCh     chan struct{}
	gossipKick chan struct{}
	prefer     []*net.IPNet

	mu      sync.Mutex
	cond    *sync.Cond
	closing bool
	dirty   bool
	live    map[*wire.Conn]struct{}
	pool    map[string][]*wire.Conn
	peers   map[string]*peerState
	records map[string]*Record
	stats   map[string]*PeerStats
	deny    map[string]bool
	dropLog map[string]time.Time
	connRTT map[string]time.Duration // last TCP connect time per address
	addrBad map[string]time.Time     // when an address last failed to connect
}

// New loads the node in p.
func New(p Paths, version string, logger *log.Logger) (*Node, error) {
	cfg, err := LoadConfig(p)
	if err != nil {
		return nil, err
	}
	key, err := identity.Load(p.Key())
	if err != nil {
		return nil, err
	}
	m, err := LoadMembers(p.Members())
	if err != nil {
		return nil, err
	}
	if !m.IsMember(key.ID()) {
		return nil, fmt.Errorf("this node is not in its own member table (revoked, or %s is damaged)", p.Members())
	}
	cert, err := identity.TLSCertificate(key)
	if err != nil {
		return nil, err
	}
	n := &Node{
		Paths: p, Cfg: cfg, Key: key, ID: key.ID(), Members: m, Version: version, Log: logger,
		serverTLS: wire.ServerTLS(cert), clientTLS: wire.ClientTLS(cert),
		handlers: map[string]Handler{}, kickCh: make(chan struct{}, 1), gossipKick: make(chan struct{}, 1),
		live: map[*wire.Conn]struct{}{}, pool: map[string][]*wire.Conn{}, peers: map[string]*peerState{},
		records: map[string]*Record{}, stats: map[string]*PeerStats{}, deny: map[string]bool{},
		dropLog: map[string]time.Time{}, connRTT: map[string]time.Duration{}, addrBad: map[string]time.Time{},
		prefer: cfg.preferNets(),
	}
	n.cond = sync.NewCond(&n.mu)
	for _, d := range cfg.Deny {
		n.deny[d] = true
	}
	n.Handle("gossip", n.handleGossip)
	n.Handle("join", n.handleJoin)
	n.Handle("park", n.handlePark)
	n.Handle("ping", func(ctx context.Context, c *wire.Conn, env *wire.Envelope) error { return c.Send("pong", nil, 0) })
	return n, nil
}

// Handle registers a request handler. Call before Start.
func (n *Node) Handle(t string, h Handler) { n.handlers[t] = h }

// Name is this node's name.
func (n *Node) Name() string { return n.Cfg.Name }

// Interval is the gossip interval.
func (n *Node) Interval() time.Duration { return n.Cfg.GossipInterval() }

func (n *Node) fresh(t time.Time) bool {
	return !t.IsZero() && time.Since(t) < 3*n.Interval()+time.Second
}

func keepAlive() net.KeepAliveConfig {
	return net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}
}

// Start opens the listener (unless no_inbound) and starts the background loops.
func (n *Node) Start(ctx context.Context) error {
	n.ctx = ctx
	if !n.Cfg.NoInbound {
		lc := net.ListenConfig{KeepAliveConfig: keepAlive()}
		ln, err := lc.Listen(ctx, "tcp", n.Cfg.ListenAddr())
		if err != nil {
			return fmt.Errorf("cannot listen on %s: %v", n.Cfg.ListenAddr(), err)
		}
		n.ln = ln
		n.Go(n.acceptLoop)
	}
	n.refreshSelf()
	n.Go(n.gossipLoop)
	return nil
}

// Wait blocks until the context ends, then closes every connection and waits
// for all goroutines started with Go.
func (n *Node) Wait() {
	<-n.ctx.Done()
	n.mu.Lock()
	n.closing = true
	conns := make([]*wire.Conn, 0, len(n.live))
	for c := range n.live {
		conns = append(conns, c)
	}
	n.pool = map[string][]*wire.Conn{}
	n.cond.Broadcast()
	n.mu.Unlock()
	if n.ln != nil {
		n.ln.Close()
	}
	for _, c := range conns {
		c.Close()
	}
	n.wg.Wait()
	n.saveIfDirty()
}

// Go runs f in a goroutine that Wait waits for. It returns false (and does
// not run f) once shutdown has begun.
func (n *Node) Go(f func(ctx context.Context)) bool {
	n.mu.Lock()
	if n.closing {
		n.mu.Unlock()
		return false
	}
	n.wg.Add(1)
	n.mu.Unlock()
	go func() {
		defer n.wg.Done()
		f(n.ctx)
	}()
	return true
}

func (n *Node) peer(id string) *peerState {
	st := n.peers[id]
	if st == nil {
		st = &peerState{}
		n.peers[id] = st
	}
	return st
}

// StatsFor returns the counters of a peer.
func (n *Node) StatsFor(id string) *PeerStats {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := n.stats[id]
	if s == nil {
		s = &PeerStats{}
		n.stats[id] = s
	}
	return s
}

// AddData counts file payload exchanged with a peer.
func (n *Node) AddData(id string, rx, tx int64) {
	s := n.StatsFor(id)
	s.DataRx.Add(rx)
	s.DataTx.Add(tx)
}

func (n *Node) denied(id string) bool {
	if len(n.deny) == 0 {
		return false
	}
	return n.deny[id] || n.deny[n.Members.Name(id)]
}

func (n *Node) markDirty() {
	n.mu.Lock()
	n.dirty = true
	n.mu.Unlock()
}

func (n *Node) saveIfDirty() {
	n.mu.Lock()
	d := n.dirty
	n.dirty = false
	n.mu.Unlock()
	if d {
		if err := n.Members.Save(); err != nil {
			n.Log.Printf("saving member table: %v", err)
		}
	}
}

func (n *Node) kick() {
	select {
	case n.kickCh <- struct{}{}:
	default:
	}
}

// track registers a live connection so shutdown can close it.
func (n *Node) track(c *wire.Conn) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closing {
		return false
	}
	n.live[c] = struct{}{}
	c.OnClose = func() {
		n.mu.Lock()
		delete(n.live, c)
		if c.Parked {
			if st := n.peers[c.Peer]; st != nil && st.parkedIn > 0 {
				st.parkedIn--
			}
		}
		n.mu.Unlock()
	}
	return true
}

// ---- accepting side ----

func (n *Node) acceptLoop(ctx context.Context) {
	for {
		raw, err := n.ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			n.Log.Printf("accept: %v", err)
			sleep(ctx, 100*time.Millisecond)
			continue
		}
		if !n.Go(func(ctx context.Context) { n.serveRaw(ctx, raw) }) {
			raw.Close()
			return
		}
	}
}

func (n *Node) serveRaw(ctx context.Context, raw net.Conn) {
	cc := &wire.CountConn{Conn: raw}
	tc := tls.Server(cc, n.serverTLS)
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	err := tc.HandshakeContext(hctx)
	cancel()
	if err != nil {
		raw.Close()
		return
	}
	c, err := n.acceptHello(tc, "", false)
	if err != nil {
		tc.Close()
		return
	}
	if c.Member {
		cc.Attach(&n.StatsFor(c.Peer).Wire)
	}
	n.serveConn(ctx, c)
}

// advSpeed is the speed a member advertises for the address with this host.
func (n *Node) advSpeed(id, host string) int {
	for _, a := range n.Members.Addrs(id) {
		if a.Host() == host {
			return a.Speed
		}
	}
	return 0
}

// setPath records which path a direct connection uses and how good it is.
func (n *Node) setPath(c *wire.Conn, host string, advSpeed int) {
	cl := classify(net.ParseIP(host), advSpeed, LocalNets(), n.prefer)
	c.Path, c.PathSpeed, c.Rank = host, cl.Speed, cl.Rank()
}

type helloMsg struct {
	Proto   int             `json:"proto,omitempty"`
	Chain   []identity.Cert `json:"chain,omitempty"`
	Name    string          `json:"name,omitempty"`
	Addrs   []Addr          `json:"addrs,omitempty"`
	Version string          `json:"version,omitempty"`
	Guest   bool            `json:"guest,omitempty"`
}

func (n *Node) hello() helloMsg {
	return helloMsg{Proto: Proto, Chain: n.Members.Chain(n.ID), Name: n.Cfg.Name, Addrs: n.Cfg.AdvertiseRecords(), Version: n.Version}
}

func protoName(version string) string {
	if version == "" {
		return "an unknown version"
	}
	return "chatmesh " + version
}

// protoMismatch explains a protocol difference from the point of view of a
// node speaking ours. A missing number (0) means protocol 1 (chatmesh 0.1.0).
func protoMismatch(theirs int, theirVersion string, ours int) error {
	theirs, ours = max(theirs, 1), max(ours, 1)
	if theirs < ours {
		return fmt.Errorf("peer runs an older protocol (%s, protocol %d; this node speaks %d), upgrade it", protoName(theirVersion), theirs, ours)
	}
	return fmt.Errorf("peer runs a newer protocol (%s, protocol %d; this node speaks %d), upgrade this node", protoName(theirVersion), theirs, ours)
}

// noteProto remembers (and logs once) that a member speaks another protocol.
func (n *Node) noteProto(id string, err error) {
	if id == "" || !n.Members.IsMember(id) {
		// a node trying to join, or a member this node has not heard of yet
		if id == "" {
			return
		}
		n.mu.Lock()
		key := "proto:" + id
		quiet := time.Since(n.dropLog[key]) < time.Minute
		if !quiet {
			n.dropLog[key] = time.Now()
		}
		n.mu.Unlock()
		if !quiet {
			n.Log.Printf("refused node %s: %v", id, err)
		}
		return
	}
	n.mu.Lock()
	st := n.peer(id)
	first := st.protoErr != err.Error()
	st.protoErr, st.lastErr = err.Error(), err.Error()
	n.mu.Unlock()
	if first {
		n.Log.Printf("%s: %v", n.Members.Name(id), err)
	}
}

// acceptHello runs the server half of HELLO. Non-members get a guest reply
// that carries nothing about the network.
func (n *Node) acceptHello(tc *tls.Conn, expect string, relayed bool) (*wire.Conn, error) {
	pub, err := wire.PeerKey(tc)
	if err != nil {
		return nil, err
	}
	id := identity.ID(pub)
	c := wire.NewConn(tc)
	tc.SetDeadline(time.Now().Add(handshakeTimeout))
	env, err := c.Recv()
	if err != nil {
		return nil, err
	}
	if env.T != "hello" {
		return nil, errors.New("expected hello")
	}
	var h helloMsg
	if err := env.Decode(&h); err != nil {
		return nil, err
	}
	if id == n.ID {
		return nil, errors.New("connected to itself")
	}
	member := false
	if len(h.Chain) > 0 && bytes.Equal(h.Chain[0].Pub, pub) {
		if n.Members.Add(h.Chain) > 0 {
			n.markDirty()
		}
		member = n.Members.IsMember(id)
	}
	if h.Proto != Proto {
		// Tell the other side in words it will show (0.1.0 prints "hello: <msg>").
		c.ReplyErr(protoMismatch(Proto, n.Version, h.Proto).Error())
		c.Flush()
		err := protoMismatch(h.Proto, h.Version, Proto)
		n.noteProto(id, err)
		return nil, err
	}
	if expect != "" && id != expect {
		return nil, errors.New("relayed peer identity mismatch")
	}
	if relayed && !member {
		return nil, errors.New("relayed connection from a non-member")
	}
	if member && !relayed && n.denied(id) {
		return nil, errors.New("peer is on the deny list")
	}
	c.Peer, c.PeerPub, c.PeerName, c.Member, c.Relayed = id, pub, h.Name, member, relayed
	reply := helloMsg{Proto: Proto, Guest: !member}
	if member {
		reply = n.hello()
		if !relayed && len(h.Addrs) > 0 && n.Members.SetAddrs(id, h.Addrs) {
			n.markDirty()
		}
		n.mu.Lock()
		n.peer(id).protoErr = ""
		n.mu.Unlock()
	}
	if err := c.SendFlush("hello", reply, 0); err != nil {
		return nil, err
	}
	tc.SetDeadline(time.Time{})
	if member && !relayed {
		host, _, _ := net.SplitHostPort(tc.RemoteAddr().String())
		n.setPath(c, host, n.advSpeed(id, host))
	}
	if !n.track(c) {
		return nil, errShutdown
	}
	return c, nil
}

// serveConn answers requests on c until it fails or a handler takes it over.
// It returns the number of requests served.
func (n *Node) serveConn(ctx context.Context, c *wire.Conn) int {
	served := 0
	detached := false
	for {
		env, err := c.Recv()
		if err != nil {
			if c.Member && !c.ClosedHere() && ctx.Err() == nil {
				n.suspect(c.Peer) // the link broke: check the member now
			}
			break
		}
		if c.Member && !n.Members.IsMember(c.Peer) {
			break // revoked meanwhile
		}
		if !c.Member && env.T != "join" {
			c.ReplyErr("not a member of this network")
			c.Flush()
			break
		}
		served++
		h := n.handlers[env.T]
		if h == nil {
			c.ReplyErr("unknown request " + env.T + " (version mismatch?)")
			if c.Flush() != nil {
				break
			}
			continue
		}
		c.SetBusy(true)
		err = h(ctx, c, env)
		c.SetBusy(false)
		if err == nil {
			if c.Flush() != nil {
				break
			}
			continue
		}
		var re *wire.ReplyError
		if errors.As(err, &re) {
			c.ReplyErr(re.Msg)
			if c.Flush() != nil {
				break
			}
			continue
		}
		if errors.Is(err, ErrDetach) {
			detached = true
		} else if !errors.Is(err, ErrClose) && ctx.Err() == nil {
			n.Log.Printf("%s request from %s ended: %v", env.T, n.Members.Name(c.Peer), err)
		}
		break
	}
	if !detached {
		c.Close()
	}
	return served
}

// ServeInner serves an end-to-end TLS session that arrives through a relay.
func (n *Node) ServeInner(ctx context.Context, raw net.Conn, from, via string) error {
	tc := tls.Server(raw, n.serverTLS)
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	err := tc.HandshakeContext(hctx)
	cancel()
	if err != nil {
		return fmt.Errorf("inner TLS: %v", err)
	}
	c, err := n.acceptHello(tc, from, true)
	if err != nil {
		tc.Close()
		return err
	}
	c.Via = via
	n.serveConn(ctx, c)
	return nil
}

func (n *Node) handlePark(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	if c.Relayed {
		return wire.Errorf("a relayed connection cannot be parked")
	}
	if err := c.SendFlush("ok", nil, 0); err != nil {
		return err
	}
	n.mu.Lock()
	c.Parked = true
	st := n.peer(c.Peer)
	st.parkedIn++
	st.lastDirect = time.Now()
	n.mu.Unlock()
	n.dropRelayed(c.Peer)
	n.Put(c)
	return ErrDetach
}

// ---- dialing side ----

func dialAny(ctx context.Context, addrs []string) (net.Conn, error) {
	if len(addrs) == 0 {
		return nil, errors.New("no address")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, len(addrs))
	d := &net.Dialer{KeepAliveConfig: keepAlive()}
	for _, a := range addrs {
		go func(a string) {
			c, err := d.DialContext(ctx, "tcp", a)
			ch <- res{c, err}
		}(a)
	}
	var errs []error
	for i := range addrs {
		r := <-ch
		if r.err == nil {
			left := len(addrs) - i - 1
			go func() {
				for j := 0; j < left; j++ {
					if r2 := <-ch; r2.c != nil {
						r2.c.Close()
					}
				}
			}()
			return r.c, nil
		}
		errs = append(errs, r.err)
	}
	return nil, errors.Join(errs...)
}

// DialDirect opens a new direct, authenticated connection to a member over
// the best address that answers (see rankAddrs).
func (n *Node) DialDirect(ctx context.Context, id string) (*wire.Conn, error) {
	return n.dialDirect(ctx, id, nil)
}

// rankFor ranks a member's addresses with this node's measurements.
func (n *Node) rankFor(addrs []Addr) []rankedAddr {
	rtt := map[string]time.Duration{}
	bad := map[string]bool{}
	n.mu.Lock()
	for _, a := range addrs {
		if d, ok := n.connRTT[a.Addr]; ok {
			rtt[a.Addr] = d
		}
		if t, ok := n.addrBad[a.Addr]; ok && time.Since(t) < addrFailTTL {
			bad[a.Addr] = true
		}
	}
	n.mu.Unlock()
	return rankAddrs(addrs, LocalNets(), n.prefer, rtt, bad)
}

func (n *Node) markAddr(addr string, ok bool, took time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ok {
		n.connRTT[addr] = took
		delete(n.addrBad, addr)
	} else {
		n.addrBad[addr] = time.Now()
	}
}

// dialDirect dials id; cands, when set, are the only addresses tried.
func (n *Node) dialDirect(ctx context.Context, id string, cands []rankedAddr) (*wire.Conn, error) {
	name := n.Members.Name(id)
	if n.denied(id) {
		return nil, fmt.Errorf("%s is on the deny list", name)
	}
	if cands == nil {
		addrs := n.Members.Addrs(id)
		if len(addrs) == 0 {
			return nil, fmt.Errorf("%s accepts no inbound connections", name)
		}
		cands = n.rankFor(addrs)
	}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	raw, ra, took, err := n.dialRanked(dctx, cands)
	if err == nil {
		var c *wire.Conn
		c, err = n.handshake(ctx, raw, id, "", &ra)
		if err == nil {
			n.mu.Lock()
			st := n.peer(id)
			st.lastDialOK = time.Now()
			st.rtt, st.rttDial = took, true
			n.mu.Unlock()
			n.dropRelayed(id)
			return c, nil
		}
	}
	if ctx.Err() == nil {
		n.mu.Lock()
		n.peer(id).dialFail = time.Now()
		n.mu.Unlock()
	}
	return nil, fmt.Errorf("direct connection to %s failed: %v", name, err)
}

// dialRanked connects to the first address in cands that answers, in order:
// the next address starts when the current one has not connected within
// dialStagger (or failed); once one connects, a better-ranked attempt still
// running gets dialGrace to catch up. The best connected address wins.
func (n *Node) dialRanked(ctx context.Context, cands []rankedAddr) (net.Conn, rankedAddr, time.Duration, error) {
	if len(cands) == 0 {
		return nil, rankedAddr{}, 0, errors.New("no address")
	}
	type res struct {
		i    int
		c    net.Conn
		err  error
		took time.Duration
	}
	ch := make(chan res, len(cands))
	cancels := make([]context.CancelFunc, len(cands))
	pending := map[int]bool{}
	d := &net.Dialer{KeepAliveConfig: keepAlive()}
	next := 0
	launch := func() {
		i := next
		next++
		actx, cancel := context.WithCancel(ctx)
		cancels[i] = cancel
		pending[i] = true
		go func() {
			t0 := time.Now()
			c, err := d.DialContext(actx, "tcp", cands[i].Addr.Addr)
			ch <- res{i, c, err, time.Since(t0)}
		}()
	}
	stagger := time.NewTimer(dialStagger)
	defer stagger.Stop()
	var grace <-chan time.Time
	var best *res
	var errs []error
	launch()
loop:
	for {
		if best != nil {
			better := false
			for i := range pending {
				if i < best.i {
					better = true
				}
			}
			if !better {
				break
			}
		} else if len(pending) == 0 {
			if next >= len(cands) {
				break
			}
			launch()
			stagger.Reset(dialStagger)
		}
		select {
		case r := <-ch:
			delete(pending, r.i)
			if r.err != nil {
				if ctx.Err() == nil {
					errs = append(errs, r.err)
					n.markAddr(cands[r.i].Addr.Addr, false, 0)
				}
				if best == nil && next < len(cands) {
					launch()
					stagger.Reset(dialStagger)
				}
				continue
			}
			n.markAddr(cands[r.i].Addr.Addr, true, r.took)
			if best == nil || r.i < best.i {
				if best != nil {
					best.c.Close()
				}
				rr := r
				best = &rr
			} else {
				r.c.Close()
			}
			if grace == nil {
				grace = time.After(dialGrace)
			}
		case <-stagger.C:
			if best == nil && next < len(cands) {
				launch()
			}
			stagger.Reset(dialStagger)
		case <-grace:
			break loop
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
			break loop
		}
	}
	for _, c := range cancels {
		if c != nil {
			c()
		}
	}
	if left := len(pending); left > 0 {
		go func() {
			for k := 0; k < left; k++ {
				if r := <-ch; r.c != nil {
					r.c.Close()
				}
			}
		}()
	}
	if best == nil {
		if len(errs) == 0 {
			errs = append(errs, errors.New("no address answered"))
		}
		return nil, rankedAddr{}, 0, errors.Join(errs...)
	}
	return best.c, cands[best.i], best.took, nil
}

// Handshake runs TLS and HELLO as the client over raw (used for relayed links).
func (n *Node) Handshake(ctx context.Context, raw net.Conn, expect, via string) (*wire.Conn, error) {
	return n.handshake(ctx, raw, expect, via, nil)
}

// handshake runs TLS and HELLO as the client. ra is the address dialed for a
// direct connection (nil for a relayed one).
func (n *Node) handshake(ctx context.Context, raw net.Conn, expect, via string, ra *rankedAddr) (*wire.Conn, error) {
	var base net.Conn = raw
	var cc *wire.CountConn
	if ra != nil {
		cc = &wire.CountConn{Conn: raw}
		base = cc
	}
	tc := tls.Client(base, n.clientTLS)
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("TLS handshake: %v", err)
	}
	fail := func(err error) (*wire.Conn, error) { tc.Close(); return nil, err }
	pub, err := wire.PeerKey(tc)
	if err != nil {
		return fail(err)
	}
	id := identity.ID(pub)
	if expect != "" && id != expect {
		return fail(fmt.Errorf("the node answering is %s, not %s", id, expect))
	}
	c := wire.NewConn(tc)
	tc.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := c.SendFlush("hello", n.hello(), 0); err != nil {
		return fail(err)
	}
	env, err := c.Recv()
	if err != nil {
		var re *wire.RemoteError
		if errors.As(err, &re) && strings.Contains(re.Msg, "protocol") {
			n.noteProto(id, errors.New(re.Msg))
		}
		return fail(fmt.Errorf("hello: %v", err))
	}
	var h helloMsg
	if err := env.Decode(&h); err != nil {
		return fail(err)
	}
	if h.Proto != Proto {
		err := protoMismatch(h.Proto, h.Version, Proto)
		n.noteProto(id, err)
		return fail(err)
	}
	if h.Guest || len(h.Chain) == 0 || !bytes.Equal(h.Chain[0].Pub, pub) {
		return fail(errors.New("the other side does not accept us as a member (different network or revoked?)"))
	}
	if n.Members.Add(h.Chain) > 0 {
		n.markDirty()
	}
	if !n.Members.IsMember(id) {
		return fail(errors.New("the other side is not a member of this network"))
	}
	tc.SetDeadline(time.Time{})
	c.Peer, c.PeerPub, c.PeerName, c.Member = id, pub, h.Name, true
	c.Relayed, c.Via = via != "", via
	if cc != nil {
		cc.Attach(&n.StatsFor(id).Wire)
	}
	if via == "" && len(h.Addrs) > 0 && n.Members.SetAddrs(id, h.Addrs) {
		n.markDirty()
	}
	if ra != nil {
		c.Dialed = true
		c.Path, c.PathSpeed, c.Rank = ra.Host(), ra.class.Speed, ra.class.Rank()
	}
	n.mu.Lock()
	n.peer(id).protoErr = ""
	n.mu.Unlock()
	if !n.track(c) {
		return fail(errShutdown)
	}
	return c, nil
}

// Get returns a connection on which this node is the client: an idle pooled
// one, a new direct dial, a link the peer parked here, or a relayed link.
// The bool reports whether it came from the pool (and may be stale).
func (n *Node) Get(ctx context.Context, id string) (*wire.Conn, bool, error) {
	return n.get(ctx, id, true)
}

// GetDirect is Get without relaying; pooled relayed links are skipped.
func (n *Node) GetDirect(ctx context.Context, id string) (*wire.Conn, bool, error) {
	return n.get(ctx, id, false)
}

func (n *Node) get(ctx context.Context, id string, allowRelay bool) (*wire.Conn, bool, error) {
	if id == n.ID {
		return nil, false, errors.New("that is this node")
	}
	// Direct links always win over relayed ones.
	if c := n.popPool(id, true); c != nil {
		return c, true, nil
	}
	n.mu.Lock()
	if n.closing {
		n.mu.Unlock()
		return nil, false, errShutdown
	}
	st := n.peer(id)
	canDial := !n.denied(id) && len(n.Members.Addrs(id)) > 0 && time.Since(st.dialFail) > negTTL(n)
	parkedIn := st.parkedIn
	n.mu.Unlock()

	var errs []error
	if canDial {
		c, err := n.DialDirect(ctx, id)
		if err == nil {
			return c, false, nil
		}
		errs = append(errs, err)
	}
	if parkedIn > 0 {
		if c := n.waitParked(ctx, id, parkWait, true); c != nil {
			return c, true, nil
		}
		errs = append(errs, errors.New("its links to us are all busy"))
	}
	if !allowRelay {
		return nil, false, fmt.Errorf("no direct link to %s: %v", n.Members.Name(id), errors.Join(errs...))
	}
	if c := n.popPool(id, false); c != nil {
		return c, true, nil
	}
	if n.RelayDial != nil && ctx.Err() == nil {
		c, err := n.RelayDial(ctx, id)
		if err == nil {
			return c, false, nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		errs = append(errs, errors.New("no route"))
	}
	return nil, false, fmt.Errorf("cannot reach %s: %v", n.Members.Name(id), errors.Join(errs...))
}

// dropRelayed closes idle relayed links to id once a direct link exists, so
// new requests move to the direct path.
func (n *Node) dropRelayed(id string) {
	n.mu.Lock()
	var drop []*wire.Conn
	keep := n.pool[id][:0]
	for _, c := range n.pool[id] {
		if c.Relayed {
			drop = append(drop, c)
		} else {
			keep = append(keep, c)
		}
	}
	n.pool[id] = keep
	n.mu.Unlock()
	for _, c := range drop {
		c.Close()
	}
}

func negTTL(n *Node) time.Duration {
	d := 2 * n.Interval()
	if d < 3*time.Second {
		d = 3 * time.Second
	}
	return d
}

func (n *Node) popPool(id string, directOnly bool) *wire.Conn {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.popLocked(id, directOnly)
}

// popLocked takes an idle connection: a direct one on the best path in the
// pool, else (unless directOnly) a relayed one.
func (n *Node) popLocked(id string, directOnly bool) *wire.Conn {
	l := n.pool[id]
	pick := -1
	for i := len(l) - 1; i >= 0; i-- {
		if !l[i].Relayed && (pick < 0 || l[i].Rank < l[pick].Rank) {
			pick = i
		}
	}
	if pick < 0 && !directOnly {
		for i := len(l) - 1; i >= 0; i-- {
			if l[i].Relayed {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		return nil
	}
	c := l[pick]
	n.pool[id] = append(l[:pick:pick], l[pick+1:]...)
	return c
}

func (n *Node) waitParked(ctx context.Context, id string, d time.Duration, directOnly bool) *wire.Conn {
	ctx2, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	stop := context.AfterFunc(ctx2, func() {
		n.mu.Lock()
		n.cond.Broadcast()
		n.mu.Unlock()
	})
	defer stop()
	n.mu.Lock()
	defer n.mu.Unlock()
	for {
		if c := n.popLocked(id, directOnly); c != nil {
			return c
		}
		if n.closing || ctx2.Err() != nil || n.peer(id).parkedIn == 0 {
			return nil
		}
		n.cond.Wait()
	}
}

// Put returns a healthy connection to the pool.
func (n *Node) Put(c *wire.Conn) {
	c.SetDeadline(time.Time{})
	n.mu.Lock()
	stale := c.Relayed && n.fresh(n.peer(c.Peer).lastDirect) // a direct path is back: retire the relayed link
	if n.closing || stale || len(n.pool[c.Peer]) >= 64 {
		n.mu.Unlock()
		c.Close()
		return
	}
	n.pool[c.Peer] = append(n.pool[c.Peer], c)
	n.cond.Broadcast()
	n.mu.Unlock()
}

// purgePool closes every idle pooled connection to id.
func (n *Node) purgePool(id string) {
	n.mu.Lock()
	l := n.pool[id]
	delete(n.pool, id)
	n.mu.Unlock()
	for _, c := range l {
		c.Close()
	}
}

func (n *Node) noteOK(c *wire.Conn) {
	n.mu.Lock()
	st := n.peer(c.Peer)
	if c.Relayed {
		st.lastRelay = time.Now()
		st.via = c.Via
	} else {
		st.lastDirect = time.Now()
	}
	st.lastErr = ""
	st.protoErr = ""
	n.mu.Unlock()
}

func (n *Node) noteRTT(id string, d time.Duration, dial bool) {
	n.mu.Lock()
	st := n.peer(id)
	if dial || !st.rttDial {
		st.rtt, st.rttDial = d, dial
	}
	n.mu.Unlock()
}

// Do runs fn on a client connection to id and returns the connection to the
// pool on success. If a pooled connection turns out dead, it retries on a
// fresh one. fn must be safe to repeat.
func (n *Node) Do(ctx context.Context, id string, fn func(c *wire.Conn) error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		c, reused, gerr := n.Get(ctx, id)
		if gerr != nil {
			if ctx.Err() == nil {
				n.suspect(id)
			}
			return gerr
		}
		err = fn(c)
		if err == nil {
			n.noteOK(c)
			n.Put(c)
			return nil
		}
		var re *wire.RemoteError
		if errors.As(err, &re) {
			n.noteOK(c)
			n.Put(c)
			return err
		}
		c.Close()
		if ctx.Err() == nil {
			n.suspect(id)
		}
		if !reused || ctx.Err() != nil {
			return err
		}
		n.purgePool(id)
	}
	return err
}

// ---- parked links ----

// maintainLinks keeps Links parked connections at every member we can dial.
func (n *Node) maintainLinks() {
	k := n.Cfg.LinksPerPeer()
	for _, cert := range n.Members.List() {
		id := cert.ID()
		if id == n.ID || n.denied(id) || len(n.Members.Addrs(id)) == 0 {
			continue
		}
		n.mu.Lock()
		if n.closing {
			n.mu.Unlock()
			return
		}
		st := n.peer(id)
		if time.Since(st.dialFail) < negTTL(n) {
			n.mu.Unlock()
			continue
		}
		need := k - st.parkedOut - st.parkingDials
		if st.parkedOut == 0 {
			// probe with one dial first; firewalled peers cost one timeout, not k
			if st.parkingDials > 0 {
				need = 0
			} else if need > 1 {
				need = 1
			}
		}
		if need <= 0 {
			n.mu.Unlock()
			continue
		}
		st.parkingDials += need
		n.mu.Unlock()
		for i := 0; i < need; i++ {
			if !n.Go(func(ctx context.Context) { n.park(ctx, id) }) {
				n.mu.Lock()
				st.parkingDials--
				n.mu.Unlock()
			}
		}
	}
}

func (n *Node) park(ctx context.Context, id string) {
	c, err := n.DialDirect(ctx, id)
	n.mu.Lock()
	st := n.peer(id)
	st.parkingDials--
	if err == nil {
		st.parkedOut++
	} else {
		st.lastErr = err.Error()
	}
	n.mu.Unlock()
	if err != nil {
		return
	}
	n.kick() // first link is up: fill the rest now
	served := 0
	n.mu.Lock()
	c.ParkedOut = true
	n.mu.Unlock()
	if err := c.Call("park", nil, nil); err == nil {
		served = n.serveConn(ctx, c)
	} else {
		c.Close()
	}
	n.mu.Lock()
	st.parkedOut--
	if served == 0 && ctx.Err() == nil {
		st.dialFail = time.Now() // link died unused: back off instead of spinning
	}
	n.mu.Unlock()
	n.kick()
}

// ---- peers view ----

// PeerInfo describes a member as this node sees it.
type PeerInfo struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Addrs     []Addr    `json:"addrs,omitempty"`
	State     string    `json:"state"`
	Path      string    `json:"path"`                 // direct 192.0.2.24 (10000 Mb/s) / relay via <name> / -
	PathAddr  string    `json:"path_addr,omitempty"`  // peer IP of the direct path in use
	PathSpeed int       `json:"path_speed,omitempty"` // Mb/s, 0 = unknown
	RTTms     float64   `json:"rtt_ms,omitempty"`     // last TCP connect time (or request round trip)
	Via       string    `json:"via,omitempty"`
	LastSeen  time.Time `json:"last_seen,omitempty"`
	Version   string    `json:"version,omitempty"`
	NoInbound bool      `json:"no_inbound,omitempty"`
	Egress    bool      `json:"egress,omitempty"`
	Self      bool      `json:"self,omitempty"`
	LinksOut  int       `json:"links_out"`
	LinksIn   int       `json:"links_in"`
	LastErr   string    `json:"last_error,omitempty"`
}

// pathView is the path to one member, computed under n.mu.
type pathView struct {
	kind  string // direct, relay, down
	addr  string
	speed int
	via   string
	rtt   time.Duration
}

// bestLinksLocked maps each member to its live direct connection on the best path.
func (n *Node) bestLinksLocked() map[string]*wire.Conn {
	best := map[string]*wire.Conn{}
	for c := range n.live {
		if !c.Member || c.Relayed || c.Path == "" {
			continue
		}
		if b := best[c.Peer]; b == nil || c.Rank < b.Rank {
			best[c.Peer] = c
		}
	}
	return best
}

func (n *Node) pathLocked(id string, best map[string]*wire.Conn) pathView {
	st := n.peer(id)
	switch {
	case n.fresh(st.lastDirect):
		v := pathView{kind: "direct", rtt: st.rtt}
		if c := best[id]; c != nil {
			v.addr, v.speed = c.Path, c.PathSpeed
		}
		return v
	case n.fresh(st.lastRelay):
		return pathView{kind: "relay", via: st.via}
	}
	return pathView{kind: "down"}
}

func (v pathView) String(name func(string) string) string {
	switch v.kind {
	case "direct":
		s := "direct"
		if v.addr != "" {
			s += " " + v.addr
		}
		if v.speed > 0 {
			s += fmt.Sprintf(" (%d Mb/s)", v.speed)
		}
		return s
	case "relay":
		return "relay via " + name(v.via)
	}
	return "-"
}

// Peers lists every member with its reachability.
func (n *Node) Peers() []PeerInfo {
	var out []PeerInfo
	certs := n.Members.List()
	addrs := map[string][]Addr{}
	for _, c := range certs {
		addrs[c.ID()] = n.Members.Addrs(c.ID())
	}
	self := n.Cfg.AdvertiseRecords()
	n.mu.Lock()
	defer n.mu.Unlock()
	best := n.bestLinksLocked()
	for _, c := range certs {
		id := c.ID()
		p := PeerInfo{ID: id, Name: c.Name, Addrs: addrs[id]}
		if r := n.records[id]; r != nil {
			p.Version, p.NoInbound, p.Egress = r.Version, r.NoInbound, r.Egress
		}
		if id == n.ID {
			p.Self, p.State, p.Version, p.Addrs, p.Path = true, "self", n.Version, self, "-"
			out = append(out, p)
			continue
		}
		st := n.peer(id)
		p.LinksOut, p.LinksIn, p.LastErr = st.parkedOut, st.parkedIn, st.lastErr
		p.LastSeen = st.lastDirect
		if st.lastRelay.After(p.LastSeen) {
			p.LastSeen = st.lastRelay
		}
		v := n.pathLocked(id, best)
		p.Path = v.String(n.Members.Name)
		switch {
		case v.kind == "direct" && (st.parkedOut > 0 || n.fresh(st.lastDialOK)):
			p.State = "direct (dialed)"
		case v.kind == "direct":
			p.State = "direct (inbound link)"
		case v.kind == "relay":
			p.Via = n.Members.Name(v.via)
			p.State = "relay via " + p.Via
		default:
			p.State = "down"
			if st.protoErr != "" {
				p.Path = "incompatible: " + st.protoErr
			}
		}
		if v.kind == "direct" {
			p.PathAddr, p.PathSpeed = v.addr, v.speed
			p.RTTms = float64(v.rtt.Microseconds()) / 1000
		}
		out = append(out, p)
	}
	return out
}

// linkRefs summarises this node's path to every other member for its record.
func (n *Node) linkRefs() []LinkRef {
	certs := n.Members.List()
	n.mu.Lock()
	defer n.mu.Unlock()
	best := n.bestLinksLocked()
	var out []LinkRef
	for _, c := range certs {
		id := c.ID()
		if id == n.ID {
			continue
		}
		v := n.pathLocked(id, best)
		l := LinkRef{Peer: id, Kind: v.kind, Addr: v.addr, Speed: v.speed, Via: v.via}
		if v.kind == "direct" {
			l.RTTms = float64(v.rtt.Microseconds()) / 1000
		}
		out = append(out, l)
	}
	return out
}

// ---- failure detection ----

// suspect checks a member at once after one of its links broke: a fresh dial
// (or a link it parked here, or a relay) and a ping. If nothing answers, the
// member is marked down and a gossip round tells the others.
func (n *Node) suspect(id string) {
	if id == "" || id == n.ID {
		return
	}
	n.mu.Lock()
	st := n.peer(id)
	alive := n.fresh(st.lastDirect) || n.fresh(st.lastRelay)
	gap := time.Second
	if !alive {
		gap = 5 * time.Second
	}
	if n.closing || st.probing || time.Since(st.lastProbe) < gap {
		n.mu.Unlock()
		return
	}
	st.probing, st.lastProbe = true, time.Now()
	n.mu.Unlock()
	ok := n.Go(func(ctx context.Context) {
		up := n.probe(ctx, id)
		n.mu.Lock()
		st.probing = false
		wasAlive := n.fresh(st.lastDirect) || n.fresh(st.lastRelay)
		if !up && ctx.Err() == nil {
			st.lastDirect, st.lastRelay, st.lastDialOK = time.Time{}, time.Time{}, time.Time{}
		}
		n.mu.Unlock()
		if !up && ctx.Err() == nil {
			n.purgePool(id)
			if wasAlive {
				n.Log.Printf("%s does not answer; marked down", n.Members.Name(id))
			}
			n.kickGossip()
		}
	})
	if !ok {
		n.mu.Lock()
		st.probing = false
		n.mu.Unlock()
	}
}

func (n *Node) probe(ctx context.Context, id string) bool {
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ping := func(c *wire.Conn) bool {
		c.SetDeadline(time.Now().Add(2 * time.Second))
		if err := c.Call("ping", nil, nil); err != nil {
			c.Close()
			return false
		}
		n.noteOK(c)
		n.Put(c)
		return true
	}
	if !n.denied(id) && len(n.Members.Addrs(id)) > 0 {
		if c, err := n.DialDirect(pctx, id); err == nil && ping(c) {
			return true
		}
	}
	for pctx.Err() == nil {
		c := n.waitParked(pctx, id, 500*time.Millisecond, true)
		if c == nil {
			break
		}
		if ping(c) {
			return true
		}
	}
	if n.RelayDial != nil && pctx.Err() == nil {
		if c, err := n.RelayDial(pctx, id); err == nil && ping(c) {
			return true
		}
	}
	return false
}

// ---- path upgrades ----

// retryBetterPaths dials, for every member reached over a worse path than
// its best advertised address, only the better addresses; on success the
// worse links this node dialed are retired when idle and re-made.
func (n *Node) retryBetterPaths() {
	for _, cert := range n.Members.List() {
		id := cert.ID()
		if id == n.ID || n.denied(id) {
			continue
		}
		addrs := n.Members.Addrs(id)
		if len(addrs) < 2 {
			continue
		}
		n.mu.Lock()
		cur, have := int64(0), false
		for c := range n.live {
			if c.Peer == id && c.Dialed && !c.Relayed && (!have || c.Rank < cur) {
				cur, have = c.Rank, true
			}
		}
		n.mu.Unlock()
		if !have {
			continue
		}
		var better []rankedAddr
		for _, r := range rankAddrs(addrs, LocalNets(), n.prefer, nil, nil) {
			if r.class.Rank() < cur {
				better = append(better, r)
			}
		}
		if len(better) == 0 {
			continue
		}
		n.Go(func(ctx context.Context) {
			c, err := n.dialDirect(ctx, id, better)
			if err != nil {
				return
			}
			n.Log.Printf("%s: a better path answers again (%s); moving links to it", n.Members.Name(id), c.Path)
			n.Put(c)
			n.retireWorse(id)
		})
	}
}

// retireWorse closes idle links this node dialed to id over a path worse
// than its best live one; maintainLinks then re-dials them on the best path.
func (n *Node) retireWorse(id string) {
	n.mu.Lock()
	best, have := int64(0), false
	for c := range n.live {
		if c.Peer == id && c.Dialed && !c.Relayed && (!have || c.Rank < best) {
			best, have = c.Rank, true
		}
	}
	if !have {
		n.mu.Unlock()
		return
	}
	var drop []*wire.Conn
	keep := n.pool[id][:0]
	for _, c := range n.pool[id] {
		if c.Dialed && !c.Relayed && c.Rank > best {
			drop = append(drop, c)
		} else {
			keep = append(keep, c)
		}
	}
	n.pool[id] = keep
	for c := range n.live {
		if c.Peer == id && c.ParkedOut && c.Rank > best && !c.Busy() {
			drop = append(drop, c)
		}
	}
	n.mu.Unlock()
	for _, c := range drop {
		c.Close()
	}
	if len(drop) > 0 {
		n.kick()
	}
}

// Alive reports whether a member was reached recently, directly or relayed.
func (n *Node) Alive(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.peers[id]
	return st != nil && (n.fresh(st.lastDirect) || n.fresh(st.lastRelay))
}

// AliveMembers lists reachable members other than this node.
func (n *Node) AliveMembers() []string {
	var out []string
	for _, c := range n.Members.List() {
		if id := c.ID(); id != n.ID && n.Alive(id) {
			out = append(out, id)
		}
	}
	return out
}

func (n *Node) reachLocked() []string {
	var out []string
	for id, st := range n.peers {
		if n.fresh(st.lastDirect) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// RelayCandidates lists members that reach target directly and that we reach
// directly, preferred relay first.
func (n *Node) RelayCandidates(target string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	pref := n.peer(target).relayPref
	var out []string
	for id, r := range n.records {
		if id == n.ID || id == target || !n.fresh(r.recv) || !slices.Contains(r.Reach, target) {
			continue
		}
		if st := n.peers[id]; st == nil || !n.fresh(st.lastDirect) || n.denied(id) {
			continue
		}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i] == pref) != (out[j] == pref) {
			return out[i] == pref
		}
		return out[i] < out[j]
	})
	return out
}

// SetRelayPref remembers which relay worked for target.
func (n *Node) SetRelayPref(target, via string) {
	n.mu.Lock()
	n.peer(target).relayPref = via
	n.mu.Unlock()
}

// StatsView is a snapshot of the counters for one peer.
type StatsView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	WireRx int64  `json:"wire_rx"`
	WireTx int64  `json:"wire_tx"`
	DataRx int64  `json:"data_rx"`
	DataTx int64  `json:"data_tx"`
}

// Stats returns the per-peer counters.
func (n *Node) Stats() []StatsView {
	n.mu.Lock()
	ids := make([]string, 0, len(n.stats))
	for id := range n.stats {
		ids = append(ids, id)
	}
	n.mu.Unlock()
	var out []StatsView
	for _, id := range ids {
		s := n.StatsFor(id)
		out = append(out, StatsView{ID: id, Name: n.Members.Name(id), WireRx: s.Wire.Rx.Load(), WireTx: s.Wire.Tx.Load(),
			DataRx: s.DataRx.Load(), DataTx: s.DataTx.Load()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Revoke removes a member (root only); the revocation spreads by gossip.
func (n *Node) Revoke(who string) (string, error) {
	if !bytes.Equal(n.Key.Pub, n.Members.Root()) {
		return "", errors.New("only the root node (the one that ran `chatmesh init`) can revoke members")
	}
	id, err := n.Members.Resolve(who)
	if err != nil {
		return "", err
	}
	if id == n.ID {
		return "", errors.New("the root cannot revoke itself")
	}
	cert, _ := n.Members.Cert(id)
	r := identity.Revoke(n.Key, cert.Pub)
	n.Members.Revoke(r)
	n.markDirty()
	n.saveIfDirty()
	n.purgePool(id)
	return cert.Name, nil
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Sleep waits for d or until ctx ends; it reports whether the full time passed.
func Sleep(ctx context.Context, d time.Duration) bool { return sleep(ctx, d) }
