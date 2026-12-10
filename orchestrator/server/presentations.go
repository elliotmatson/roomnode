package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	roompres "github.com/elliotmatson/roomnode/internal/presentation"
)

// Presentations are ordered slides that rooms play on their own: pictures
// and videos from the content library, web pages and NDI sources. A room
// plays the one its fleet settings name in the "presentation" section
// ({"playing": id}); desiredConfig replaces that with the presentation
// itself, with each file's checksum, so the room can download and check
// the media and keep playing without the orchestrator.

// Slide types, as the device understands them.
const (
	slideImage = "image"
	slideVideo = "video"
	slideWeb   = "web"
	slideNDI   = "ndi"
)

// presSlide is one stored slide. Pictures and videos name a content file;
// their type comes from the file's content type when sent to rooms.
type presSlide struct {
	Type    string  `json:"type"`              // "media", "web" or "ndi"
	Content string  `json:"content,omitempty"` // media: content file name
	URL     string  `json:"url,omitempty"`
	Source  string  `json:"source,omitempty"`  // NDI source name
	Seconds float64 `json:"seconds,omitempty"` // 0: a picture's default, a video's length
}

const slideMedia = "media"

// presNotSet is the fleet settings form's "not set here" choice.
const presNotSet = "-"

type presentation struct {
	ID        string
	Name      string
	Slides    []presSlide
	UpdatedAt time.Time
}

const (
	maxPresentations = 500
	maxSlides        = 500
	maxSlideSeconds  = 24 * 60 * 60
)

func (s *Server) listPresentations(ctx context.Context) ([]presentation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,slides_json,updated_at FROM presentations ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []presentation
	for rows.Next() {
		p, err := scanPresentation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanPresentation(sc interface{ Scan(...any) error }) (presentation, error) {
	var p presentation
	var slides string
	var up int64
	if err := sc.Scan(&p.ID, &p.Name, &slides, &up); err != nil {
		return p, err
	}
	json.Unmarshal([]byte(slides), &p.Slides)
	p.UpdatedAt = time.Unix(up, 0)
	return p, nil
}

func (s *Server) loadPresentation(ctx context.Context, id string) (presentation, error) {
	return scanPresentation(s.db.QueryRowContext(ctx, `SELECT id,name,slides_json,updated_at FROM presentations WHERE id=?`, id))
}

func (s *Server) savePresentation(ctx context.Context, p presentation) error {
	if p.Slides == nil {
		p.Slides = []presSlide{}
	}
	b, err := json.Marshal(p.Slides)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO presentations(id,name,slides_json,updated_at) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, slides_json=excluded.slides_json, updated_at=excluded.updated_at`,
		p.ID, p.Name, string(b), s.now().Unix())
	return err
}

// validSlide checks one slide as an admin entered it.
func validSlide(sl presSlide) error {
	if sl.Seconds < 0 || sl.Seconds > maxSlideSeconds {
		return errors.New("seconds must be between 0 and 86400")
	}
	switch sl.Type {
	case slideMedia:
		if !validContentName(sl.Content) {
			return errors.New("choose a file")
		}
	case slideWeb:
		u, err := url.Parse(sl.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("enter a web address starting with http:// or https://")
		}
	case slideNDI:
		if strings.TrimSpace(sl.Source) == "" || len(sl.Source) > 200 {
			return errors.New("enter an NDI source name")
		}
	default:
		return errors.New("unknown slide type")
	}
	return nil
}

// mediaKind is a content file's slide type: image, video, or "" for files
// a room can't show.
func mediaKind(contentType string) string {
	switch {
	case strings.HasPrefix(contentType, "image/"):
		return slideImage
	case strings.HasPrefix(contentType, "video/"):
		return slideVideo
	}
	return ""
}

// expandPresentation replaces the merged config's presentation choice with
// what the room needs to play it. Every room gets the section, so a room
// stops playing when its presentation is unassigned or deleted. Slides
// whose file is missing or can't be shown are left out.
func (s *Server) expandPresentation(ctx context.Context, doc map[string]any) error {
	choice := layerChoice(doc)
	// Every key is always sent: rooms lay a pushed section over what they
	// have, so a missing "schedule" would leave an old one in place.
	out := map[string]any{"playing": "", "schedule": []roompres.Entry{}, "presentations": []any{}}
	doc["presentation"] = out
	if choice.Playing == "" && len(choice.Schedule) == 0 {
		return nil
	}
	files, err := s.listContent(ctx)
	if err != nil {
		return err
	}
	byName := map[string]contentInfo{}
	for _, f := range files {
		byName[f.Name] = f
	}
	sent := map[string]bool{}
	var pres []any
	// send adds a presentation to the section once, and says whether it
	// exists (a deleted one plays as if it wasn't chosen).
	send := func(id string) (bool, error) {
		if id == "" || sent[id] {
			return sent[id], nil
		}
		p, err := s.loadPresentation(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		sent[id] = true
		pres = append(pres, map[string]any{"id": p.ID, "name": p.Name, "slides": deviceSlides(p, byName)})
		return true, nil
	}
	if ok, err := send(choice.Playing); err != nil {
		return err
	} else if ok {
		out["playing"] = choice.Playing
	}
	sched := []roompres.Entry{}
	for _, e := range choice.Schedule {
		ok, err := send(e.Playing)
		if err != nil {
			return err
		}
		if ok || e.Playing == "" {
			sched = append(sched, e)
		}
	}
	out["schedule"] = sched
	if pres != nil {
		out["presentations"] = pres
	}
	return nil
}

// presChoice is what a settings layer chooses: a presentation for any
// other time, and a schedule.
type presChoice struct {
	Playing  string           `json:"playing"`
	Schedule []roompres.Entry `json:"schedule,omitempty"`
}

// layerChoice reads the presentation choice from a config document.
func layerChoice(doc map[string]any) presChoice {
	var c presChoice
	if sec, ok := doc["presentation"]; ok {
		b, _ := json.Marshal(sec)
		json.Unmarshal(b, &c)
	}
	return c
}

// uses says whether the choice plays presentation id at some time.
func (c presChoice) uses(id string) bool {
	if c.Playing == id {
		return true
	}
	for _, e := range c.Schedule {
		if e.Playing == id {
			return true
		}
	}
	return false
}

// weekDays are the schedule's days, Monday first, as the form shows them.
var weekDays = []struct{ Key, Label string }{
	{"mon", "Mon"}, {"tue", "Tue"}, {"wed", "Wed"}, {"thu", "Thu"}, {"fri", "Fri"}, {"sat", "Sat"}, {"sun", "Sun"},
}

// schedRow is one line of the schedule form.
type schedRow struct {
	roompres.Entry
	N     int
	Dated bool
	Day   map[string]bool
	Blank bool // the empty line for adding one
}

func schedRows(entries []roompres.Entry) []schedRow {
	rows := make([]schedRow, 0, len(entries)+1)
	for i, e := range entries {
		r := schedRow{Entry: e, N: i, Dated: e.From != "", Day: map[string]bool{}}
		for _, d := range e.Days {
			r.Day[d] = true
		}
		rows = append(rows, r)
	}
	return append(rows, schedRow{N: len(entries), Day: map[string]bool{}, Blank: true})
}

// presentationForm reads the Presentation card: what plays at any other
// time and the schedule. A nil section means "not set here". The section
// always carries a schedule (empty when there is none), so a lower
// level's schedule doesn't show through.
func (s *Server) presentationForm(r *http.Request) (map[string]any, string) {
	f := r.PostForm
	playing := f.Get("presentation")
	known := map[string]bool{}
	if list, err := s.listPresentations(r.Context()); err == nil {
		for _, p := range list {
			known[p.ID] = true
		}
	}
	if playing != presNotSet && playing != "" && !known[playing] {
		return nil, "That presentation no longer exists."
	}
	rows, _ := strconv.Atoi(f.Get("sched_rows"))
	sched := []roompres.Entry{}
	moveDown := -1 // index in sched of a line moving down, until the next line
	for i := 0; i < rows && i <= 200; i++ {
		k := func(name string) string { return fmt.Sprintf("s%d.%s", i, name) }
		if f.Get(k("remove")) != "" {
			continue
		}
		e := roompres.Entry{Start: f.Get(k("start")), End: f.Get(k("end")), Playing: f.Get(k("playing"))}
		if f.Get(k("kind")) == "dates" {
			e.From, e.To = f.Get(k("from")), f.Get(k("to"))
			if e.To == e.From {
				e.To = ""
			}
		} else {
			e.Days = f[k("days")]
		}
		if e.Start == "" && e.End == "" && e.From == "" && len(e.Days) == 0 {
			continue // the empty line
		}
		if err := e.Check(known); err != nil {
			return nil, fmt.Sprintf("Nothing was saved. Schedule line %d %v.", len(sched)+1, err)
		}
		if f.Get("move") == fmt.Sprintf("up:%d", i) && len(sched) > 0 {
			sched = append(sched[:len(sched)-1], e, sched[len(sched)-1])
			continue
		}
		if moveDown >= 0 && moveDown == len(sched)-1 {
			// The line before this one asked to go down: swap them.
			sched = append(sched[:moveDown], e, sched[moveDown])
			moveDown = -1
			continue
		}
		if f.Get("move") == fmt.Sprintf("down:%d", i) {
			moveDown = len(sched)
		}
		sched = append(sched, e)
	}
	if playing == presNotSet {
		if len(sched) == 0 {
			return nil, ""
		}
		playing = ""
	}
	return map[string]any{"playing": playing, "schedule": sched}, ""
}

// deviceSlides is a presentation's slides as rooms take them.
func deviceSlides(p presentation, byName map[string]contentInfo) []any {
	slides := []any{}
	for _, sl := range p.Slides {
		m := map[string]any{}
		if sl.Seconds > 0 {
			m["seconds"] = sl.Seconds
		}
		switch sl.Type {
		case slideMedia:
			f, ok := byName[sl.Content]
			kind := mediaKind(f.ContentType)
			if !ok || kind == "" {
				continue
			}
			m["type"], m["content"], m["sha256"] = kind, f.Name, f.SHA256
			if kind == slideVideo && f.Media.DurationMS > 0 {
				m["length_ms"] = f.Media.DurationMS
			}
		case slideWeb:
			m["type"], m["url"] = slideWeb, sl.URL
		case slideNDI:
			m["type"], m["source"] = slideNDI, sl.Source
		default:
			continue
		}
		slides = append(slides, m)
	}
	return slides
}

// presentationUsers names the places that assign presentation id: "every
// room", profiles and rooms.
func (s *Server) presentationUsers(ctx context.Context, id string) []string {
	var out []string
	uses := func(raw string) bool {
		var doc map[string]any
		return json.Unmarshal([]byte(raw), &doc) == nil && layerChoice(doc).uses(id)
	}
	if g, err := s.globalConfig(ctx); err == nil && uses(string(g)) {
		out = append(out, "every room")
	}
	if ps, err := s.listProfiles(ctx); err == nil {
		for _, p := range ps {
			if uses(string(p.Config)) {
				out = append(out, "profile "+p.Name)
			}
		}
	}
	if devs, err := s.listDevices(ctx); err == nil {
		for _, d := range devs {
			if uses(string(d.Config)) {
				out = append(out, deviceName(d))
			}
		}
	}
	return out
}

// ---- pages ----

type presRow struct {
	presentation
	Users []string
}

func (s *Server) uiPresentations(w http.ResponseWriter, r *http.Request, ss session) {
	list, err := s.listPresentations(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	rows := make([]presRow, len(list))
	for i, p := range list {
		rows[i] = presRow{p, s.presentationUsers(r.Context(), p.ID)}
	}
	p := s.page(r, ss, "Presentations", "presentations")
	p.D = rows
	s.render(w, http.StatusOK, "presentations", p)
}

func (s *Server) uiPresentationCreate(w http.ResponseWriter, r *http.Request, ss session) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > 100 {
		back(w, r, "/ui/presentations", "", "Enter a name (100 characters at most).")
		return
	}
	var n int
	s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM presentations`).Scan(&n)
	if n >= maxPresentations {
		back(w, r, "/ui/presentations", "", fmt.Sprintf("There can be %d presentations at most.", maxPresentations))
		return
	}
	p := presentation{ID: newPresentationID(), Name: name}
	if err := s.savePresentation(r.Context(), p); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("presentation created", "id", p.ID, "by", ss.User)
	http.Redirect(w, r, "/ui/presentations/"+p.ID, http.StatusSeeOther)
}

type slideRow struct {
	presSlide
	Index   int
	Missing bool   // media file deleted or not showable
	Kind    string // "Picture", "Video", "Web page", "NDI"
	Length  string // a video's length
	Problem string // why rooms can't play the video
}

func (s *Server) uiPresentation(w http.ResponseWriter, r *http.Request, ss session) {
	pr, err := s.loadPresentation(r.Context(), r.PathValue("id"))
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "No such presentation.")
		return
	}
	files, err := s.listContent(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	kinds := map[string]string{}
	info := map[string]mediaInfo{}
	var media []contentInfo
	for _, f := range files {
		if k := mediaKind(f.ContentType); k != "" {
			kinds[f.Name] = k
			info[f.Name] = f.Media
			media = append(media, f)
		}
	}
	rows := make([]slideRow, len(pr.Slides))
	for i, sl := range pr.Slides {
		row := slideRow{presSlide: sl, Index: i}
		switch sl.Type {
		case slideMedia:
			switch kinds[sl.Content] {
			case slideImage:
				row.Kind = "Picture"
			case slideVideo:
				row.Kind = "Video"
				row.Length, row.Problem = info[sl.Content].Length(), info[sl.Content].Problem()
			default:
				row.Kind, row.Missing = "File", true
			}
		case slideWeb:
			row.Kind = "Web page"
		case slideNDI:
			row.Kind = "NDI"
		}
		rows[i] = row
	}
	p := s.page(r, ss, pr.Name, "presentations")
	p.D = map[string]any{"P": pr, "Slides": rows, "Media": media, "Users": s.presentationUsers(r.Context(), pr.ID)}
	s.render(w, http.StatusOK, "presentation", p)
}

// uiPresentationEdit handles the presentation page's forms, by "do":
// rename, add, save (a slide's length), up, down, remove, delete.
func (s *Server) uiPresentationEdit(w http.ResponseWriter, r *http.Request, ss session) {
	ctx := r.Context()
	pr, err := s.loadPresentation(ctx, r.PathValue("id"))
	if err != nil {
		s.uiFail(w, r, http.StatusNotFound, "No such presentation.")
		return
	}
	here := "/ui/presentations/" + pr.ID
	idx, ierr := strconv.Atoi(r.FormValue("i"))
	slideAt := func() bool { return ierr == nil && idx >= 0 && idx < len(pr.Slides) }
	seconds := func() (float64, bool) {
		v := strings.TrimSpace(r.FormValue("seconds"))
		if v == "" {
			return 0, true
		}
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil && f >= 0 && f <= maxSlideSeconds
	}
	notice := "Saved. Rooms pick up the change within a minute."
	switch r.FormValue("do") {
	case "rename":
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" || len(name) > 100 {
			back(w, r, here, "", "Enter a name (100 characters at most).")
			return
		}
		pr.Name = name
	case "add":
		if len(pr.Slides) >= maxSlides {
			back(w, r, here, "", fmt.Sprintf("A presentation can have %d slides at most.", maxSlides))
			return
		}
		sec, ok := seconds()
		if !ok {
			back(w, r, here, "", "Seconds must be a number from 0 to 86400.")
			return
		}
		sl := presSlide{Type: r.FormValue("type"), Seconds: sec}
		switch sl.Type {
		case slideMedia:
			sl.Content = r.FormValue("content")
		case slideWeb:
			sl.URL = strings.TrimSpace(r.FormValue("url"))
		case slideNDI:
			sl.Source = strings.TrimSpace(r.FormValue("source"))
		}
		if err := validSlide(sl); err != nil {
			back(w, r, here, "", "Slide not added: "+err.Error()+".")
			return
		}
		pr.Slides = append(pr.Slides, sl)
		notice = "Slide added. Rooms pick up the change within a minute."
	case "save":
		sec, ok := seconds()
		if !slideAt() || !ok {
			back(w, r, here, "", "Seconds must be a number from 0 to 86400.")
			return
		}
		pr.Slides[idx].Seconds = sec
	case "up", "down":
		j := idx - 1
		if r.FormValue("do") == "down" {
			j = idx + 1
		}
		if !slideAt() || j < 0 || j >= len(pr.Slides) {
			http.Redirect(w, r, here, http.StatusSeeOther)
			return
		}
		pr.Slides[idx], pr.Slides[j] = pr.Slides[j], pr.Slides[idx]
	case "remove":
		if !slideAt() {
			http.Redirect(w, r, here, http.StatusSeeOther)
			return
		}
		pr.Slides = append(pr.Slides[:idx], pr.Slides[idx+1:]...)
		notice = "Slide removed."
	case "delete":
		if _, err := s.db.ExecContext(ctx, `DELETE FROM presentations WHERE id=?`, pr.ID); err != nil {
			s.internal(w, err)
			return
		}
		s.log.Info("presentation deleted", "id", pr.ID, "by", ss.User)
		back(w, r, "/ui/presentations", "Deleted "+pr.Name+".", "")
		return
	default:
		back(w, r, here, "", "Unknown action.")
		return
	}
	if err := s.savePresentation(ctx, pr); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("presentation changed", "id", pr.ID, "do", r.FormValue("do"), "by", ss.User)
	back(w, r, here, notice, "")
}

func newPresentationID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
