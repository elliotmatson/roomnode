package server

// Remote links (docs/design/remote.md): an admin makes a link for one room,
// or for every room with a tag or in a profile, and sends it to whoever
// runs an event. Opening it sets a cookie for /r/ and lands on the phone
// page (internal/remoteui, the same page rooms serve for paired phones),
// which controls the link's rooms through the presentation command until
// the link ends or is revoked. The token is 128 random bits, stored hashed.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
	"github.com/elliotmatson/roomnode/internal/remoteui"
)

const (
	remoteCookie    = "rn_remote"
	maxLinkName     = 40
	linkRatePerMin  = 120 // remote API calls per link per minute
	keepEndedLinks  = 7 * 24 * time.Hour
	remoteLinkLabel = "link"
)

// What a link reaches.
const (
	linkRoom    = "room"    // Target is a device ID
	linkTag     = "tag"     // Target is a tag
	linkProfile = "profile" // Target is a profile ID
)

// remoteLink is one link.
type remoteLink struct {
	ID        int64
	Kind      string
	Target    string
	Name      string
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    time.Time
}

// by is how commands from the link are attributed: "link: Sam".
func (l remoteLink) by() string {
	if l.Name == "" {
		return remoteLinkLabel
	}
	return remoteLinkLabel + ": " + l.Name
}

// byText turns a command's or override's "by" into words: "link: Sam" is
// "Sam's link".
func byText(by string) string { return remoteui.ByText(by) }

func newLinkToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// cleanLinkName keeps a link's name short and printable.
func cleanLinkName(s string) (string, error) {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if len([]rune(s)) > maxLinkName {
		return "", errors.New("the name is too long (40 characters at most)")
	}
	return s, nil
}

// roomRemote is whether a room's phone remote is on, and the room's time
// zone (for "end of today"). The orchestrator's settings win when they set
// it (they're pushed to the room); otherwise the room's own setting, as it
// last reported it, counts.
type roomRemote struct {
	On   bool
	Zone *time.Location
}

func (s *Server) roomRemote(ctx context.Context, d fleetapi.Device) roomRemote {
	out := roomRemote{Zone: time.Local}
	raw, _, err := s.desiredConfig(ctx, d)
	if err != nil {
		return out
	}
	var doc struct {
		Remote struct {
			Enabled *bool `json:"enabled"`
		} `json:"remote"`
		System struct {
			Timezone string `json:"timezone"`
		} `json:"system"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return out
	}
	if doc.Remote.Enabled != nil {
		out.On = *doc.Remote.Enabled
	} else {
		secs, _ := s.deviceSections(ctx, d.ID)
		for _, sec := range secs {
			if sec.Name == "remote" {
				out.On = sec.Values["enabled"] == true
			}
		}
	}
	if doc.System.Timezone != "" {
		if z, err := time.LoadLocation(doc.System.Timezone); err == nil {
			out.Zone = z
		}
	}
	return out
}

// linkEnd is when a link made now ends: after hours, or at the end of
// today in the room's time zone.
func linkEnd(now time.Time, hours int, zone *time.Location) time.Time {
	if hours > 0 {
		return now.Add(time.Duration(hours) * time.Hour)
	}
	return remoteui.EndOfDay(now, zone)
}

func (s *Server) createLink(ctx context.Context, kind, target, name, by string, expires time.Time) (string, error) {
	tok := newLinkToken()
	_, err := s.db.ExecContext(ctx, `INSERT INTO remote_links(kind,target,token_hash,name,created_by,created_at,expires_at) VALUES(?,?,?,?,?,?,?)`,
		kind, target, hashSecret(tok), name, by, s.now().Unix(), expires.Unix())
	if err != nil {
		return "", err
	}
	s.log.Info("remote link made", "kind", kind, "target", target, "name", name, "by", by, "until", expires.Format(time.RFC3339))
	return tok, nil
}

const linkCols = `id,kind,target,name,created_by,created_at,expires_at,used_at`

func scanLink(sc interface{ Scan(...any) error }) (remoteLink, error) {
	var l remoteLink
	var c, e, u int64
	if err := sc.Scan(&l.ID, &l.Kind, &l.Target, &l.Name, &l.CreatedBy, &c, &e, &u); err != nil {
		return l, err
	}
	l.CreatedAt, l.ExpiresAt = time.Unix(c, 0), time.Unix(e, 0)
	if u > 0 {
		l.UsedAt = time.Unix(u, 0)
	}
	return l, nil
}

// activeLinks lists the links that haven't ended, soonest end first, and
// forgets links that ended a while ago.
func (s *Server) activeLinks(ctx context.Context) ([]remoteLink, error) {
	now := s.now()
	old := now.Add(-keepEndedLinks).Unix()
	s.db.ExecContext(ctx, `DELETE FROM remote_links WHERE expires_at<? OR (revoked_at>0 AND revoked_at<?)`, old, old)
	rows, err := s.db.QueryContext(ctx, `SELECT `+linkCols+` FROM remote_links
		WHERE revoked_at=0 AND expires_at>? ORDER BY expires_at, id`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []remoteLink
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// linkByToken finds a live link.
func (s *Server) linkByToken(ctx context.Context, tok string) (remoteLink, bool) {
	if tok == "" || len(tok) > 64 {
		return remoteLink{}, false
	}
	l, err := scanLink(s.db.QueryRowContext(ctx, `SELECT `+linkCols+` FROM remote_links
		WHERE token_hash=? AND revoked_at=0 AND expires_at>?`, hashSecret(tok), s.now().Unix()))
	return l, err == nil
}

func (s *Server) revokeLink(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE remote_links SET revoked_at=? WHERE id=? AND revoked_at=0`, s.now().Unix(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ---- which rooms a link reaches ----

// profilesOf lists the profiles that reach room d (by tag or by name).
func profilesOf(ps []profile, d fleetapi.Device) []profile {
	var out []profile
	for _, p := range ps {
		if slices.Contains(p.Rooms, d.ID) || slices.ContainsFunc(p.Tags, func(t string) bool { return slices.Contains(d.Groups, t) }) {
			out = append(out, p)
		}
	}
	return out
}

// reaches says whether link l reaches room d.
func (l remoteLink) reaches(d fleetapi.Device, ps []profile) bool {
	switch l.Kind {
	case linkRoom:
		return l.Target == d.ID
	case linkTag:
		return slices.Contains(d.Groups, l.Target)
	case linkProfile:
		return slices.ContainsFunc(profilesOf(ps, d), func(p profile) bool { return p.ID == l.Target })
	}
	return false
}

// linkRooms lists the rooms a link reaches now, by name. Worked out each
// time, so a room given the tag later is included.
func (s *Server) linkRooms(ctx context.Context, l remoteLink) []fleetapi.Device {
	if l.Kind == linkRoom {
		d, err := s.loadDevice(ctx, l.Target)
		if err != nil {
			return nil
		}
		return []fleetapi.Device{d}
	}
	devs, _ := s.listDevices(ctx)
	ps, _ := s.listProfiles(ctx)
	var out []fleetapi.Device
	for _, d := range devs {
		if l.reaches(d, ps) {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(deviceName(out[i])) < strings.ToLower(deviceName(out[j])) })
	return out
}

// linkWhat says what a link reaches, in words: "Hall", "Tag: Kids".
func (s *Server) linkWhat(ctx context.Context, l remoteLink) string {
	switch l.Kind {
	case linkTag:
		return "Tag: " + l.Target
	case linkProfile:
		ps, _ := s.listProfiles(ctx)
		for _, p := range ps {
			if p.ID == l.Target {
				return "Profile: " + p.Name
			}
		}
		return "Profile (deleted)"
	}
	if d, err := s.loadDevice(ctx, l.Target); err == nil {
		return deviceName(d)
	}
	return "A removed room"
}

// linkBase is the address links start with.
func (s *Server) linkBase(r *http.Request) string {
	switch {
	case s.opts.RemoteURL != "":
		return s.opts.RemoteURL
	case s.opts.PublicURL != "":
		return s.opts.PublicURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// ---- host routing ----

func hostOnly(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func isRemotePath(p string) bool { return p == "/r" || strings.HasPrefix(p, "/r/") }

// byHost keeps the admin pages off the remote address and the remote off
// the admin address, once a remote address is set.
func (s *Server) byHost(h http.Handler) http.Handler {
	if s.opts.RemoteURL == "" {
		return h
	}
	u, _ := url.Parse(s.opts.RemoteURL)
	remote := hostOnly(u.Host)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (hostOnly(r.Host) == remote) != isRemotePath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// ---- rate limit ----

type linkWindow struct {
	start time.Time
	n     int
}

// linkLimiter allows linkRatePerMin remote API calls per link per minute.
type linkLimiter struct {
	now func() time.Time
	mu  sync.Mutex
	m   map[int64]*linkWindow
}

func newLinkLimiter(now func() time.Time) *linkLimiter {
	return &linkLimiter{now: now, m: map[int64]*linkWindow{}}
}

func (l *linkLimiter) allow(id int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	w := l.m[id]
	if w == nil || now.Sub(w.start) >= time.Minute {
		if len(l.m) > 10000 {
			for k, v := range l.m {
				if now.Sub(v.start) >= time.Minute {
					delete(l.m, k)
				}
			}
		}
		w = &linkWindow{start: now}
		l.m[id] = w
	}
	w.n++
	return w.n <= linkRatePerMin
}

// ---- the phone remote (/r/) ----

func (s *Server) remoteRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /r/{$}", s.remoteHome)
	mux.HandleFunc("GET /r/remote.js", remoteAsset)
	mux.HandleFunc("GET /r/remote.css", remoteAsset)
	mux.HandleFunc("GET /r/{token}", s.remoteOpen)
	mux.HandleFunc("GET /r/api/state", s.remoteAPI(s.remoteState))
	mux.HandleFunc("POST /r/api/do", s.remoteAPI(s.remoteDo))
	mux.HandleFunc("GET /r/api/preview", s.remoteAPI(s.remotePreview))
}

func remoteAsset(w http.ResponseWriter, r *http.Request) {
	if !remoteui.ServeAsset(w, strings.TrimPrefix(r.URL.Path, "/r/")) {
		http.NotFound(w, r)
	}
}

func (s *Server) remoteSecure(r *http.Request) bool {
	return r.TLS != nil || strings.HasPrefix(s.opts.RemoteURL, "https://") ||
		(s.opts.RemoteURL == "" && strings.HasPrefix(s.opts.PublicURL, "https://"))
}

// remoteOpen takes a link's token, sets the cookie and moves to /r/, so
// the token leaves the address bar and history.
func (s *Server) remoteOpen(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	l, ok := s.linkByToken(r.Context(), tok)
	remoteui.Headers(w)
	if !ok {
		s.log.Info("remote link refused", "ip", s.clientIP(r))
		// The page asks api/state, which says the link has ended.
		http.Redirect(w, r, "/r/", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: remoteCookie, Value: tok, Path: "/r/", Expires: l.ExpiresAt,
		HttpOnly: true, Secure: s.remoteSecure(r), SameSite: http.SameSiteLaxMode})
	s.db.ExecContext(r.Context(), `UPDATE remote_links SET used_at=? WHERE id=?`, s.now().Unix(), l.ID)
	s.log.Info("remote link opened", "link", l.ID, "name", l.Name, "ip", s.clientIP(r))
	http.Redirect(w, r, "/r/", http.StatusSeeOther)
}

func (s *Server) cookieLink(r *http.Request) (remoteLink, bool) {
	c, err := r.Cookie(remoteCookie)
	if err != nil {
		return remoteLink{}, false
	}
	return s.linkByToken(r.Context(), c.Value)
}

func (s *Server) remoteHome(w http.ResponseWriter, r *http.Request) { remoteui.ServePage(w) }

// remoteCall is a remote API request from a live link, for one room.
type remoteCall struct {
	link  remoteLink
	dev   fleetapi.Device
	rr    roomRemote
	rooms []fleetapi.Device // every room the link reaches with the remote on
}

// remoteAPI checks the link and picks the room: ?room=, else the first the
// link reaches.
func (s *Server) remoteAPI(h func(http.ResponseWriter, *http.Request, remoteCall)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		remoteui.Headers(w)
		l, ok := s.cookieLink(r)
		if !ok {
			httpErr(w, http.StatusUnauthorized, "Ask whoever sent it for a new one.")
			return
		}
		if !s.linkLimit.allow(l.ID) {
			w.Header().Set("Retry-After", "60")
			httpErr(w, http.StatusTooManyRequests, "Too many requests. Wait a minute.")
			return
		}
		c := remoteCall{link: l}
		zones := map[string]roomRemote{}
		for _, d := range s.linkRooms(r.Context(), l) {
			if rr := s.roomRemote(r.Context(), d); rr.On {
				d.Live = s.hub.live(d.ID)
				c.rooms = append(c.rooms, d)
				zones[d.ID] = rr
			}
		}
		if len(c.rooms) == 0 {
			msg := "The phone remote is off in this room."
			if l.Kind != linkRoom {
				msg = "The phone remote is off in these rooms."
			}
			httpErr(w, http.StatusForbidden, msg)
			return
		}
		want := r.URL.Query().Get("room")
		c.dev = c.rooms[0]
		for _, d := range c.rooms {
			if d.ID == want {
				c.dev = d
			}
		}
		c.rr = zones[c.dev.ID]
		s.hub.watched(c.dev.ID) // keeps its picture and slide fresh
		h(w, r, c)
	}
}

func (s *Server) remoteState(w http.ResponseWriter, r *http.Request, c remoteCall) {
	d := c.dev
	v := s.view(d)
	st := remoteui.State{Room: v.Name, Live: d.Live, Can: v.Can[fleetapi.CmdPresentation], Source: d.CurrentSource,
		Presentations: []remoteui.Pres{}}
	for _, p := range s.roomPresentations(r.Context(), d) {
		st.Presentations = append(st.Presentations, remoteui.Pres{ID: p.ID, Name: p.Name})
	}
	for _, src := range d.Sources {
		if src.Kind == "presentation" || src.Kind == "slides" {
			continue
		}
		st.Sources = append(st.Sources, remoteui.Source{Name: src.Name, Label: remoteui.KindLabel(src.Kind)})
	}
	if p := d.Presentation; p != nil {
		st.Playing, st.Paused = p.Playing, p.Paused
		st.Override = remoteui.OverrideText(p.Override, p.By, p.Until, c.rr.Zone)
		st.Back = p.Override != "" || p.Paused || p.OwnPlace ||
			(p.Playing != "" && d.CurrentSource != "Presentation" && d.CurrentSource != "Idle" && d.CurrentSource != "")
		st.Slide, st.Next = slideView(p.Slide), slideView(p.NextSlide)
	}
	st.Until = remoteui.UntilText(c.link.ExpiresAt, s.now(), c.rr.Zone)
	_, st.Preview = s.hub.preview(d.ID)
	if c.link.Kind != linkRoom {
		st.RoomID = d.ID
		for _, x := range c.rooms {
			room := remoteui.Room{ID: x.ID, Name: s.view(x).Name, Live: x.Live}
			if pc := presView(x.Presentation, x.CurrentSource); pc != nil && pc.Playing != "" {
				room.Playing = pc.Playing
			} else if x.CurrentSource != "" {
				room.Playing = x.CurrentSource
			}
			st.Rooms = append(st.Rooms, room)
		}
	}
	writeJSON(w, http.StatusOK, st)
}

func slideView(s *fleetapi.SlideStatus) *remoteui.Slide {
	if s == nil {
		return nil
	}
	return &remoteui.Slide{Label: s.Label, Number: s.Number, Count: s.Count}
}

func (s *Server) remoteDo(w http.ResponseWriter, r *http.Request, c remoteCall) {
	var req remoteui.Request
	if err := readJSONLimit(r, &req, 4<<10); err != nil {
		badBody(w, err)
		return
	}
	if !remoteui.Actions[req.Action] {
		httpErr(w, http.StatusBadRequest, "Unknown action.")
		return
	}
	if req.Room != "" && req.Room != c.dev.ID {
		found := false
		for _, d := range c.rooms {
			if d.ID == req.Room {
				c.dev, found = d, true
			}
		}
		if !found {
			httpErr(w, http.StatusForbidden, "This link doesn't reach that room.")
			return
		}
	}
	d := c.dev
	if !s.view(d).Can[fleetapi.CmdPresentation] {
		httpErr(w, http.StatusConflict, "This room's software is too old for the phone remote.")
		return
	}
	a := fleetapi.PresentationArgs{Action: req.Action, By: c.link.by()}
	switch req.Action {
	case "play":
		if req.ID != "" && !slices.ContainsFunc(s.roomPresentations(r.Context(), d), func(p idName) bool { return p.ID == req.ID }) {
			httpErr(w, http.StatusBadRequest, "This room doesn't have that presentation.")
			return
		}
		a.ID = req.ID
		switch req.For {
		case "next":
			a.UntilNext = true
		case "", "0":
		default:
			m, err := strconv.Atoi(req.For)
			if err != nil || m < 0 || m > 24*60 {
				httpErr(w, http.StatusBadRequest, "Pick how long.")
				return
			}
			a.Minutes = m
		}
	case "source":
		if !slices.ContainsFunc(d.Sources, func(src fleetapi.Source) bool {
			return src.Name == req.Source && src.Kind != "presentation" && src.Kind != "slides"
		}) {
			httpErr(w, http.StatusBadRequest, "This room doesn't have that source.")
			return
		}
		a.Source = req.Source
	}
	cmd, err := s.EnqueueCommand(r.Context(), d.ID, fleetapi.CmdPresentation, a, a.By)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, "Couldn't send that to the room.")
		return
	}
	if d.Live {
		if done, err := s.WaitCommand(r.Context(), cmd.ID, commandTimeout(fleetapi.CmdPresentation)); err == nil {
			cmd = done
		}
	}
	ok, pending, msg := s.outcome(cmd)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "pending": pending, "message": msg})
}

func (s *Server) remotePreview(w http.ResponseWriter, r *http.Request, c remoteCall) {
	r.SetPathValue("id", c.dev.ID)
	s.previewGet(w, r)
}

// ---- making and revoking links ----

// linkRow is a link as a list shows it.
type linkRow struct {
	ID                    int64
	Name, What, By, Until string
	Used                  bool
}

func (s *Server) linkRow(ctx context.Context, l remoteLink, zone *time.Location) linkRow {
	row := linkRow{ID: l.ID, Name: l.Name, What: s.linkWhat(ctx, l), By: l.CreatedBy, Used: !l.UsedAt.IsZero()}
	if row.Name == "" {
		row.Name = "No name"
	}
	row.Until = strings.TrimPrefix(remoteui.UntilText(l.ExpiresAt, s.now(), zone), "Until ")
	if row.Until == "the end of today" {
		row.Until = "End of today"
	}
	return row
}

// roomLinkRows lists the links that reach room d.
func (s *Server) roomLinkRows(ctx context.Context, d fleetapi.Device, zone *time.Location) []linkRow {
	links, _ := s.activeLinks(ctx)
	ps, _ := s.listProfiles(ctx)
	out := []linkRow{}
	for _, l := range links {
		if l.reaches(d, ps) {
			out = append(out, s.linkRow(ctx, l, zone))
		}
	}
	return out
}

// linkScope is a choice of rooms for a new link on a room's page.
type linkScope struct{ Value, Label string }

func (s *Server) linkScopes(ctx context.Context, d fleetapi.Device) []linkScope {
	out := []linkScope{{"room", "This room"}}
	for _, t := range d.Groups {
		out = append(out, linkScope{"tag:" + t, "Every room tagged " + t})
	}
	ps, _ := s.listProfiles(ctx)
	for _, p := range profilesOf(ps, d) {
		out = append(out, linkScope{"profile:" + p.ID, "Every room in " + p.Name})
	}
	return out
}

func (s *Server) uiLinkCreate(w http.ResponseWriter, r *http.Request, ss session) {
	id := r.PathValue("id")
	page := "/ui/devices/" + id
	d, err := s.loadDevice(r.Context(), id)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "That room isn't here any more (it may have been removed).")
		return
	}
	rr := s.roomRemote(r.Context(), d)
	if !rr.On {
		back(w, r, page, "", "Turn on the phone remote for this room first.")
		return
	}
	name, err := cleanLinkName(r.FormValue("name"))
	if err != nil {
		back(w, r, page, "", capitalize(err.Error())+".")
		return
	}
	kind, target := linkRoom, id
	if scope := r.FormValue("rooms"); scope != "" && scope != "room" {
		if !slices.ContainsFunc(s.linkScopes(r.Context(), d), func(x linkScope) bool { return x.Value == scope }) {
			back(w, r, page, "", "Pick which rooms.")
			return
		}
		kind, target, _ = strings.Cut(scope, ":")
	}
	hours := 0
	switch r.FormValue("for") {
	case "1":
		hours = 1
	case "4":
		hours = 4
	}
	tok, err := s.createLink(r.Context(), kind, target, name, ss.User, linkEnd(s.now(), hours, rr.Zone))
	if err != nil {
		back(w, r, page, "", "Couldn't make the link.")
		return
	}
	s.renderDevice(w, r, ss, s.linkBase(r)+"/r/"+tok)
}

func (s *Server) uiLinkRevoke(w http.ResponseWriter, r *http.Request, ss session) {
	to := "/ui/links"
	if id := r.PathValue("id"); id != "" {
		to = "/ui/devices/" + id
	}
	lid, _ := strconv.ParseInt(r.PathValue("lid"), 10, 64)
	ok, err := s.revokeLink(r.Context(), lid)
	switch {
	case err != nil:
		back(w, r, to, "", "Couldn't revoke the link.")
	case !ok:
		back(w, r, to, "That link had already ended.", "")
	default:
		s.log.Info("remote link revoked", "link", lid, "by", ss.User)
		back(w, r, to, "Link revoked.", "")
	}
}

// uiLinkRevokeAll ends every link that reaches a room.
func (s *Server) uiLinkRevokeAll(w http.ResponseWriter, r *http.Request, ss session) {
	id := r.PathValue("id")
	d, err := s.loadDevice(r.Context(), id)
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "That room isn't here any more (it may have been removed).")
		return
	}
	links, _ := s.activeLinks(r.Context())
	ps, _ := s.listProfiles(r.Context())
	n := 0
	for _, l := range links {
		if l.reaches(d, ps) {
			if ok, _ := s.revokeLink(r.Context(), l.ID); ok {
				n++
			}
		}
	}
	s.log.Info("remote links revoked", "device", id, "count", n, "by", ss.User)
	back(w, r, "/ui/devices/"+id, "Links revoked.", "")
}

// uiLinks lists every live link.
func (s *Server) uiLinks(w http.ResponseWriter, r *http.Request, ss session) {
	links, _ := s.activeLinks(r.Context())
	rows := []linkRow{}
	for _, l := range links {
		rows = append(rows, s.linkRow(r.Context(), l, time.Local))
	}
	p := s.page(r, ss, "Remote links", "links")
	p.D = rows
	s.render(w, http.StatusOK, "links", p)
}
