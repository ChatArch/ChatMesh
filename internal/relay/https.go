// HTTPS egress carries the client's TLS stream over one authenticated,
// non-relayed mesh connection. Only the destination hostname crosses the
// control protocol. HTTP headers, URLs and credentials stay inside TLS.
package relay

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/wire"
)

const (
	httpsMethod    = "https-connect"
	connectTimeout = 15 * time.Second
	streamLifetime = 10 * time.Minute
)

type httpsRequest struct {
	Host string `json:"host"`
}

// HTTPS is shared by the local control socket and the authenticated peer handler.
type HTTPS struct {
	node   *mesh.Node
	peers  map[string]bool
	hosts  []string
	slots  chan struct{}
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

// InstallHTTPS enables local clients to use a peer. Serving others requires
// direct internet access and explicit peer IDs and DNS suffixes on the exit.
func InstallHTTPS(n *mesh.Node, egress string) *HTTPS {
	h := &HTTPS{
		node: n, slots: make(chan struct{}, 32),
		lookup: net.DefaultResolver.LookupNetIP,
		dial:   (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
	}
	if egress == "direct" {
		h.peers = map[string]bool{}
		for _, id := range strings.Split(os.Getenv("CHATMESH_HTTPS_PEERS"), ",") {
			// Match the full authenticated ID, never a name or prefix.
			id = strings.TrimSpace(id)
			if len(id) == 16 {
				h.peers[id] = true
			}
		}
		for _, host := range strings.Split(os.Getenv("CHATMESH_HTTPS_HOSTS"), ",") {
			host = strings.TrimSpace(host)
			if validHost(host) {
				h.hosts = append(h.hosts, strings.ToLower(host))
			}
		}
	}
	n.Handle(httpsMethod, h.serve)
	return h
}

var dnsLabel = regexp.MustCompile("^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$")

func validHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	first := host[strings.LastIndexByte(host, '.')+1]
	return first < '0' || first > '9'
}

func (h *HTTPS) allows(host string) bool {
	if !validHost(host) {
		return false
	}
	host = strings.ToLower(host)
	for _, suffix := range h.hosts {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

// IsGlobalUnicast also accepts shared, reserved, benchmarking and documentation
// networks. Keep special-use ranges out of the public destination set.
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.175.48.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func publicIPv4(ip netip.Addr) bool {
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

func (h *HTTPS) dialOrigin(ctx context.Context, host string) (net.Conn, error) {
	// Absolute lookup avoids local DNS search suffixes. Validate every answer
	// first and only ever dial one of those literal IPv4 addresses.
	addrs, err := h.lookup(ctx, "ip4", host+".")
	if err != nil || len(addrs) == 0 {
		return nil, wire.Errorf("HTTPS destination lookup failed")
	}
	local, err := net.InterfaceAddrs()
	if err != nil {
		return nil, wire.Errorf("cannot check local addresses")
	}
	for _, ip := range addrs {
		ip = ip.Unmap()
		if !publicIPv4(ip) {
			return nil, wire.Errorf("non-public HTTPS destination")
		}
		for _, addr := range local {
			if network, ok := addr.(*net.IPNet); ok && network.IP.Equal(net.IP(ip.AsSlice())) {
				return nil, wire.Errorf("local HTTPS destination")
			}
		}
	}
	for _, ip := range addrs {
		addr := netip.AddrPortFrom(ip.Unmap(), 443)
		if conn, err := h.dial(ctx, "tcp4", addr.String()); err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, wire.Errorf("HTTPS destination unavailable")
}

func (h *HTTPS) serve(ctx context.Context, c *wire.Conn, env *wire.Envelope) error {
	if !c.Member || c.Relayed || !h.peers[c.Peer] || !h.node.Members.IsMember(c.Peer) {
		return wire.Errorf("HTTPS egress not permitted")
	}
	var req httpsRequest
	if env.N != 0 || env.Decode(&req) != nil || !h.allows(req.Host) {
		return wire.Errorf("HTTPS destination not permitted")
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return wire.Errorf("HTTPS egress busy")
	}
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	origin, err := h.dialOrigin(setup, req.Host)
	cancel()
	if err != nil {
		return err
	}
	defer origin.Close()
	c.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := c.SendFlush("connected", nil, 0); err != nil {
		return mesh.ErrClose
	}
	h.bridge(ctx, c, origin)
	return mesh.ErrClose
}

// Connect calls ready once before handing the local socket to the raw stream.
// It never emits control data or retries a request after that handoff.
func (h *HTTPS) Connect(ctx context.Context, peer, host string, local net.Conn, ready func() error) error {
	if !validHost(host) {
		return errors.New("invalid HTTPS hostname")
	}
	id, err := h.node.Members.Resolve(peer)
	if err != nil || id == h.node.ID {
		return errors.New("invalid HTTPS peer")
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return errors.New("HTTPS egress busy")
	}
	setup, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	c, err := h.node.DialDirect(setup, id)
	if err != nil {
		return errors.New("HTTPS peer unavailable")
	}
	defer c.Close()
	deadline, _ := setup.Deadline()
	c.SetDeadline(deadline)
	if err := c.SendFlush(httpsMethod, httpsRequest{Host: host}, 0); err != nil {
		return errors.New("HTTPS peer unavailable")
	}
	reply, err := c.Recv()
	if err != nil || reply.T != "connected" || reply.N != 0 {
		return errors.New("HTTPS peer declined or could not connect")
	}
	local.SetWriteDeadline(deadline)
	if ready() == nil {
		h.bridge(ctx, c, local)
	}
	return nil
}

func (h *HTTPS) bridge(ctx context.Context, c *wire.Conn, other net.Conn) {
	deadline := time.Now().Add(streamLifetime)
	c.SetDeadline(deadline)
	other.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { other.Close(); c.Close() })
	defer stop()
	var traffic wire.Counters
	counted := &wire.CountConn{Conn: c.Stream()}
	counted.Attach(&traffic)
	splice(counted, other)
	h.node.AddData(c.Peer, traffic.Rx.Load(), traffic.Tx.Load())
}
