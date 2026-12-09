package addons

// Downloaded add-on programs. Companion and Companion Satellite are not in
// the image: when one of them is enabled, the root helper downloads the
// release pinned below for this CPU, checks its SHA-256, unpacks it into a
// root-owned directory under the helper's add-on dir
// (BaseDir/<name>/<version>) and points BaseDir/<name>/current at it. The
// unit roomnode renders runs the program from "current", so a new pin is
// installed on the next Apply and swapped in with a restart.
//
// The pins live in code, not in settings: the helper only ever fetches these
// exact files, whatever roomnoded asks for.

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Asset is one downloadable archive.
type Asset struct {
	URL    string
	SHA256 string
	Size   int64
	// Unverified: a Bitfocus channel build, which has no published
	// checksum (see channels.go). A pinned asset always has SHA256.
	Unverified bool
}

// Release is a pinned upstream release of a downloaded add-on.
type Release struct {
	Name    string // add-on name; also the directory under BaseDir
	Title   string // shown in status, e.g. "Companion"
	Product string // Bitfocus's product name, for its stable and beta builds
	Version string
	Unit    string           // restarted when an install finishes, if its unit file exists
	Assets  map[string]Asset // by GOARCH
	// Check names files that must exist (relative to the version dir) for
	// the install to count as complete, e.g. the node binary and main script.
	Check []string
	// layout turns the unpacked archive (raw, the archive's top directory)
	// into the install tree at out. nil: raw is the install tree.
	layout func(raw, out string, lim *unpackLimits) error
}

// Releases are the pinned downloads, by add-on name.
//
// Companion 5.1.4 and Companion Satellite 3.9.0 are the current stable builds
// listed by https://api.bitfocus.io/v1/product/<product>/packages?branch=stable
// (checked 2026-12-08). Bitfocus publishes no checksums (their GitHub releases
// carry no assets), so the SHA-256 values and sizes below were computed from
// the files downloaded on 2026-12-08.
var Releases = map[string]*Release{
	"companion": {
		Name: "companion", Title: "Companion", Product: "companion", Version: "5.1.4", Unit: CompanionUnit,
		Assets: map[string]Asset{
			"amd64": {
				URL:    "https://cf-pub.bitfocus.io/companion/companion/companion-linux-x64-5.1.4-10065-stable-6b1f1ee943.tar.gz",
				SHA256: "7623b9e62fab335d1a2c98b73332ba426bff5a4284276e75fa35a01e71d496b1",
				Size:   395665361,
			},
			"arm64": {
				URL:    "https://cf-pub.bitfocus.io/companion/companion/companion-linux-arm64-5.1.4-10065-stable-6b1f1ee943.tar.gz",
				SHA256: "3f90168958fa57c8afea2caa234f46737890c64855feca1dbd80a94523c9a65c",
				Size:   394454652,
			},
		},
		Check: []string{companionNode, companionMain},
	},
	"satellite": {
		Name: "satellite", Title: "Companion Satellite", Product: "companion-satellite", Version: "3.9.0", Unit: SatelliteUnit,
		Assets: map[string]Asset{
			"amd64": {
				URL:    "https://cf-pub.bitfocus.io/companion/companion-satellite/companion-satellite-x64-817-a055972.tar.gz",
				SHA256: "312981e1eb123f77dba54d57251a38d5ab756a2754be822b3a1240d34e23a9dc",
				Size:   269743098,
			},
			"arm64": {
				URL:    "https://cf-pub.bitfocus.io/companion/companion-satellite/companion-satellite-arm64-817-a055972.tar.gz",
				SHA256: "8678a753cc9333fa76e7c4f26eceecb227450db8ec36753a5215b3470db74c17",
				Size:   269625781,
			},
		},
		Check:  []string{satelliteNode, satelliteMain},
		layout: satelliteLayout,
	},
}

// Paths inside an install, relative to BaseDir/<name>/current.
const (
	companionNode = "resources/node-runtimes/main/bin/node"
	companionMain = "resources/main.js"
	satelliteNode = "node-runtimes/node26/bin/node" // satellite wants node 24+; the build bundles 22 and 26
	satelliteMain = "satellite/dist/main.js"
)

// Limits on a download and what it unpacks to.
const (
	maxReleaseDownload = 1 << 30 // 1 GiB
	maxUnpackedBytes   = 3 << 30 // 3 GiB
	maxUnpackedFiles   = 50000
)

// Install states.
const (
	InstallNone        = "not-installed"
	InstallChecking    = "checking" // looking up a Bitfocus build
	InstallDownloading = "downloading"
	InstallUnpacking   = "unpacking"
	InstallDone        = "installed"
	InstallFailed      = "error"
)

// InstallStatus reports a downloaded add-on's install.
type InstallStatus struct {
	State   string `json:"state"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"` // the version wanted (being installed)
	Channel string `json:"channel,omitempty"` // its channel; "" recommended
	// Installed is the version "current" points at, if any.
	Installed string `json:"installed,omitempty"`
	Done      int64  `json:"done,omitempty"`  // bytes downloaded
	Total     int64  `json:"total,omitempty"` // bytes expected
	Error     string `json:"error,omitempty"`
}

// Percent is how much of the download is done, 0-100.
func (s InstallStatus) Percent() int {
	if s.Total <= 0 {
		return 0
	}
	p := int(s.Done * 100 / s.Total)
	return min(max(p, 0), 100)
}

// Summary is a one-line description for the dashboard.
func (s InstallStatus) Summary() string {
	switch s.State {
	case InstallChecking:
		return fmt.Sprintf("Looking up the %s build from Bitfocus…", s.Title)
	case InstallDownloading:
		return fmt.Sprintf("Downloading %s %s: %d%%", s.Title, s.Version, s.Percent())
	case InstallUnpacking:
		return fmt.Sprintf("Unpacking %s %s…", s.Title, s.Version)
	case InstallDone:
		return fmt.Sprintf("%s %s installed", s.Title, s.Installed)
	case InstallFailed:
		return fmt.Sprintf("Couldn't install %s %s: %s", s.Title, s.Version, s.Error)
	}
	return fmt.Sprintf("%s isn't installed yet", s.Title)
}

// Installer installs a downloaded add-on.
type Installer interface {
	// Install makes sure the build w asks for (by default the pinned
	// release) of name is installed. It returns at once; a lookup and
	// download run in the background (see InstallStatus) and restart the
	// add-on's unit when they finish.
	Install(ctx context.Context, name string, w Want) error
	// InstallStatus reports the install of name.
	InstallStatus(ctx context.Context, name string) (InstallStatus, error)
}

// Fetcher downloads a URL into w.
type Fetcher func(ctx context.Context, url string, w io.Writer) error

func httpFetch(ctx context.Context, u string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "roomnode")
	resp, err := (&http.Client{Timeout: 2 * time.Hour}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, maxReleaseDownload+1))
	if err == nil && n > maxReleaseDownload {
		err = fmt.Errorf("download is larger than %d bytes", maxReleaseDownload)
	}
	return err
}

// LocalInstaller installs releases into BaseDir directly. The root helper
// uses one; so does roomnoded when it runs without the helper.
type LocalInstaller struct {
	BaseDir  string
	UnitDir  string
	Services ServiceManager
	Fetch    Fetcher // nil: HTTPS GET
	GOARCH   string  // "": runtime.GOARCH
	Releases map[string]*Release
	Log      interface{ Warn(string, ...any) }

	mu   sync.Mutex
	jobs map[string]*installJob
}

type installJob struct {
	want    Want
	st      InstallStatus
	running bool
}

// installedInfo is BaseDir/<name>/install.json: which channel the installed
// build came from, so the newest-in-channel choice knows whether to keep it.
type installedInfo struct {
	Version string `json:"version"`
	Channel string `json:"channel"`
}

const installedInfoFile = "install.json"

func (l *LocalInstaller) installedInfo(r *Release) installedInfo {
	b, err := os.ReadFile(filepath.Join(l.BaseDir, r.Name, installedInfoFile))
	var in installedInfo
	if err == nil {
		_ = json.Unmarshal(b, &in)
	}
	return in
}

func archOr(a string) string {
	if a == "" {
		return runtime.GOARCH
	}
	return a
}

func (l *LocalInstaller) release(name string) (*Release, Asset, error) {
	rels := l.Releases
	if rels == nil {
		rels = Releases
	}
	r, ok := rels[name]
	if !ok {
		return nil, Asset{}, fmt.Errorf("%q is not a downloaded add-on", name)
	}
	arch := archOr(l.GOARCH)
	a, ok := r.Assets[arch]
	if !ok {
		return nil, Asset{}, fmt.Errorf("%s has no download for %s", r.Title, arch)
	}
	return r, a, nil
}

// installed returns the version "current" points at, if that install is complete.
func (l *LocalInstaller) installed(r *Release) string {
	dir := filepath.Join(l.BaseDir, r.Name)
	target, err := os.Readlink(filepath.Join(dir, "current"))
	if err != nil || strings.ContainsAny(target, "/\\") {
		return ""
	}
	for _, c := range r.Check {
		if _, err := os.Stat(filepath.Join(dir, target, c)); err != nil {
			return ""
		}
	}
	return target
}

// Install implements Installer.
func (l *LocalInstaller) Install(_ context.Context, name string, w Want) error {
	if err := w.Check(); err != nil {
		return err
	}
	r, a, err := l.release(name)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.jobs == nil {
		l.jobs = map[string]*installJob{}
	}
	if j := l.jobs[name]; j != nil && j.running {
		if j.want == w {
			return nil
		}
		return fmt.Errorf("%s is still installing %s; try again when it's done", r.Title, j.st.Version)
	}
	installed := l.installed(r)
	if w.Channel == ChannelRecommended {
		if installed == r.Version {
			l.jobs[name] = &installJob{want: w, st: InstallStatus{State: InstallDone, Title: r.Title, Version: r.Version, Installed: r.Version}}
			return nil
		}
		j := &installJob{want: w, running: true,
			st: InstallStatus{State: InstallDownloading, Title: r.Title, Version: r.Version, Installed: installed, Total: a.Size}}
		l.jobs[name] = j
		go l.run(r, a, j)
		return nil
	}
	// A Bitfocus build. Picked one already in: nothing to do, no lookup.
	info := l.installedInfo(r)
	fromChannel := installed != "" && info.Version == installed && info.Channel == w.Channel
	if fromChannel && (w.Version == installed || (w.Version == "" && !w.Upgrade)) {
		l.jobs[name] = &installJob{want: w, st: InstallStatus{State: InstallDone, Title: r.Title, Version: installed, Channel: w.Channel, Installed: installed}}
		return nil
	}
	j := &installJob{want: w, running: true,
		st: InstallStatus{State: InstallChecking, Title: r.Title, Version: w.Version, Channel: w.Channel, Installed: installed}}
	l.jobs[name] = j
	go l.runChannel(r, j, installed)
	return nil
}

// runChannel looks up the Bitfocus build j wants and installs it.
func (l *LocalInstaller) runChannel(r *Release, j *installJob, installed string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	list, err := listBuilds(ctx, l.Fetch, r.Product, j.want.Channel, archOr(l.GOARCH))
	cancel()
	var b Build
	if err == nil {
		b, err = resolve(list, j.want)
	}
	if err == nil {
		err = checkBuildURL(b.URL) // listBuilds already did; never download elsewhere
	}
	if err != nil {
		if l.Log != nil {
			l.Log.Warn("addon build lookup failed", "addon", r.Name, "channel", j.want.Channel, "err", err)
		}
		l.mu.Lock()
		j.running = false
		j.st.State, j.st.Error = InstallFailed, err.Error()
		l.mu.Unlock()
		return
	}
	if b.Version == installed {
		// Already installed (say, from another channel): just note it.
		err := l.writeInstalledInfo(r, installedInfo{Version: b.Version, Channel: j.want.Channel})
		l.mu.Lock()
		j.running = false
		j.st = InstallStatus{State: InstallDone, Title: r.Title, Version: b.Version, Channel: j.want.Channel, Installed: b.Version}
		if err != nil {
			j.st.State, j.st.Error = InstallFailed, err.Error()
		}
		l.mu.Unlock()
		return
	}
	rc := *r
	rc.Version = b.Version
	l.mu.Lock()
	j.st.State, j.st.Version = InstallDownloading, b.Version
	l.mu.Unlock()
	l.run(&rc, Asset{URL: b.URL, Unverified: true}, j)
}

func (l *LocalInstaller) writeInstalledInfo(r *Release, in installedInfo) error {
	b, _ := json.Marshal(in)
	p := filepath.Join(l.BaseDir, r.Name, installedInfoFile)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// InstallStatus implements Installer.
func (l *LocalInstaller) InstallStatus(_ context.Context, name string) (InstallStatus, error) {
	r, _, err := l.release(name)
	if err != nil {
		return InstallStatus{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if j := l.jobs[name]; j != nil {
		return j.st, nil
	}
	st := InstallStatus{State: InstallNone, Title: r.Title, Version: r.Version, Installed: l.installed(r)}
	if st.Installed != "" {
		st.State, st.Version = InstallDone, st.Installed
		if in := l.installedInfo(r); in.Version == st.Installed {
			st.Channel = in.Channel
		}
	}
	return st, nil
}

// Wait blocks until no install is running (for tests).
func (l *LocalInstaller) Wait() {
	for {
		l.mu.Lock()
		busy := false
		for _, j := range l.jobs {
			busy = busy || j.running
		}
		l.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (l *LocalInstaller) run(r *Release, a Asset, j *installJob) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	defer cancel()
	err := l.install(ctx, r, a, j)
	if err != nil && l.Log != nil {
		l.Log.Warn("addon install failed", "addon", r.Name, "version", r.Version, "err", err)
	}
	// Start (or restart) the add-on if it is enabled, i.e. its unit is there.
	if err == nil && l.Services != nil && r.Unit != "" {
		if _, serr := os.Stat(filepath.Join(l.UnitDir, r.Unit)); serr == nil {
			if rerr := l.Services.Restart(ctx, r.Unit); rerr != nil && l.Log != nil {
				l.Log.Warn("addon restart after install", "unit", r.Unit, "err", rerr)
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	j.running = false
	if err != nil {
		j.st.State, j.st.Error = InstallFailed, err.Error()
		return
	}
	j.st = InstallStatus{State: InstallDone, Title: r.Title, Version: r.Version, Channel: j.want.Channel, Installed: r.Version}
}

// progressWriter counts bytes into the job's status.
type progressWriter struct {
	l *LocalInstaller
	j *installJob
}

func (p progressWriter) Write(b []byte) (int, error) {
	p.l.mu.Lock()
	p.j.st.Done += int64(len(b))
	p.l.mu.Unlock()
	return len(b), nil
}

func (l *LocalInstaller) install(ctx context.Context, r *Release, a Asset, j *installJob) error {
	dir := filepath.Join(l.BaseDir, r.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	// Leftovers of an interrupted install.
	for _, p := range []string{".download", ".stage"} {
		if err := os.RemoveAll(filepath.Join(dir, p)); err != nil {
			return err
		}
	}
	dl := filepath.Join(dir, ".download")
	f, err := os.OpenFile(dl, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(dl)
	defer f.Close()

	fetch := l.Fetch
	if fetch == nil {
		fetch = httpFetch
	}
	h := sha256.New()
	cw := &countWriter{max: maxReleaseDownload}
	if err := fetch(ctx, a.URL, io.MultiWriter(f, h, cw, progressWriter{l, j})); err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if a.Size > 0 && cw.n != a.Size {
		return fmt.Errorf("download is %d bytes, expected %d", cw.n, a.Size)
	}
	switch sum := hex.EncodeToString(h.Sum(nil)); {
	case a.Unverified:
		// A Bitfocus channel build: no checksum to check (see channels.go).
	case a.SHA256 == "":
		return errors.New("the download has no checksum to check")
	case sum != a.SHA256:
		return fmt.Errorf("download checksum is %s, expected %s", sum, a.SHA256)
	}
	l.mu.Lock()
	j.st.State = InstallUnpacking
	l.mu.Unlock()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	stage := filepath.Join(dir, ".stage")
	if err := os.Mkdir(stage, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	lim := &unpackLimits{bytes: maxUnpackedBytes, files: maxUnpackedFiles}
	raw := filepath.Join(stage, "raw")
	if err := os.Mkdir(raw, 0o755); err != nil {
		return err
	}
	if err := unpackTarGz(ctx, bufio.NewReader(f), raw, 1, lim); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	tree := raw
	if r.layout != nil {
		tree = filepath.Join(stage, "out")
		if err := os.Mkdir(tree, 0o755); err != nil {
			return err
		}
		if err := r.layout(raw, tree, lim); err != nil {
			return fmt.Errorf("unpack: %w", err)
		}
	}
	for _, c := range r.Check {
		// Stat follows links such as node-runtimes/main, which stay in the tree.
		if fi, err := os.Stat(filepath.Join(tree, c)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("the download has no %s", c)
		}
	}

	final := filepath.Join(dir, r.Version)
	if err := os.RemoveAll(final); err != nil {
		return err
	}
	if err := os.Rename(tree, final); err != nil {
		return err
	}
	// Point "current" at it atomically.
	tmp := filepath.Join(dir, ".current")
	os.Remove(tmp)
	if err := os.Symlink(r.Version, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "current")); err != nil {
		return err
	}
	if err := l.writeInstalledInfo(r, installedInfo{Version: r.Version, Channel: j.want.Channel}); err != nil {
		return err
	}
	// Drop other versions (only version-named dirs: an older roomnode kept
	// Companion's own data in BaseDir/companion/data).
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if n := e.Name(); e.IsDir() && n != r.Version && buildVersionRe.MatchString(n) {
			_ = os.RemoveAll(filepath.Join(dir, n))
		}
	}
	return nil
}

type countWriter struct{ n, max int64 }

func (c *countWriter) Write(b []byte) (int, error) {
	c.n += int64(len(b))
	if c.n > c.max {
		return 0, fmt.Errorf("download is larger than %d bytes", c.max)
	}
	return len(b), nil
}

// ---- bounded unpacking ----

// unpackLimits are shared by every step of one install.
type unpackLimits struct {
	bytes int64
	files int
}

func (l *unpackLimits) file(size int64) error {
	l.files--
	l.bytes -= size
	if l.files < 0 {
		return errors.New("too many files")
	}
	if l.bytes < 0 {
		return errors.New("unpacks to too much data")
	}
	return nil
}

// cleanRel validates an archive member name and strips strip leading
// components. It returns "" for a name that strips to nothing.
func cleanRel(name string, strip int) (string, error) {
	if strings.ContainsRune(name, 0) || strings.Contains(name, "\\") {
		return "", fmt.Errorf("bad name %q", name)
	}
	name = strings.TrimPrefix(name, "./")
	if path.IsAbs(name) {
		return "", fmt.Errorf("absolute path %q", name)
	}
	parts := strings.Split(strings.Trim(name, "/"), "/")
	for _, p := range parts {
		if p == ".." {
			return "", fmt.Errorf("path %q leaves the archive", name)
		}
	}
	if len(parts) <= strip {
		return "", nil
	}
	rel := path.Clean(strings.Join(parts[strip:], "/"))
	if rel == "." || rel == "" {
		return "", nil
	}
	return rel, nil
}

// noLinkParents refuses rel if any directory on the way from root to it is a
// symlink, so a member can't be written through a link planted earlier.
func noLinkParents(root, rel string) error {
	cur := root
	parts := strings.Split(rel, "/")
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%q goes through a link or file", rel)
		}
	}
	return nil
}

// linkInside checks that a symlink at rel pointing to target stays in the tree.
func linkInside(rel, target string) error {
	if target == "" || path.IsAbs(target) || strings.ContainsRune(target, 0) {
		return fmt.Errorf("link %q -> %q leaves the archive", rel, target)
	}
	if res := path.Join(path.Dir(rel), target); res == ".." || strings.HasPrefix(res, "../") {
		return fmt.Errorf("link %q -> %q leaves the archive", rel, target)
	}
	return nil
}

func fileMode(m int64) fs.FileMode {
	if m&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// writeMember creates dst/rel from r (at most size bytes). It never follows
// a symlink, drops setuid/setgid bits and owners, and counts against lim.
func writeMember(dst, rel string, r io.Reader, size int64, mode fs.FileMode, lim *unpackLimits) error {
	if err := lim.file(size); err != nil {
		return err
	}
	if err := noLinkParents(dst, rel); err != nil {
		return err
	}
	p := filepath.Join(dst, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(p); err == nil {
		if fi.IsDir() {
			return fmt.Errorf("%q is both a directory and a file", rel)
		}
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("%q is %d bytes, expected %d", rel, n, size)
	}
	if err != nil {
		return err
	}
	return os.Chmod(p, mode) // the umask may have taken bits off
}

func writeLink(dst, rel, target string, lim *unpackLimits) error {
	if err := lim.file(0); err != nil {
		return err
	}
	if err := linkInside(rel, target); err != nil {
		return err
	}
	if err := noLinkParents(dst, rel); err != nil {
		return err
	}
	p := filepath.Join(dst, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(p); err == nil {
		if fi.IsDir() {
			return fmt.Errorf("%q is both a directory and a link", rel)
		}
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	return os.Symlink(target, p)
}

// unpackTarGz unpacks a gzip'd tar into dst, which must exist. Only regular
// files, directories and symlinks that stay inside dst are allowed; device
// nodes, hard links and anything outside dst make it fail.
func unpackTarGz(ctx context.Context, r io.Reader, dst string, strip int, lim *unpackLimits) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("not a gzip archive: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := cleanRel(h.Name, strip)
		if err != nil {
			return err
		}
		if rel == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := lim.file(0); err != nil {
				return err
			}
			if err := noLinkParents(dst, rel+"/x"); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Join(dst, filepath.FromSlash(rel)), 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if h.Size < 0 {
				return fmt.Errorf("bad size for %q", rel)
			}
			if err := writeMember(dst, rel, tr, h.Size, fileMode(h.Mode), lim); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := writeLink(dst, rel, h.Linkname, lim); err != nil {
				return err
			}
		case tar.TypeXGlobalHeader:
		default:
			return fmt.Errorf("%q: unsupported archive entry type %q", rel, h.Typeflag)
		}
	}
}

// ---- Satellite ----

// satelliteLayout lays a Companion Satellite desktop build out the way
// Bitfocus's own headless installer (pi-image/update.sh) does: the app
// unpacked from resources/app.asar as satellite/, with webui/dist, modules,
// assets and node-runtimes beside it. The Electron binary isn't used.
func satelliteLayout(raw, out string, lim *unpackLimits) error {
	res := filepath.Join(raw, "resources")
	if err := unpackAsar(filepath.Join(res, "app.asar"), filepath.Join(res, "app.asar.unpacked"), filepath.Join(out, "satellite"), lim); err != nil {
		return err
	}
	moves := []struct{ from, to string }{
		{"webui", "webui/dist"},
		{"node-runtimes", "node-runtimes"},
		{"assets", "assets"},
		{"modules", "modules"},
	}
	for _, m := range moves {
		src := filepath.Join(res, m.from)
		fi, err := os.Lstat(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("resources/%s is not a directory", m.from)
		}
		dst := filepath.Join(out, filepath.FromSlash(m.to))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
	}
	return nil
}

// asarEntry is a node of an asar archive's header.
type asarEntry struct {
	Files      map[string]*asarEntry `json:"files"`
	Size       *int64                `json:"size"`
	Offset     string                `json:"offset"`
	Unpacked   bool                  `json:"unpacked"`
	Executable bool                  `json:"executable"`
	Link       *string               `json:"link"`
}

const maxAsarHeader = 64 << 20

// unpackAsar extracts an Electron asar archive into dst (created), taking
// files marked "unpacked" from unpackedDir, with the same rules as tar.
func unpackAsar(archive, unpackedDir, dst string, lim *unpackLimits) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	// Header: uint32 4, uint32 header pickle size, then the pickle: uint32
	// payload size, uint32 JSON length, JSON. Data starts after the pickle.
	var hdr [16]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return fmt.Errorf("asar: %w", err)
	}
	pickle := int64(binary.LittleEndian.Uint32(hdr[4:8]))
	jsonLen := int64(binary.LittleEndian.Uint32(hdr[12:16]))
	if binary.LittleEndian.Uint32(hdr[0:4]) != 4 || jsonLen > maxAsarHeader || jsonLen+8 > pickle || 8+pickle > fi.Size() {
		return errors.New("asar: bad header")
	}
	js := make([]byte, jsonLen)
	if _, err := io.ReadFull(f, js); err != nil {
		return fmt.Errorf("asar: %w", err)
	}
	var root asarEntry
	if err := json.Unmarshal(js, &root); err != nil {
		return fmt.Errorf("asar header: %w", err)
	}
	base := 8 + pickle
	if err := os.Mkdir(dst, 0o755); err != nil {
		return err
	}
	var walk func(e *asarEntry, rel string, depth int) error
	walk = func(e *asarEntry, rel string, depth int) error {
		if depth > 64 {
			return errors.New("asar: nested too deeply")
		}
		for name, c := range e.Files {
			if c == nil || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
				return fmt.Errorf("asar: bad name %q", name)
			}
			r := name
			if rel != "" {
				r = rel + "/" + name
			}
			switch {
			case c.Files != nil:
				if err := lim.file(0); err != nil {
					return err
				}
				if err := noLinkParents(dst, r+"/x"); err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Join(dst, filepath.FromSlash(r)), 0o755); err != nil {
					return err
				}
				if err := walk(c, r, depth+1); err != nil {
					return err
				}
			case c.Link != nil:
				// asar links are relative to the archive root.
				to, err := cleanRel(*c.Link, 0)
				if err != nil || to == "" {
					return fmt.Errorf("asar: link %q -> %q leaves the archive", r, *c.Link)
				}
				target, err := filepath.Rel(filepath.Dir(filepath.FromSlash("/"+r)), filepath.FromSlash("/"+to))
				if err != nil {
					return err
				}
				if err := writeLink(dst, r, filepath.ToSlash(target), lim); err != nil {
					return err
				}
			case c.Size != nil:
				size := *c.Size
				mode := fs.FileMode(0o644)
				if c.Executable {
					mode = 0o755
				}
				if size < 0 {
					return fmt.Errorf("asar: bad size for %q", r)
				}
				if c.Unpacked {
					src, err := cleanRel(r, 0)
					if err != nil {
						return err
					}
					if err := noLinkParents(unpackedDir, src); err != nil {
						return err
					}
					sf, err := os.Open(filepath.Join(unpackedDir, filepath.FromSlash(src)))
					if err != nil {
						return fmt.Errorf("asar: unpacked file: %w", err)
					}
					sfi, err := sf.Stat()
					if err == nil && !sfi.Mode().IsRegular() {
						err = fmt.Errorf("asar: unpacked %q is not a regular file", r)
					}
					if err == nil {
						err = writeMember(dst, r, sf, sfi.Size(), mode, lim)
					}
					sf.Close()
					if err != nil {
						return err
					}
					continue
				}
				var off int64
				if _, err := fmt.Sscan(c.Offset, &off); err != nil || off < 0 || base+off+size > fi.Size() {
					return fmt.Errorf("asar: bad offset for %q", r)
				}
				if err := writeMember(dst, r, io.NewSectionReader(f, base+off, size), size, mode, lim); err != nil {
					return err
				}
			default:
				return fmt.Errorf("asar: unknown entry %q", r)
			}
		}
		return nil
	}
	return walk(&root, "", 0)
}
