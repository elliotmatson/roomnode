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
	playing := ""
	if sec, ok := doc["presentation"].(map[string]any); ok {
		playing, _ = sec["playing"].(string)
	}
	out := map[string]any{"playing": "", "presentations": []any{}}
	doc["presentation"] = out
	if playing == "" {
		return nil
	}
	p, err := s.loadPresentation(ctx, playing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	files, err := s.listContent(ctx)
	if err != nil {
		return err
	}
	byName := map[string]contentInfo{}
	for _, f := range files {
		byName[f.Name] = f
	}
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
	out["playing"] = p.ID
	out["presentations"] = []any{map[string]any{"id": p.ID, "name": p.Name, "slides": slides}}
	return nil
}

// presentationUsers names the places that assign presentation id: "every
// room", profiles and rooms.
func (s *Server) presentationUsers(ctx context.Context, id string) []string {
	var out []string
	uses := func(raw string) bool {
		var m struct {
			P struct {
				Playing string `json:"playing"`
			} `json:"presentation"`
		}
		return json.Unmarshal([]byte(raw), &m) == nil && m.P.Playing == id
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
