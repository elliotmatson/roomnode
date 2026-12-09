package addons

// Choosing which Companion or Satellite build to run. The default is the
// release pinned in Releases, checked against its SHA-256. An admin may
// instead follow Bitfocus's stable or beta channel, or pick one of their
// builds. Bitfocus publishes no checksums, so those downloads are trusted
// only as far as HTTPS to Bitfocus's own servers: the root helper looks the
// build up itself, from api.bitfocus.io, and downloads only from Bitfocus's
// hosts. roomnoded names a channel and a version, never a URL.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Channels of Bitfocus builds.
const (
	ChannelRecommended = ""       // the release pinned in Releases
	ChannelStable      = "stable" // Bitfocus's stable releases
	ChannelBeta        = "beta"   // Bitfocus's beta (main branch) builds
)

// Want says which build of a downloaded add-on to install.
type Want struct {
	// Channel is ChannelRecommended, ChannelStable or ChannelBeta.
	Channel string `json:"channel,omitempty"`
	// Version is a build in Channel; "" is the newest one.
	Version string `json:"version,omitempty"`
	// Upgrade: with Version "", install the channel's newest build even if
	// one from the channel is installed already. Without it the installed
	// build stays (it was the newest when chosen); automatic updates set it.
	Upgrade bool `json:"upgrade,omitempty"`
}

var buildVersionRe = regexp.MustCompile(`^[0-9][0-9A-Za-z.+-]{0,63}$`)

// Check reports whether w is a choice the helper may act on.
func (w Want) Check() error {
	switch w.Channel {
	case ChannelRecommended:
		if w.Version != "" {
			return errors.New("the recommended build has no version to pick")
		}
	case ChannelStable, ChannelBeta:
	default:
		return fmt.Errorf("unknown channel %q", w.Channel)
	}
	if w.Version != "" && !buildVersionRe.MatchString(w.Version) {
		return fmt.Errorf("version %q is not a version", w.Version)
	}
	return nil
}

// ReleaseChoice is the settings part that picks a build. Companion and
// Satellite embed it.
type ReleaseChoice struct {
	Channel    string `json:"channel"`     // ChannelRecommended, ChannelStable or ChannelBeta
	Version    string `json:"version"`     // "" newest in Channel
	AutoUpdate bool   `json:"auto_update"` // install newer builds each night
}

// Want is the install to ask for at Apply.
func (c ReleaseChoice) Want() Want { return Want{Channel: c.Channel, Version: c.Version} }

// Check validates the choice.
// carry adjusts c, a submitted choice, to the saved one: when the channel
// changes but the build is still the one saved for the old channel (the
// form sends the menu's old value back), the build goes back to the newest
// of the new channel. A build picked in the same save is kept.
func (c *ReleaseChoice) carry(prev ReleaseChoice) {
	if c.Channel != prev.Channel && c.Version == prev.Version {
		c.Version = ""
	}
}

func (c ReleaseChoice) Check() error { return c.Want().Check() }

// Follows reports whether automatic updates apply: a channel's newest build.
func (c ReleaseChoice) Follows() bool {
	return c.AutoUpdate && c.Channel != ChannelRecommended && c.Version == ""
}

// releaseFields are the settings fields for ReleaseChoice.
func releaseFields(title string) []config.Field {
	return []config.Field{
		{Key: "channel", Label: "Version", Type: "select", Advanced: true,
			Choices: []config.Option{
				{Value: ChannelRecommended, Label: "Recommended (tested with roomnode)"},
				{Value: ChannelStable, Label: "Bitfocus stable"},
				{Value: ChannelBeta, Label: "Bitfocus beta"},
			},
			Help: "Recommended is the " + title + " release this roomnode version was tested with, checked against a known checksum. Bitfocus stable and beta follow Bitfocus's own releases; Bitfocus publishes no checksums, so those are trusted as downloaded from Bitfocus."},
		{Key: "version", Label: "Build", Type: "select", Advanced: true,
			Help: "For Bitfocus stable or beta: the newest build, or a particular one."},
		{Key: "auto_update", Label: "Update automatically", Type: "bool", Advanced: true,
			Help: "With the newest Bitfocus stable or beta build, install newer builds overnight (between 2 and 5 a.m.). Off: the build installed stays until you pick another."},
	}
}

// ---- Bitfocus's release list ----

// bitfocusAPI lists a product's builds. Tests replace it.
var bitfocusAPI = "https://api.bitfocus.io/v1/product/%s/packages?branch=%s&limit=200"

// bitfocusHosts are the only hosts builds are downloaded from.
var bitfocusHosts = map[string]bool{"cf-pub.bitfocus.io": true, "s4.bitfocus.io": true}

// bitfocusTargets are Bitfocus's names for the Linux archives, by GOARCH.
var bitfocusTargets = map[string]string{"amd64": "linux-tgz", "arm64": "linux-arm64-tgz"}

// Build is one downloadable build.
type Build struct {
	Version string // without a leading "v"
	URL     string
}

// listBuilds returns the channel's builds for arch, newest first.
func listBuilds(ctx context.Context, fetch Fetcher, product, channel, arch string) ([]Build, error) {
	if channel != ChannelStable && channel != ChannelBeta {
		return nil, fmt.Errorf("unknown channel %q", channel)
	}
	target, ok := bitfocusTargets[arch]
	if !ok {
		return nil, fmt.Errorf("Bitfocus has no Linux build for %s", arch)
	}
	if fetch == nil {
		fetch = httpFetch
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var buf limitedBuffer
	buf.max = 4 << 20
	if err := fetch(ctx, fmt.Sprintf(bitfocusAPI, url.PathEscape(product), url.QueryEscape(channel)), &buf); err != nil {
		return nil, fmt.Errorf("Bitfocus release list: %w", err)
	}
	var doc struct {
		Packages []struct {
			Version   string `json:"version"`
			Target    string `json:"target"`
			URI       string `json:"uri"`
			Published string `json:"published"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		return nil, fmt.Errorf("Bitfocus release list: %w", err)
	}
	var out []Build
	seen := map[string]bool{}
	for _, p := range doc.Packages { // Bitfocus lists newest first
		if p.Target != target {
			continue
		}
		v := strings.TrimPrefix(p.Version, "v")
		if !buildVersionRe.MatchString(v) || seen[v] || checkBuildURL(p.URI) != nil {
			continue
		}
		seen[v] = true
		out = append(out, Build{Version: v, URL: p.URI})
	}
	return out, nil
}

// checkBuildURL accepts only HTTPS archives on Bitfocus's hosts.
func checkBuildURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || !bitfocusHosts[u.Hostname()] || u.Port() != "" || u.User != nil ||
		!strings.HasSuffix(u.Path, ".tar.gz") {
		return fmt.Errorf("%q is not a Bitfocus download", s)
	}
	return nil
}

// resolve picks the build w asks for from list.
func resolve(list []Build, w Want) (Build, error) {
	if len(list) == 0 {
		return Build{}, errors.New("Bitfocus lists no build for this device")
	}
	if w.Version == "" {
		return list[0], nil
	}
	for _, b := range list {
		if b.Version == w.Version {
			return b, nil
		}
	}
	return Build{}, fmt.Errorf("Bitfocus no longer lists version %s", w.Version)
}

type limitedBuffer struct {
	bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(b []byte) (int, error) {
	if l.Len()+len(b) > l.max {
		return 0, errors.New("response is too large")
	}
	return l.Buffer.Write(b)
}

// ---- version choices for the dashboard ----

// buildLister lists builds for the dashboard's version menu (roomnoded
// itself, unprivileged), cached for a while. Tests replace it.
var buildLister = &buildCache{ttl: 15 * time.Minute}

type buildCache struct {
	ttl   time.Duration
	fetch Fetcher
	arch  string

	mu   sync.Mutex
	list map[string][]Build
	at   map[string]time.Time
}

// get returns product's builds in channel, from the cache if fresh; nil if
// the list can't be had.
func (c *buildCache) get(product, channel string) []Build {
	k := product + "/" + channel
	c.mu.Lock()
	if t, ok := c.at[k]; ok && time.Since(t) < c.ttl {
		l := c.list[k]
		c.mu.Unlock()
		return l
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l, err := listBuilds(ctx, c.fetch, product, channel, archOr(c.arch))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.list == nil {
		c.list, c.at = map[string][]Build{}, map[string]time.Time{}
	}
	if err != nil {
		// Try again in a minute rather than on every page load.
		c.at[k] = time.Now().Add(time.Minute - c.ttl)
		return c.list[k]
	}
	c.list[k], c.at[k] = l, time.Now()
	return l
}

// versionChoices are the "version" menu's options for the chosen channel.
// The current pick stays listed even if Bitfocus dropped it.
func versionChoices(release string, c ReleaseChoice) []config.Option {
	opts := []config.Option{{Value: "", Label: "Newest"}}
	r := Releases[release]
	if c.Channel == ChannelRecommended || r == nil {
		if r != nil {
			opts[0].Label = "Recommended: " + r.Version
		}
		return opts
	}
	found := c.Version == ""
	for i, b := range buildLister.get(r.Product, c.Channel) {
		if i >= 30 {
			break
		}
		opts = append(opts, config.Option{Value: b.Version, Label: b.Version})
		found = found || b.Version == c.Version
	}
	if !found {
		opts = append(opts, config.Option{Value: c.Version, Label: c.Version})
	}
	return opts
}
