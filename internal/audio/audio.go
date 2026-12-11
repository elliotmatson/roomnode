// Package audio chooses where the room's sound goes and how loud it is,
// through PipeWire (the session's sound server; WirePlumber is its
// policy). Every player (Chromium, uxplay, GStreamer) plays to PipeWire's
// default output, so choosing an output is setting that default, after
// switching the sound card to the profile that has it when needed (an
// Intel HDA card has HDMI and analog as separate profiles).
//
// It reads PipeWire with pw-dump and changes it with wpctl, as the
// session's user (roomnoded runs as that user).
package audio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Output is one place sound can go.
type Output struct {
	// Key names it in settings: "profile:<device>/<profile>" for a sound
	// card's output (HDMI, headphones) or "sink:<node>" for any other
	// output (a network or AES67 stream).
	Key   string `json:"key"`
	Label string `json:"label"`
	// Current: sound goes here now.
	Current bool `json:"current,omitempty"`
}

// Status is what the Diagnostics page shows.
type Status struct {
	Outputs []Output `json:"outputs"`
	Chosen  string   `json:"chosen"` // "" = automatic
	Volume  int      `json:"volume"`
	Error   string   `json:"error,omitempty"`
	// Seen sums up what PipeWire reported, for working out why an
	// output is missing.
	Seen string `json:"seen,omitempty"`
}

// Manager keeps PipeWire's default output and volume as set.
type Manager struct {
	// Run runs a command and returns its standard output; tests replace
	// it. nil: exec with XDG_RUNTIME_DIR set.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	Log *slog.Logger
	// Every is how often PipeWire is checked; 0: 15 seconds (a screen
	// plugged in brings new outputs, and WirePlumber may move the sound).
	Every time.Duration

	mu      sync.Mutex
	key     string
	volume  int
	outputs []Output
	seen    string
	err     string
	wake    chan struct{}
}

// New returns a Manager with volume 100 and automatic output.
func New(log *slog.Logger) *Manager {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Manager{Log: log, volume: 100, wake: make(chan struct{}, 1)}
}

// Set chooses the output ("" leaves it to WirePlumber) and the volume in
// percent; they're applied in the background.
func (m *Manager) Set(key string, volume int) {
	m.mu.Lock()
	m.key, m.volume = key, volume
	m.mu.Unlock()
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Outputs lists the outputs last seen.
func (m *Manager) Outputs() []Output {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.outputs)
}

// Status reports the outputs and the last error.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Status{Outputs: slices.Clone(m.outputs), Chosen: m.key, Volume: m.volume, Error: m.err, Seen: m.seen}
}

// Loop applies the settings until ctx ends.
func (m *Manager) Loop(ctx context.Context) {
	every := m.Every
	if every == 0 {
		every = 15 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		m.Sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.wake:
		}
	}
}

// Sync reads PipeWire once and applies the settings.
func (m *Manager) Sync(ctx context.Context) {
	m.mu.Lock()
	key, vol := m.key, m.volume
	m.mu.Unlock()
	err := m.apply(ctx, key, vol)
	g, rerr := m.read(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if rerr == nil {
		m.outputs, m.seen = g.outputs(), g.summary
	}
	prev := m.err
	m.err = ""
	if err = errors.Join(err, rerr); err != nil {
		if prev != err.Error() {
			m.Log.Warn("sound output", "err", err)
		}
		m.err = err.Error()
	}
}

func (m *Manager) apply(ctx context.Context, key string, vol int) error {
	g, err := m.read(ctx)
	if err != nil {
		return err
	}
	var errs []error
	if key != "" {
		errs = append(errs, m.route(ctx, g, key))
	}
	if g.defaultSink != "" {
		v := strconv.FormatFloat(float64(max(0, min(vol, 100)))/100, 'f', 2, 64)
		_, err := m.run(ctx, "wpctl", "set-volume", "@DEFAULT_AUDIO_SINK@", v)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// route makes key's output the default, switching its card's profile
// first when needed.
func (m *Manager) route(ctx context.Context, g *graph, key string) error {
	if name, ok := strings.CutPrefix(key, "sink:"); ok {
		n := g.sinkByName(name)
		if n == nil {
			return fmt.Errorf("sound output %q isn't there", name)
		}
		if g.defaultSink == name {
			return nil
		}
		_, err := m.run(ctx, "wpctl", "set-default", strconv.Itoa(n.ID))
		return err
	}
	rest, ok := strings.CutPrefix(key, "profile:")
	devName, profName, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 {
		return fmt.Errorf("unknown sound output %q", key)
	}
	d := g.deviceByName(devName)
	if d == nil {
		return fmt.Errorf("sound card %q isn't there", devName)
	}
	p := d.profile(profName)
	if p == nil || p.Available == "no" {
		return fmt.Errorf("%s isn't available on %s (is the screen connected?)", profileLabel(profName, p), d.Desc)
	}
	if d.Active != p.Index {
		if _, err := m.run(ctx, "wpctl", "set-profile", strconv.Itoa(d.ID), strconv.Itoa(p.Index)); err != nil {
			return err
		}
		// The card's sink for the new profile takes a moment to appear.
		for i := 0; i < 20; i++ {
			time.Sleep(100 * time.Millisecond)
			ng, err := m.read(ctx)
			if err != nil {
				return err
			}
			if s := ng.sinkOfDevice(d.ID); s != nil {
				g = ng
				break
			}
		}
	}
	s := g.sinkOfDevice(d.ID)
	if s == nil {
		return fmt.Errorf("%s has no output", d.Desc)
	}
	if g.defaultSink == s.Name {
		return nil
	}
	_, err := m.run(ctx, "wpctl", "set-default", strconv.Itoa(s.ID))
	return err
}

func (m *Manager) read(ctx context.Context) (*graph, error) {
	out, err := m.run(ctx, "pw-dump")
	if err != nil {
		return nil, fmt.Errorf("reading PipeWire: %w", err)
	}
	return parse(out)
}

func (m *Manager) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if m.Run != nil {
		return m.Run(ctx, name, args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = os.Environ()
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", os.Getuid()))
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return nil, fmt.Errorf("%s: %s", name, s)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// ---- pw-dump ----

type profile struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Available   string `json:"available"`
	// Classes lists the node classes the profile makes. pw-dump writes
	// it as [n, [class, count, key, value…], …] (older versions flat).
	Classes json.RawMessage `json:"classes"`
}

// hasSink: the profile has an output.
func (p profile) hasSink() bool {
	var v any
	if json.Unmarshal(p.Classes, &v) != nil {
		return false
	}
	var find func(any) bool
	find = func(v any) bool {
		switch t := v.(type) {
		case string:
			return t == "Audio/Sink"
		case []any:
			return slices.ContainsFunc(t, find)
		}
		return false
	}
	return find(v)
}

type device struct {
	ID       int
	Name     string
	Desc     string
	Active   int
	Profiles []profile
}

func (d *device) profile(name string) *profile {
	for i := range d.Profiles {
		if d.Profiles[i].Name == name {
			return &d.Profiles[i]
		}
	}
	return nil
}

type node struct {
	ID     int
	Name   string
	Desc   string
	Device int // 0: not a sound card's
}

type graph struct {
	devices     []device
	sinks       []node
	defaultSink string
	summary     string
}

func (g *graph) deviceByName(n string) *device {
	for i := range g.devices {
		if g.devices[i].Name == n {
			return &g.devices[i]
		}
	}
	return nil
}

func (g *graph) sinkByName(n string) *node {
	for i := range g.sinks {
		if g.sinks[i].Name == n {
			return &g.sinks[i]
		}
	}
	return nil
}

func (g *graph) sinkOfDevice(id int) *node {
	for i := range g.sinks {
		if g.sinks[i].Device == id {
			return &g.sinks[i]
		}
	}
	return nil
}

func parse(b []byte) (*graph, error) {
	var objs []struct {
		ID   int    `json:"id"`
		Type string `json:"type"`
		Info *struct {
			Props  map[string]any `json:"props"`
			Params struct {
				EnumProfile []profile `json:"EnumProfile"`
				Profile     []profile `json:"Profile"`
			} `json:"params"`
		} `json:"info"`
		Props    map[string]any `json:"props"`
		Metadata []struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(b, &objs); err != nil {
		return nil, fmt.Errorf("reading pw-dump: %w", err)
	}
	str := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	num := func(m map[string]any, k string) int {
		switch v := m[k].(type) {
		case float64:
			return int(v)
		case string:
			n, _ := strconv.Atoi(v)
			return n
		}
		return 0
	}
	g := &graph{}
	types := map[string]int{}
	var cards []string
	defer func() {
		var parts []string
		for t, n := range types {
			parts = append(parts, fmt.Sprintf("%s %d", strings.TrimPrefix(t, "PipeWire:Interface:"), n))
		}
		slices.Sort(parts)
		for _, d := range g.devices {
			var ps []string
			for _, p := range d.Profiles {
				ps = append(ps, fmt.Sprintf("%s(%s,sink=%v)", p.Name, p.Available, p.hasSink()))
			}
			cards = append(cards, fmt.Sprintf("%s [active %d: %s]", d.Name, d.Active, strings.Join(ps, " ")))
		}
		var sinks []string
		for _, s := range g.sinks {
			sinks = append(sinks, fmt.Sprintf("%s(dev %d)", s.Name, s.Device))
		}
		g.summary = fmt.Sprintf("%s; cards: %s; sinks: %s; default: %q", strings.Join(parts, ", "), strings.Join(cards, "; "), strings.Join(sinks, ", "), g.defaultSink)
	}()
	for _, o := range objs {
		types[o.Type]++
		if o.Info != nil && o.Type == "PipeWire:Interface:Device" {
			types["media.class="+str(o.Info.Props, "media.class")]++
		}
		switch {
		case o.Type == "PipeWire:Interface:Metadata" && str(o.Props, "metadata.name") == "default":
			for _, md := range o.Metadata {
				if md.Key != "default.audio.sink" {
					continue
				}
				var v struct{ Name string }
				if json.Unmarshal(md.Value, &v) == nil {
					g.defaultSink = v.Name
				}
			}
		case o.Info == nil:
		case o.Type == "PipeWire:Interface:Device" && str(o.Info.Props, "media.class") == "Audio/Device":
			d := device{ID: o.ID, Name: str(o.Info.Props, "device.name"), Active: -1,
				Desc: firstOf(str(o.Info.Props, "device.description"), str(o.Info.Props, "device.nick"), str(o.Info.Props, "device.name"))}
			d.Profiles = o.Info.Params.EnumProfile
			if len(o.Info.Params.Profile) > 0 {
				d.Active = o.Info.Params.Profile[0].Index
			}
			g.devices = append(g.devices, d)
		case o.Type == "PipeWire:Interface:Node" && str(o.Info.Props, "media.class") == "Audio/Sink":
			g.sinks = append(g.sinks, node{ID: o.ID, Name: str(o.Info.Props, "node.name"), Device: num(o.Info.Props, "device.id"),
				Desc: firstOf(str(o.Info.Props, "node.description"), str(o.Info.Props, "node.nick"), str(o.Info.Props, "node.name"))})
		}
	}
	return g, nil
}

// outputs lists every sound card output that can play now and every
// sink that isn't a sound card's.
func (g *graph) outputs() []Output {
	var out []Output
	for _, d := range g.devices {
		for _, p := range d.Profiles {
			if p.Name == "off" || p.Name == "pro-audio" || p.Available == "no" || !p.hasSink() {
				continue
			}
			o := Output{Key: "profile:" + d.Name + "/" + p.Name, Label: d.Desc + ": " + profileLabel(p.Name, &p)}
			if d.Active == p.Index {
				if s := g.sinkOfDevice(d.ID); s != nil && s.Name == g.defaultSink {
					o.Current = true
				}
			}
			out = append(out, o)
		}
	}
	for _, s := range g.sinks {
		if s.Device != 0 {
			continue
		}
		out = append(out, Output{Key: "sink:" + s.Name, Label: s.Desc, Current: s.Name == g.defaultSink})
	}
	return out
}

// profileLabel turns "Digital Stereo (HDMI 2) Output + Analog Stereo
// Input" into "Digital Stereo (HDMI 2)".
func profileLabel(name string, p *profile) string {
	d := name
	if p != nil && p.Description != "" {
		d = p.Description
	}
	if i := strings.Index(d, " + "); i > 0 {
		d = d[:i]
	}
	return strings.TrimSuffix(d, " Output")
}

func firstOf(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
