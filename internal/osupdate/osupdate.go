// Package osupdate updates a roomnode image install from GitHub releases.
//
// Releases (this file) runs in roomnoded: it lists the releases that carry
// an update bundle for this device, on the "stable" channel (normal
// releases) or "beta" (prereleases too), so a person can update, switch to
// a beta, or go back to an older version.
//
// Job (job.go) runs in the root helper: it downloads one bundle and hands
// it to RAUC, which checks its signature and installs it into the other
// A/B slot. The device then restarts into it; if the new version doesn't
// come up, the bootloader falls back to the old one.
package osupdate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Channels.
const (
	Stable = "stable"
	Beta   = "beta"
)

// DefaultRepo is where releases are published.
const DefaultRepo = "elliotmatson/roomnode"

// Release is one version that can be installed on this device.
type Release struct {
	Version    string    `json:"version"` // tag without the leading "v"
	Tag        string    `json:"tag"`
	Name       string    `json:"name"`
	Prerelease bool      `json:"prerelease"`
	Published  time.Time `json:"published"`
	URL        string    `json:"url"`  // the bundle
	Size       int64     `json:"size"` // bundle bytes
	Notes      string    `json:"notes,omitempty"`
	Page       string    `json:"page,omitempty"` // release page
}

// Releases lists installable releases from GitHub.
type Releases struct {
	Repo   string // owner/name; default DefaultRepo
	Target string // RAUC compatible, e.g. "roomnode-nuc"
	API    string // default https://api.github.com
	Client *http.Client
	TTL    time.Duration // cache; default 10 minutes

	mu      sync.Mutex
	cached  []Release
	fetched time.Time
	err     error
}

type ghRelease struct {
	Tag        string    `json:"tag_name"`
	Name       string    `json:"name"`
	Draft      bool      `json:"draft"`
	Prerelease bool      `json:"prerelease"`
	Published  time.Time `json:"published_at"`
	Body       string    `json:"body"`
	HTMLURL    string    `json:"html_url"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

// List returns the releases for channel, newest version first. Stable
// leaves out prereleases. force skips the cache.
func (r *Releases) List(ctx context.Context, channel string, force bool) ([]Release, error) {
	all, err := r.all(ctx, force)
	if err != nil {
		return nil, err
	}
	var out []Release
	for _, rel := range all {
		if rel.Prerelease && channel != Beta {
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

// Latest returns the newest release on channel, if any.
func (r *Releases) Latest(ctx context.Context, channel string) (Release, bool, error) {
	l, err := r.List(ctx, channel, false)
	if err != nil || len(l) == 0 {
		return Release{}, false, err
	}
	return l[0], true, nil
}

// Find returns the release with this version (on any channel).
func (r *Releases) Find(ctx context.Context, version string) (Release, error) {
	all, err := r.all(ctx, false)
	if err != nil {
		return Release{}, err
	}
	for _, rel := range all {
		if rel.Version == version {
			return rel, nil
		}
	}
	return Release{}, fmt.Errorf("version %s has no update for this device", version)
}

func (r *Releases) all(ctx context.Context, force bool) ([]Release, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ttl := r.TTL
	if ttl == 0 {
		ttl = 10 * time.Minute
	}
	if !force && !r.fetched.IsZero() && time.Since(r.fetched) < ttl {
		return r.cached, r.err
	}
	rels, err := r.fetch(ctx)
	r.fetched = time.Now()
	if err != nil {
		r.err = err
		// Keep showing the last good list.
		if r.cached != nil {
			return r.cached, nil
		}
		return nil, err
	}
	r.cached, r.err = rels, nil
	return rels, nil
}

func (r *Releases) fetch(ctx context.Context) ([]Release, error) {
	if r.Target == "" {
		return nil, errors.New("this device can't be updated (not installed from a roomnode image)")
	}
	api, repo := r.API, r.Repo
	if api == "" {
		api = "https://api.github.com"
	}
	if repo == "" {
		repo = DefaultRepo
	}
	cl := r.Client
	if cl == nil {
		cl = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/repos/"+repo+"/releases?per_page=30", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "roomnode-update")
	resp, err := cl.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var gh []ghRelease
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 8<<20)).Decode(&gh); err != nil {
		return nil, fmt.Errorf("GitHub's answer couldn't be read: %w", err)
	}
	var out []Release
	for _, g := range gh {
		if g.Draft {
			continue
		}
		v := strings.TrimPrefix(g.Tag, "v")
		want := r.Target + "-" + v + ".raucb"
		for _, a := range g.Assets {
			if a.Name != want || !strings.HasPrefix(a.URL, "https://") {
				continue
			}
			notes := g.Body
			if len(notes) > 4000 {
				notes = notes[:4000]
			}
			out = append(out, Release{Version: v, Tag: g.Tag, Name: g.Name, Prerelease: g.Prerelease,
				Published: g.Published, URL: a.URL, Size: a.Size, Notes: notes, Page: g.HTMLURL})
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return Compare(out[i].Version, out[j].Version) > 0 })
	return out, nil
}

// Compare orders versions like semver: 1.2.0 > 1.2.0-beta.2 > 1.2.0-beta.1
// > 1.1.9. Versions that aren't x.y.z sort below those that are.
func Compare(a, b string) int {
	pa, oka := parse(a)
	pb, okb := parse(b)
	switch {
	case !oka && !okb:
		return strings.Compare(a, b)
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa.n[i] != pb.n[i] {
			if pa.n[i] < pb.n[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case pa.pre == pb.pre:
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	}
	return comparePre(pa.pre, pb.pre)
}

type ver struct {
	n   [3]int
	pre string
}

func parse(s string) (ver, bool) {
	s = strings.TrimPrefix(s, "v")
	var v ver
	core, pre, _ := strings.Cut(s, "-")
	v.pre = pre
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v.n[i] = n
	}
	return v, true
}

func comparePre(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		ai, aerr := strconv.Atoi(as[i])
		bi, berr := strconv.Atoi(bs[i])
		switch {
		case aerr == nil && berr == nil:
			if ai != bi {
				if ai < bi {
					return -1
				}
				return 1
			}
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		default:
			if c := strings.Compare(as[i], bs[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(as) < len(bs):
		return -1
	case len(as) > len(bs):
		return 1
	}
	return 0
}

// CurrentVersion reads IMAGE_VERSION from os-release ("" when unknown).
func CurrentVersion(osRelease string) string {
	return keyValue(osRelease, "IMAGE_VERSION", "=")
}

// Target reads RAUC's compatible string from system.conf ("" when this
// isn't an image install).
func Target(systemConf string) string {
	return keyValue(systemConf, "compatible", "=")
}

func keyValue(path, key, sep string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), sep)
		if ok && strings.TrimSpace(k) == key {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}
