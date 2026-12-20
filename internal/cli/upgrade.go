package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ChatArch/ChatMesh/internal/mesh"
	"github.com/ChatArch/ChatMesh/internal/transfer"
)

// githubReleases is where release builds live unless release_url is set.
const githubReleases = "https://github.com/ChatArch/ChatMesh/releases"

// releasePlatforms are the builds a release carries.
var releasePlatforms = []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"}

func buildName(tag, goos, goarch string) string { return "chatmesh-" + tag + "-" + goos + "-" + goarch }

// buildVersion returns the version in a build name for this platform.
func buildVersion(name, goos, goarch string) (string, bool) {
	suffix := "-" + goos + "-" + goarch
	if !strings.HasPrefix(name, "chatmesh-") || !strings.HasSuffix(name, suffix) {
		return "", false
	}
	v := strings.TrimSuffix(strings.TrimPrefix(name, "chatmesh-"), suffix)
	return v, v != ""
}

// cmdUpgrade replaces this binary with a newer build: one published in the
// network (chatmesh-<version>-<os>-<arch>), or with --from-github a release
// downloaded through the network's download helpers and then published.
func cmdUpgrade(p mesh.Paths, args []string) error {
	fs := flags("upgrade")
	restart := fs.Bool("restart", false, "restart the node on the new binary afterwards")
	fromGH := fs.Bool("from-github", false, "download the release (helpers with internet access fetch it), publish it in the network, then replace this binary")
	all := fs.Bool("all-platforms", false, "with --from-github: download and publish the builds of all four platforms")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("usage: chatmesh upgrade [version] [--restart] | chatmesh upgrade --from-github [version] [--all-platforms] [--restart]")
	}
	if *all && !*fromGH {
		return errors.New("--all-platforms goes with --from-github")
	}
	want := ""
	if len(pos) == 1 {
		want = pos[0]
	}
	var src, label string
	if *fromGH {
		src, label, err = upgradeFromRelease(p, want, *all)
	} else {
		src, label, err = upgradeFromMesh(p, want)
	}
	if err != nil || src == "" {
		return err
	}
	exe, err := selfExe()
	if err != nil {
		return err
	}
	if err := replaceBinary(src, exe); err != nil {
		return err
	}
	fmt.Printf("replaced %s with %s\n", exe, label)
	if *restart {
		return restartNode(p, exe)
	}
	fmt.Println("the running node keeps the old code until it restarts: chatmesh down && chatmesh up -d (or upgrade --restart)")
	return nil
}

func selfExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func replaceBinary(src, exe string) error {
	tmp := exe + ".new"
	if err := copyFile(src, tmp, 0o755); err != nil {
		return fmt.Errorf("cannot write next to %s: %v", exe, err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// upgradeFromMesh picks the requested build, or the newest one above this
// binary's version, from the network's catalog.
func upgradeFromMesh(p mesh.Paths, want string) (string, string, error) {
	raw, err := call(p, ctlReq{Cmd: "ls"}, nil)
	if err != nil {
		return "", "", err
	}
	var cat []transfer.CatalogEntry
	if err := json.Unmarshal(raw, &cat); err != nil {
		return "", "", err
	}
	var pick *transfer.CatalogEntry
	pickV := ""
	for i := range cat { // newest first
		e := &cat[i]
		v, ok := buildVersion(e.Name, runtime.GOOS, runtime.GOARCH)
		if !ok || e.Files != 1 {
			continue
		}
		if want != "" {
			if v == want || tagOf(v) == tagOf(want) {
				pick = e
				break
			}
			continue
		}
		if newerThan(v, Version) && (pick == nil || newerThan(v, pickV)) {
			pick, pickV = e, v
		}
	}
	plat := runtime.GOOS + "-" + runtime.GOARCH
	if pick == nil {
		if want != "" {
			return "", "", fmt.Errorf("no published build chatmesh-%s-%s; publish one with `chatmesh publish chatmesh-%s-%s`, or use --from-github", tagOf(want), plat, tagOf(want), plat)
		}
		return "", "", fmt.Errorf("no published build for %s is newer than this one (%s); see `chatmesh ls`, or use --from-github", plat, Version)
	}
	pr := &printer{tty: isTTY()}
	raw, err = call(p, ctlReq{Cmd: "upgrade-fetch", Query: pick.ID}, pr.event)
	pr.endLine()
	if err != nil {
		return "", "", err
	}
	var uf upgradeFile
	if err := json.Unmarshal(raw, &uf); err != nil || uf.Path == "" {
		return "", "", fmt.Errorf("the node did not say where the build is: %s", raw)
	}
	return uf.Path, pick.Name, nil
}

// releaseURLs returns where SHA256SUMS and the builds are. A release_url is
// a plain directory holding the files and SHA256SUMS (a mirror).
func releaseURLs(base, tag string) (sums string, file func(name string) string) {
	if base = strings.TrimRight(base, "/"); base != "" {
		return base + "/SHA256SUMS", func(name string) string { return base + "/" + name }
	}
	if tag == "" {
		sums = githubReleases + "/latest/download/SHA256SUMS"
	} else {
		sums = githubReleases + "/download/" + tag + "/SHA256SUMS"
	}
	return sums, func(name string) string { return githubReleases + "/download/" + tag + "/" + name }
}

// parseSums reads "hex  name" lines.
func parseSums(r io.Reader) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && len(f[0]) == 64 {
			out[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return out
}

// upgradeFromRelease downloads a release with a cooperative download job
// (so a node without internet access gets it through its helpers), checks it
// against SHA256SUMS, publishes it in the network and returns this platform's
// file.
func upgradeFromRelease(p mesh.Paths, want string, all bool) (string, string, error) {
	cfg, err := mesh.LoadConfig(p)
	if err != nil {
		return "", "", err
	}
	if _, err := call(p, ctlReq{Cmd: "ping"}, nil); err != nil {
		return "", "", err
	}
	tag := tagOf(want)
	sumsURL, _ := releaseURLs(cfg.ReleaseURL, tag)
	dir := filepath.Join(p.Upgrades(), "release-"+time.Now().Format("20060102-150405"))
	sumsPath := filepath.Join(dir, "SHA256SUMS")
	fmt.Printf("reading %s\n", sumsURL)
	if err := runDownload(p, sumsURL, sumsPath, ""); err != nil {
		return "", "", fmt.Errorf("SHA256SUMS: %v", err)
	}
	f, err := os.Open(sumsPath)
	if err != nil {
		return "", "", err
	}
	sums := parseSums(f)
	f.Close()
	if tag == "" {
		for name := range sums {
			if v, ok := buildVersion(name, runtime.GOOS, runtime.GOARCH); ok && (tag == "" || newerThan(v, tag)) {
				tag = tagOf(v)
			}
		}
		if tag == "" {
			return "", "", fmt.Errorf("%s lists no build for %s/%s", sumsURL, runtime.GOOS, runtime.GOARCH)
		}
		if !newerThan(tag, Version) {
			fmt.Printf("this is %s and the newest release is %s: nothing to do\n", Version, tag)
			return "", "", nil
		}
	}
	_, fileURL := releaseURLs(cfg.ReleaseURL, tag)
	plats := []string{runtime.GOOS + "/" + runtime.GOARCH}
	if all {
		plats = releasePlatforms
	}
	own := ""
	for _, pl := range plats {
		goos, goarch, _ := strings.Cut(pl, "/")
		name := buildName(tag, goos, goarch)
		sum, ok := sums[name]
		if !ok {
			if goos == runtime.GOOS && goarch == runtime.GOARCH {
				return "", "", fmt.Errorf("SHA256SUMS of %s has no %s", tag, name)
			}
			fmt.Printf("skipping %s: not in SHA256SUMS\n", name)
			continue
		}
		dst := filepath.Join(dir, name)
		fmt.Printf("downloading %s\n", name)
		if err := runDownload(p, fileURL(name), dst, sum); err != nil {
			return "", "", fmt.Errorf("%s: %v", name, err)
		}
		os.Chmod(dst, 0o755)
		if _, err := call(p, ctlReq{Cmd: "publish", Path: dst}, nil); err != nil {
			return "", "", fmt.Errorf("publishing %s: %v", name, err)
		}
		fmt.Printf("published %s in the network (others: chatmesh upgrade)\n", name)
		if goos == runtime.GOOS && goarch == runtime.GOARCH {
			own = dst
		}
	}
	if own == "" {
		return "", "", errors.New("this platform's build was not downloaded")
	}
	return own, buildName(tag, runtime.GOOS, runtime.GOARCH), nil
}

func runDownload(p mesh.Paths, url, dst, sum string) error {
	pr := &printer{tty: isTTY()}
	_, err := call(p, ctlReq{Cmd: "download", URL: url, Path: dst, SHA256: sum, Seg: 16 << 20, Conns: 4}, pr.event)
	pr.endLine()
	return err
}

// restartNode restarts the running node so it runs exe: through systemd or
// launchd when `chatmesh service` runs it, else down + up -d.
func restartNode(p mesh.Paths, exe string) error {
	raw, err := call(p, ctlReq{Cmd: "status"}, nil)
	if err != nil {
		fmt.Println("no node is running for " + p.Home + "; start it with `chatmesh up -d`")
		return nil
	}
	var st statusView
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	switch st.Managed {
	case "systemd":
		if out, err := exec.Command("systemctl", "--user", "restart", unitName).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl --user restart %s: %v %s", unitName, err, strings.TrimSpace(string(out)))
		}
		return waitRestarted(p, st.Pid)
	case "launchd":
		target := fmt.Sprintf("gui/%d/%s", os.Getuid(), launchdLabel)
		if out, err := exec.Command("launchctl", "kickstart", "-k", target).CombinedOutput(); err != nil {
			return fmt.Errorf("launchctl kickstart -k %s: %v %s", target, err, strings.TrimSpace(string(out)))
		}
		return waitRestarted(p, st.Pid)
	}
	fmt.Printf("stopping the node (pid %d)\n", st.Pid)
	if _, err := call(p, ctlReq{Cmd: "down"}, nil); err != nil {
		return err
	}
	if err := waitExit(st.Pid, 30*time.Second); err != nil {
		return err
	}
	cmd := exec.Command(exe, "up", "-d")
	cmd.Env = append(envWithout(serviceEnv), "CHATMESH_HOME="+p.Home)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("starting the new binary: %v", err)
	}
	return printRunning(p)
}

func waitExit(pid int, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("the old node (pid %d) did not exit within %s", pid, d)
}

func waitRestarted(p mesh.Paths, oldPid int) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := call(p, ctlReq{Cmd: "status"}, nil); err == nil {
			var st statusView
			if json.Unmarshal(raw, &st) == nil && st.Pid != oldPid {
				return printRunning(p)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("the node did not come back within 30s; see `chatmesh service status` and node.log")
}

func printRunning(p mesh.Paths) error {
	raw, err := call(p, ctlReq{Cmd: "status"}, nil)
	if err != nil {
		return err
	}
	var st statusView
	json.Unmarshal(raw, &st)
	fmt.Printf("node %s runs chatmesh %s (pid %d)\n", st.Name, st.Version, st.Pid)
	return nil
}

func envWithout(key string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
