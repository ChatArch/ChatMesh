package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ChatArch/ChatMesh/internal/mesh"
)

const (
	unitName     = "chatmesh.service"
	launchdLabel = "io.chatarch.chatmesh"
	// serviceEnv is set by the unit / launch agent so the node knows who runs it.
	serviceEnv = "CHATMESH_SERVICE"
)

// cmdService installs, removes or shows the per-user service that starts
// the node at boot (systemd user unit on Linux, launch agent on macOS).
func cmdService(p mesh.Paths, args []string) error {
	pos, err := parse(flags("service"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: chatmesh service install|uninstall|status")
	}
	if _, err := mesh.LoadConfig(p); err != nil && pos[0] == "install" {
		return err
	}
	var sm serviceManager
	switch runtime.GOOS {
	case "linux":
		sm = systemdUser{}
	case "darwin":
		sm = launchAgent{}
	default:
		return fmt.Errorf("chatmesh service is not supported on %s", runtime.GOOS)
	}
	switch pos[0] {
	case "install":
		return serviceInstall(p, sm)
	case "uninstall":
		return sm.uninstall()
	case "status":
		return serviceStatus(p, sm)
	}
	return errors.New("usage: chatmesh service install|uninstall|status")
}

type serviceManager interface {
	path() (string, error)
	render(exe, home string) string
	activate() error
	uninstall() error
	status() []string // lines describing the service state
	startHint() string
}

// homeDir is $HOME (as set; tests rely on it), else the user database.
func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// homeEnv returns the CHATMESH_HOME value the service needs ("" for the default).
func homeEnv(home string) string {
	abs, err := filepath.Abs(home)
	if err != nil {
		abs = home
	}
	if abs == filepath.Join(homeDir(), ".chatmesh") {
		return ""
	}
	return abs
}

func serviceInstall(p mesh.Paths, sm serviceManager) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	file, err := sm.path()
	if err != nil {
		return err
	}
	if raw, err := call(p, ctlReq{Cmd: "status"}, nil); err == nil {
		managed := ""
		if v, ok := statusField(raw, "managed"); ok {
			managed = v
		}
		if managed == "" {
			fmt.Println("stopping the node started with `chatmesh up -d`; the service will run it from now on")
			if err := cmdDown(p, nil); err != nil {
				return err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(file, []byte(sm.render(exe, p.Home)), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote " + file)
	if err := sm.activate(); err != nil {
		return err
	}
	for i := 0; i < 30; i++ { // give the service a moment to come up
		if _, err := call(p, ctlReq{Cmd: "ping"}, nil); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return serviceStatus(p, sm)
}

func serviceStatus(p mesh.Paths, sm serviceManager) error {
	file, err := sm.path()
	if err != nil {
		return err
	}
	if _, err := os.Stat(file); err != nil {
		fmt.Println("service: not installed (" + file + ")")
	} else {
		fmt.Println("service: installed (" + file + ")")
		for _, l := range sm.status() {
			fmt.Println(l)
		}
	}
	if raw, err := call(p, ctlReq{Cmd: "status"}, nil); err == nil {
		pid, _ := statusField(raw, "pid")
		managed, _ := statusField(raw, "managed")
		if managed == "" {
			managed = "started by hand (`chatmesh up`)"
		}
		fmt.Printf("node: running, pid %s, %s\n", pid, managed)
	} else {
		fmt.Println("node: not running for " + p.Home)
	}
	return nil
}

// statusField reads one top-level field of the status JSON as text.
func statusField(raw []byte, key string) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case float64:
		return fmt.Sprintf("%.0f", x), true
	default:
		return fmt.Sprint(x), true
	}
}

// installedServiceFor reports whether a service file exists that runs the
// node in home, and the hint for starting it.
func installedServiceFor(home string) (bool, string) {
	var sm serviceManager
	switch runtime.GOOS {
	case "linux":
		sm = systemdUser{}
	case "darwin":
		sm = launchAgent{}
	default:
		return false, ""
	}
	file, err := sm.path()
	if err != nil {
		return false, ""
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return false, ""
	}
	want := homeEnv(home)
	got := ""
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if v, ok := strings.CutPrefix(l, "Environment=CHATMESH_HOME="); ok {
			got = strings.Trim(v, `"`)
		}
		if strings.Contains(l, "<key>CHATMESH_HOME</key>") && sc.Scan() {
			got = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(sc.Text()), "<string>"), "</string>")
		}
	}
	return got == want, sm.startHint()
}

func runQuiet(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func runLoud(name string, args ...string) error {
	out, err := runQuiet(name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %v %s", name, strings.Join(args, " "), err, out)
	}
	return nil
}

// ---- systemd (Linux) ----

type systemdUser struct{}

func (systemdUser) path() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(base, "systemd", "user", unitName), nil
}

func systemdQuote(s string) string {
	if strings.ContainsAny(s, " \t\"\\") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return s
}

func (systemdUser) render(exe, home string) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=ChatMesh node\nWants=network-online.target\nAfter=network-online.target\n\n[Service]\n")
	fmt.Fprintf(&b, "ExecStart=%s up\n", systemdQuote(exe))
	b.WriteString("Restart=on-failure\nRestartSec=5\n")
	b.WriteString("Environment=" + serviceEnv + "=systemd\n")
	if h := homeEnv(home); h != "" {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote("CHATMESH_HOME="+h))
	}
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

func (systemdUser) activate() error {
	if err := runLoud("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := runLoud("systemctl", "--user", "enable", "--now", unitName); err != nil {
		return err
	}
	if l := lingerState(); l != "yes" {
		fmt.Printf("note: lingering is off for %s, so the node starts only once you log in; to start it at boot run: sudo loginctl enable-linger %s\n", userName(), userName())
	}
	return nil
}

func (systemdUser) uninstall() error {
	file, _ := systemdUser{}.path()
	runQuiet("systemctl", "--user", "disable", "--now", unitName)
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		return err
	}
	runQuiet("systemctl", "--user", "daemon-reload")
	fmt.Println("removed " + file + " (the node was stopped)")
	return nil
}

func (systemdUser) status() []string {
	en, _ := runQuiet("systemctl", "--user", "is-enabled", unitName)
	ac, _ := runQuiet("systemctl", "--user", "is-active", unitName)
	return []string{"enabled: " + en, "active: " + ac, "linger: " + lingerState()}
}

func (systemdUser) startHint() string { return "systemctl --user start " + unitName }

func userName() string {
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return "$USER"
}

func lingerState() string {
	out, err := runQuiet("loginctl", "show-user", userName(), "-p", "Linger")
	if err != nil {
		return "unknown"
	}
	return strings.TrimPrefix(out, "Linger=")
}

// ---- launchd (macOS) ----

type launchAgent struct{}

func (launchAgent) path() (string, error) {
	return filepath.Join(homeDir(), "Library", "LaunchAgents", launchdLabel+".plist"), nil
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func (launchAgent) render(exe, home string) string {
	abs, _ := filepath.Abs(home)
	var env strings.Builder
	env.WriteString("\t\t<key>" + serviceEnv + "</key>\n\t\t<string>launchd</string>\n")
	if h := homeEnv(home); h != "" {
		env.WriteString("\t\t<key>CHATMESH_HOME</key>\n\t\t<string>" + xmlEscape(h) + "</string>\n")
	}
	logf := xmlEscape(filepath.Join(abs, "node.log"))
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + launchdLabel + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + xmlEscape(exe) + `</string>
		<string>up</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
` + env.String() + `	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>StandardOutPath</key>
	<string>` + logf + `</string>
	<key>StandardErrorPath</key>
	<string>` + logf + `</string>
</dict>
</plist>
`
}

func launchTarget() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (launchAgent) activate() error {
	file, _ := launchAgent{}.path()
	runQuiet("launchctl", "bootout", launchTarget()+"/"+launchdLabel) // reload if it was loaded
	return runLoud("launchctl", "bootstrap", launchTarget(), file)
}

func (launchAgent) uninstall() error {
	file, _ := launchAgent{}.path()
	runQuiet("launchctl", "bootout", launchTarget()+"/"+launchdLabel)
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		return err
	}
	fmt.Println("removed " + file + " (the node was stopped)")
	return nil
}

func (launchAgent) status() []string {
	if _, err := runQuiet("launchctl", "print", launchTarget()+"/"+launchdLabel); err != nil {
		return []string{"loaded: no"}
	}
	return []string{"loaded: yes"}
}

func (launchAgent) startHint() string {
	return "launchctl kickstart " + launchTarget() + "/" + launchdLabel
}
