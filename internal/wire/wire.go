// Package wire defines the framing used between nodes: a 4-byte big-endian
// length, a JSON envelope, and optionally N raw bytes after it. It also holds
// the TLS settings and the byte-counting connection wrapper.
package wire

import (
	"bufio"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
)

// MaxHeader bounds the JSON part of a frame.
const MaxHeader = 64 << 20

// BufSize is the size of the buffered reader and writer on every connection.
const BufSize = 512 << 10

// Envelope is the JSON part of a frame.
type Envelope struct {
	T    string          `json:"t"`
	Err  string          `json:"err,omitempty"`
	N    int64           `json:"n,omitempty"`
	Body json.RawMessage `json:"body,omitempty"`
}

// Decode unmarshals the body into v.
func (e *Envelope) Decode(v any) error {
	if v == nil || len(e.Body) == 0 {
		return nil
	}
	return json.Unmarshal(e.Body, v)
}

// RemoteError is an error the other side replied with. The connection stays usable.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return e.Msg }

// ReplyError is returned by a handler to send an error reply and keep serving.
type ReplyError struct{ Msg string }

func (e *ReplyError) Error() string { return e.Msg }

// Errorf builds a ReplyError.
func Errorf(format string, a ...any) error { return &ReplyError{Msg: fmt.Sprintf(format, a...)} }

// Conn is an authenticated connection to a peer. One request runs on it at a
// time; the side that sends requests is the "client" of this connection.
type Conn struct {
	net.Conn
	R *bufio.Reader
	W *bufio.Writer

	Peer      string // node ID of the other side
	PeerName  string
	PeerPub   []byte
	Member    bool
	Relayed   bool   // end-to-end TLS through a relay
	Via       string // relay node ID when Relayed
	Parked    bool   // the peer dialed this connection and parked it with us
	Dialed    bool   // this node dialed the connection (pooled or parked at the peer)
	ParkedOut bool   // this node dialed it and parked it at the peer, which sends requests on it

	// Direct connections only: the peer's IP on this path, the path's link
	// speed (Mb/s, 0 = unknown) and its rank (smaller = better path).
	Path      string
	PathSpeed int
	Rank      int64

	busy    atomic.Bool // a request is being served on it
	closed  atomic.Bool // Close was called on this side
	once    sync.Once
	OnClose func()
}

// SetBusy marks whether a request is being served on c.
func (c *Conn) SetBusy(b bool) { c.busy.Store(b) }

// Busy reports whether a request is being served on c.
func (c *Conn) Busy() bool { return c.busy.Load() }

// ClosedHere reports whether this side closed c.
func (c *Conn) ClosedHere() bool { return c.closed.Load() }

// NewConn wraps c with buffers.
func NewConn(c net.Conn) *Conn {
	return &Conn{Conn: c, R: bufio.NewReaderSize(c, BufSize), W: bufio.NewWriterSize(c, BufSize)}
}

// Close closes the connection once and runs OnClose.
func (c *Conn) Close() error {
	var err error
	c.closed.Store(true)
	c.once.Do(func() {
		err = c.Conn.Close()
		if c.OnClose != nil {
			c.OnClose()
		}
	})
	return err
}

func (c *Conn) send(env *Envelope, body any) error {
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		env.Body = b
	}
	h, err := json.Marshal(env)
	if err != nil {
		return err
	}
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(h)))
	if _, err := c.W.Write(l[:]); err != nil {
		return err
	}
	_, err = c.W.Write(h)
	return err
}

// Send buffers one frame. n announces raw bytes the caller writes after it.
func (c *Conn) Send(t string, body any, n int64) error {
	return c.send(&Envelope{T: t, N: n}, body)
}

// Flush pushes buffered frames.
func (c *Conn) Flush() error { return c.W.Flush() }

// SendFlush sends one frame and flushes.
func (c *Conn) SendFlush(t string, body any, n int64) error {
	if err := c.Send(t, body, n); err != nil {
		return err
	}
	return c.W.Flush()
}

// ReplyErr buffers an error reply.
func (c *Conn) ReplyErr(msg string) error {
	return c.send(&Envelope{T: "error", Err: msg}, nil)
}

// Recv reads one frame header. An "error" frame is returned as *RemoteError.
func (c *Conn) Recv() (*Envelope, error) {
	var l [4]byte
	if _, err := io.ReadFull(c.R, l[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(l[:])
	if n > MaxHeader {
		return nil, fmt.Errorf("frame header too large (%d bytes)", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.R, buf); err != nil {
		return nil, err
	}
	var env Envelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return nil, fmt.Errorf("bad frame: %v", err)
	}
	if env.T == "error" {
		return &env, &RemoteError{Msg: env.Err}
	}
	return &env, nil
}

// Call sends a request, flushes, reads one reply and decodes it into resp.
func (c *Conn) Call(t string, req, resp any) error {
	if err := c.SendFlush(t, req, 0); err != nil {
		return err
	}
	env, err := c.Recv()
	if err != nil {
		return err
	}
	return env.Decode(resp)
}

// Stream returns a net.Conn view of c that first drains bytes already
// buffered by the reader. Used once a connection switches to raw bytes.
func (c *Conn) Stream() net.Conn {
	c.W.Flush()
	return &streamConn{Conn: c, r: c.R}
}

type streamConn struct {
	net.Conn
	r io.Reader
}

func (s *streamConn) Read(p []byte) (int, error) { return s.r.Read(p) }

// Counters count bytes on a link.
type Counters struct {
	Rx, Tx atomic.Int64
}

// CountConn counts bytes read and written once counters are attached.
type CountConn struct {
	net.Conn
	c atomic.Pointer[Counters]
}

// Attach starts counting into k.
func (c *CountConn) Attach(k *Counters) { c.c.Store(k) }

func (c *CountConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if k := c.c.Load(); k != nil && n > 0 {
		k.Rx.Add(int64(n))
	}
	return n, err
}

func (c *CountConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if k := c.c.Load(); k != nil && n > 0 {
		k.Tx.Add(int64(n))
	}
	return n, err
}

const alpn = "chatmesh/1"

// ServerTLS is the TLS config for the accepting side. Any client certificate
// is accepted at the TLS layer; membership is checked in the HELLO exchange.
func ServerTLS(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAnyClientCert,
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{alpn},
	}
}

// ClientTLS is the TLS config for the dialing side.
func ClientTLS(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true, // identity is checked against the member certificate chain
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{alpn},
	}
}

// PeerKey returns the ed25519 key the peer proved during the handshake.
func PeerKey(tc *tls.Conn) (ed25519.PublicKey, error) {
	st := tc.ConnectionState()
	if len(st.PeerCertificates) == 0 {
		return nil, errors.New("peer sent no certificate")
	}
	pk, ok := st.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("peer certificate is not ed25519")
	}
	return pk, nil
}
