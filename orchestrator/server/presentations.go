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
	"slices"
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
	slideImage  = "image"
	slideVideo  = "video"
	slideWeb    = "web"
	slideNDI    = "ndi"
	slideStream = "stream" // a live HLS stream (URL)
)

// presSlide is one stored slide. Pictures and videos name a content file;
// their type comes from the file's content type when sent to rooms.
type presSlide struct {
	Type    string  `json:"type"`              // "media", "web" or "ndi"
	Content string  `json:"content,omitempty"` // media: content file name
	URL     string  `json:"url,omitempty"`
	Source  string  `json:"source,omitempty"`  // NDI source name
	Seconds float64 `json:"seconds,omitempty"` // 0: a picture's default, a video's length
	Fit     string  `json:"fit,omitempty"`     // media: roompres.Fit*; "" uses the presentation's
	Sound   bool    `json:"sound,omitempty"`   // stream: play its sound (else muted)
}

const (
	slideMedia       = "media"
	slidePlaceholder = "placeholder" // planned: Content is its note
)

// presNotSet is the fleet settings form's "not set here" choice.
const presNotSet = "-"

type presentation struct {
	ID     string
	Name   string
	Slides []presSlide
	// Tags: rooms with one of them get it ahead of time, so a phone or
	// the room can play it, even when nothing schedules it there.
	Tags      []string
	Options   presOptions
	UpdatedAt time.Time
}

// presOptions is how a presentation plays, in the room's own terms
// (internal/presentation.Presentation).
type presOptions struct {
	Seconds    float64 `json:"seconds,omitempty"`    // per picture; 0: the room's default (10)
	Transition string  `json:"transition,omitempty"` // "" (fade) or "none"
	Advance    string  `json:"advance,omitempty"`    // "" (timed) or "manual"
	Fit        string  `json:"fit,omitempty"`        // roompres.Fit*; "" is fit
}

const (
	maxPresentations = 500
	maxSlides        = 500
	maxSlideSeconds  = 24 * 60 * 60
)

func (s *Server) listPresentations(ctx context.Context) ([]presentation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,slides_json,tags_json,options_json,updated_at FROM presentations ORDER BY name COLLATE NOCASE, id`)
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
	var slides, tags, opts string
	var up int64
	if err := sc.Scan(&p.ID, &p.Name, &slides, &tags, &opts, &up); err != nil {
		return p, err
	}
	json.Unmarshal([]byte(opts), &p.Options)
	json.Unmarshal([]byte(slides), &p.Slides)
	json.Unmarshal([]byte(tags), &p.Tags)
	p.UpdatedAt = time.Unix(up, 0)
	return p, nil
}

func (s *Server) loadPresentation(ctx context.Context, id string) (presentation, error) {
	return scanPresentation(s.db.QueryRowContext(ctx, `SELECT id,name,slides_json,tags_json,options_json,updated_at FROM presentations WHERE id=?`, id))
}

func (s *Server) savePresentation(ctx context.Context, p presentation) error {
	if p.Slides == nil {
		p.Slides = []presSlide{}
	}
	if p.Tags == nil {
		p.Tags = []string{}
	}
	b, err := json.Marshal(p.Slides)
	if err != nil {
		return err
	}
	t, _ := json.Marshal(p.Tags)
	o, _ := json.Marshal(p.Options)
	_, err = s.db.ExecContext(ctx, `INSERT INTO presentations(id,name,slides_json,tags_json,options_json,updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, slides_json=excluded.slides_json, tags_json=excluded.tags_json,
		options_json=excluded.options_json, updated_at=excluded.updated_at`,
		p.ID, p.Name, string(b), string(t), string(o), s.now().Unix())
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
	case slideStream:
		u, err := url.Parse(sl.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(sl.URL) > 2000 {
			return errors.New("enter a stream address starting with http:// or https:// (usually ending in .m3u8)")
		}
	case slideNDI:
		if strings.TrimSpace(sl.Source) == "" || len(sl.Source) > 200 {
			return errors.New("enter an NDI source name")
		}
	case slidePlaceholder:
		if strings.TrimSpace(sl.Content) == "" || len([]rune(sl.Content)) > 100 {
			return errors.New("enter a note (100 characters at most)")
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
func (s *Server) expandPresentation(ctx context.Context, doc map[string]any, roomTags []string) error {
	choice := layerChoice(doc)
	// Every key is always sent: rooms lay a pushed section over what they
	// have, so a missing "schedule" would leave an old one in place.
	out := map[string]any{"playing": "", "schedule": []roompres.Entry{}, "presentations": []any{}}
	doc["presentation"] = out
	var tagged []string // presentations tagged for the room
	if len(roomTags) > 0 {
		all, err := s.listPresentations(ctx)
		if err != nil {
			return err
		}
		for _, p := range all {
			if slices.ContainsFunc(p.Tags, func(t string) bool { return slices.Contains(roomTags, t) }) {
				tagged = append(tagged, p.ID)
			}
		}
	}
	if choice.Playing == "" && len(choice.Schedule) == 0 && len(tagged) == 0 {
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
		m := map[string]any{"id": p.ID, "name": p.Name, "slides": deviceSlides(p, byName)}
		if o := p.Options; o.Seconds > 0 {
			m["seconds"] = o.Seconds
		}
		if o := p.Options; o.Transition != "" {
			m["transition"] = o.Transition
		}
		if o := p.Options; o.Advance != "" {
			m["advance"] = o.Advance
		}
		if o := p.Options; o.Fit != "" {
			m["fit"] = o.Fit
		}
		pres = append(pres, m)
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
	for _, id := range tagged { // on hand, not scheduled
		if _, err := send(id); err != nil {
			return err
		}
	}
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

// The schedule form is shared with the room's dashboard.
var weekDays = roompres.WeekDays

func schedRows(entries []roompres.Entry) []roompres.FormRow { return roompres.FormRows(entries) }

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
	sched, err := roompres.ParseForm(f, known)
	if err != nil {
		return nil, "Nothing was saved. Schedule " + err.Error() + "."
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
			if f.Size > 0 {
				m["size"] = f.Size
			}
			if sl.Fit != "" {
				m["fit"] = sl.Fit
			}
			if kind == slideVideo && f.Media.DurationMS > 0 {
				m["length_ms"] = f.Media.DurationMS
			}
		case slideWeb:
			m["type"], m["url"] = slideWeb, sl.URL
		case slideNDI:
			m["type"], m["source"] = slideNDI, sl.Source
		case slideStream:
			m["type"], m["url"] = roompres.TypeStream, sl.URL
			if sl.Fit != "" {
				m["fit"] = sl.Fit
			}
			if sl.Sound {
				m["sound"] = true
			}
		case slidePlaceholder:
			m["type"], m["content"] = roompres.TypePlaceholder, sl.Content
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
		case slideStream:
			row.Kind = "Stream"
		case slidePlaceholder:
			row.Kind = "Placeholder"
		}
		rows[i] = row
	}
	p := s.page(r, ss, pr.Name, "presentations")
	type tagBox struct {
		Name   string
		Member bool
	}
	var tags []tagBox
	for _, t := range s.tagNames(r.Context()) {
		tags = append(tags, tagBox{t, slices.Contains(pr.Tags, t)})
	}
	p.D = map[string]any{"P": pr, "Slides": rows, "Media": media, "Users": s.presentationUsers(r.Context(), pr.ID), "Tags": tags}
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
		case slideWeb, slideStream:
			sl.URL = strings.TrimSpace(r.FormValue("url"))
		case slideNDI:
			sl.Source = strings.TrimSpace(r.FormValue("source"))
		case slidePlaceholder:
			sl.Content, sl.Seconds = strings.TrimSpace(r.FormValue("note")), 0
		}
		if err := validSlide(sl); err != nil {
			back(w, r, here, "", "Slide not added: "+err.Error()+".")
			return
		}
		pr.Slides = append(pr.Slides, sl)
		notice = "Slide added. Rooms pick up the change within a minute."
	case "settings":
		name := strings.TrimSpace(r.FormValue("name"))
		if name == "" || len(name) > 100 {
			back(w, r, here, "", "Enter a name (100 characters at most).")
			return
		}
		o := presOptions{}
		if v := strings.TrimSpace(r.FormValue("seconds")); v != "" {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || f < 1 || f > maxSlideSeconds {
				back(w, r, here, "", "Seconds per picture must be a number from 1 to 86400.")
				return
			}
			o.Seconds = f
		}
		if r.FormValue("transition") == "none" {
			o.Transition = "none"
		}
		if r.FormValue("advance") == roompres.AdvanceManual {
			o.Advance = roompres.AdvanceManual
		}
		if f := roompres.CleanFit(r.FormValue("fit")); f != roompres.FitFit {
			o.Fit = f
		}
		pr.Name, pr.Options = name, o
	case "fill":
		// A placeholder becomes a picture or video, in its place.
		if !slideAt() || pr.Slides[idx].Type != slidePlaceholder {
			back(w, r, here, "", "That slide isn't a placeholder.")
			return
		}
		sl := presSlide{Type: slideMedia, Content: r.FormValue("content")}
		if err := validSlide(sl); err != nil {
			back(w, r, here, "", "Not filled: "+err.Error()+".")
			return
		}
		pr.Slides[idx] = sl
		notice = "Placeholder filled. Rooms pick up the change within a minute."
	case "save":
		sec, ok := seconds()
		if !slideAt() || !ok {
			back(w, r, here, "", "Seconds must be a number from 0 to 86400.")
			return
		}
		pr.Slides[idx].Seconds = sec
		if t := pr.Slides[idx].Type; t == slideMedia || t == slideStream {
			pr.Slides[idx].Fit = roompres.CleanFit(r.FormValue("fit"))
		}
		if pr.Slides[idx].Type == slideStream {
			pr.Slides[idx].Sound = r.FormValue("sound") != ""
		}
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
	case "tags":
		pr.Tags = []string{}
		known := s.tagNames(ctx)
		for _, t := range r.Form["tag"] {
			if slices.Contains(known, t) && !slices.Contains(pr.Tags, t) {
				pr.Tags = append(pr.Tags, t)
			}
		}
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
