package mesh

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/ChatArch/ChatMesh/internal/fsutil"
)

// Paths locates the files of one node's state directory.
type Paths struct{ Home string }

// DefaultHome is $CHATMESH_HOME or ~/.chatmesh.
func DefaultHome() string {
	if h := os.Getenv("CHATMESH_HOME"); h != "" {
		return h
	}
	u, err := os.UserHomeDir()
	if err != nil {
		u = "."
	}
	return filepath.Join(u, ".chatmesh")
}

func (p Paths) Key() string       { return filepath.Join(p.Home, "key") }
func (p Paths) Config() string    { return filepath.Join(p.Home, "config.json") }
func (p Paths) Members() string   { return filepath.Join(p.Home, "members.json") }
func (p Paths) Invites() string   { return filepath.Join(p.Home, "invites.json") }
func (p Paths) Manifests() string { return filepath.Join(p.Home, "manifests") }
func (p Paths) Parts() string     { return filepath.Join(p.Home, "parts") }
func (p Paths) Jobs() string      { return filepath.Join(p.Home, "jobs") }
func (p Paths) Upgrades() string  { return filepath.Join(p.Home, "upgrades") }
func (p Paths) Log() string       { return filepath.Join(p.Home, "node.log") }

// Socket is the control socket. Unix socket paths are limited to ~104 bytes,
// so long homes fall back to a hashed name in the temp directory.
func (p Paths) Socket() string {
	s := filepath.Join(p.Home, "ctl.sock")
	if len(s) <= 100 {
		return s
	}
	abs, _ := filepath.Abs(p.Home)
	h := sha256.Sum256([]byte(abs))
	return filepath.Join(os.TempDir(), "chatmesh-"+hex.EncodeToString(h[:6])+".sock")
}

// Config is config.json. Zero values mean "use the default".
type Config struct {
	Name      string   `json:"name"`
	Listen    string   `json:"listen,omitempty"`    // default ":17946"
	Advertise []string `json:"advertise,omitempty"` // default: derived from listen
	NoInbound bool     `json:"no_inbound,omitempty"`

	Egress      string   `json:"egress,omitempty"` // auto | direct | none | proxy:<url>
	EgressProbe string   `json:"egress_probe,omitempty"`
	Deny        []string `json:"deny,omitempty"` // node IDs or names never dialed or accepted directly

	Conns     int    `json:"conns,omitempty"`      // parallel connections per source, default 4
	Links     int    `json:"links,omitempty"`      // connections parked at each dialable member, default conns+4
	RateLimit int64  `json:"rate_limit,omitempty"` // upload cap for block serving, bytes/s
	GossipMS  int    `json:"gossip_ms,omitempty"`
	LeaseMS   int    `json:"lease_ms,omitempty"`
	BlockSize int64  `json:"block_size,omitempty"`
	Inbox     string `json:"inbox,omitempty"`

	Prefer       []string `json:"prefer,omitempty"`        // CIDRs tried first, in this order
	StallTimeout Duration `json:"stall_timeout,omitempty"` // give up a fetch with no holder and no progress, default 10m
	Fsync        *bool    `json:"fsync,omitempty"`         // flush received files to disk before reporting done, default true
	Web          string   `json:"web,omitempty"`           // status page address, e.g. 127.0.0.1:17950; empty = off
	ReleaseURL   string   `json:"release_url,omitempty"`   // directory with release files + SHA256SUMS (default: GitHub Releases)
	PathRetryMS  int      `json:"path_retry_ms,omitempty"` // how often a better address is retried, default 60000
}

// Duration is a time span in config.json: a Go duration string ("10m",
// "90s") or a number of seconds.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("bad duration %q (try \"10m\")", s)
		}
		*d = Duration(v)
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return fmt.Errorf("bad duration %s", b)
	}
	*d = Duration(secs * float64(time.Second))
	return nil
}

// DefaultPort is the default TCP port.
const DefaultPort = 17946

// LoadConfig reads config.json.
func LoadConfig(p Paths) (*Config, error) {
	var c Config
	if err := fsutil.ReadJSON(p.Config(), &c); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no node here (%s); run `chatmesh init` or `chatmesh join <invite>` first", p.Home)
		}
		return nil, fmt.Errorf("reading %s: %v", p.Config(), err)
	}
	if _, err := ParsePrefer(c.Prefer); err != nil {
		return nil, fmt.Errorf("%s: %v", p.Config(), err)
	}
	return &c, nil
}

// Save writes config.json.
func (c *Config) Save(p Paths) error { return fsutil.WriteJSON(p.Config(), c, 0o600) }

func (c *Config) ListenAddr() string {
	if c.Listen == "" {
		return fmt.Sprintf(":%d", DefaultPort)
	}
	return c.Listen
}

func (c *Config) ConnsPerSource() int {
	if c.Conns <= 0 {
		return 4
	}
	return c.Conns
}

func (c *Config) LinksPerPeer() int {
	if c.Links <= 0 {
		return c.ConnsPerSource() + 4
	}
	return c.Links
}

func (c *Config) GossipInterval() time.Duration {
	if c.GossipMS <= 0 {
		return 5 * time.Second
	}
	return time.Duration(c.GossipMS) * time.Millisecond
}

func (c *Config) Lease() time.Duration {
	if c.LeaseMS <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.LeaseMS) * time.Millisecond
}

func (c *Config) Block() int64 {
	if c.BlockSize <= 0 {
		return 4 << 20
	}
	return c.BlockSize
}

// Stall is how long a fetch may go with no reachable holder and no progress.
func (c *Config) Stall() time.Duration {
	if c.StallTimeout <= 0 {
		return 10 * time.Minute
	}
	return time.Duration(c.StallTimeout)
}

// SyncFiles reports whether received files are fsynced before completion.
func (c *Config) SyncFiles() bool { return c.Fsync == nil || *c.Fsync }

// PathRetry is how often a better address to a member is tried again.
func (c *Config) PathRetry() time.Duration {
	if c.PathRetryMS <= 0 {
		return time.Minute
	}
	return time.Duration(c.PathRetryMS) * time.Millisecond
}

func (c *Config) preferNets() []*net.IPNet {
	n, _ := ParsePrefer(c.Prefer)
	return n
}

func (c *Config) InboxDir() string {
	if c.Inbox != "" {
		return c.Inbox
	}
	u, err := os.UserHomeDir()
	if err != nil {
		u = "."
	}
	return filepath.Join(u, "chatmesh-inbox")
}

// AdvertiseRecords lists the advertised addresses with network and speed.
func (c *Config) AdvertiseRecords() []Addr {
	nets := LocalNets()
	var out []Addr
	for _, a := range c.AdvertiseAddrs() {
		out = append(out, describe(nets, a))
	}
	return out
}

// AdvertiseAddrs lists the addresses other members should dial.
func (c *Config) AdvertiseAddrs() []string {
	if c.NoInbound {
		return nil
	}
	if len(c.Advertise) > 0 {
		return c.Advertise
	}
	host, port, err := net.SplitHostPort(c.ListenAddr())
	if err != nil {
		return nil
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		return []string{c.ListenAddr()}
	}
	var out []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() || ipn.IP.To4() == nil {
			continue
		}
		out = append(out, net.JoinHostPort(ipn.IP.String(), port))
	}
	if len(out) == 0 {
		out = []string{net.JoinHostPort("127.0.0.1", port)}
	}
	return out
}
