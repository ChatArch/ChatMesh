package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ChatArch/ChatMesh/internal/mesh"
)

func TestSemver(t *testing.T) {
	cases := []struct {
		a, b  string
		newer bool
	}{
		{"v0.2.0", "0.1.0", true},
		{"0.10.0", "v0.9.9", true},
		{"v0.2.0", "v0.2.0-rc1", true},
		{"v0.2.0-rc2", "v0.2.0-rc1", true},
		{"v0.2.0", "dev", true},
		{"v0.2.0", "dev-0123456789ab", true},
		{"v0.1.0", "v0.2.0", false},
		{"v0.2.0", "v0.2.0", false},
		{"v9", "v0.2.0", false}, // not a version: never "newer"
		{"v1.0.0+build5", "v1.0.0", false},
	}
	for _, c := range cases {
		if got := newerThan(c.a, c.b); got != c.newer {
			t.Errorf("newerThan(%q, %q) = %v", c.a, c.b, got)
		}
	}
	if tagOf("0.2.0") != "v0.2.0" || tagOf("v0.2.0") != "v0.2.0" || tagOf("") != "" {
		t.Error("tagOf")
	}
}

func TestBuildNamesAndSums(t *testing.T) {
	if v, ok := buildVersion("chatmesh-v0.2.0-linux-amd64", "linux", "amd64"); !ok || v != "v0.2.0" {
		t.Fatalf("buildVersion: %q %v", v, ok)
	}
	if _, ok := buildVersion("chatmesh-v0.2.0-linux-arm64", "linux", "amd64"); ok {
		t.Fatal("other platform matched")
	}
	sums := parseSums(strings.NewReader(strings.Repeat("a", 64) + "  chatmesh-v0.2.0-linux-amd64\n" +
		strings.Repeat("B", 64) + " *chatmesh-v0.2.0-darwin-arm64\nnot a line\n"))
	if sums["chatmesh-v0.2.0-linux-amd64"] != strings.Repeat("a", 64) || sums["chatmesh-v0.2.0-darwin-arm64"] != strings.Repeat("b", 64) || len(sums) != 2 {
		t.Fatalf("parseSums: %v", sums)
	}
	s, f := releaseURLs("", "")
	if s != githubReleases+"/latest/download/SHA256SUMS" {
		t.Fatal(s)
	}
	s, f = releaseURLs("http://mirror.example/chatmesh/", "v0.2.0")
	if s != "http://mirror.example/chatmesh/SHA256SUMS" || f("x") != "http://mirror.example/chatmesh/x" {
		t.Fatal(s, f("x"))
	}
	_, f = releaseURLs("", "v0.2.0")
	if f("chatmesh-v0.2.0-linux-amd64") != githubReleases+"/download/v0.2.0/chatmesh-v0.2.0-linux-amd64" {
		t.Fatal(f("chatmesh-v0.2.0-linux-amd64"))
	}
}

func TestSystemdUnit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	u := systemdUser{}.render("/opt/chat mesh/chatmesh", filepath.Join(home, ".chatmesh"))
	for _, want := range []string{`ExecStart="/opt/chat mesh/chatmesh" up`, "Restart=on-failure", "Environment=CHATMESH_SERVICE=systemd", "WantedBy=default.target"} {
		if !strings.Contains(u, want) {
			t.Fatalf("unit lacks %q:\n%s", want, u)
		}
	}
	if strings.Contains(u, "CHATMESH_HOME") {
		t.Fatalf("default home written into the unit:\n%s", u)
	}
	u = systemdUser{}.render("/usr/local/bin/chatmesh", "/srv/mesh")
	if !strings.Contains(u, "Environment=CHATMESH_HOME=/srv/mesh") {
		t.Fatalf("custom home missing:\n%s", u)
	}
	p := launchAgent{}.render("/usr/local/bin/chatmesh", "/srv/mesh")
	for _, want := range []string{"<string>io.chatarch.chatmesh</string>", "<key>CHATMESH_HOME</key>", "<string>/srv/mesh</string>", "<string>/srv/mesh/node.log</string>"} {
		if !strings.Contains(p, want) {
			t.Fatalf("plist lacks %q:\n%s", want, p)
		}
	}
}

// TestServiceInstallLinux runs `service install|status|uninstall` against
// fake systemctl and loginctl that record their arguments.
func TestServiceInstallLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd user units are Linux only")
	}
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	os.MkdirAll(bin, 0o755)
	logf := filepath.Join(base, "calls.log")
	script := "#!/bin/sh\necho \"$(basename \"$0\") $*\" >> " + logf + "\ncase \"$*\" in *Linger*) echo Linger=no ;; *is-enabled*) echo enabled ;; *is-active*) echo active ;; esac\n"
	for _, name := range []string{"systemctl", "loginctl"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("USER", "tester")
	p := mesh.Paths{Home: filepath.Join(base, "node")}
	if _, err := mesh.Init(p, "alpha", "127.0.0.1:1", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := cmdService(p, []string{"install"}); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(base, "home", ".config", "systemd", "user", "chatmesh.service")
	b, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "Environment=CHATMESH_HOME="+p.Home) {
		t.Fatalf("unit:\n%s", b)
	}
	if ok, hint := installedServiceFor(p.Home); !ok || !strings.Contains(hint, "systemctl --user start") {
		t.Fatalf("up -d would not see the service: %v %q", ok, hint)
	}
	if ok, _ := installedServiceFor(filepath.Join(base, "other")); ok {
		t.Fatal("service matched another home")
	}
	if err := cmdService(p, []string{"uninstall"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatal("unit file left behind")
	}
	calls, _ := os.ReadFile(logf)
	for _, want := range []string{"systemctl --user daemon-reload", "systemctl --user enable --now chatmesh.service",
		"loginctl show-user tester -p Linger", "systemctl --user disable --now chatmesh.service"} {
		if !strings.Contains(string(calls), want) {
			t.Fatalf("missing call %q in:\n%s", want, calls)
		}
	}
}
