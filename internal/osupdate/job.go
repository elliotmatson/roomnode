package osupdate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Job states.
const (
	StateIdle        = "idle"
	StateDownloading = "downloading"
	StateInstalling  = "installing"
	StateInstalled   = "installed" // restart to use it
	StateFailed      = "failed"
)

// Request asks the root helper to install a bundle: from URL (https), or
// the file the dashboard uploaded (File).
type Request struct {
	URL     string `json:"url,omitempty"`
	Size    int64  `json:"size,omitempty"`
	File    bool   `json:"file,omitempty"`
	Version string `json:"version,omitempty"` // for the status line only
}

// Status is the job's progress.
type Status struct {
	State   string    `json:"state"`
	Version string    `json:"version,omitempty"`
	Percent int       `json:"percent"`
	Error   string    `json:"error,omitempty"`
	Updated time.Time `json:"updated"`
}

// Busy reports whether a download or install is running.
func (s Status) Busy() bool { return s.State == StateDownloading || s.State == StateInstalling }

// UploadPath is where the dashboard (roomnoded, as the roomnode user) saves
// an uploaded bundle for the helper to install.
const UploadPath = "/var/lib/roomnode/update/upload.raucb"

// MaxBundle is the largest bundle downloaded.
var MaxBundle int64 = 4 << 30

// Job downloads and installs one bundle at a time. It runs as root.
type Job struct {
	// WorkDir holds the downloaded bundle (root-only).
	WorkDir string
	// UploadPath is where roomnoded puts an uploaded bundle.
	UploadPath string
	Rauc       string // default "rauc"
	Client     *http.Client

	mu sync.Mutex
	st Status
}

// Status returns the job's progress.
func (j *Job) Status() Status {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.st.State == "" {
		return Status{State: StateIdle}
	}
	return j.st
}

func (j *Job) set(f func(*Status)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f(&j.st)
	j.st.Updated = time.Now()
}

// Start checks req and starts the job in the background.
func (j *Job) Start(req Request) error {
	if !req.File {
		u, err := url.Parse(req.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("update address must be https://")
		}
	}
	j.mu.Lock()
	if j.st.State == StateDownloading || j.st.State == StateInstalling {
		j.mu.Unlock()
		return errors.New("an update is already running")
	}
	j.st = Status{State: StateDownloading, Version: req.Version, Updated: time.Now()}
	if req.File {
		j.st.State = StateInstalling
	}
	j.mu.Unlock()
	go j.run(req)
	return nil
}

func (j *Job) run(req Request) {
	path, err := j.bundle(req)
	if err == nil {
		j.set(func(s *Status) { s.State, s.Percent = StateInstalling, 100 })
		err = j.install(path)
	}
	if !req.File && path != "" {
		os.Remove(path)
	}
	if req.File && j.UploadPath != "" {
		os.Remove(j.UploadPath)
	}
	if err != nil {
		j.set(func(s *Status) { s.State, s.Error = StateFailed, err.Error() })
		return
	}
	j.set(func(s *Status) { s.State, s.Error = StateInstalled, "" })
}

// bundle returns the path of the bundle to install.
func (j *Job) bundle(req Request) (string, error) {
	if req.File {
		fi, err := os.Lstat(j.UploadPath)
		if err != nil || !fi.Mode().IsRegular() {
			return "", errors.New("no uploaded update file")
		}
		return j.UploadPath, nil
	}
	if err := os.MkdirAll(j.WorkDir, 0o700); err != nil {
		return "", err
	}
	if req.Size > 0 {
		if free := diskFree(j.WorkDir); free > 0 && free < req.Size+(256<<20) {
			return "", fmt.Errorf("not enough space to download the update (%d MB needed)", (req.Size>>20)+256)
		}
	}
	cl := j.Client
	if cl == nil {
		cl = &http.Client{Timeout: 2 * time.Hour}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return "", err
	}
	hr.Header.Set("User-Agent", "roomnode-update")
	resp, err := cl.Do(hr)
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download failed: %s", resp.Status)
	}
	total := resp.ContentLength
	if total <= 0 {
		total = req.Size
	}
	path := filepath.Join(j.WorkDir, "update.raucb")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	pw := &progress{total: total, set: func(p int) { j.set(func(s *Status) { s.Percent = p }) }}
	n, err := io.Copy(io.MultiWriter(f, pw), io.LimitReader(resp.Body, MaxBundle+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > MaxBundle {
		err = errors.New("update file is too big")
	}
	if err != nil {
		os.Remove(path)
		return "", fmt.Errorf("download failed: %w", err)
	}
	return path, nil
}

func (j *Job) install(path string) error {
	rauc := j.Rauc
	if rauc == "" {
		rauc = "rauc"
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	out, err := exec.CommandContext(ctx, rauc, "install", "--", path).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(lastLines(out, 3)))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("install failed: %s", msg)
	}
	return nil
}

func lastLines(b []byte, n int) []byte {
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return bytes.Join(lines, []byte(" "))
}

type progress struct {
	total, done int64
	last        int
	set         func(int)
}

func (p *progress) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if p.total > 0 {
		pct := int(p.done * 100 / p.total)
		if pct > 99 {
			pct = 99
		}
		if pct != p.last {
			p.last = pct
			p.set(pct)
		}
	}
	return len(b), nil
}

func diskFree(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
