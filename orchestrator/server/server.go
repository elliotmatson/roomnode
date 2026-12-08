// Package server is the roomnode orchestrator: device inventory, enrollment,
// layered config push, content hosting and staged RAUC rollouts.
package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// Options configure a Server.
type Options struct {
	DBPath     string // SQLite file
	ContentDir string // uploaded content files
	// AdminPassword is the local admin password: the only login without
	// OIDC, and the break-glass login with it. Required unless OIDC is set.
	AdminPassword string
	// PublicURL is how admins reach the orchestrator, e.g.
	// https://roomnode.example.ts.net. It sets the OIDC callback URL and,
	// when https, marks cookies Secure even if TLS ends at a proxy.
	PublicURL     string
	OIDC          *OIDCConfig // optional single sign-on
	PollSeconds   int         // heartbeat interval suggested to devices (default 30)
	AdminTokenTTL time.Duration
	Logger        *slog.Logger
	Now           func() time.Time // for tests
}

// Server is the orchestrator.
type Server struct {
	db      *sql.DB
	opts    Options
	log     *slog.Logger
	now     func() time.Time
	hub     *hub
	oidc    *oidcProvider
	limiter *auth.Limiter
	pages   map[string]*template.Template
}

// New opens the database and returns a Server.
func New(opts Options) (*Server, error) {
	opts.PublicURL = strings.TrimRight(opts.PublicURL, "/")
	if opts.AdminPassword == "" && opts.OIDC == nil {
		return nil, errors.New("set an admin password, single sign-on (OIDC), or both")
	}
	if opts.PollSeconds <= 0 {
		opts.PollSeconds = 30
	}
	if opts.AdminTokenTTL <= 0 {
		opts.AdminTokenTTL = 24 * time.Hour
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, log: opts.Logger, now: opts.Now, hub: newHub(), limiter: auth.NewLimiter(8, 10*time.Minute)}
	if opts.OIDC != nil {
		cfg := *opts.OIDC
		if cfg.RedirectURL == "" && opts.PublicURL != "" {
			cfg.RedirectURL = opts.PublicURL + "/ui/auth/callback"
		}
		var err error
		if s.oidc, err = newOIDC(cfg, opts.Now); err != nil {
			return nil, err
		}
	}
	pages, err := parsePages()
	if err != nil {
		return nil, err
	}
	s.pages = pages
	if err := os.MkdirAll(opts.ContentDir, 0o755); err != nil {
		return nil, err
	}
	db, err := openDB(opts.DBPath)
	if err != nil {
		return nil, err
	}
	s.db = db
	return s, nil
}

// Close releases the database.
func (s *Server) Close() error { return s.db.Close() }

// Handler returns the HTTP handler for the whole orchestrator.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)

	// Device API.
	mux.HandleFunc("POST /api/v1/enroll", s.enroll)
	mux.HandleFunc("POST /api/v1/device/heartbeat", s.device(s.heartbeat))
	mux.HandleFunc("GET /api/v1/device/config", s.device(s.deviceConfig))
	mux.HandleFunc("POST /api/v1/device/config/applied", s.device(s.configApplied))
	mux.HandleFunc("POST /api/v1/device/update/result", s.device(s.updateResult))
	mux.HandleFunc("GET /api/v1/device/commands", s.device(s.deviceCommands))
	mux.HandleFunc("POST /api/v1/device/commands/{id}/result", s.device(s.deviceCommandResult))
	mux.HandleFunc("POST /api/v1/device/schema", s.device(s.deviceSchema))
	mux.HandleFunc("PUT /api/v1/device/preview", s.device(s.devicePreview))
	mux.HandleFunc("GET /content/{name}", s.contentGet)

	// Admin API.
	mux.HandleFunc("POST /api/v1/login", s.login)
	a := func(p string, h http.HandlerFunc) { mux.HandleFunc(p, s.admin(h)) }
	a("GET /api/v1/devices", s.listDevicesH)
	a("GET /api/v1/devices/{id}", s.getDeviceH)
	a("PATCH /api/v1/devices/{id}", s.patchDevice)
	a("DELETE /api/v1/devices/{id}", s.deleteDevice)
	a("GET /api/v1/devices/{id}/schema", s.getSchemaH)
	a("GET /api/v1/devices/{id}/preview", s.previewGet)
	a("GET /api/v1/devices/{id}/commands", s.listCommandsH)
	a("POST /api/v1/devices/{id}/commands", s.postCommandH)
	a("GET /api/v1/devices/{id}/commands/{cid}", s.getCommandH)
	a("GET /api/v1/enrollment-tokens", s.listTokens)
	a("POST /api/v1/enrollment-tokens", s.createToken)
	a("GET /api/v1/groups", s.listGroupsH)
	a("PUT /api/v1/groups/{name}", s.putGroup)
	a("DELETE /api/v1/groups/{name}", s.deleteGroup)
	a("GET /api/v1/global-config", s.getGlobal)
	a("PUT /api/v1/global-config", s.putGlobal)
	a("GET /api/v1/content", s.listContentH)
	a("POST /api/v1/content", s.uploadContent)
	a("DELETE /api/v1/content/{name}", s.deleteContent)
	a("GET /api/v1/releases", s.listReleasesH)
	a("POST /api/v1/releases", s.createRelease)
	a("GET /api/v1/rollouts", s.listRolloutsH)
	a("POST /api/v1/rollouts", s.createRollout)
	a("POST /api/v1/rollouts/{id}/advance", s.advanceRollout)
	a("POST /api/v1/rollouts/{id}/halt", s.haltRollout)

	s.uiRoutes(mux)
	return mux
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20))
	return dec.Decode(v)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.log.Error("internal error", "err", err)
	httpErr(w, http.StatusInternalServerError, "internal error")
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.db.PingContext(r.Context()); err != nil {
		httpErr(w, http.StatusServiceUnavailable, "db: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---- auth ----

type ctxKey int

const deviceIDKey ctxKey = 0

func (s *Server) device(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.deviceFromKey(r.Context(), bearer(r))
		if !ok {
			httpErr(w, http.StatusUnauthorized, "invalid device credential")
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), deviceIDKey, id)))
	}
}

func (s *Server) deviceFromKey(ctx context.Context, key string) (string, bool) {
	if key == "" {
		return "", false
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM devices WHERE key_hash=?`, hashSecret(key)).Scan(&id)
	return id, err == nil
}

func deviceID(r *http.Request) string { return r.Context().Value(deviceIDKey).(string) }

// ---- enrollment ----

type tokenReq struct {
	Label     string   `json:"label"`
	Reusable  bool     `json:"reusable"`
	Groups    []string `json:"groups"`
	ExpiresIn string   `json:"expires_in"` // Go duration, e.g. "72h"; empty = never
}

type tokenInfo struct {
	ID        int64      `json:"id"`
	Label     string     `json:"label"`
	Reusable  bool       `json:"reusable"`
	Groups    []string   `json:"groups"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	UsedAt    *time.Time `json:"used_at,omitempty"`
	Uses      int        `json:"uses"`
	Token     string     `json:"token,omitempty"` // only on create
}

// CreateEnrollmentToken makes a token; the plaintext is returned once.
func (s *Server) CreateEnrollmentToken(ctx context.Context, req tokenReq) (tokenInfo, error) {
	var exp int64
	info := tokenInfo{Label: req.Label, Reusable: req.Reusable, Groups: req.Groups}
	if req.ExpiresIn != "" {
		d, err := time.ParseDuration(req.ExpiresIn)
		if err != nil {
			return info, fmt.Errorf("expires_in: %w", err)
		}
		t := s.now().Add(d)
		exp = t.Unix()
		info.ExpiresAt = &t
	}
	if info.Groups == nil {
		info.Groups = []string{}
	}
	g, _ := json.Marshal(info.Groups)
	tok := randomToken("rne_")
	res, err := s.db.ExecContext(ctx, `INSERT INTO enrollment_tokens(token_hash,label,reusable,groups_json,expires_at,created_at) VALUES(?,?,?,?,?,?)`,
		hashSecret(tok), req.Label, req.Reusable, string(g), exp, s.now().Unix())
	if err != nil {
		return info, err
	}
	info.ID, _ = res.LastInsertId()
	info.Token = tok
	return info, nil
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	var req tokenReq
	if err := readJSON(r, &req); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := s.CreateEnrollmentToken(r.Context(), req)
	if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) listTokensData(ctx context.Context) ([]tokenInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,label,reusable,groups_json,expires_at,used_at,uses FROM enrollment_tokens ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []tokenInfo{}
	for rows.Next() {
		var t tokenInfo
		var g string
		var exp int64
		var used sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Label, &t.Reusable, &g, &exp, &used, &t.Uses); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(g), &t.Groups)
		if exp > 0 {
			e := time.Unix(exp, 0)
			t.ExpiresAt = &e
		}
		if used.Valid {
			u := time.Unix(used.Int64, 0)
			t.UsedAt = &u
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	t, err := s.listTokensData(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	var req fleetapi.EnrollRequest
	if err := readJSON(r, &req); err != nil || req.Token == "" {
		httpErr(w, http.StatusBadRequest, "token required")
		return
	}
	now := s.now().Unix()
	th := hashSecret(req.Token)
	// Atomically claim the token: single-use tokens can only be claimed once.
	res, err := s.db.ExecContext(r.Context(), `UPDATE enrollment_tokens SET used_at=?, uses=uses+1
		WHERE token_hash=? AND (reusable=1 OR used_at IS NULL) AND (expires_at=0 OR expires_at>?)`, now, th, now)
	if err != nil {
		s.internal(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		httpErr(w, http.StatusForbidden, "enrollment token invalid, expired or already used")
		return
	}
	var groups string
	if err := s.db.QueryRowContext(r.Context(), `SELECT groups_json FROM enrollment_tokens WHERE token_hash=?`, th).Scan(&groups); err != nil {
		s.internal(w, err)
		return
	}
	id := randomToken("dev_")[:20]
	key := randomToken("rnd_")
	st, _ := json.Marshal(fleetapi.Status{Hostname: req.Hostname, Model: req.Model, Arch: req.Arch, Version: req.Version})
	if _, err := s.db.ExecContext(r.Context(), `INSERT INTO devices(id,key_hash,status_json,groups_json,enrolled_at,last_seen) VALUES(?,?,?,?,?,?)`,
		id, hashSecret(key), string(st), groups, now, now); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("device enrolled", "id", id, "hostname", req.Hostname)
	writeJSON(w, http.StatusOK, fleetapi.EnrollResponse{DeviceID: id, APIKey: key})
}

// ---- devices ----

func (s *Server) loadDevice(ctx context.Context, id string) (fleetapi.Device, error) {
	var d fleetapi.Device
	var st, g, c string
	var seen, enr int64
	err := s.db.QueryRowContext(ctx, `SELECT id,label,status_json,groups_json,config_json,applied_version,config_error,last_seen,enrolled_at FROM devices WHERE id=?`, id).
		Scan(&d.ID, &d.Label, &st, &g, &c, &d.AppliedConfigVersion, &d.ConfigError, &seen, &enr)
	if err != nil {
		return d, err
	}
	json.Unmarshal([]byte(st), &d.Status)
	json.Unmarshal([]byte(g), &d.Groups)
	if d.Groups == nil {
		d.Groups = []string{}
	}
	d.Config = json.RawMessage(c)
	d.LastSeen, d.EnrolledAt = time.Unix(seen, 0), time.Unix(enr, 0)
	d.Live = s.hub.live(d.ID)
	return d, nil
}

func (s *Server) listDevices(ctx context.Context) ([]fleetapi.Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM devices ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	out := []fleetapi.Device{}
	for _, id := range ids {
		d, err := s.loadDevice(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, v, err := s.desiredConfig(ctx, d); err == nil {
			d.DesiredConfigVersion = v
		}
		out = append(out, d)
	}
	return out, nil
}

func (s *Server) listDevicesH(w http.ResponseWriter, r *http.Request) {
	d, err := s.listDevices(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) getDeviceH(w http.ResponseWriter, r *http.Request) {
	d, err := s.loadDevice(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		httpErr(w, http.StatusNotFound, "no such device")
		return
	} else if err != nil {
		s.internal(w, err)
		return
	}
	if _, v, err := s.desiredConfig(r.Context(), d); err == nil {
		d.DesiredConfigVersion = v
	}
	writeJSON(w, http.StatusOK, d)
}

func validObject(raw json.RawMessage) bool {
	var m map[string]any
	return json.Unmarshal(raw, &m) == nil && m != nil
}

func (s *Server) patchDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label  *string         `json:"label"`
		Groups *[]string       `json:"groups"`
		Config json.RawMessage `json:"config"`
	}
	if err := readJSON(r, &req); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	if _, err := s.loadDevice(r.Context(), id); err != nil {
		httpErr(w, http.StatusNotFound, "no such device")
		return
	}
	if req.Label != nil {
		if err := s.setDeviceLabel(r.Context(), id, *req.Label); err != nil {
			httpErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.Groups != nil {
		if err := s.setDeviceGroups(r.Context(), id, *req.Groups); err != nil {
			httpErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if len(req.Config) > 0 {
		if !validObject(req.Config) {
			httpErr(w, http.StatusBadRequest, "config must be a JSON object")
			return
		}
		if _, err := s.db.ExecContext(r.Context(), `UPDATE devices SET config_json=? WHERE id=?`, string(req.Config), id); err != nil {
			s.internal(w, err)
			return
		}
	}
	s.getDeviceH(w, r)
}

func (s *Server) deleteDevice(w http.ResponseWriter, r *http.Request) {
	s.removeDevice(r.Context(), r.PathValue("id"))
	w.WriteHeader(http.StatusNoContent)
}

// removeDevice revokes a device's credential and forgets it.
func (s *Server) removeDevice(ctx context.Context, id string) {
	s.db.ExecContext(ctx, `DELETE FROM devices WHERE id=?`, id)
	s.db.ExecContext(ctx, `DELETE FROM commands WHERE device_id=?`, id)
	s.hub.forget(id)
}

func (s *Server) setDeviceLabel(ctx context.Context, id, label string) error {
	label = strings.TrimSpace(label)
	if len(label) > 100 {
		return errors.New("name is too long (100 characters at most)")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET label=? WHERE id=?`, label, id)
	return err
}

func validGroupName(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' || r == ' ') {
			return false
		}
	}
	return true
}

func (s *Server) setDeviceGroups(ctx context.Context, id string, groups []string) error {
	seen := map[string]bool{}
	clean := []string{}
	for _, g := range groups {
		g = strings.TrimSpace(g)
		if g == "" || seen[g] {
			continue
		}
		if !validGroupName(g) {
			return fmt.Errorf("group name %q: use letters, numbers, spaces, - _ or .", g)
		}
		seen[g] = true
		clean = append(clean, g)
	}
	sort.Strings(clean)
	b, _ := json.Marshal(clean)
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET groups_json=? WHERE id=?`, string(b), id)
	return err
}

// ---- groups & config layering ----

type group struct {
	Name     string          `json:"name"`
	Priority int             `json:"priority"` // lower merges first; higher wins
	Config   json.RawMessage `json:"config"`
}

func (s *Server) listGroups(ctx context.Context) ([]group, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,priority,config_json FROM groups ORDER BY priority,name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []group{}
	for rows.Next() {
		var g group
		var c string
		if err := rows.Scan(&g.Name, &g.Priority, &c); err != nil {
			return nil, err
		}
		g.Config = json.RawMessage(c)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Server) listGroupsH(w http.ResponseWriter, r *http.Request) {
	g, err := s.listGroups(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) putGroup(w http.ResponseWriter, r *http.Request) {
	var g group
	if err := readJSON(r, &g); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(g.Config) == 0 {
		g.Config = json.RawMessage("{}")
	}
	if !validObject(g.Config) {
		httpErr(w, http.StatusBadRequest, "config must be a JSON object")
		return
	}
	g.Name = r.PathValue("name")
	if err := s.saveGroup(r.Context(), g); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) saveGroup(ctx context.Context, g group) error {
	if !validGroupName(g.Name) {
		return fmt.Errorf("group name %q: use letters, numbers, spaces, - _ or . (64 at most)", g.Name)
	}
	if len(g.Config) == 0 {
		g.Config = json.RawMessage("{}")
	}
	if !validObject(g.Config) {
		return errors.New("config must be a JSON object")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO groups(name,priority,config_json) VALUES(?,?,?)
		ON CONFLICT(name) DO UPDATE SET priority=excluded.priority, config_json=excluded.config_json`, g.Name, g.Priority, string(g.Config))
	return err
}

func (s *Server) saveGlobal(ctx context.Context, raw json.RawMessage) error {
	if !validObject(raw) {
		return errors.New("config must be a JSON object")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES('global_config',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(raw))
	return err
}

func (s *Server) deleteGroup(w http.ResponseWriter, r *http.Request) {
	s.db.ExecContext(r.Context(), `DELETE FROM groups WHERE name=?`, r.PathValue("name"))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) globalConfig(ctx context.Context) (json.RawMessage, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='global_config'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(v), err
}

func (s *Server) getGlobal(w http.ResponseWriter, r *http.Request) {
	g, err := s.globalConfig(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(g)
}

func (s *Server) putGlobal(w http.ResponseWriter, r *http.Request) {
	var raw json.RawMessage
	if err := readJSON(r, &raw); err != nil || !validObject(raw) {
		httpErr(w, http.StatusBadRequest, "config must be a JSON object")
		return
	}
	if _, err := s.db.ExecContext(r.Context(), `INSERT INTO settings(key,value) VALUES('global_config',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(raw)); err != nil {
		s.internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(raw)
}

// desiredConfig merges global < groups (by priority, then name) < device.
func (s *Server) desiredConfig(ctx context.Context, d fleetapi.Device) ([]byte, string, error) {
	global, err := s.globalConfig(ctx)
	if err != nil {
		return nil, "", err
	}
	groups, err := s.listGroups(ctx)
	if err != nil {
		return nil, "", err
	}
	member := map[string]bool{}
	for _, g := range d.Groups {
		member[g] = true
	}
	layers := []json.RawMessage{global}
	for _, g := range groups { // already sorted by priority, name
		if member[g.Name] {
			layers = append(layers, g.Config)
		}
	}
	layers = append(layers, d.Config)
	doc, err := MergeLayers(layers...)
	if err != nil {
		return nil, "", err
	}
	v, b, err := ConfigVersion(doc)
	return b, v, err
}

// ---- device endpoints ----

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	var hb fleetapi.Heartbeat
	if err := readJSON(r, &hb); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	id := deviceID(r)
	st, _ := json.Marshal(hb.Status)
	if _, err := s.db.ExecContext(r.Context(), `UPDATE devices SET status_json=?, last_seen=? WHERE id=?`, string(st), s.now().Unix(), id); err != nil {
		s.internal(w, err)
		return
	}
	if hb.AppliedConfigVersion != "" {
		s.db.ExecContext(r.Context(), `UPDATE devices SET applied_version=? WHERE id=?`, hb.AppliedConfigVersion, id)
	}
	d, err := s.loadDevice(r.Context(), id)
	if err != nil {
		s.internal(w, err)
		return
	}
	_, ver, err := s.desiredConfig(r.Context(), d)
	if err != nil {
		s.internal(w, err)
		return
	}
	upd, err := s.pendingUpdate(r.Context(), d)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fleetapi.HeartbeatResponse{
		ConfigVersion: ver, Update: upd, PollSeconds: s.opts.PollSeconds,
		Features:   []string{fleetapi.FeatureCommands, fleetapi.FeatureSchema},
		SchemaHash: s.schemaHash(r.Context(), id),
	})
}

func (s *Server) deviceConfig(w http.ResponseWriter, r *http.Request) {
	d, err := s.loadDevice(r.Context(), deviceID(r))
	if err != nil {
		s.internal(w, err)
		return
	}
	b, ver, err := s.desiredConfig(r.Context(), d)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fleetapi.DesiredConfig{Version: ver, Config: b})
}

func (s *Server) configApplied(w http.ResponseWriter, r *http.Request) {
	var req fleetapi.ConfigApplied
	if err := readJSON(r, &req); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var q string
	var args []any
	if req.Error != "" {
		q, args = `UPDATE devices SET config_error=? WHERE id=?`, []any{req.Version + ": " + req.Error, deviceID(r)}
	} else {
		q, args = `UPDATE devices SET applied_version=?, config_error='' WHERE id=?`, []any{req.Version, deviceID(r)}
	}
	if _, err := s.db.ExecContext(r.Context(), q, args...); err != nil {
		s.internal(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- content ----

type contentInfo struct {
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256"`
	ContentType string    `json:"content_type"`
	URL         string    `json:"url"`
	UploadedAt  time.Time `json:"uploaded_at"`
}

func validContentName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, `/\`) && !strings.HasPrefix(n, ".") && len(n) <= 200
}

func (s *Server) listContent(ctx context.Context) ([]contentInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,size,sha256,content_type,uploaded_at FROM content ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []contentInfo{}
	for rows.Next() {
		var c contentInfo
		var up int64
		if err := rows.Scan(&c.Name, &c.Size, &c.SHA256, &c.ContentType, &up); err != nil {
			return nil, err
		}
		c.UploadedAt = time.Unix(up, 0)
		c.URL = "/content/" + c.Name
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Server) listContentH(w http.ResponseWriter, r *http.Request) {
	c, err := s.listContent(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// uploadContent accepts multipart/form-data with a "file" part; optional
// "name" field overrides the filename.
func (s *Server) uploadContent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 512<<20)
	f, hdr, err := r.FormFile("file")
	if err != nil {
		httpErr(w, http.StatusBadRequest, "multipart field \"file\" required")
		return
	}
	defer f.Close()
	name := r.FormValue("name")
	if name == "" {
		name = filepath.Base(hdr.Filename)
	}
	if !validContentName(name) {
		httpErr(w, http.StatusBadRequest, "invalid name")
		return
	}
	info, err := s.storeContent(r.Context(), name, hdr.Header.Get("Content-Type"), f)
	if err != nil {
		s.internal(w, err)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/ui/content", http.StatusSeeOther)
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) deleteContent(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("name")
	if !validContentName(n) {
		httpErr(w, http.StatusBadRequest, "invalid name")
		return
	}
	s.db.ExecContext(r.Context(), `DELETE FROM content WHERE name=?`, n)
	os.Remove(filepath.Join(s.opts.ContentDir, n))
	w.WriteHeader(http.StatusNoContent)
}

// contentGet serves content to enrolled devices and admins.
func (s *Server) contentGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.deviceFromKey(r.Context(), bearer(r)); !ok && !s.isAdmin(r) {
		httpErr(w, http.StatusUnauthorized, "device or admin credential required")
		return
	}
	n := r.PathValue("name")
	if !validContentName(n) {
		httpErr(w, http.StatusNotFound, "not found")
		return
	}
	var ct string
	if err := s.db.QueryRowContext(r.Context(), `SELECT content_type FROM content WHERE name=?`, n).Scan(&ct); err != nil {
		httpErr(w, http.StatusNotFound, "not found")
		return
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeFile(w, r, filepath.Join(s.opts.ContentDir, n))
}

// ---- releases & rollouts ----

type release struct {
	ID        int64     `json:"id"`
	Version   string    `json:"version"`
	BundleURL string    `json:"bundle_url"`
	SHA256    string    `json:"sha256,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) listReleases(ctx context.Context) ([]release, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,version,bundle_url,sha256,notes,created_at FROM releases ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []release{}
	for rows.Next() {
		var x release
		var c int64
		if err := rows.Scan(&x.ID, &x.Version, &x.BundleURL, &x.SHA256, &x.Notes, &c); err != nil {
			return nil, err
		}
		x.CreatedAt = time.Unix(c, 0)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Server) listReleasesH(w http.ResponseWriter, r *http.Request) {
	x, err := s.listReleases(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, x)
}

func (s *Server) createRelease(w http.ResponseWriter, r *http.Request) {
	var x release
	if err := readJSON(r, &x); err != nil || x.Version == "" || x.BundleURL == "" {
		httpErr(w, http.StatusBadRequest, "version and bundle_url required")
		return
	}
	x.CreatedAt = s.now()
	res, err := s.db.ExecContext(r.Context(), `INSERT INTO releases(version,bundle_url,sha256,notes,created_at) VALUES(?,?,?,?,?)`,
		x.Version, x.BundleURL, x.SHA256, x.Notes, x.CreatedAt.Unix())
	if err != nil {
		s.internal(w, err)
		return
	}
	x.ID, _ = res.LastInsertId()
	writeJSON(w, http.StatusCreated, x)
}

type rollout struct {
	ID               int64          `json:"id"`
	ReleaseID        int64          `json:"release_id"`
	Version          string         `json:"version"`
	Group            string         `json:"group,omitempty"` // empty = whole fleet
	Stages           []int          `json:"stages"`          // cumulative percentages, e.g. [5,25,100]
	Stage            int            `json:"stage"`           // index into Stages
	FailureThreshold float64        `json:"failure_threshold"`
	State            string         `json:"state"` // active, halted, done
	Counts           map[string]int `json:"counts"`
	CreatedAt        time.Time      `json:"created_at"`
}

func (s *Server) loadRollouts(ctx context.Context, where string, args ...any) ([]rollout, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.release_id,l.version,r.group_name,r.stages_json,r.stage,r.failure_threshold,r.state,r.created_at
		FROM rollouts r JOIN releases l ON l.id=r.release_id `+where+` ORDER BY r.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	out := []rollout{}
	for rows.Next() {
		var x rollout
		var st string
		var c int64
		if err := rows.Scan(&x.ID, &x.ReleaseID, &x.Version, &x.Group, &st, &x.Stage, &x.FailureThreshold, &x.State, &c); err != nil {
			rows.Close()
			return nil, err
		}
		json.Unmarshal([]byte(st), &x.Stages)
		x.CreatedAt = time.Unix(c, 0)
		out = append(out, x)
	}
	rows.Close()
	for i := range out {
		out[i].Counts = map[string]int{}
		cr, err := s.db.QueryContext(ctx, `SELECT status,COUNT(*) FROM update_results WHERE rollout_id=? GROUP BY status`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for cr.Next() {
			var k string
			var n int
			cr.Scan(&k, &n)
			out[i].Counts[k] = n
		}
		cr.Close()
	}
	return out, nil
}

func (s *Server) listRolloutsH(w http.ResponseWriter, r *http.Request) {
	x, err := s.loadRollouts(r.Context(), "")
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, x)
}

func validStages(st []int) bool {
	if len(st) == 0 {
		return false
	}
	prev := 0
	for _, p := range st {
		if p <= prev || p > 100 {
			return false
		}
		prev = p
	}
	return true
}

func (s *Server) createRollout(w http.ResponseWriter, r *http.Request) {
	var req rollout
	if err := readJSON(r, &req); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Stages) == 0 {
		req.Stages = []int{10, 50, 100}
	}
	if !validStages(req.Stages) {
		httpErr(w, http.StatusBadRequest, "stages must be strictly increasing percentages in 1..100")
		return
	}
	if req.FailureThreshold <= 0 || req.FailureThreshold > 1 {
		req.FailureThreshold = 0.2
	}
	var one int
	if err := s.db.QueryRowContext(r.Context(), `SELECT 1 FROM releases WHERE id=?`, req.ReleaseID).Scan(&one); err != nil {
		httpErr(w, http.StatusBadRequest, "no such release")
		return
	}
	st, _ := json.Marshal(req.Stages)
	res, err := s.db.ExecContext(r.Context(), `INSERT INTO rollouts(release_id,group_name,stages_json,failure_threshold,created_at) VALUES(?,?,?,?,?)`,
		req.ReleaseID, req.Group, string(st), req.FailureThreshold, s.now().Unix())
	if err != nil {
		s.internal(w, err)
		return
	}
	id, _ := res.LastInsertId()
	x, err := s.loadRollouts(r.Context(), "WHERE r.id=?", id)
	if err != nil || len(x) == 0 {
		s.internal(w, fmt.Errorf("reload rollout: %v", err))
		return
	}
	writeJSON(w, http.StatusCreated, x[0])
}

func (s *Server) advanceRollout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	x, err := s.loadRollouts(r.Context(), "WHERE r.id=?", id)
	if err != nil || len(x) == 0 {
		httpErr(w, http.StatusNotFound, "no such rollout")
		return
	}
	ro := x[0]
	if ro.State != "active" {
		httpErr(w, http.StatusConflict, "rollout is "+ro.State)
		return
	}
	if ro.Stage+1 >= len(ro.Stages) {
		s.db.ExecContext(r.Context(), `UPDATE rollouts SET state='done' WHERE id=?`, ro.ID)
	} else {
		s.db.ExecContext(r.Context(), `UPDATE rollouts SET stage=stage+1 WHERE id=?`, ro.ID)
	}
	x, _ = s.loadRollouts(r.Context(), "WHERE r.id=?", id)
	writeJSON(w, http.StatusOK, x[0])
}

func (s *Server) haltRollout(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.db.ExecContext(r.Context(), `UPDATE rollouts SET state='halted' WHERE id=?`, id)
	x, err := s.loadRollouts(r.Context(), "WHERE r.id=?", id)
	if err != nil || len(x) == 0 {
		httpErr(w, http.StatusNotFound, "no such rollout")
		return
	}
	writeJSON(w, http.StatusOK, x[0])
}

// pendingUpdate picks the newest active rollout that targets this device at
// its current stage and that the device hasn't already attempted.
func (s *Server) pendingUpdate(ctx context.Context, d fleetapi.Device) (*fleetapi.Update, error) {
	ros, err := s.loadRollouts(ctx, "WHERE r.state='active'")
	if err != nil {
		return nil, err
	}
	member := map[string]bool{}
	for _, g := range d.Groups {
		member[g] = true
	}
	for _, ro := range ros {
		if ro.Group != "" && !member[ro.Group] {
			continue
		}
		if ro.Version == d.Version {
			continue
		}
		if !InStage(ro.ID, d.ID, ro.Stages[ro.Stage]) {
			continue
		}
		var status string
		err := s.db.QueryRowContext(ctx, `SELECT status FROM update_results WHERE rollout_id=? AND device_id=?`, ro.ID, d.ID).Scan(&status)
		if err == nil && status != "pending" {
			continue // already succeeded or failed; don't retry automatically
		}
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO update_results(rollout_id,device_id,status,updated_at) VALUES(?,?,'pending',?)`,
				ro.ID, d.ID, s.now().Unix()); err != nil {
				return nil, err
			}
		}
		var u fleetapi.Update
		if err := s.db.QueryRowContext(ctx, `SELECT id,version,bundle_url,sha256 FROM releases WHERE id=?`, ro.ReleaseID).
			Scan(&u.ReleaseID, &u.Version, &u.BundleURL, &u.SHA256); err != nil {
			return nil, err
		}
		u.RolloutID = ro.ID
		return &u, nil
	}
	return nil, nil
}

func (s *Server) updateResult(w http.ResponseWriter, r *http.Request) {
	var req fleetapi.UpdateResult
	if err := readJSON(r, &req); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	status := "succeeded"
	if !req.Success {
		status = "failed"
	}
	if _, err := s.db.ExecContext(r.Context(), `INSERT INTO update_results(rollout_id,device_id,status,error,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(rollout_id,device_id) DO UPDATE SET status=excluded.status, error=excluded.error, updated_at=excluded.updated_at`,
		req.RolloutID, deviceID(r), status, req.Error, s.now().Unix()); err != nil {
		s.internal(w, err)
		return
	}
	x, err := s.loadRollouts(r.Context(), "WHERE r.id=?", req.RolloutID)
	if err == nil && len(x) == 1 && x[0].State == "active" &&
		ShouldHalt(x[0].Counts["failed"], x[0].Counts["succeeded"], x[0].FailureThreshold) {
		s.db.ExecContext(r.Context(), `UPDATE rollouts SET state='halted' WHERE id=?`, req.RolloutID)
		s.log.Warn("rollout halted: failure threshold reached", "rollout", req.RolloutID, "counts", x[0].Counts)
	}
	w.WriteHeader(http.StatusNoContent)
}

// sortedKeys is used by the UI.
func sortedKeys(m map[string]string) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}
