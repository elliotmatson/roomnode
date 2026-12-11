package fleet

// The command channel: the device keeps a long-poll open to the
// orchestrator (it can't be reached from outside, being behind NAT), runs
// what arrives and acknowledges each command. While an admin has the device
// open in the orchestrator, it also uploads a small screen preview every few
// seconds. Its settings schema is reported so the orchestrator can render
// forms. All of it is used only when the orchestrator advertises the
// feature in its heartbeat response.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// pollWait is how long the orchestrator may hold a command long-poll.
const pollWait = 25 * time.Second

// watchGrace is how long the device keeps sending previews after the last
// poll that said someone is watching.
const watchGrace = 30 * time.Second

// watchedBeat is the heartbeat interval while someone is watching, so a
// phone remote shows the slide on screen.
const watchedBeat = 5 * time.Second

func (c *Client) setFeatures(fs []string) {
	m := map[string]bool{}
	for _, f := range fs {
		m[f] = true
	}
	c.mu.Lock()
	had := c.features[fleetapi.FeatureCommands]
	c.features = m
	c.mu.Unlock()
	if m[fleetapi.FeatureCommands] && !had {
		select {
		case c.cmdWake <- struct{}{}:
		default:
		}
	}
}

func (c *Client) hasFeature(f string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.features[f]
}

// capabilities lists the command types this device can carry out.
func (c *Client) capabilities() []string {
	var out []string
	add := func(ok bool, t string) {
		if ok {
			out = append(out, t)
		}
	}
	add(c.opts.SelectSource != nil, fleetapi.CmdSelectSource)
	add(c.opts.Identify != nil, fleetapi.CmdIdentify)
	add(c.opts.Restart != nil, fleetapi.CmdRestart)
	add(c.opts.Reboot != nil, fleetapi.CmdReboot)
	add(c.opts.Sections != nil, fleetapi.CmdSetSection)
	add(c.opts.Snapshot != nil, fleetapi.CmdPreview)
	add(c.opts.Control != nil, fleetapi.CmdPresentation)
	add(c.hasUpdater, fleetapi.CapOSUpdate)
	return out
}

// commandLoop long-polls for commands while the client is enabled, enrolled
// and the orchestrator supports it. The heartbeat loop handles enrollment
// and re-enrollment; this loop just waits until that has happened.
func (c *Client) commandLoop(ctx context.Context) {
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		s := c.snapshot()
		c.mu.Lock()
		cred := c.cred
		ready := c.features[fleetapi.FeatureCommands]
		c.mu.Unlock()
		if !s.Enabled || cred == nil || cred.URL != s.URL || !ready {
			select {
			case <-ctx.Done():
				return
			case <-c.cmdWake:
			case <-time.After(30 * time.Second):
			}
			continue
		}
		err := c.pollOnce(ctx, s, cred)
		if err == nil {
			backoff = 0
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errUnauthorized) {
			c.poke() // let the heartbeat loop find out and re-enroll
		}
		if backoff == 0 {
			backoff = 2 * time.Second
		} else {
			backoff = min(backoff*2, c.opts.MaxBackoff)
		}
		c.log.Debug("command poll failed", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-c.cmdWake:
		case <-time.After(backoff):
		}
	}
}

// pollOnce waits for commands, runs them and reports the results.
func (c *Client) pollOnce(ctx context.Context, s Settings, cred *Credential) error {
	hc, err := httpClient(s)
	if err != nil {
		return err
	}
	var poll fleetapi.CommandPoll
	path := "/api/v1/device/commands?wait=" + pollWait.String()
	if err := c.call(ctx, hc, cred, "GET", path, nil, &poll); err != nil {
		return err
	}
	c.mu.Lock()
	if poll.Watch {
		started := time.Now().After(c.watchUntil)
		c.watchUntil = time.Now().Add(watchGrace)
		if poll.PreviewSeconds > 0 {
			every := time.Duration(poll.PreviewSeconds) * time.Second
			// Someone opened the room's own page while it was on the
			// slower Screens page: send the next preview now.
			started = started || every < c.previewEvery
			c.previewEvery = every
		}
		if started {
			select {
			case c.previewWake <- struct{}{}:
			default:
			}
		}
	} else {
		c.watchUntil = time.Time{}
	}
	c.mu.Unlock()
	// Restart and reboot act only once every command in the batch has run
	// and been acknowledged, so none of them is lost.
	var afters []func()
	for _, cmd := range poll.Commands {
		res, after := c.execute(ctx, hc, cred, cmd)
		if res.OK {
			c.log.Info("orchestrator command done", "id", cmd.ID, "type", cmd.Type)
		} else {
			c.log.Warn("orchestrator command failed", "id", cmd.ID, "type", cmd.Type, "err", res.Error)
		}
		if err := c.call(ctx, hc, cred, "POST", fmt.Sprintf("/api/v1/device/commands/%d/result", cmd.ID), res, nil); err != nil {
			c.log.Warn("reporting command result failed", "id", cmd.ID, "err", err)
		}
		if after != nil {
			afters = append(afters, after)
		}
	}
	for _, after := range afters {
		after()
	}
	if len(poll.Commands) > 0 {
		c.poke() // heartbeat now so the orchestrator shows the new state
	}
	return nil
}

var errNotSupported = errors.New("this device can't do that (not supported by its software)")

// execute runs one command. after, if set, runs once the result has been
// reported (restart and reboot acknowledge before acting).
func (c *Client) execute(ctx context.Context, hc *http.Client, cred *Credential, cmd fleetapi.Command) (fleetapi.CommandResult, func()) {
	fail := func(err error) (fleetapi.CommandResult, func()) {
		return fleetapi.CommandResult{Error: err.Error()}, nil
	}
	ok := func(msg string) (fleetapi.CommandResult, func()) {
		return fleetapi.CommandResult{OK: true, Message: msg}, nil
	}
	later := func(f func() error, msg string) (fleetapi.CommandResult, func()) {
		if f == nil {
			return fail(errNotSupported)
		}
		return fleetapi.CommandResult{OK: true, Message: msg}, func() {
			time.Sleep(300 * time.Millisecond)
			if err := f(); err != nil {
				c.log.Error(cmd.Type+" failed", "err", err)
			}
		}
	}
	switch cmd.Type {
	case fleetapi.CmdSelectSource:
		var a fleetapi.SelectSourceArgs
		if err := json.Unmarshal(cmd.Args, &a); err != nil || a.Source == "" {
			return fail(errors.New("no source given"))
		}
		if c.opts.SelectSource == nil {
			return fail(errNotSupported)
		}
		if err := c.opts.SelectSource(a.Source); err != nil {
			return fail(err)
		}
		return ok("Now showing " + a.Source)
	case fleetapi.CmdIdentify:
		if c.opts.Identify == nil {
			return fail(errNotSupported)
		}
		var a fleetapi.IdentifyArgs
		if len(cmd.Args) > 0 && string(cmd.Args) != "null" {
			if err := json.Unmarshal(cmd.Args, &a); err != nil {
				return fail(fmt.Errorf("bad arguments: %w", err))
			}
		}
		secs := identifySeconds(a.Seconds)
		if err := c.opts.Identify(ctx, time.Duration(secs)*time.Second); err != nil {
			return fail(err)
		}
		return ok(fmt.Sprintf("Showing this device's name for %d seconds", secs))
	case fleetapi.CmdRestart:
		return later(c.opts.Restart, "Restarting roomnode")
	case fleetapi.CmdReboot:
		return later(c.opts.Reboot, "Rebooting")
	case fleetapi.CmdSetSection:
		var a fleetapi.SetSectionArgs
		if err := json.Unmarshal(cmd.Args, &a); err != nil {
			return fail(fmt.Errorf("bad arguments: %w", err))
		}
		if err := c.setSection(a); err != nil {
			return fail(err)
		}
		return ok("Saved")
	case fleetapi.CmdPresentation:
		var a fleetapi.PresentationArgs
		if err := json.Unmarshal(cmd.Args, &a); err != nil || a.Action == "" {
			return fail(errors.New("no action given"))
		}
		if c.opts.Control == nil {
			return fail(errNotSupported)
		}
		if a.By == "" {
			a.By = "orchestrator"
		}
		if err := c.opts.Control(a); err != nil {
			return fail(err)
		}
		c.poke() // report the change now, not at the next heartbeat
		return ok("Done")
	case fleetapi.CmdPreview:
		if c.opts.Snapshot == nil {
			return fail(errNotSupported)
		}
		if err := c.uploadPreview(ctx, hc, cred); errors.Is(err, errNoScreen) {
			return fail(errors.New("no screen is connected to this device"))
		} else if err != nil {
			return fail(err)
		}
		return ok("Preview updated")
	}
	return fail(fmt.Errorf("unknown command %q (update roomnode on this device)", cmd.Type))
}

// identifySeconds applies the default (15 s) and limits (5..120 s).
func identifySeconds(n int) int {
	switch {
	case n == 0:
		return 15
	case n < 5:
		return 5
	case n > 120:
		return 120
	}
	return n
}

// setSection applies a settings change the way the device dashboard's form
// does: the values are overlaid on the current settings, and password
// fields that are absent, empty or masked keep their stored secret.
func (c *Client) setSection(a fleetapi.SetSectionArgs) error {
	if c.opts.Sections == nil {
		return errNotSupported
	}
	if a.Section == c.Name() {
		return errors.New("the orchestrator connection can only be changed on the device itself")
	}
	var sec config.Section
	for _, s := range c.opts.Sections.Sections() {
		if s.Name() == a.Section {
			sec = s
			break
		}
	}
	if sec == nil {
		return fmt.Errorf("no settings called %q on this device", a.Section)
	}
	raw, err := json.Marshal(mergeValues(sec, a.Values))
	if err != nil {
		return err
	}
	return c.opts.Sections.Set(a.Section, raw)
}

// mergeValues overlays vals on sec's current (public) settings. Password
// fields are left out unless given a new value, so the section keeps its
// stored secret; masked values sent back mean "unchanged".
func mergeValues(sec config.Section, vals map[string]any) map[string]any {
	secret := map[string]bool{}
	if sch, ok := sec.(config.Schema); ok {
		for _, f := range sch.Fields() {
			if f.Type == "password" {
				secret[f.Key] = true
			}
		}
	}
	cur := toMap(sec.Get())
	for k := range secret {
		delete(cur, k)
	}
	for k, v := range vals {
		s, isStr := v.(string)
		if isStr && s == fleetapi.Masked {
			continue // a masked secret sent back: keep it
		}
		if secret[k] && isStr && s == "" {
			continue
		}
		cur[k] = v
	}
	return cur
}

// schemaReport describes every section but "fleet" (which the
// orchestrator may not change). Secrets are masked: password fields by
// schema, and secret-looking keys of sections without a schema.
func (c *Client) schemaReport() (fleetapi.SchemaReport, bool) {
	if c.opts.Sections == nil {
		return fleetapi.SchemaReport{}, false
	}
	rep := fleetapi.SchemaReport{Sections: []fleetapi.SectionSchema{}}
	for _, sec := range c.opts.Sections.Sections() {
		if sec.Name() == c.Name() {
			continue
		}
		ss := fleetapi.SectionSchema{Name: sec.Name(), Title: sec.Title(), Values: toMap(sec.Get())}
		if g, ok := sec.(interface{ Group() string }); ok {
			ss.Group = g.Group()
		}
		if sch, ok := sec.(config.Schema); ok {
			ss.Fields = sch.Fields()
		}
		fleetapi.MaskValues(ss.Values, ss.Fields)
		rep.Sections = append(rep.Sections, ss)
	}
	b, _ := json.Marshal(rep.Sections)
	sum := sha256.Sum256(b)
	rep.Hash = hex.EncodeToString(sum[:12])
	return rep, true
}

func (c *Client) reportSchema(ctx context.Context, hc *http.Client, cred *Credential, serverHash string) error {
	rep, ok := c.schemaReport()
	if !ok || rep.Hash == serverHash {
		return nil
	}
	if err := c.call(ctx, hc, cred, "POST", "/api/v1/device/schema", rep, nil); err != nil {
		return err
	}
	c.mu.Lock()
	c.schemaSent = rep.Hash
	c.mu.Unlock()
	return nil
}

// previewLoop uploads a screen preview every previewEvery while someone is
// watching the device in the orchestrator.
func (c *Client) previewLoop(ctx context.Context) {
	for {
		wait := time.Minute
		c.mu.Lock()
		watching := time.Now().Before(c.watchUntil)
		every := c.previewEvery
		cred := c.cred
		c.mu.Unlock()
		if watching && c.opts.Snapshot != nil && cred != nil && c.hasFeature(fleetapi.FeatureCommands) {
			wait = every
			if hc, err := httpClient(c.snapshot()); err == nil {
				if err := c.uploadPreview(ctx, hc, cred); err != nil {
					c.log.Debug("preview upload failed", "err", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-c.previewWake:
		case <-time.After(wait):
		}
	}
}

// maxPreview caps a preview upload; the orchestrator enforces the same.
const maxPreview = 2 << 20

// errNoScreen: no monitor is connected, so there is nothing to preview.
var errNoScreen = errors.New("no screen connected")

// isNoScreen recognises the screen capturer's "no monitor" error.
// TODO: errors.Is(err, screen.ErrNoScreen) once internal/screen exports it.
func isNoScreen(err error) bool {
	return err != nil && (errors.Is(err, errNoScreen) || strings.Contains(err.Error(), "no screen connected"))
}

// screenProbeEvery is how often the heartbeat checks for a monitor when
// no preview has been taken lately.
var screenProbeEvery = 2 * time.Minute

// noteScreen records what a snapshot said about the monitor and reports
// whether that changed. Other errors say nothing either way.
func (c *Client) noteScreen(err error) bool {
	st := fleetapi.DisplayOK
	if isNoScreen(err) {
		st = fleetapi.DisplayNone
	} else if err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	changed := c.screenState != "" && c.screenState != st
	c.screenState, c.screenAt = st, time.Now()
	return changed
}

// displayState is Status.Display: from the last snapshot, or a fresh one
// when that is older than screenProbeEvery.
func (c *Client) displayState() string {
	if c.opts.Snapshot == nil {
		return ""
	}
	c.mu.Lock()
	st, at := c.screenState, c.screenAt
	c.mu.Unlock()
	if st != "" && time.Since(at) < screenProbeEvery {
		return st
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, err := c.opts.Snapshot(ctx)
	cancel()
	c.noteScreen(err)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.screenState
}

func (c *Client) uploadPreview(ctx context.Context, hc *http.Client, cred *Credential) error {
	if c.opts.Snapshot == nil {
		return errNotSupported
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	img, err := c.opts.Snapshot(sctx)
	cancel()
	if c.noteScreen(err) {
		c.poke() // tell the orchestrator the monitor came or went
	}
	if isNoScreen(err) {
		return errNoScreen
	}
	if err != nil {
		return fmt.Errorf("screenshot: %w", err)
	}
	if len(img) == 0 || len(img) > maxPreview {
		return fmt.Errorf("screenshot: %d bytes (must be 1..%d)", len(img), maxPreview)
	}
	ct := http.DetectContentType(img)
	if ct != "image/jpeg" && ct != "image/png" {
		return fmt.Errorf("screenshot: got %s, want a JPEG or PNG", ct)
	}
	return c.send(ctx, hc, cred, "PUT", "/api/v1/device/preview", ct, bytes.NewReader(img), nil)
}

func toMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}
