package mesh

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Addr is an address a member advertises, with the network it belongs to on
// that member and the link speed of that network there (Mb/s, 0 = unknown).
// Older state files hold plain strings; they decode with CIDR "" and speed 0.
type Addr struct {
	Addr  string `json:"addr"`
	CIDR  string `json:"cidr,omitempty"`
	Speed int    `json:"speed,omitempty"`
}

// UnmarshalJSON accepts both {"addr":...} and the plain string of 0.1.0.
func (a *Addr) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*a = Addr{Addr: s}
		return nil
	}
	type plain Addr
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*a = Addr(p)
	return nil
}

// Host is the IP (or host name) part of the address.
func (a Addr) Host() string {
	h, _, err := net.SplitHostPort(a.Addr)
	if err != nil {
		return a.Addr
	}
	return h
}

// AddrStrings returns the bare host:port strings.
func AddrStrings(as []Addr) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.Addr)
	}
	return out
}

// PlainAddrs wraps host:port strings without network information.
func PlainAddrs(ss []string) []Addr {
	out := make([]Addr, 0, len(ss))
	for _, s := range ss {
		out = append(out, Addr{Addr: s})
	}
	return out
}

// LocalNet is one IPv4 network this machine is attached to.
type LocalNet struct {
	Net   *net.IPNet
	Iface string
	Speed int // Mb/s, 0 = unknown
}

// TestSpeedEnv fakes link speeds in tests: "127.0.0.0/8=1000,127.1.0.0/16=10000".
// Each entry sets the speed of a local network with that exact CIDR, or adds
// it as a local network when there is none.
const TestSpeedEnv = "CHATMESH_TEST_IFSPEED"

var localCache struct {
	mu   sync.Mutex
	at   time.Time
	nets []LocalNet
}

// LocalNets lists this machine's IPv4 networks with link speeds. The result
// is cached for a few seconds.
func LocalNets() []LocalNet {
	localCache.mu.Lock()
	defer localCache.mu.Unlock()
	if localCache.nets != nil && time.Since(localCache.at) < 10*time.Second {
		return localCache.nets
	}
	nets := scanLocalNets()
	nets = applySpeedOverrides(nets, os.Getenv(TestSpeedEnv))
	localCache.nets, localCache.at = nets, time.Now()
	return nets
}

func scanLocalNets() []LocalNet {
	var out []LocalNet
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		speed := linkSpeed(ifc.Name)
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			n := &net.IPNet{IP: ipn.IP.Mask(ipn.Mask).To4(), Mask: ipn.Mask}
			out = append(out, LocalNet{Net: n, Iface: ifc.Name, Speed: speed})
		}
	}
	return out
}

// linkSpeed reads the negotiated speed of an interface (Linux only; bonds
// and bridges report through the same file).
func linkSpeed(iface string) int {
	if runtime.GOOS != "linux" {
		return 0
	}
	b, err := os.ReadFile("/sys/class/net/" + iface + "/speed")
	if err != nil {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func applySpeedOverrides(nets []LocalNet, spec string) []LocalNet {
	if strings.TrimSpace(spec) == "" {
		return nets
	}
	out := append([]LocalNet(nil), nets...)
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			continue
		}
		_, n, err := net.ParseCIDR(strings.TrimSpace(k))
		if err != nil {
			continue
		}
		speed, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			continue
		}
		found := false
		for i := range out {
			if out[i].Net.String() == n.String() {
				out[i].Speed, found = speed, true
			}
		}
		if !found {
			out = append(out, LocalNet{Net: n, Iface: "test", Speed: speed})
		}
	}
	return out
}

// lookupNet returns the most specific local network containing ip.
func lookupNet(nets []LocalNet, ip net.IP) *LocalNet {
	var best *LocalNet
	bestOnes := -1
	for i := range nets {
		if !nets[i].Net.Contains(ip) {
			continue
		}
		if ones, _ := nets[i].Net.Mask.Size(); ones > bestOnes {
			best, bestOnes = &nets[i], ones
		}
	}
	return best
}

// describe adds network and speed to an address this node advertises.
func describe(nets []LocalNet, addr string) Addr {
	a := Addr{Addr: addr}
	ip := net.ParseIP(a.Host())
	if ip == nil {
		return a
	}
	if ln := lookupNet(nets, ip); ln != nil {
		a.CIDR, a.Speed = ln.Net.String(), ln.Speed
	}
	return a
}

// PathClass orders paths to a member: a lower Pref (index in the prefer
// list) wins, then a lower Tier (1 = same network as one of ours, 2 = routed),
// then a higher Speed.
type PathClass struct {
	Pref  int
	Tier  int
	Speed int
}

const noPref = 1 << 16

// Rank packs the class into one number; smaller is better.
func (p PathClass) Rank() int64 {
	sp := p.Speed
	if sp < 0 {
		sp = 0
	}
	if sp > math.MaxInt32 {
		sp = math.MaxInt32
	}
	return int64(p.Pref)<<40 | int64(p.Tier)<<32 | int64(math.MaxInt32-sp)
}

// combineSpeed is min(ours, theirs), ignoring a side that does not know.
func combineSpeed(local, remote int) int {
	switch {
	case local > 0 && remote > 0:
		return min(local, remote)
	case local > 0:
		return local
	default:
		return max(remote, 0)
	}
}

// ParsePrefer parses the prefer list of the configuration.
func ParsePrefer(list []string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, s := range list {
		_, n, err := net.ParseCIDR(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("prefer: %q is not a CIDR (like 192.0.2.0/24)", s)
		}
		out = append(out, n)
	}
	return out, nil
}

// classify scores the path to ip; advSpeed is what the member advertised.
func classify(ip net.IP, advSpeed int, local []LocalNet, prefer []*net.IPNet) PathClass {
	c := PathClass{Pref: noPref, Tier: 2}
	if ip == nil {
		return c
	}
	for i, p := range prefer {
		if p.Contains(ip) {
			c.Pref = i
			break
		}
	}
	if ln := lookupNet(local, ip); ln != nil {
		c.Tier = 1
		c.Speed = combineSpeed(ln.Speed, advSpeed)
	}
	return c
}

// rankedAddr is one candidate address with its score.
type rankedAddr struct {
	Addr
	class  PathClass
	rtt    time.Duration // last TCP connect time, 0 = unknown
	failed bool          // failed recently: tried after the others
}

// rankAddrs sorts a member's addresses for dialing: prefer list, then same
// network by speed, then routed; equal classes by measured connect time.
// Addresses that failed recently go last (they are retried periodically).
func rankAddrs(addrs []Addr, local []LocalNet, prefer []*net.IPNet, rtt map[string]time.Duration, failed map[string]bool) []rankedAddr {
	out := make([]rankedAddr, 0, len(addrs))
	for _, a := range addrs {
		r := rankedAddr{Addr: a, class: classify(net.ParseIP(a.Host()), a.Speed, local, prefer)}
		r.rtt = rtt[a.Addr]
		r.failed = failed[a.Addr]
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.failed != b.failed {
			return !a.failed
		}
		if ra, rb := a.class.Rank(), b.class.Rank(); ra != rb {
			return ra < rb
		}
		if (a.rtt > 0) != (b.rtt > 0) {
			return a.rtt > 0
		}
		return a.rtt < b.rtt
	})
	return out
}
