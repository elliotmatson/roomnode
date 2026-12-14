// Package server is the roomnode orchestrator: device inventory, enrollment,
// layered config push, content hosting and staged RAUC rollouts.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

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
	PublicURL string
	// RemoteURL is the public address remote links use, e.g.
	// https://remote.example.org (docs/design/remote.md). When set, that
	// host serves only /r/ and every other host refuses /r/. Empty: links
	// use PublicURL and /r/ is served on every host.
	RemoteURL     string
	OIDC          *OIDCConfig // optional single sign-on
	PollSeconds   int         // heartbeat interval suggested to devices (default 30)
	AdminTokenTTL time.Duration
	// TrustedProxies are the peers whose X-Forwarded-For names the client
	// (for login throttling and logs). nil means loopback and private
	// networks; an empty, non-nil slice trusts nobody.
	TrustedProxies []netip.Prefix
	Logger         *slog.Logger
	Now            func() time.Time // for tests
}

// Server is the orchestrator.
type Server struct {
	db      *sql.DB
	opts    Options
	log     *slog.Logger
	now     func() time.Time
	hub     *hub
	oidc    *oidcProvider
	guard   *loginGuard
	trusted []netip.Prefix
	pages   map[string]*template.Template

	linkLimit *linkLimiter
}

// New opens the database and returns a Server.
func New(opts Options) (*Server, error) {
	opts.PublicURL = strings.TrimRight(opts.PublicURL, "/")
	opts.RemoteURL = strings.TrimRight(opts.RemoteURL, "/")
	if opts.RemoteURL != "" {
		u, err := url.Parse(opts.RemoteURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("remote URL %q: want https://host", opts.RemoteURL)
		}
	}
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
	s := &Server{opts: opts, log: opts.Logger, now: opts.Now, hub: newHub(), guard: newLoginGuard(opts.Now), trusted: opts.TrustedProxies,
		linkLimit: newLinkLimiter(opts.Now)}
	if s.trusted == nil {
		s.trusted = defaultTrustedProxies
	}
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
	a("DELETE /api/v1/enrollment-tokens/{id}", s.deleteTokenH)
	a("POST /api/v1/sessions/revoke-all", s.revokeAllH)
	a("GET /api/v1/groups", s.groupsGone)
	a("PUT /api/v1/groups/{name}", s.groupsGone)
	a("DELETE /api/v1/groups/{name}", s.groupsGone)
	a("GET /api/v1/tags", s.listTagsH)
	a("GET /api/v1/profiles", s.listProfilesH)
	a("PUT /api/v1/profiles/{id}", s.putProfile)
	a("DELETE /api/v1/profiles/{id}", s.deleteProfileH)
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
	s.remoteRoutes(mux)
	return s.byHost(s.deadlines(mux))
}

// Per-request I/O deadlines. The server has only a header timeout (devices
// hold the command long-poll open, so there is no global WriteTimeout);
// each request gets deadlines that fit what it does.
const (
	readDeadline    = 30 * time.Second
	writeDeadline   = time.Minute
	uploadDeadline  = 15 * time.Minute // 512 MiB from a slow uplink
	contentDeadline = 30 * time.Minute // large files to slow devices
	bundleDeadline  = 2 * time.Hour    // a 4 GB presentation file over a slow link
)

// ioDeadlines is how long r may take to read its body and to answer.
func ioDeadlines(r *http.Request) (read, write time.Duration) {
	read, write = readDeadline, writeDeadline
	switch p := r.URL.Path; {
	case p == "/api/v1/device/commands":
		write = maxPollWait + 30*time.Second
	case r.Method == http.MethodPost && (p == "/api/v1/content" || p == "/ui/content"):
		read, write = uploadDeadline, uploadDeadline+time.Minute
	case r.Method == http.MethodPut && p == "/ui/presentations/import":
		read, write = bundleDeadline, bundleDeadline+10*time.Minute // then unpacked into Content
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/ui/presentations/") && strings.HasSuffix(p, "/export"):
		write = bundleDeadline
	case strings.HasPrefix(p, "/content/"):
		write = contentDeadline
	}
	return read, write
}

func (s *Server) deadlines(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read, write := ioDeadlines(r)
		rc := http.NewResponseController(w)
		now := time.Now()
		rc.SetReadDeadline(now.Add(read)) // errors: not a real connection (tests)
		rc.SetWriteDeadline(now.Add(write))
		h.ServeHTTP(w, r)
	})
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

// errNotJSON rejects a body that isn't labelled application/json. Browsers
// can send text/plain and form types cross-site without a preflight; JSON
// they can't, so this closes the simple-request CSRF path on the API.
var errNotJSON = errors.New("the request body must be JSON (Content-Type: application/json)")

const maxJSONBody = 4 << 20

func readJSON(r *http.Request, v any) error { return readJSONLimit(r, v, maxJSONBody) }

func readJSONLimit(r *http.Request, v any, limit int64) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return errNotJSON
	}
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, limit))
	return dec.Decode(v)
}

// badBody answers a readJSON error.
func badBody(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, errNotJSON):
		httpErr(w, http.StatusUnsupportedMediaType, err.Error())
	case errors.As(err, &mbe):
		httpErr(w, http.StatusRequestEntityTooLarge, "request body too large")
	default:
		httpErr(w, http.StatusBadRequest, err.Error())
	}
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
		badBody(w, err)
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

// enrollRequest is fleetapi.EnrollRequest plus an optional nonce: a random
// value the device generates once and keeps until enrolment succeeds. If the
// response is lost (a flaky network, a timeout), the device retries with
// the same token and nonce and gets a fresh key for the same device record,
// even though a single-use token is already spent. That works only until
// the device's first heartbeat and within an hour of enrolling.
type enrollRequest struct {
	fleetapi.EnrollRequest
	Nonce string `json:"nonce,omitempty"`
}

const enrollRetryWindow = time.Hour

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	var req enrollRequest
	if err := readJSON(r, &req); err != nil {
		badBody(w, err)
		return
	}
	if req.Token == "" {
		httpErr(w, http.StatusBadRequest, "token required")
		return
	}
	if len(req.Nonce) > 200 || (req.Nonce != "" && len(req.Nonce) < 16) {
		httpErr(w, http.StatusBadRequest, "nonce must be 16 to 200 characters")
		return
	}
	resp, status, err := s.enrollTx(r.Context(), req)
	if err != nil {
		s.internal(w, err)
		return
	}
	if status != http.StatusOK {
		httpErr(w, status, "enrollment token invalid, expired or already used")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// enrollTx claims the token and creates the device in one transaction, so a
// failure part-way never burns a single-use token.
func (s *Server) enrollTx(ctx context.Context, req enrollRequest) (fleetapi.EnrollResponse, int, error) {
	now := s.now().Unix()
	th := hashSecret(req.Token)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fleetapi.EnrollResponse{}, 0, err
	}
	defer tx.Rollback()
	key := randomToken("rnd_")
	nonce := ""
	if req.Nonce != "" {
		nonce = hashSecret("enroll-nonce:" + req.Nonce)
		// A retry of an enrolment whose answer was lost.
		var id string
		err := tx.QueryRowContext(ctx, `SELECT d.id FROM devices d JOIN enrollment_tokens t ON t.id=d.enroll_token_id
			WHERE t.token_hash=? AND d.enroll_nonce=? AND d.enrolled_at>?`, th, nonce, now-int64(enrollRetryWindow/time.Second)).Scan(&id)
		if err == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE devices SET key_hash=? WHERE id=?`, hashSecret(key), id); err != nil {
				return fleetapi.EnrollResponse{}, 0, err
			}
			if err := tx.Commit(); err != nil {
				return fleetapi.EnrollResponse{}, 0, err
			}
			s.log.Info("device enrollment retried", "id", id, "hostname", req.Hostname)
			return fleetapi.EnrollResponse{DeviceID: id, APIKey: key}, http.StatusOK, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fleetapi.EnrollResponse{}, 0, err
		}
	}
	// Claim the token: single-use tokens can only be claimed once.
	res, err := tx.ExecContext(ctx, `UPDATE enrollment_tokens SET used_at=?, uses=uses+1
		WHERE token_hash=? AND (reusable=1 OR used_at IS NULL) AND (expires_at=0 OR expires_at>?)`, now, th, now)
	if err != nil {
		return fleetapi.EnrollResponse{}, 0, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fleetapi.EnrollResponse{}, http.StatusForbidden, nil
	}
	var tokID int64
	var groups string
	if err := tx.QueryRowContext(ctx, `SELECT id,groups_json FROM enrollment_tokens WHERE token_hash=?`, th).Scan(&tokID, &groups); err != nil {
		return fleetapi.EnrollResponse{}, 0, err
	}
	id := randomToken("dev_")[:20]
	st, _ := json.Marshal(fleetapi.Status{Hostname: clip(req.Hostname, 255), Model: clip(req.Model, 255), Arch: clip(req.Arch, 64), Version: clip(req.Version, 64)})
	if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id,key_hash,status_json,groups_json,enrolled_at,last_seen,enroll_nonce,enroll_token_id) VALUES(?,?,?,?,?,?,?,?)`,
		id, hashSecret(key), string(st), groups, now, now, nonce, tokID); err != nil {
		return fleetapi.EnrollResponse{}, 0, err
	}
	if err := tx.Commit(); err != nil {
		return fleetapi.EnrollResponse{}, 0, err
	}
	s.log.Info("device enrolled", "id", id, "hostname", req.Hostname)
	return fleetapi.EnrollResponse{DeviceID: id, APIKey: key}, http.StatusOK, nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// deleteToken revokes an enrollment token. Rooms that already joined with
// it are not affected.
func (s *Server) deleteToken(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM enrollment_tokens WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Server) deleteTokenH(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httpErr(w, http.StatusBadRequest, "bad token id")
		return
	}
	ok, err := s.deleteToken(r.Context(), id)
	if err != nil {
		s.internal(w, err)
		return
	}
	if !ok {
		httpErr(w, http.StatusNotFound, "no such token")
		return
	}
	s.log.Info("enrollment token revoked", "id", id, "by", s.who(r))
	w.WriteHeader(http.StatusNoContent)
}

// revokeAllH signs every admin out (the API's "sign out everywhere").
func (s *Server) revokeAllH(w http.ResponseWriter, r *http.Request) {
	if err := s.signOutEverywhere(r.Context()); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("all admin sessions revoked", "by", s.who(r))
	w.WriteHeader(http.StatusNoContent)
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
		badBody(w, err)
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
	s.db.ExecContext(ctx, `DELETE FROM remote_links WHERE kind='room' AND target=?`, id)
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
			return fmt.Errorf("tag %q: use letters, numbers, spaces, - _ or . (64 at most)", g)
		}
		seen[g] = true
		clean = append(clean, g)
	}
	sort.Strings(clean)
	b, _ := json.Marshal(clean)
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET groups_json=? WHERE id=?`, string(b), id)
	return err
}

// ---- config layering ----

func (s *Server) saveGlobal(ctx context.Context, raw json.RawMessage) error {
	if !validObject(raw) {
		return errors.New("config must be a JSON object")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES('global_config',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(raw))
	return err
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

// desiredConfig merges every-room settings < the room's profiles (lower in
// the list first, so higher wins) < the room's own settings.
func (s *Server) desiredConfig(ctx context.Context, d fleetapi.Device) ([]byte, string, error) {
	global, err := s.globalConfig(ctx)
	if err != nil {
		return nil, "", err
	}
	all, err := s.listProfiles(ctx)
	if err != nil {
		return nil, "", err
	}
	mine := profilesFor(all, d)
	layers := []json.RawMessage{global}
	for i := len(mine) - 1; i >= 0; i-- {
		layers = append(layers, mine[i].Config)
	}
	layers = append(layers, d.Config)
	doc, err := MergeLayers(layers...)
	if err != nil {
		return nil, "", err
	}
	if err := s.expandPresentation(ctx, doc, d.Groups); err != nil {
		return nil, "", err
	}
	v, b, err := ConfigVersion(doc)
	return b, v, err
}

// ---- device endpoints ----

// Device reports are stored and re-read on every UI page, so they're
// bounded well below the general request cap.
const (
	maxStatusBytes = 64 << 10
	maxSchemaBytes = 1 << 20
)

// statusExtra holds heartbeat status fields newer devices send that this
// orchestrator reads by name, whatever fleetapi version it was built with
// (they're kept in status_json either way).
type statusExtra struct {
	OSVersion          string `json:"os_version,omitempty"`   // running OS image version
	Display            string `json:"display,omitempty"`      // "ok", "none" (no screen), "" unknown
	ConfigError        string `json:"config_error,omitempty"` // the device rejected a pushed config
	CredentialRejected any    `json:"credential_rejected,omitempty"`
}

// runningVersion is what a device runs, for rollouts: the OS image version
// when it reports one, else its software version.
func runningVersion(d fleetapi.Device, x statusExtra) string {
	if x.OSVersion != "" {
		return x.OSVersion
	}
	return d.Version
}

// deviceExtra reads the extra status fields of a stored device.
func (s *Server) deviceExtra(ctx context.Context, id string) statusExtra {
	var raw string
	var x statusExtra
	if s.db.QueryRowContext(ctx, `SELECT status_json FROM devices WHERE id=?`, id).Scan(&raw) == nil {
		json.Unmarshal([]byte(raw), &x)
	}
	return x
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4*maxStatusBytes))
	if err != nil {
		httpErr(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var hb fleetapi.Heartbeat
	if err := readJSON(r, &hb); err != nil {
		badBody(w, err)
		return
	}
	var x statusExtra
	json.Unmarshal(body, &x)
	x.OSVersion, x.Display, x.ConfigError = clip(x.OSVersion, 64), clip(x.Display, 16), clip(x.ConfigError, 2000)
	id := deviceID(r)
	// Store what this fleetapi knows plus the extra fields by name.
	var stm map[string]any
	b, _ := json.Marshal(hb.Status)
	json.Unmarshal(b, &stm)
	xb, _ := json.Marshal(x)
	json.Unmarshal(xb, &stm)
	st, _ := json.Marshal(stm)
	if len(st) > maxStatusBytes {
		httpErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("status is too large (%d bytes at most)", maxStatusBytes))
		return
	}
	// The first heartbeat ends the enrollment retry window.
	if _, err := s.db.ExecContext(r.Context(), `UPDATE devices SET status_json=?, last_seen=?, enroll_nonce='' WHERE id=?`, string(st), s.now().Unix(), id); err != nil {
		s.internal(w, err)
		return
	}
	if hb.AppliedConfigVersion != "" {
		s.db.ExecContext(r.Context(), `UPDATE devices SET applied_version=? WHERE id=?`, clip(hb.AppliedConfigVersion, 64), id)
	}
	// A device that reports a rollout's version has installed it, even if
	// its result never arrived (it rebooted into the new version first).
	if v := runningVersion(fleetapi.Device{Status: hb.Status}, x); v != "" {
		s.db.ExecContext(r.Context(), `UPDATE update_results SET status='succeeded', error='', updated_at=?
			WHERE device_id=? AND status='pending' AND rollout_id IN
			(SELECT r.id FROM rollouts r JOIN releases l ON l.id=r.release_id WHERE l.version=?)`, s.now().Unix(), id, v)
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
	upd, err := s.pendingUpdate(r.Context(), d, runningVersion(d, x))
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
		badBody(w, err)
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
	Media       mediaInfo `json:"media"`
}

func validContentName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, `/\`) && !strings.HasPrefix(n, ".") && len(n) <= 200
}

func (s *Server) listContent(ctx context.Context) ([]contentInfo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,size,sha256,content_type,uploaded_at,media_json FROM content ORDER BY name`)
	if err != nil {
		return nil, err
	}
	out := []contentInfo{}
	var unread []int
	for rows.Next() {
		var c contentInfo
		var up int64
		var media string
		if err := rows.Scan(&c.Name, &c.Size, &c.SHA256, &c.ContentType, &up, &media); err != nil {
			rows.Close()
			return nil, err
		}
		c.UploadedAt = time.Unix(up, 0)
		c.URL = contentURL(c.Name)
		json.Unmarshal([]byte(media), &c.Media)
		if c.Media.V < mediaVersion {
			unread = append(unread, len(out))
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Files stored before this reader version are read once, here.
	for _, i := range unread {
		out[i].Media = s.saveMediaInfo(ctx, out[i].Name, out[i].ContentType)
	}
	return out, nil
}

// saveMediaInfo reads a stored file's video details and records them.
func (s *Server) saveMediaInfo(ctx context.Context, name, ctype string) mediaInfo {
	m := probeMedia(filepath.Join(s.opts.ContentDir, name), ctype)
	b, _ := json.Marshal(m)
	s.db.ExecContext(ctx, `UPDATE content SET media_json=? WHERE name=?`, string(b), name)
	return m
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
	f, err := os.Open(filepath.Join(s.opts.ContentDir, n))
	if err != nil {
		httpErr(w, http.StatusNotFound, "not found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		httpErr(w, http.StatusNotFound, "not found")
		return
	}
	// Uploaded files come from this site, where an admin's session lives:
	// never let one run script here. The sandbox CSP gives an opened HTML
	// or SVG file an opaque origin with no scripts, nosniff stops browsers
	// guessing a type, and anything that isn't plain media downloads
	// instead of opening. Devices fetch with a bearer key and ignore these.
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	if !inlineMedia(ct) {
		h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(n))
	}
	http.ServeContent(w, r, n, fi.ModTime(), f)
}

// inlineMedia reports whether a content type may open in the browser:
// raster images, video and audio. SVG, HTML, PDF and everything else
// download.
func inlineMedia(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/avif":
		return true
	}
	return strings.HasPrefix(mt, "video/") || strings.HasPrefix(mt, "audio/")
}

// contentURL is the path a file is served at.
func contentURL(name string) string { return "/content/" + url.PathEscape(name) }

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
	if err := readJSON(r, &x); err != nil {
		badBody(w, err)
		return
	}
	if err := validRelease(&x); err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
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

// validRelease checks a new release. The bundle is downloaded by every
// device in a rollout, so it must come over HTTPS from a real host.
func validRelease(x *release) error {
	x.Version, x.BundleURL, x.SHA256 = strings.TrimSpace(x.Version), strings.TrimSpace(x.BundleURL), strings.ToLower(strings.TrimSpace(x.SHA256))
	if x.Version == "" || x.BundleURL == "" {
		return errors.New("version and bundle_url required")
	}
	if len(x.Version) > 64 || len(x.BundleURL) > 2000 || len(x.Notes) > 10000 {
		return errors.New("version, bundle_url or notes is too long")
	}
	u, err := url.Parse(x.BundleURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("bundle_url must be an https:// link")
	}
	if x.SHA256 != "" {
		if b, err := hex.DecodeString(x.SHA256); err != nil || len(b) != sha256.Size {
			return errors.New("sha256 must be 64 hexadecimal characters")
		}
	}
	return nil
}

type rollout struct {
	ID               int64          `json:"id"`
	ReleaseID        int64          `json:"release_id"`
	Version          string         `json:"version"`
	Group            string         `json:"group,omitempty"` // empty = whole fleet
	Stages           []int          `json:"stages"`          // cumulative percentages, e.g. [5,25,100]
	Stage            int            `json:"stage"`           // index into Stages
	FailureThreshold float64        `json:"failure_threshold"`
	State            string         `json:"state"` // active, halted, done, superseded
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
		badBody(w, err)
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
	id, err := s.startRollout(r.Context(), req.ReleaseID, req.Group, req.Stages, req.FailureThreshold)
	if err != nil {
		s.internal(w, err)
		return
	}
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
	ok, err := s.advance(r.Context(), ro)
	if err != nil {
		s.internal(w, err)
		return
	}
	if !ok {
		httpErr(w, http.StatusConflict, "rollout changed meanwhile; reload it and try again")
		return
	}
	x, err = s.loadRollouts(r.Context(), "WHERE r.id=?", id)
	if err != nil || len(x) == 0 {
		httpErr(w, http.StatusNotFound, "no such rollout")
		return
	}
	writeJSON(w, http.StatusOK, x[0])
}

// startRollout creates a rollout of release relID. Older active rollouts to
// the same rooms (the same tag, or any when this one is for every room) are
// superseded, so they can't hand their version out alongside this one.
func (s *Server) startRollout(ctx context.Context, relID int64, group string, stages []int, threshold float64) (int64, error) {
	st, _ := json.Marshal(stages)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO rollouts(release_id,group_name,stages_json,failure_threshold,created_at) VALUES(?,?,?,?,?)`,
		relID, group, string(st), threshold, s.now().Unix())
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rollouts SET state='superseded' WHERE state='active' AND id<? AND (?='' OR group_name=?)`,
		id, group, group); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// advance moves ro on to its next stage, or finishes it after the last. It
// only applies to the stage the caller saw: false when ro changed meanwhile
// (another advance won, or it was halted).
func (s *Server) advance(ctx context.Context, ro rollout) (bool, error) {
	q := `UPDATE rollouts SET stage=stage+1 WHERE id=? AND stage=? AND state='active'`
	if ro.Stage+1 >= len(ro.Stages) {
		q = `UPDATE rollouts SET state='done' WHERE id=? AND stage=? AND state='active'`
	}
	res, err := s.db.ExecContext(ctx, q, ro.ID, ro.Stage)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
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

// CapOSUpdate is the capability a device reports (Status.Capabilities) when
// it can install OS updates (an image install with an updater).
const CapOSUpdate = "os_update"

// CapIdentify is reported by devices that can show their name on screen.
const CapIdentify = fleetapi.CmdIdentify

const skippedText = "can't update (not an image install)"

// displayNone is the heartbeat's "display" when no screen is connected
// (fleetapi.DisplayNone on newer builds).
const displayNone = "none"

// pendingUpdate picks the newest active rollout that targets this device at
// its current stage and that the device hasn't already attempted.
func (s *Server) pendingUpdate(ctx context.Context, d fleetapi.Device, running string) (*fleetapi.Update, error) {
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
		if ro.Version == running || !upgrade(running, ro.Version) {
			continue // never a downgrade, nor a guess
		}
		if len(ro.Stages) == 0 {
			continue
		}
		pct := ro.Stages[min(ro.Stage, len(ro.Stages)-1)]
		if !InStage(ro.ID, d.ID, pct) {
			continue
		}
		if !slices.Contains(d.Capabilities, CapOSUpdate) {
			// Not an image install (or older software): it can't take an
			// OS update. Record that instead of failing the rollout.
			if _, err := s.db.ExecContext(ctx, `INSERT INTO update_results(rollout_id,device_id,status,error,updated_at) VALUES(?,?,'skipped',?,?)
				ON CONFLICT(rollout_id,device_id) DO UPDATE SET status='skipped', error=excluded.error, updated_at=excluded.updated_at
				WHERE update_results.status='pending'`, ro.ID, d.ID, skippedText, s.now().Unix()); err != nil {
				return nil, err
			}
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
		badBody(w, err)
		return
	}
	status := "succeeded"
	if !req.Success {
		status = "failed"
	}
	// Only the answer to an update this device was actually sent counts: a
	// device can't report on (or halt) a rollout that didn't target it.
	res, err := s.db.ExecContext(r.Context(), `UPDATE update_results SET status=?, error=?, updated_at=?
		WHERE rollout_id=? AND device_id=? AND status='pending'`,
		status, clip(req.Error, 2000), s.now().Unix(), req.RolloutID, deviceID(r))
	if err != nil {
		s.internal(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		httpErr(w, http.StatusConflict, "no pending update for this device in that rollout")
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
