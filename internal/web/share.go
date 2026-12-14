package web

// Nearby rooms (docs/design/nearby.md): this room's side of sharing. It
// answers nearby rooms at /share/api/ (paired ones may read its
// presentations and shareable settings), and its dashboard page
// /system/nearby lists the rooms it finds, pairs with them and copies
// from them.

import (
	"bytes"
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
	"path/filepath"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/display"
	"github.com/elliotmatson/roomnode/internal/share"
)

const nearbyPath = "/system/nearby"

// Share wires Nearby rooms. Store is required.
type Share struct {
	Store  *share.Store
	Client *share.Client
	// ShowCode shows a pairing code for room from on the TV; HideCode
	// takes it off. Either may be nil.
	ShowCode func(code, from string, until time.Time) error
	HideCode func()
	// Managed lists, per section, the keys the orchestrator sets here.
	Managed func() map[string]map[string]bool
	// Zone is the room's time zone.
	Zone func() *time.Location
	// Browse finds nearby rooms; nil: Client.Browse over mDNS (tests
	// replace it).
	Browse func(ctx context.Context, self string) ([]share.Nearby, error)
}

// sharePairing is a code this room is waiting for, from a nearby room.
type sharePairing struct {
	share.Nearby
	until time.Time
}

func (s *Server) shareRoutes(mux *http.ServeMux) {
	if s.o.Share == nil {
		return
	}
	mux.HandleFunc("GET /share/api/info", s.shareInfo)
	mux.HandleFunc("POST /share/api/pair/start", s.sharePairStart)
	mux.HandleFunc("POST /share/api/pair", s.sharePair)
	mux.HandleFunc("GET /share/api/offer", s.shareAPI(s.shareOffer))
	mux.HandleFunc("GET /share/api/presentations/{id}", s.shareAPI(s.sharePresentation))
	mux.HandleFunc("GET /share/api/pictures/{key}", s.shareAPI(s.sharePicture))
}

func (s *Server) shareProtRoutes(prot *http.ServeMux) {
	if s.o.Share == nil {
		return
	}
	prot.HandleFunc("GET "+nearbyPath, s.nearbyPage)
	prot.HandleFunc("POST "+nearbyPath, s.nearbySubmit)
	prot.HandleFunc("GET "+nearbyPath+"/{id}", s.nearbyRoomPage)
	prot.HandleFunc("POST "+nearbyPath+"/{id}", s.nearbyRoomSubmit)
}

// roomName is this room's name: the Name setting, or the host name.
func (s *Server) roomName() string {
	if v, err := s.o.Store.Get("system"); err == nil {
		b, _ := json.Marshal(v)
		var sys struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(b, &sys) == nil && strings.TrimSpace(sys.Name) != "" {
			return strings.TrimSpace(sys.Name)
		}
	}
	return s.device().Hostname
}

func (s *Server) me() share.Room {
	return share.Room{ID: s.o.Share.Store.ID(), Name: s.roomName()}
}

// ---- what nearby rooms call ----

func (s *Server) shareInfo(w http.ResponseWriter, r *http.Request) {
	me := s.me()
	writeJSON(w, http.StatusOK, share.Info{ID: me.ID, Name: me.Name, Version: s.device().Version, Shared: s.o.Share.Store.Shared()})
}

func readShareJSON(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<10)).Decode(v)
}

func cleanRoom(rm share.Room) (share.Room, bool) {
	rm.ID, rm.Name = strings.TrimSpace(rm.ID), strings.TrimSpace(rm.Name)
	if rm.ID == "" || len(rm.ID) > 64 || rm.Name == "" {
		return rm, false
	}
	if len([]rune(rm.Name)) > 60 {
		rm.Name = string([]rune(rm.Name)[:60])
	}
	return rm, true
}

func (s *Server) sharePairStart(w http.ResponseWriter, r *http.Request) {
	var req share.PairRequest
	if readShareJSON(r, &req) != nil {
		writeErr(w, http.StatusBadRequest, errors.New("bad request"))
		return
	}
	from, ok := cleanRoom(req.Room)
	if !ok {
		writeErr(w, http.StatusBadRequest, errors.New("bad request"))
		return
	}
	code, until, err := s.o.Share.Store.Start(from, auth.ClientIP(r))
	switch {
	case errors.Is(err, share.ErrOff):
		writeErr(w, http.StatusForbidden, errors.New(s.roomName()+" doesn't share with nearby rooms."))
		return
	case errors.Is(err, share.ErrBusy):
		writeErr(w, http.StatusTooManyRequests, errors.New("Wait a few seconds and try again."))
		return
	case errors.Is(err, share.ErrPairing):
		writeErr(w, http.StatusTooManyRequests, errors.New(s.roomName()+" is pairing with another room. Try again in 2 minutes."))
		return
	case errors.Is(err, share.ErrTooMany):
		s.log.Warn("nearby rooms: too many pairing codes asked for", "for", from.Name, "ip", auth.ClientIP(r))
		writeErr(w, http.StatusTooManyRequests, errors.New("Too many pairing codes were asked for. Try again later."))
		return
	case err != nil:
		s.internalErr(w, err)
		return
	}
	if s.o.Share.ShowCode != nil {
		if err := s.o.Share.ShowCode(code, from.Name, until); err != nil {
			s.log.Warn("nearby rooms: showing the code failed", "err", err)
		}
	}
	s.log.Info("nearby rooms: pairing code shown", "for", from.Name, "ip", auth.ClientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"until": until})
}

func (s *Server) sharePair(w http.ResponseWriter, r *http.Request) {
	var req share.PairRequest
	if readShareJSON(r, &req) != nil {
		writeErr(w, http.StatusBadRequest, errors.New("bad request"))
		return
	}
	from, ok := cleanRoom(req.Room)
	if !ok {
		writeErr(w, http.StatusBadRequest, errors.New("bad request"))
		return
	}
	tok, err := s.o.Share.Store.Redeem(from, strings.TrimSpace(req.Code))
	switch {
	case errors.Is(err, share.ErrNoCode):
		writeErr(w, http.StatusUnauthorized, errors.New("The code ran out. Pair again for a new one."))
		return
	case errors.Is(err, share.ErrWrongCode):
		s.log.Info("nearby rooms: wrong pairing code", "from", from.Name, "ip", auth.ClientIP(r))
		writeErr(w, http.StatusUnauthorized, errors.New("That code isn't right."))
		return
	case err != nil:
		s.internalErr(w, err)
		return
	}
	if s.o.Share.HideCode != nil {
		s.o.Share.HideCode()
	}
	s.log.Info("nearby rooms: paired", "with", from.Name, "ip", auth.ClientIP(r))
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

func (s *Server) internalErr(w http.ResponseWriter, err error) {
	s.log.Error("nearby rooms", "err", err)
	writeErr(w, http.StatusInternalServerError, errors.New("Something went wrong in this room."))
}

// shareAPI lets a paired room through.
func (s *Server) shareAPI(h func(http.ResponseWriter, *http.Request, share.Room)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		rm, ok := s.o.Share.Store.Reader(tok)
		if !ok {
			writeErr(w, http.StatusUnauthorized, errors.New("This room isn't paired with "+s.roomName()+" any more. Pair again."))
			return
		}
		h(w, r, rm)
	}
}

func (s *Server) shareOffer(w http.ResponseWriter, r *http.Request, _ share.Room) {
	o := share.Offer{Presentations: []share.OfferedPresentation{}, Settings: []share.OfferedGroup{}}
	if s.o.Presentations != nil {
		for _, p := range s.o.Presentations.List() {
			o.Presentations = append(o.Presentations, share.OfferedPresentation{ID: p.ID, Name: p.Name, Slides: p.Slides, Ready: s.o.Presentations.HasAllMedia(p.ID)})
		}
	}
	for _, g := range share.Groups {
		v, err := s.o.Store.Get(g.Section)
		if err != nil {
			continue
		}
		b, _ := json.Marshal(v)
		if vals, ok := g.Pick(b); ok {
			o.Settings = append(o.Settings, share.OfferedGroup{ID: g.ID, Label: g.Label, Values: vals})
		}
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) sharePresentation(w http.ResponseWriter, r *http.Request, rm share.Room) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("id")
	if !s.o.Presentations.HasAllMedia(id) {
		writeErr(w, http.StatusConflict, errors.New("Not all of its pictures and videos are downloaded yet."))
		return
	}
	longTransfer(w)
	w.Header().Set("Content-Type", "application/zip")
	if _, err := s.o.Presentations.Export(id, w); err != nil {
		s.log.Warn("nearby rooms: presentation copy", "id", id, "err", err)
		return
	}
	s.log.Info("nearby rooms: presentation copied", "id", id, "to", rm.Name)
}

// sharePicture serves an idle screen picture by its setting, only from
// the media areas.
func (s *Server) sharePicture(w http.ResponseWriter, r *http.Request, _ share.Room) {
	key := r.PathValue("key")
	g, _ := share.GroupByID("idle")
	area, ok := g.Pictures[key]
	if !ok || s.o.Media == nil {
		http.NotFound(w, r)
		return
	}
	v, err := s.o.Store.Get(g.Section)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	p, _ := m[key].(string)
	dir, ok := s.o.Media.Dir(area)
	if p == "" || !ok {
		http.NotFound(w, r)
		return
	}
	if rel, err := filepath.Rel(dir, filepath.Clean(p)); err != nil || rel == "." || strings.HasPrefix(rel, "..") || strings.Contains(rel, string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	longTransfer(w)
	http.ServeFile(w, r, p)
}

// ---- the dashboard ----

type nearbyRow struct {
	ID, Name, Addr string
	Shared, Paired bool
	Missing        bool // paired, but not found now
}

type nearbyView struct {
	Shared    bool
	Code      string
	CodeFor   string
	CodeUntil string
	Readers   []share.ReaderInfo
	Rooms     []nearbyRow
	Waiting   *nearbyRow // asked for a code; enter it here
	NotFound  string
}

func (s *Server) zone() *time.Location {
	if s.o.Share.Zone != nil {
		if z := s.o.Share.Zone(); z != nil {
			return z
		}
	}
	return time.Local
}

func (s *Server) waiting() *sharePairing {
	s.pairMu.Lock()
	defer s.pairMu.Unlock()
	if s.pairing != nil && time.Now().After(s.pairing.until) {
		s.pairing = nil
	}
	return s.pairing
}

func (s *Server) setWaiting(p *sharePairing) {
	s.pairMu.Lock()
	s.pairing = p
	s.pairMu.Unlock()
}

// browse finds nearby rooms, noting where paired ones are now.
func (s *Server) browse(ctx context.Context) ([]share.Nearby, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	find := s.o.Share.Browse
	if find == nil {
		find = func(ctx context.Context, self string) ([]share.Nearby, error) {
			return s.o.Share.Client.Browse(ctx, self, 1500*time.Millisecond)
		}
	}
	found, err := find(ctx, s.o.Share.Store.ID())
	for _, n := range found {
		s.o.Share.Store.Seen(n.ID, n.Name, n.Addr)
	}
	return found, err
}

func (s *Server) nearbyPage(w http.ResponseWriter, r *http.Request) {
	st := s.o.Share.Store
	p := s.newPage(r, "Nearby rooms")
	p.Extra = "nearby"
	v := &nearbyView{Shared: st.Shared(), Readers: st.Readers()}
	if code, from, until, ok := st.Pending(); ok {
		v.Code, v.CodeFor, v.CodeUntil = code, from.Name, until.In(s.zone()).Format("15:04")
	}
	if wp := s.waiting(); wp != nil {
		v.Waiting = &nearbyRow{ID: wp.ID, Name: wp.Name, Addr: wp.Addr}
	}
	found, err := s.browse(r.Context())
	if err != nil {
		s.log.Warn("nearby rooms: looking", "err", err)
		v.NotFound = "Couldn't look for rooms on this network."
	}
	seen := map[string]bool{}
	for _, n := range found {
		_, paired := st.Source(n.ID)
		v.Rooms = append(v.Rooms, nearbyRow{ID: n.ID, Name: n.Name, Addr: n.Addr, Shared: n.Shared, Paired: paired})
		seen[n.ID] = true
	}
	for _, src := range st.Sources() {
		if !seen[src.ID] {
			v.Rooms = append(v.Rooms, nearbyRow{ID: src.ID, Name: src.Name, Addr: src.Addr, Paired: true, Missing: true})
		}
	}
	p.Nearby = v
	p.Notice = map[string]string{"paired": "Paired.", "saved": "Saved.", "removed": "Removed."}[r.URL.Query().Get("msg")]
	p.Error = nearbyError(r.URL.Query().Get("error"))
	if m := r.URL.Query().Get("why"); m != "" && len(m) < 300 {
		p.Error = m
	}
	s.render(w, http.StatusOK, "page", p)
}

func nearbyError(code string) string {
	return map[string]string{
		"unreachable": "The room didn't answer. Check that it's on and on this network.",
		"code":        "Enter the 6-digit code.",
		"gone":        "That room isn't paired any more.",
	}[code]
}

// remoteWhy is a nearby room's refusal, in its words, or a stock reason.
func remoteWhy(err error) (code, why string) {
	var re *share.RemoteError
	if errors.As(err, &re) {
		return "", re.Msg
	}
	return "unreachable", ""
}

func (s *Server) nearbySubmit(w http.ResponseWriter, r *http.Request) {
	st := s.o.Share.Store
	back := func(msg, code, why string) {
		q := url.Values{}
		if msg != "" {
			q.Set("msg", msg)
		}
		if code != "" {
			q.Set("error", code)
		}
		if why != "" {
			q.Set("why", why)
		}
		to := nearbyPath
		if len(q) > 0 {
			to += "?" + q.Encode()
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
	switch r.PostFormValue("op") {
	case "shared":
		on := r.PostFormValue("on") == "1"
		if err := st.SetShared(on); err != nil {
			back("", "", err.Error())
			return
		}
		if !on && s.o.Share.HideCode != nil {
			s.o.Share.HideCode()
		}
		s.log.Info("nearby rooms: sharing", "on", on, "ip", auth.ClientIP(r))
		back("saved", "", "")
	case "cancel-code":
		st.Cancel()
		if s.o.Share.HideCode != nil {
			s.o.Share.HideCode()
		}
		back("", "", "")
	case "remove-reader":
		st.RemoveReader(r.PostFormValue("id"))
		s.log.Info("nearby rooms: access removed", "id", r.PostFormValue("id"), "ip", auth.ClientIP(r))
		back("removed", "", "")
	case "pair-start":
		// Pair only with a room found just now, at its address.
		id := r.PostFormValue("id")
		found, _ := s.browse(r.Context())
		var room *share.Nearby
		for i := range found {
			if found[i].ID == id {
				room = &found[i]
			}
		}
		if room == nil {
			back("", "unreachable", "")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		if err := s.o.Share.Client.StartPair(ctx, room.Addr, s.me()); err != nil {
			code, why := remoteWhy(err)
			back("", code, why)
			return
		}
		s.setWaiting(&sharePairing{Nearby: *room, until: time.Now().Add(share.PairFor)})
		back("", "", "")
	case "pair":
		wp := s.waiting()
		code := strings.TrimSpace(r.PostFormValue("code"))
		if wp == nil {
			back("", "", "The code ran out. Pair again for a new one.")
			return
		}
		if len(code) != 6 {
			back("", "code", "")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		tok, err := s.o.Share.Client.Pair(ctx, wp.Addr, s.me(), code)
		if err != nil {
			code, why := remoteWhy(err)
			back("", code, why)
			return
		}
		if err := st.AddSource(share.Room{ID: wp.ID, Name: wp.Name}, tok, wp.Addr); err != nil {
			back("", "", err.Error())
			return
		}
		s.setWaiting(nil)
		s.log.Info("nearby rooms: paired with", "room", wp.Name, "ip", auth.ClientIP(r))
		http.Redirect(w, r, nearbyPath+"/"+url.PathEscape(wp.ID), http.StatusSeeOther)
	case "pair-cancel":
		s.setWaiting(nil)
		back("", "", "")
	case "forget":
		st.RemoveSource(r.PostFormValue("id"))
		back("removed", "", "")
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}

type nearbyGroup struct {
	ID, Label string
	Managed   bool
}

type nearbyRoomView struct {
	ID, Name      string
	Presentations []share.OfferedPresentation
	Groups        []nearbyGroup
}

func (s *Server) managed(g share.Group) bool {
	if s.o.Share.Managed == nil {
		return false
	}
	keys := s.o.Share.Managed()[g.Section]
	if keys["*"] {
		return true
	}
	for _, k := range g.Keys {
		if keys[k] {
			return true
		}
	}
	return false
}

func (s *Server) nearbyRoomPage(w http.ResponseWriter, r *http.Request) {
	src, ok := s.o.Share.Store.Source(r.PathValue("id"))
	if !ok {
		http.Redirect(w, r, nearbyPath+"?error=gone", http.StatusSeeOther)
		return
	}
	p := s.newPage(r, src.Name)
	p.Extra = "nearby-room"
	p.Back = &navItem{Href: nearbyPath, Label: "Nearby rooms"}
	v := &nearbyRoomView{ID: src.ID, Name: src.Name}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	offer, err := s.o.Share.Client.Offer(ctx, src)
	if err != nil {
		// It may have moved: look again once.
		if _, rerr := s.browse(r.Context()); rerr == nil {
			src, _ = s.o.Share.Store.Source(src.ID)
			offer, err = s.o.Share.Client.Offer(ctx, src)
		}
	}
	if err != nil {
		code, why := remoteWhy(err)
		p.Error = nearbyError(code) + why
	}
	v.Presentations = offer.Presentations
	for _, og := range offer.Settings {
		if g, ok := share.GroupByID(og.ID); ok {
			if _, has := s.o.Store.Section(g.Section); has {
				v.Groups = append(v.Groups, nearbyGroup{ID: g.ID, Label: g.Label, Managed: s.managed(g)})
			}
		}
	}
	p.NearbyRoom = v
	if n := r.URL.Query().Get("copied"); n != "" && len(n) < 400 {
		p.Notice = n
	}
	if m := r.URL.Query().Get("why"); m != "" && len(m) < 1500 {
		p.Error = m
	}
	s.render(w, http.StatusOK, "page", p)
}

// nearbyRoomSubmit copies what was ticked from the nearby room.
func (s *Server) nearbyRoomSubmit(w http.ResponseWriter, r *http.Request) {
	src, ok := s.o.Share.Store.Source(r.PathValue("id"))
	if !ok {
		http.Redirect(w, r, nearbyPath+"?error=gone", http.StatusSeeOther)
		return
	}
	here := nearbyPath + "/" + url.PathEscape(src.ID)
	if r.PostFormValue("op") == "forget" {
		s.o.Share.Store.RemoveSource(src.ID)
		http.Redirect(w, r, nearbyPath+"?msg=removed", http.StatusSeeOther)
		return
	}
	r.ParseForm()
	pres, groups := r.PostForm["pres"], r.PostForm["group"]
	if len(pres)+len(groups) == 0 {
		http.Redirect(w, r, here+"?"+url.Values{"why": {"Tick what to copy."}}.Encode(), http.StatusSeeOther)
		return
	}
	// Copying takes as long as the downloads do; the answer comes after.
	longTransfer(w)
	ctx, cancel := context.WithTimeout(r.Context(), transferTime)
	defer cancel()
	var problems []string
	var offer share.Offer
	if len(groups) > 0 {
		var err error
		if offer, err = s.o.Share.Client.Offer(ctx, src); err != nil {
			_, why := remoteWhy(err)
			problems = append(problems, "Settings: "+strings.TrimSuffix(or(why, "the room didn't answer"), "."))
			groups = nil
		}
	}
	copied := 0
	for _, id := range pres {
		if s.o.Presentations == nil {
			break
		}
		rc, err := s.o.Share.Client.Presentation(ctx, src, id)
		if err != nil {
			_, why := remoteWhy(err)
			problems = append(problems, strings.TrimSuffix(or(why, "the room didn't answer"), "."))
			continue
		}
		_, skipped, err := s.o.Presentations.ImportReader(rc)
		rc.Close()
		if err != nil {
			problems = append(problems, strings.TrimSuffix(sentence(err.Error()), "."))
			continue
		}
		copied++
		for _, sk := range skipped {
			problems = append(problems, strings.TrimSuffix(sk, "."))
		}
	}
	set := 0
	for _, id := range groups {
		g, ok := share.GroupByID(id)
		if !ok || s.managed(g) {
			continue
		}
		var vals map[string]json.RawMessage
		for _, og := range offer.Settings {
			if og.ID == id {
				vals = og.Values
			}
		}
		if vals == nil {
			continue
		}
		if err := s.copyGroup(ctx, src, g, vals); err != nil {
			problems = append(problems, g.Label+": "+strings.TrimSuffix(err.Error(), "."))
			continue
		}
		set++
	}
	s.log.Info("nearby rooms: copied", "from", src.Name, "presentations", copied, "settings", set, "problems", len(problems), "ip", auth.ClientIP(r))
	q := url.Values{}
	var done []string
	if copied > 0 {
		done = append(done, plural(copied, "presentation"))
	}
	if set > 0 {
		done = append(done, plural(set, "setting group"))
	}
	if len(done) > 0 {
		q.Set("copied", "Copied "+strings.Join(done, " and ")+".")
	}
	if len(problems) > 10 {
		problems = append(problems[:10], fmt.Sprintf("and %d more", len(problems)-10))
	}
	if len(problems) > 0 {
		q.Set("why", "Not copied: "+strings.Join(problems, "; ")+".")
	}
	http.Redirect(w, r, here+"?"+q.Encode(), http.StatusSeeOther)
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// copyGroup sets a settings group from a nearby room's values, copying
// its pictures into this room's media.
func (s *Server) copyGroup(ctx context.Context, src share.Source, g share.Group, vals map[string]json.RawMessage) error {
	vals = maps(vals)
	for key, area := range g.Pictures {
		raw, ok := vals[key]
		if !ok {
			continue
		}
		var p string
		json.Unmarshal(raw, &p)
		if _, preset := display.BackgroundPreset(p); p == "" || preset {
			continue // nothing to copy
		}
		path, err := s.copyPicture(ctx, src, key, area)
		if err != nil {
			return err
		}
		vals[key], _ = json.Marshal(path)
	}
	cur, err := s.o.Store.Get(g.Section)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(cur)
	merged, err := share.Merge(b, vals)
	if err != nil {
		return err
	}
	return s.o.Store.Set(g.Section, merged)
}

func maps(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// copyPicture fetches a nearby room's picture and keeps it in area,
// reusing a picture already there with the same contents.
func (s *Server) copyPicture(ctx context.Context, src share.Source, key, area string) (string, error) {
	if s.o.Media == nil {
		return "", errors.New("this room has no pictures")
	}
	rc, err := s.o.Share.Client.Picture(ctx, src, key)
	if err != nil {
		_, why := remoteWhy(err)
		return "", errors.New(or(why, "the picture didn't come"))
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxUpload+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxUpload {
		return "", errors.New("the picture is too big")
	}
	sum := sha256.Sum256(data)
	if files, err := s.o.Media.List(area); err == nil {
		for _, f := range files {
			if b, err := os.ReadFile(f.Path); err == nil {
				if h := sha256.Sum256(b); hex.EncodeToString(h[:]) == hex.EncodeToString(sum[:]) {
					return f.Path, nil
				}
			}
		}
	}
	name := key
	f, err := s.o.Media.Save(area, name, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	return f.Path, nil
}
