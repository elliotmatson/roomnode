// Package ndi provides the "ndi" config section, which downloads the NDI
// runtime library after the user explicitly accepts the NDI SDK license, and
// mDNS discovery of NDI sources.
//
// roomnode never bundles the NDI runtime.
package ndi

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// LicenseURL is shown in the dashboard next to the acceptance checkbox.
// NDI publishes no web page for the SDK license agreement: it ships as a
// file in the root of the SDK, and this docs page describes it (checked
// 2026-12-08; the old ndi.video/sdk-license-agreement/ URL is a 404).
const LicenseURL = "https://docs.ndi.video/all/developing-with-ndi/sdk/licensing"

// DefaultURL is the official NDI SDK for Linux download.
// Reachable as of 2026-12-08 (HTTP 200, ~67 MB, application/x-gzip); it is
// not linked from ndi.video, which gates the SDK behind a form, so it is
// configurable in the section. TODO(verify): archive layout (the
// self-extracting .sh and lib/<arch> names) has not been checked, because
// downloading it means accepting NDI's license.
const DefaultURL = "https://downloads.ndi.tv/SDK/NDI_SDK_Linux/Install_NDI_SDK_v6_Linux.tar.gz"

// MaxDownload caps the download size.
const MaxDownload = 1 << 30

// Settings are the "ndi" section's settings.
type Settings struct {
	// AcceptLicense records that the user accepted the NDI SDK license.
	// Nothing is downloaded without it.
	AcceptLicense bool   `json:"accept_license"`
	URL           string `json:"url"`
	SHA256        string `json:"sha256,omitempty"` // optional; verified when set
	Size          int64  `json:"size,omitempty"`   // optional; verified when set
	// ArchDir is the SDK's lib/<dir> to install, e.g. x86_64-linux-gnu.
	ArchDir string `json:"arch_dir"`
}

// DefaultArchDir maps GOARCH to the NDI SDK's library directory.
func DefaultArchDir(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64-linux-gnu"
	case "arm64":
		return "aarch64-rpi4-linux-gnueabi"
	case "arm":
		return "arm-rpi4-linux-gnueabihf"
	}
	return ""
}

// Downloader fetches a URL into w and returns the bytes written.
type Downloader interface {
	Fetch(ctx context.Context, url string, w io.Writer) (int64, error)
}

// HTTPDownloader is the real Downloader.
type HTTPDownloader struct{ Client *http.Client }

// Fetch implements Downloader.
func (d HTTPDownloader) Fetch(ctx context.Context, u string, w io.Writer) (int64, error) {
	c := d.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "roomnode")
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download %s: HTTP %s", u, resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, MaxDownload+1))
	if err == nil && n > MaxDownload {
		err = fmt.Errorf("download larger than %d bytes", MaxDownload)
	}
	return n, err
}

// State values reported in Status.
const (
	StateNotAccepted = "license-not-accepted"
	StateDownloading = "downloading"
	StateInstalled   = "installed"
	StateError       = "error"
	StateIdle        = "not-installed"
)

// Status is the section's live status.
type Status struct {
	State      string   `json:"state"`
	LicenseURL string   `json:"license_url"`
	Library    string   `json:"library,omitempty"` // path to libndi.so.N
	Version    string   `json:"version,omitempty"` // from the file name
	Files      []string `json:"files,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// installed is persisted next to the library to skip re-downloads.
type installed struct {
	URL, SHA256, ArchDir string
	Files                []string
}

// Runtime is the "ndi" config.Section.
type Runtime struct {
	dir string
	dl  Downloader

	mu       sync.Mutex
	cur      Settings
	status   Status
	cancel   context.CancelFunc
	inflight Settings
	wg       sync.WaitGroup
}

var (
	_ config.Section = (*Runtime)(nil)
	_ config.Schema  = (*Runtime)(nil)
)

// New returns the "ndi" section. dir is writable, e.g.
// /var/lib/roomnode/addons/ndi; the library lands in dir/lib.
// dl may be nil for the real HTTP downloader.
func New(dir string, dl Downloader) *Runtime {
	if dl == nil {
		dl = HTTPDownloader{}
	}
	r := &Runtime{dir: dir, dl: dl, cur: Settings{URL: DefaultURL, ArchDir: DefaultArchDir(runtime.GOARCH)}}
	r.status = Status{State: StateNotAccepted, LicenseURL: LicenseURL}
	return r
}

func (r *Runtime) Name() string  { return "ndi" }
func (r *Runtime) Title() string { return "NDI runtime" }

// Fields implements config.Schema.
func (r *Runtime) Fields() []config.Field {
	return []config.Field{
		{Key: "accept_license", Label: "I accept the NDI SDK license", Type: "bool",
			Help: "Read the license at " + LicenseURL + ". roomnode downloads the NDI runtime from NDI only after you accept it; it is never bundled."},
		{Key: "url", Label: "Download URL", Type: "string", Help: "Official NDI SDK for Linux archive (https)"},
		{Key: "sha256", Label: "Expected SHA-256", Type: "string", Help: "Optional; the download is rejected if it differs"},
		{Key: "size", Label: "Expected size (bytes)", Type: "int", Help: "Optional"},
		{Key: "arch_dir", Label: "Library directory", Type: "select",
			Options: []string{"x86_64-linux-gnu", "aarch64-rpi4-linux-gnueabi", "aarch64-linux-gnu", "arm-rpi4-linux-gnueabihf"},
			Help:    "SDK lib/ subdirectory for this device"},
	}
}

// Get implements config.Section.
func (r *Runtime) Get() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

// Status implements config.Section.
func (r *Runtime) Status() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

var (
	shaRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	archRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

func (s *Settings) validate() error {
	s.SHA256 = strings.ToLower(strings.TrimSpace(s.SHA256))
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("url must be an https URL")
	}
	if s.SHA256 != "" && !shaRe.MatchString(s.SHA256) {
		return fmt.Errorf("sha256 must be 64 hex characters")
	}
	if s.Size < 0 || s.Size > MaxDownload {
		return fmt.Errorf("size out of range")
	}
	if !archRe.MatchString(s.ArchDir) {
		return fmt.Errorf("arch_dir is required (e.g. x86_64-linux-gnu)")
	}
	return nil
}

// Set implements config.Section. Accepting the license starts a background
// download (see Status); revoking it removes the installed runtime.
func (r *Runtime) Set(raw json.RawMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.cur
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		return fmt.Errorf("ndi: invalid settings: %w", err)
	}
	if err := next.validate(); err != nil {
		return fmt.Errorf("ndi: %w", err)
	}
	r.cur = next

	if !next.AcceptLicense {
		r.stopLocked()
		if err := os.RemoveAll(filepath.Join(r.dir, "lib")); err != nil {
			r.status = Status{State: StateError, LicenseURL: LicenseURL, Error: err.Error()}
			return err
		}
		os.Remove(filepath.Join(r.dir, "installed.json"))
		r.status = Status{State: StateNotAccepted, LicenseURL: LicenseURL}
		return nil
	}
	if inst, ok := r.readInstalled(); ok && inst.URL == next.URL && inst.SHA256 == next.SHA256 && inst.ArchDir == next.ArchDir {
		r.status = r.installedStatus(inst)
		return nil
	}
	if r.cancel != nil && r.inflight == next {
		return nil // same download already in flight
	}
	r.startLocked(next)
	return nil
}

func (r *Runtime) startLocked(s Settings) {
	r.stopLocked()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.inflight = cancel, s
	r.status = Status{State: StateDownloading, LicenseURL: LicenseURL}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		stage, files, err := r.install(ctx, s)
		if stage != "" {
			defer os.RemoveAll(stage)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		// Cancelled (license revoked, settings changed): put nothing in
		// place. The check and the swap happen under the lock Set holds,
		// so a revoke can't land between them.
		if ctx.Err() != nil {
			return
		}
		r.cancel = nil
		var inst installed
		if err == nil {
			inst, err = r.commit(stage, s, files)
		}
		if err != nil {
			r.status = Status{State: StateError, LicenseURL: LicenseURL, Error: err.Error()}
			return
		}
		r.status = r.installedStatus(inst)
	}()
}

func (r *Runtime) stopLocked() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
}

// Wait blocks until any background install finishes (for tests and shutdown).
func (r *Runtime) Wait() { r.wg.Wait() }

// LibraryDir is where libndi.so* is installed (for LD_LIBRARY_PATH or
// NDI_RUNTIME_DIR_V6).
func (r *Runtime) LibraryDir() string { return filepath.Join(r.dir, "lib") }

func (r *Runtime) readInstalled() (installed, bool) {
	var inst installed
	b, err := os.ReadFile(filepath.Join(r.dir, "installed.json"))
	if err != nil || json.Unmarshal(b, &inst) != nil || len(inst.Files) == 0 {
		return inst, false
	}
	return inst, true
}

func (r *Runtime) installedStatus(inst installed) Status {
	st := Status{State: StateInstalled, LicenseURL: LicenseURL, Files: inst.Files}
	for _, f := range inst.Files {
		if v, ok := strings.CutPrefix(f, "libndi.so."); ok && strings.Count(v, ".") > strings.Count(st.Version, ".") {
			st.Version, st.Library = v, filepath.Join(r.LibraryDir(), f)
		}
	}
	return st
}

// install downloads and unpacks into a staging directory, which it
// returns (the caller removes it); commit puts it in place.
func (r *Runtime) install(ctx context.Context, s Settings) (string, []string, error) {
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp(r.dir, ".download-*")
	if err != nil {
		return "", nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	h := sha256.New()
	n, err := r.dl.Fetch(ctx, s.URL, io.MultiWriter(tmp, h))
	if err != nil {
		return "", nil, fmt.Errorf("download: %w", err)
	}
	if s.Size > 0 && n != s.Size {
		return "", nil, fmt.Errorf("download is %d bytes, expected %d", n, s.Size)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); s.SHA256 != "" && sum != s.SHA256 {
		return "", nil, fmt.Errorf("sha256 mismatch: got %s, expected %s", sum, s.SHA256)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return "", nil, err
	}

	stage, err := os.MkdirTemp(r.dir, ".lib-*")
	if err != nil {
		return "", nil, err
	}
	lim := &extractLimit{bytes: MaxExtract, files: MaxLibFiles}
	files, err := extract(ctxReader{ctx, bufio.NewReader(tmp)}, s.ArchDir, stage, 0, lim)
	if err != nil {
		return stage, nil, err
	}
	if len(files) == 0 {
		return stage, nil, fmt.Errorf("no lib/%s/libndi.so* found in the download (wrong arch_dir or archive layout?)", s.ArchDir)
	}
	return stage, files, nil
}

// commit replaces the library directory with stage. Caller holds r.mu.
func (r *Runtime) commit(stage string, s Settings, files []string) (installed, error) {
	lib := r.LibraryDir()
	if err := os.RemoveAll(lib); err != nil {
		return installed{}, err
	}
	if err := os.Rename(stage, lib); err != nil {
		return installed{}, err
	}
	if err := os.Chmod(lib, 0o755); err != nil {
		return installed{}, err
	}
	sort.Strings(files)
	inst := installed{URL: s.URL, SHA256: s.SHA256, ArchDir: s.ArchDir, Files: files}
	b, _ := json.Marshal(inst)
	return inst, os.WriteFile(filepath.Join(r.dir, "installed.json"), b, 0o644)
}

// Limits on what extract writes.
const (
	MaxExtract  = 256 << 20 // bytes of libraries
	MaxLibFiles = 32        // library files and links
)

type extractLimit struct {
	bytes int64
	files int
}

// ctxReader stops reading once ctx is done, so a cancelled install stops
// unpacking too.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// archiveMarker separates the shell script from the embedded tarball in
// NDI's Install_NDI_SDK_*.sh.
const archiveMarker = "__NDI_ARCHIVE_BEGIN__"

var libRe = regexp.MustCompile(`^libndi\.so(\.[0-9]+)*$`)

// extract reads a gzip'd tar and copies lib/<archDir>/libndi.so* (files and
// symlinks) into dst. A *.sh entry containing archiveMarker is treated as
// NDI's self-extracting installer and searched recursively. It never
// executes anything from the download.
func extract(r io.Reader, archDir, dst string, depth int, lim *extractLimit) ([]string, error) {
	if depth > 2 {
		return nil, errors.New("archive nested too deeply")
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("not a gzip archive: %w", err)
	}
	tr := tar.NewReader(gz)
	var files []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read archive: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		base := path.Base(name)
		switch {
		case strings.HasSuffix(name, ".sh") && h.Typeflag == tar.TypeReg:
			data, err := io.ReadAll(io.LimitReader(tr, MaxDownload))
			if err != nil {
				return nil, err
			}
			i := bytes.Index(data, []byte("\n"+archiveMarker+"\n"))
			if i < 0 {
				continue
			}
			inner, err := extract(bytes.NewReader(data[i+len(archiveMarker)+2:]), archDir, dst, depth+1, lim)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", base, err)
			}
			files = append(files, inner...)
		case libRe.MatchString(base) && strings.HasSuffix(path.Dir(name), "lib/"+archDir):
			out := filepath.Join(dst, base)
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeSymlink {
				continue
			}
			if lim.files--; lim.files < 0 {
				return nil, errors.New("too many library files in the archive")
			}
			// A later entry of the same name replaces the earlier one;
			// never write through a link left by it.
			os.Remove(out)
			switch h.Typeflag {
			case tar.TypeReg:
				if h.Size > lim.bytes {
					return nil, errors.New("libraries in the archive are too large")
				}
				f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
				if err != nil {
					return nil, err
				}
				n, err := io.Copy(f, io.LimitReader(tr, lim.bytes+1))
				f.Close()
				if err != nil {
					return nil, err
				}
				if lim.bytes -= n; lim.bytes < 0 {
					return nil, errors.New("libraries in the archive are too large")
				}
			case tar.TypeSymlink:
				target := path.Base(h.Linkname) // never point outside dst
				if !libRe.MatchString(target) {
					continue
				}
				if err := os.Symlink(target, out); err != nil {
					return nil, err
				}
			}
			files = append(files, base)
		}
	}
}
