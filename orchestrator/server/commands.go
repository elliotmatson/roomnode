package server

// The command channel. Devices are behind NAT, so an admin's command is
// queued in the commands table and the device picks it up through a
// long-poll (GET /api/v1/device/commands?wait=25s) that the hub wakes as
// soon as something is queued. The device runs it and posts a result, which
// wakes anyone waiting for it (the UI waits a few seconds so a click shows
// its outcome). The hub also tracks who is looking at which device so the
// device knows when to upload screen previews, and holds the latest preview
// per device in memory.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

const (
	maxPollWait     = 30 * time.Second
	watchedPollWait = 10 * time.Second // re-poll sooner while watched so Watch stays fresh
	watchFor        = 20 * time.Second // a page view or live refresh counts as watching this long
	previewSeconds  = 4
	glanceSeconds   = 15              // previews for the Screens page, slower than a room's page
	queuedTTL       = 2 * time.Minute // a device that's offline longer doesn't get stale clicks
	sentTTL         = 4 * time.Minute // no answer after being picked up
	maxPreviewBytes = 2 << 20
	keepCommands    = 50 // per device
)

type preview struct {
	img   []byte
	ctype string
	at    time.Time
}

type hub struct {
	mu       sync.Mutex
	polls    map[string]map[chan struct{}]struct{}
	lastPoll map[string]time.Time
	watch    map[string]time.Time
	glance   map[string]time.Time // shown on the Screens page
	results  map[int64]map[chan struct{}]struct{}
	previews map[string]preview
}

func newHub() *hub {
	return &hub{
		polls:    map[string]map[chan struct{}]struct{}{},
		lastPoll: map[string]time.Time{},
		watch:    map[string]time.Time{},
		glance:   map[string]time.Time{},
		results:  map[int64]map[chan struct{}]struct{}{},
		previews: map[string]preview{},
	}
}

func subscribe[K comparable](m map[K]map[chan struct{}]struct{}, k K) chan struct{} {
	ch := make(chan struct{}, 1)
	if m[k] == nil {
		m[k] = map[chan struct{}]struct{}{}
	}
	m[k][ch] = struct{}{}
	return ch
}

func broadcast[K comparable](m map[K]map[chan struct{}]struct{}, k K) {
	for ch := range m[k] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// waitDevice registers a long-poll; call done when it returns.
func (h *hub) waitDevice(id string) (ch chan struct{}, done func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch = subscribe(h.polls, id)
	h.lastPoll[id] = time.Now()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.polls[id], ch)
		if len(h.polls[id]) == 0 {
			delete(h.polls, id)
		}
		h.lastPoll[id] = time.Now()
	}
}

func (h *hub) wakeDevice(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	broadcast(h.polls, id)
}

// live reports whether the device holds the command channel open (or did
// a moment ago, between polls).
func (h *hub) live(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.polls[id]) > 0 || time.Since(h.lastPoll[id]) < 5*time.Second
}

// watched marks that someone is looking at the device; the first look in a
// while wakes its long-poll so previews start right away.
func (h *hub) watched(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	was := time.Now().Before(h.watch[id])
	h.watch[id] = time.Now().Add(watchFor)
	if !was {
		broadcast(h.polls, id)
	}
}

// glanced marks a room as shown on the Screens page: it sends previews,
// but slower than for its own page.
func (h *hub) glanced(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	was := h.levelLocked(id)
	h.glance[id] = time.Now().Add(watchFor)
	if was == 0 {
		broadcast(h.polls, id)
	}
}

func (h *hub) watching(id string) bool { return h.previewEvery(id) > 0 }

// previewEvery is how often the room should send a preview, in seconds; 0
// when nobody is looking.
func (h *hub) previewEvery(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.levelLocked(id)
}

func (h *hub) levelLocked(id string) int {
	now := time.Now()
	switch {
	case now.Before(h.watch[id]):
		return previewSeconds
	case now.Before(h.glance[id]):
		return glanceSeconds
	}
	return 0
}

func (h *hub) waitResult(cmd int64) (chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := subscribe(h.results, cmd)
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.results[cmd], ch)
		if len(h.results[cmd]) == 0 {
			delete(h.results, cmd)
		}
	}
}

func (h *hub) resultReady(cmd int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	broadcast(h.results, cmd)
}

func (h *hub) setPreview(id string, p preview) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.previews[id] = p
}

func (h *hub) preview(id string) (preview, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.previews[id]
	return p, ok
}

func (h *hub) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.previews, id)
	delete(h.watch, id)
	delete(h.glance, id)
	broadcast(h.polls, id)
}

// ---- commands ----

// commandInfo is a command as the admin API and UI see it.
type commandInfo struct {
	ID        int64           `json:"id"`
	DeviceID  string          `json:"device_id"`
	Type      string          `json:"type"`
	Args      json.RawMessage `json:"args,omitempty"`
	State     string          `json:"state"` // queued, sending, sent, done, failed, expired
	Message   string          `json:"message,omitempty"`
	CreatedBy string          `json:"created_by,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	SentAt    *time.Time      `json:"sent_at,omitempty"`
	DoneAt    *time.Time      `json:"done_at,omitempty"`
}

// Finished reports whether the command has reached a final state.
func (c commandInfo) Finished() bool {
	return c.State == "done" || c.State == "failed" || c.State == "expired"
}

var commandTypes = map[string]bool{
	fleetapi.CmdSelectSource: true, fleetapi.CmdIdentify: true, fleetapi.CmdRestart: true,
	fleetapi.CmdReboot: true, fleetapi.CmdSetSection: true, fleetapi.CmdPreview: true,
	fleetapi.CmdPresentation: true,
}

// presActions are the actions of a presentation command.
var presActions = map[string]bool{"next": true, "previous": true, "pause": true, "resume": true, "play": true, "source": true, "schedule": true}

var errNoDevice = errors.New("no such device")

// EnqueueCommand queues a command for a device and wakes its long-poll.
func (s *Server) EnqueueCommand(ctx context.Context, deviceID, typ string, args any, by string) (commandInfo, error) {
	if !commandTypes[typ] {
		return commandInfo{}, fmt.Errorf("unknown command type %q", typ)
	}
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM devices WHERE id=?`, deviceID).Scan(&one); err != nil {
		return commandInfo{}, errNoDevice
	}
	raw := []byte("{}")
	if args != nil {
		var err error
		if raw, err = json.Marshal(args); err != nil {
			return commandInfo{}, err
		}
	}
	if err := validateArgs(typ, raw); err != nil {
		return commandInfo{}, err
	}
	now := s.now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO commands(device_id,type,args_json,created_by,created_at) VALUES(?,?,?,?,?)`,
		deviceID, typ, string(raw), by, now.Unix())
	if err != nil {
		return commandInfo{}, err
	}
	id, _ := res.LastInsertId()
	s.db.ExecContext(ctx, `DELETE FROM commands WHERE device_id=? AND id NOT IN
		(SELECT id FROM commands WHERE device_id=? ORDER BY id DESC LIMIT ?)`, deviceID, deviceID, keepCommands)
	s.hub.wakeDevice(deviceID)
	s.log.Info("command queued", "device", deviceID, "type", typ, "id", id, "by", by)
	return s.loadCommand(ctx, id)
}

func validateArgs(typ string, raw json.RawMessage) error {
	switch typ {
	case fleetapi.CmdSelectSource:
		var a fleetapi.SelectSourceArgs
		if json.Unmarshal(raw, &a) != nil || a.Source == "" {
			return errors.New(`select_source needs {"source": "<name>"}`)
		}
	case fleetapi.CmdSetSection:
		var a fleetapi.SetSectionArgs
		if json.Unmarshal(raw, &a) != nil || a.Section == "" || a.Values == nil {
			return errors.New(`set_section needs {"section": "<name>", "values": {...}}`)
		}
		if a.Section == "fleet" {
			return errors.New("the fleet connection can only be changed on the device itself")
		}
	case fleetapi.CmdPresentation:
		var a fleetapi.PresentationArgs
		if json.Unmarshal(raw, &a) != nil || !presActions[a.Action] {
			return errors.New(`presentation needs {"action": "next|previous|pause|resume|play|source|schedule"}`)
		}
		if a.Action == "source" && a.Source == "" {
			return errors.New(`presentation "source" needs {"source": "<name>"}`)
		}
		if a.Minutes < 0 || a.Minutes > 24*60 {
			return errors.New("minutes must be 0 (until changed) to 1440")
		}
	case fleetapi.CmdIdentify:
		// Optional {"seconds": n}: 0 means the device's default (15 s); the
		// device clamps the rest to 5..120.
		if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
			return nil
		}
		var a identifyArgs
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(&a) != nil || a.Seconds < 0 || a.Seconds > maxIdentifySeconds {
			return fmt.Errorf(`identify takes {"seconds": 0..%d} (0: the device's default)`, maxIdentifySeconds)
		}
	}
	return nil
}

// identifyArgs are the arguments of an identify command (fleetapi's
// IdentifyArgs on newer builds): how long the screen shows the room's name.
type identifyArgs struct {
	Seconds int `json:"seconds,omitempty"`
}

const (
	identifySeconds    = 15  // what the UI's Identify button asks for
	maxIdentifySeconds = 120 // the device clamps to 5..120
)

const commandCols = `id,device_id,type,args_json,state,message,created_by,created_at,sent_at,done_at`

func scanCommand(sc interface{ Scan(...any) error }) (commandInfo, error) {
	var c commandInfo
	var args string
	var cr, sent, done int64
	if err := sc.Scan(&c.ID, &c.DeviceID, &c.Type, &args, &c.State, &c.Message, &c.CreatedBy, &cr, &sent, &done); err != nil {
		return c, err
	}
	c.Args = json.RawMessage(args)
	c.CreatedAt = time.Unix(cr, 0)
	if sent > 0 {
		t := time.Unix(sent, 0)
		c.SentAt = &t
	}
	if done > 0 {
		t := time.Unix(done, 0)
		c.DoneAt = &t
	}
	return c, nil
}

func (s *Server) expireCommands(ctx context.Context) {
	now := s.now()
	s.db.ExecContext(ctx, `UPDATE commands SET state='expired', done_at=?, message='The device was offline, so this was not done.'
		WHERE state IN ('queued','sending') AND created_at<?`, now.Unix(), now.Add(-queuedTTL).Unix())
	s.db.ExecContext(ctx, `UPDATE commands SET state='expired', done_at=?, message='The device did not answer.'
		WHERE state='sent' AND sent_at<?`, now.Unix(), now.Add(-sentTTL).Unix())
}

func (s *Server) loadCommand(ctx context.Context, id int64) (commandInfo, error) {
	s.expireCommands(ctx)
	return scanCommand(s.db.QueryRowContext(ctx, `SELECT `+commandCols+` FROM commands WHERE id=?`, id))
}

func (s *Server) recentCommands(ctx context.Context, deviceID string, n int) ([]commandInfo, error) {
	s.expireCommands(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT `+commandCols+` FROM commands WHERE device_id=? ORDER BY id DESC LIMIT ?`, deviceID, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []commandInfo{}
	for rows.Next() {
		c, err := scanCommand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// WaitCommand waits up to d for a command to finish and returns its state.
func (s *Server) WaitCommand(ctx context.Context, id int64, d time.Duration) (commandInfo, error) {
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	for {
		ch, done := s.hub.waitResult(id)
		c, err := s.loadCommand(ctx, id)
		if err != nil || c.Finished() {
			done()
			return c, err
		}
		select {
		case <-ch:
		case <-deadline.C:
			done()
			return c, nil
		case <-ctx.Done():
			done()
			return c, ctx.Err()
		}
		done()
	}
}

// claimCommands picks the device's queued commands and marks them
// 'sending': no other poll takes them, but they only count as sent once
// the response carrying them has been written (finishSend).
func (s *Server) claimCommands(ctx context.Context, deviceID string) ([]fleetapi.Command, error) {
	s.expireCommands(ctx)
	rows, err := s.db.QueryContext(ctx, `SELECT id,type,args_json,created_at FROM commands WHERE device_id=? AND state='queued' ORDER BY id LIMIT 20`, deviceID)
	if err != nil {
		return nil, err
	}
	var all []fleetapi.Command
	for rows.Next() {
		var c fleetapi.Command
		var args string
		var cr int64
		if err := rows.Scan(&c.ID, &c.Type, &args, &cr); err != nil {
			rows.Close()
			return nil, err
		}
		c.Args, c.CreatedAt = json.RawMessage(args), time.Unix(cr, 0)
		all = append(all, c)
	}
	rows.Close()
	out := []fleetapi.Command{}
	for _, c := range all {
		res, err := s.db.ExecContext(ctx, `UPDATE commands SET state='sending' WHERE id=? AND state='queued'`, c.ID)
		if err != nil {
			s.releaseCommands(ctx, out)
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			out = append(out, c)
		}
	}
	return out, nil
}

// finishSend records the outcome of writing claimed commands to the
// device: sent, or back in the queue for the next poll.
func (s *Server) finishSend(ctx context.Context, cmds []fleetapi.Command, delivered bool) {
	if !delivered {
		s.releaseCommands(ctx, cmds)
		return
	}
	for _, c := range cmds {
		// Only from 'sending': the device may already have answered.
		s.db.ExecContext(ctx, `UPDATE commands SET state='sent', sent_at=? WHERE id=? AND state='sending'`, s.now().Unix(), c.ID)
	}
}

func (s *Server) releaseCommands(ctx context.Context, cmds []fleetapi.Command) {
	for _, c := range cmds {
		s.db.ExecContext(ctx, `UPDATE commands SET state='queued' WHERE id=? AND state='sending'`, c.ID)
	}
}

// writePoll writes a long-poll answer and reports whether it reached the
// connection (written and flushed without error).
func writePoll(w http.ResponseWriter, resp fleetapi.CommandPoll) bool {
	b, err := json.Marshal(resp)
	if err != nil {
		return false
	}
	b = append(b, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(b); err != nil {
		return false
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	return true
}

// deviceCommands is the device long-poll.
func (s *Server) deviceCommands(w http.ResponseWriter, r *http.Request) {
	id := deviceID(r)
	wait, _ := time.ParseDuration(r.URL.Query().Get("wait"))
	wait = max(0, min(wait, maxPollWait))
	start := time.Now()
	everyAtStart := s.hub.previewEvery(id)
	if everyAtStart > 0 {
		wait = min(wait, watchedPollWait)
	}
	deadline := start.Add(wait)
	for {
		ch, done := s.hub.waitDevice(id)
		cmds, err := s.claimCommands(r.Context(), id)
		if err != nil {
			done()
			s.internal(w, err)
			return
		}
		every := s.hub.previewEvery(id)
		rem := time.Until(deadline)
		if len(cmds) > 0 || every != everyAtStart || rem <= 0 {
			done()
			resp := fleetapi.CommandPoll{Commands: cmds, Watch: every > 0, PreviewSeconds: every}
			ok := writePoll(w, resp)
			// The request context may be cancelled once the client has
			// gone; record the outcome regardless.
			s.finishSend(context.WithoutCancel(r.Context()), cmds, ok)
			if !ok && len(cmds) > 0 {
				s.log.Warn("command poll answer not delivered; commands requeued", "device", id, "n", len(cmds))
			}
			return
		}
		t := time.NewTimer(rem)
		select {
		case <-ch:
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
			done()
			return
		}
		t.Stop()
		done()
		// A deleted device must stop polling.
		if _, ok := s.deviceFromKey(r.Context(), bearer(r)); !ok {
			httpErr(w, http.StatusUnauthorized, "invalid device credential")
			return
		}
	}
}

func (s *Server) deviceCommandResult(w http.ResponseWriter, r *http.Request) {
	cid, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httpErr(w, http.StatusBadRequest, "bad command id")
		return
	}
	var res fleetapi.CommandResult
	if err := readJSON(r, &res); err != nil {
		badBody(w, err)
		return
	}
	state, msg := "done", res.Message
	if !res.OK {
		state, msg = "failed", res.Error
		if msg == "" {
			msg = "failed"
		}
	}
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	out, err := s.db.ExecContext(r.Context(), `UPDATE commands SET state=?, message=?, done_at=?
		WHERE id=? AND device_id=? AND state IN ('queued','sending','sent','expired')`, state, msg, s.now().Unix(), cid, deviceID(r))
	if err != nil {
		s.internal(w, err)
		return
	}
	if n, _ := out.RowsAffected(); n == 0 {
		httpErr(w, http.StatusNotFound, "no such open command")
		return
	}
	s.hub.resultReady(cid)
	w.WriteHeader(http.StatusNoContent)
}

// ---- schema ----

func (s *Server) deviceSchema(w http.ResponseWriter, r *http.Request) {
	var rep fleetapi.SchemaReport
	if err := readJSONLimit(r, &rep, 2*maxSchemaBytes); err != nil {
		badBody(w, err)
		return
	}
	// The device masks secrets; mask again in case an old or buggy one didn't.
	for i := range rep.Sections {
		if rep.Sections[i].Values == nil {
			rep.Sections[i].Values = map[string]any{}
		}
		fleetapi.MaskValues(rep.Sections[i].Values, rep.Sections[i].Fields)
	}
	b, err := json.Marshal(rep.Sections)
	if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(b) > maxSchemaBytes || len(rep.Hash) > 128 {
		httpErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("settings schema is too large (%d bytes at most)", maxSchemaBytes))
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `UPDATE devices SET schema_json=?, schema_hash=? WHERE id=?`, string(b), rep.Hash, deviceID(r)); err != nil {
		s.internal(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deviceSections returns the settings schema a device reported (nil if none).
func (s *Server) deviceSections(ctx context.Context, id string) ([]fleetapi.SectionSchema, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT schema_json FROM devices WHERE id=?`, id).Scan(&raw); err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	var out []fleetapi.SectionSchema
	err := json.Unmarshal([]byte(raw), &out)
	return out, err
}

func (s *Server) schemaHash(ctx context.Context, id string) string {
	var h string
	s.db.QueryRowContext(ctx, `SELECT schema_hash FROM devices WHERE id=?`, id).Scan(&h)
	return h
}

// knownSections merges the schemas of all devices (the most recently seen
// device wins) for the group and global settings forms. Values are dropped.
func (s *Server) knownSections(ctx context.Context) (map[string]fleetapi.SectionSchema, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT schema_json FROM devices WHERE schema_json<>'' ORDER BY last_seen`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]fleetapi.SectionSchema{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var secs []fleetapi.SectionSchema
		if json.Unmarshal([]byte(raw), &secs) != nil {
			continue
		}
		for _, sec := range secs {
			sec.Values = nil
			out[sec.Name] = sec
		}
	}
	return out, rows.Err()
}

// ---- preview ----

func (s *Server) devicePreview(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxPreviewBytes+1))
	if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(b) == 0 || len(b) > maxPreviewBytes {
		httpErr(w, http.StatusRequestEntityTooLarge, "preview must be 1 byte to 2 MiB")
		return
	}
	ct := http.DetectContentType(b)
	if ct != "image/jpeg" && ct != "image/png" {
		httpErr(w, http.StatusUnsupportedMediaType, "preview must be a JPEG or PNG")
		return
	}
	s.hub.setPreview(deviceID(r), preview{img: b, ctype: ct, at: s.now()})
	w.WriteHeader(http.StatusNoContent)
}

// previewGet serves the latest preview to admins (and counts as watching).
func (s *Server) previewGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.hub.watched(id)
	p, ok := s.hub.preview(id)
	if !ok {
		httpErr(w, http.StatusNotFound, "no preview yet")
		return
	}
	w.Header().Set("Content-Type", p.ctype)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Last-Modified", p.at.UTC().Format(http.TimeFormat))
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(p.img))
}

// ---- admin API ----

func (s *Server) postCommandH(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type string          `json:"type"`
		Args json.RawMessage `json:"args"`
	}
	if err := readJSON(r, &req); err != nil {
		badBody(w, err)
		return
	}
	var args any
	if len(req.Args) > 0 {
		args = req.Args
	}
	c, err := s.EnqueueCommand(r.Context(), r.PathValue("id"), req.Type, args, s.who(r))
	if errors.Is(err, errNoDevice) {
		httpErr(w, http.StatusNotFound, err.Error())
		return
	} else if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if d, _ := time.ParseDuration(r.URL.Query().Get("wait")); d > 0 {
		c, _ = s.WaitCommand(r.Context(), c.ID, min(d, maxPollWait))
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) listCommandsH(w http.ResponseWriter, r *http.Request) {
	c, err := s.recentCommands(r.Context(), r.PathValue("id"), keepCommands)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) getCommandH(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("cid"), 10, 64)
	if err != nil {
		httpErr(w, http.StatusBadRequest, "bad command id")
		return
	}
	var c commandInfo
	if d, _ := time.ParseDuration(r.URL.Query().Get("wait")); d > 0 {
		c, err = s.WaitCommand(r.Context(), id, min(d, maxPollWait))
	} else {
		c, err = s.loadCommand(r.Context(), id)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && c.DeviceID != r.PathValue("id")) {
		httpErr(w, http.StatusNotFound, "no such command")
		return
	} else if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) getSchemaH(w http.ResponseWriter, r *http.Request) {
	secs, err := s.deviceSections(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		httpErr(w, http.StatusNotFound, "no such device")
		return
	} else if err != nil {
		s.internal(w, err)
		return
	}
	if secs == nil {
		secs = []fleetapi.SectionSchema{}
	}
	writeJSON(w, http.StatusOK, fleetapi.SchemaReport{Hash: s.schemaHash(r.Context(), r.PathValue("id")), Sections: secs})
}
