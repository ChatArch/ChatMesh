package cli

import (
	"runtime/debug"
	"strconv"
	"strings"
)

func init() {
	if Version == "dev" {
		Version = buildInfoVersion()
	}
}

// buildInfoVersion names a binary built without -ldflags: `go install
// ...@v0.2.0` records the module version; a source build records the commit.
func buildInfoVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	rev, dirty := "", false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return "dev-" + rev
}

// semver is a parsed MAJOR.MINOR.PATCH[-PRE] version; ok is false for
// anything else ("dev" builds), which sorts below every release.
type semver struct {
	n   [3]int
	pre string
	ok  bool
}

func parseSemver(s string) semver {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	var v semver
	core := s
	if i := strings.IndexByte(s, '-'); i >= 0 {
		core, v.pre = s[:i], s[i+1:]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}
	}
	for i, p := range parts {
		x, err := strconv.Atoi(p)
		if err != nil || x < 0 {
			return semver{}
		}
		v.n[i] = x
	}
	v.ok = true
	return v
}

// cmp orders versions; a release is newer than its pre-releases.
func (a semver) cmp(b semver) int {
	if a.ok != b.ok {
		if a.ok {
			return 1
		}
		return -1
	}
	for i := 0; i < 3; i++ {
		if a.n[i] != b.n[i] {
			if a.n[i] > b.n[i] {
				return 1
			}
			return -1
		}
	}
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1
	case b.pre == "":
		return -1
	case a.pre > b.pre:
		return 1
	}
	return -1
}

// newerThan reports whether version a is newer than b.
func newerThan(a, b string) bool { return parseSemver(a).cmp(parseSemver(b)) > 0 }

// tagOf normalises a version to the release tag form (v0.2.0).
func tagOf(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}
