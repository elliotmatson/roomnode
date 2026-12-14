package web

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/presentation"
)

// Presentations is the room's presentations (*presentation.Player): the
// Presentations page lists them and edits the room's own.
type Presentations interface {
	List() []presentation.Info
	Local(id string) (presentation.Presentation, bool)
	Default() string
	PlayingID() string
	CreateLocal(name string) (string, error)
	EditLocal(id, name string, seconds float64, transition, advance string) error
	DeleteLocal(id string) error
	SetDefault(id string) error
	LocalSchedule() []presentation.Entry
	SetLocalSchedule(entries []presentation.Entry) error
	OrchestratorChooses() bool
	LocalWeek(start time.Time) []presentation.DaySpans
	AddPicture(id, path, name string) error
	AddPlaceholder(id, note string) error
	AddStream(id, url string) error
	Export(id string, w io.Writer) (string, error)
	HasAllMedia(id string) bool
	ImportReader(r io.Reader) (string, []string, error)
	FillPlaceholder(id string, i int, path, name string) error
	SlideOff(id string, i int, off bool) error
	SetFit(id, fit string) error
	SetSlideFit(id string, i int, fit string) error
	SetSlideSound(id string, i int, on bool) error
	Status() any
	Reserve() int64
	SetReserve(bytes int64) error
	MoveSlide(id string, i, step int) error
	RemoveSlide(id string, i int) error
	MediaPath(sum string) (string, bool)
}

const presentationsPath = "/display/presentations"

// presListView is the Presentations page.
type presListView struct {
	All      []presentation.Info
	Local    []presentation.Info
	Default  string
	Playing  string
	Sched    []presentation.FormRow
	Days     any
	Orch     bool // the orchestrator chooses what plays
	Week     []weekDay
	Legend   []weekKey
	HasSched bool
	Problems []string
}

// weekDay is a column of the week view (an SVG, as the dashboard's CSP
// allows no inline styles): spans in units of 3 minutes, 480 a day.
type weekDay struct {
	X     int
	Label string
	Today bool
	NowY  int // where the clock is, on today's column
	Spans []weekSpan
}

type weekSpan struct {
	Y, H  int
	Class string
	Label string
	Title string
}

type weekKey struct{ Class, Name string }

// weekColors is how many presentation colours the week view has.
const weekColors = 6

func (s *Server) presListView() *presListView {
	p := s.o.Presentations
	v := &presListView{All: p.List(), Default: p.Default(), Playing: p.PlayingID(), Days: presentation.WeekDays, Orch: p.OrchestratorChooses()}
	names := map[string]string{}
	class := map[string]string{}
	for _, pr := range v.All {
		if pr.Local {
			class[pr.ID] = "rn-wk" + strconv.Itoa(len(v.Local)%weekColors)
			v.Local = append(v.Local, pr)
			names[pr.ID] = pr.Name
		}
	}
	if st, ok := p.Status().(presentation.Status); ok {
		v.Problems = st.Problems
	}
	sched := p.LocalSchedule()
	v.Sched = presentation.FormRows(sched)
	v.HasSched = len(sched) > 0 || v.Default != ""
	used := map[string]bool{}
	now := time.Now()
	for i, d := range p.LocalWeek(now) {
		wd := weekDay{X: 40 + i*100, Label: d.Day.Format("Mon 2"), Today: i == 0}
		if i == 0 {
			t := now.In(d.Day.Location())
			wd.NowY = 24 + (t.Hour()*60+t.Minute())/3
		}
		for _, sp := range d.Spans {
			if sp.Playing == "" {
				continue
			}
			used[sp.Playing] = true
			ws := weekSpan{Y: 24 + sp.Start/3, H: (sp.End - sp.Start) / 3, Class: class[sp.Playing],
				Title: fmt.Sprintf("%s %s–%s", names[sp.Playing], hhmm(sp.Start), hhmm(sp.End))}
			if ws.H >= 16 {
				ws.Label = names[sp.Playing]
			}
			wd.Spans = append(wd.Spans, ws)
		}
		v.Week = append(v.Week, wd)
	}
	for _, pr := range v.Local {
		if used[pr.ID] {
			v.Legend = append(v.Legend, weekKey{Class: class[pr.ID], Name: pr.Name})
		}
	}
	return v
}

func hhmm(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

// presSlideView is a slide of the room's own presentation on its page.
type presSlideView struct {
	Index       int
	Name        string
	Src         string
	Off         bool
	Placeholder bool
	// Box names a slide shown without a picture ("Stream", "Video", "Web
	// page", "NDI"); URL is its address, when it has one.
	Box  string
	URL  string
	Fits bool   // has a scaling (pictures, videos, streams)
	Fit  string // "" uses the presentation's
	// Stream and Sound: a stream slide, and whether it plays its sound.
	Stream, Sound bool
}

// presView is one of the room's own presentations, on its page.
type presView struct {
	ID, Name, Seconds, Transition, Fit string
	Manual                             bool
	Default, Playing                   bool
	Slides                             []presSlideView
	First                              *presSlideView // the first picture, for the preview
	Pictures                           int
}

func (s *Server) presView(pr presentation.Presentation) *presView {
	v := &presView{ID: pr.ID, Name: pr.Name, Transition: pr.Transition, Fit: pr.Fit, Manual: pr.Manual(),
		Default: s.o.Presentations.Default() == pr.ID, Playing: s.o.Presentations.PlayingID() == pr.ID}
	if v.Transition == "" {
		v.Transition = presentation.TransitionFade
	}
	if pr.Seconds > 0 {
		v.Seconds = strconv.FormatFloat(pr.Seconds, 'f', -1, 64)
	}
	for i, sl := range pr.Slides {
		if sl.Type == presentation.TypePlaceholder {
			v.Slides = append(v.Slides, presSlideView{Index: i, Name: sl.Content, Off: sl.Off, Placeholder: true})
			continue
		}
		sv := presSlideView{Index: i, Name: sl.Content, Off: sl.Off, Fit: sl.Fit, Fits: true}
		switch sl.Type {
		case presentation.TypeStream:
			sv.Box, sv.Name, sv.URL = "Stream", presentation.StreamHost(sl.URL), sl.URL
			sv.Stream, sv.Sound = true, sl.Sound
		case presentation.TypeWeb:
			sv.Box, sv.Name, sv.URL, sv.Fits = "Web page", presentation.StreamHost(sl.URL), sl.URL, false
		case presentation.TypeNDI:
			sv.Box, sv.Name, sv.Fits = "NDI", sl.Source, false
		case presentation.TypeVideo:
			sv.Box = "Video"
		default:
			sv.Src = "/presentations/media/" + sl.SHA256
		}
		v.Slides = append(v.Slides, sv)
		if sv.Box != "" {
			continue
		}
		v.Pictures++
	}
	for i := range v.Slides {
		if v.Slides[i].Src != "" {
			v.First = &v.Slides[i]
			break
		}
	}
	return v
}

// presentationExport sends presentation id as a bundle (.zip).
func (s *Server) presentationExport(w http.ResponseWriter, r *http.Request) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("id")
	if !s.o.Presentations.HasAllMedia(id) {
		http.Error(w, "Not all of this presentation's pictures and videos are downloaded yet. Try again later.", http.StatusConflict)
		return
	}
	// Streamed: the name comes from the presentation itself.
	name := "presentation"
	for _, p := range s.o.Presentations.List() {
		if p.ID == id {
			name = p.Name
		}
	}
	longTransfer(w)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": fileName(name) + ".zip"}))
	if _, err := s.o.Presentations.Export(id, w); err != nil {
		s.log.Warn("presentation export", "id", id, "err", err)
		return
	}
	s.log.Info("presentation exported", "id", id, "ip", auth.ClientIP(r))
}

// fileName makes a presentation's name safe as a download's file name.
func fileName(name string) string {
	out := strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, name)
	if out = strings.Trim(out, " .-"); out == "" {
		out = "presentation"
	}
	return out
}

// presentationImport takes a bundle as the request body (PUT, with
// X-CSRF-Token) and makes it one of the room's presentations. It answers
// {"next": its page} or the reason it can't.
func (s *Server) presentationImport(w http.ResponseWriter, r *http.Request) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	id, skipped, err := s.o.Presentations.ImportReader(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		msg := sentence(err.Error())
		if errors.As(err, &tooBig) {
			msg = fmt.Sprintf("The file is too big: %d GB at most.", presentation.MaxBundle>>30)
		}
		s.log.Warn("presentation import refused", "err", err)
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	s.log.Info("presentation imported", "id", id, "skipped", len(skipped), "ip", auth.ClientIP(r))
	v := url.Values{"msg": {"imported"}}
	if len(skipped) > 10 {
		skipped = append(skipped[:10], fmt.Sprintf("and %d more", len(skipped)-10))
	}
	if len(skipped) > 0 {
		v.Set("skipped", strings.Join(skipped, "; "))
	}
	writeJSON(w, http.StatusOK, map[string]string{"next": presentationsPath + "/" + id + "?" + v.Encode()})
}

// presentationsSubmit handles the Presentations page: a new presentation
// and the default.
func (s *Server) presentationsSubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	back := func(q string) { http.Redirect(w, r, presentationsPath+q, http.StatusSeeOther) }
	switch r.PostFormValue("op") {
	case "new":
		id, err := s.o.Presentations.CreateLocal(r.PostFormValue("name"))
		if err != nil {
			back("?error=" + presErrCode(err))
			return
		}
		s.log.Info("presentation created", "id", id, "ip", auth.ClientIP(r))
		http.Redirect(w, r, presentationsPath+"/"+id, http.StatusSeeOther)
	case "default":
		if err := s.o.Presentations.SetDefault(r.PostFormValue("default")); err != nil {
			back("?error=" + presErrCode(err))
			return
		}
		back("?msg=saved")
	case "schedule":
		known := map[string]bool{}
		for _, pr := range s.o.Presentations.List() {
			if pr.Local {
				known[pr.ID] = true
			}
		}
		def := r.PostFormValue("default")
		if def != "" && !known[def] {
			back("?error=pres-missing")
			return
		}
		sched, err := presentation.ParseForm(r.PostForm, known)
		if err == nil {
			err = s.o.Presentations.SetLocalSchedule(sched)
		}
		if err == nil {
			err = s.o.Presentations.SetDefault(def)
		}
		if err != nil {
			back("?error=" + presErrCode(err))
			return
		}
		s.log.Info("schedule saved", "lines", len(sched), "ip", auth.ClientIP(r))
		back("?msg=saved#schedule")
	case "storage":
		gb, err := strconv.ParseFloat(strings.TrimSpace(r.PostFormValue("keep_free")), 64)
		if err != nil || gb < 0 || gb > 1024 {
			back("?error=pres-keep")
			return
		}
		if err := s.o.Presentations.SetReserve(int64(gb * (1 << 30))); err != nil {
			back("?error=pres-keep")
			return
		}
		s.log.Info("presentation storage", "keep_free_gb", gb, "ip", auth.ClientIP(r))
		back("?msg=saved#storage")
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}

// localPresentationPage shows one of the room's own presentations.
func (s *Server) localPresentationPage(w http.ResponseWriter, r *http.Request) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	pr, ok := s.o.Presentations.Local(r.PathValue("id"))
	if !ok {
		s.errorPage(w, r, http.StatusNotFound, "This presentation doesn't exist")
		return
	}
	p := s.newPage(r, pr.Name)
	p.Extra = "local-presentation"
	p.Back = &navItem{Href: presentationsPath, Label: "Presentations"}
	p.Pres = s.presView(pr)
	p.Media = s.mediaView()
	switch r.URL.Query().Get("msg") {
	case "imported":
		p.Notice = "Imported."
		if sk := r.URL.Query().Get("skipped"); sk != "" && len(sk) < 2000 {
			p.Notice = "Imported, with some slides left out: " + sk + "."
		}
	case "saved":
		p.Notice = "Saved."
	case "uploaded":
		p.Notice = "Uploaded."
	case "deleted":
		p.Notice = "Deleted."
	}
	p.Error = errorText(r.URL.Query().Get("error"))
	s.render(w, http.StatusOK, "page", p)
}

// localPresentationSubmit changes one of the room's own presentations.
func (s *Server) localPresentationSubmit(w http.ResponseWriter, r *http.Request) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	id := r.PathValue("id")
	here := presentationsPath + "/" + id
	wantJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	back := func(msg string, err error) {
		if wantJSON {
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": errorText(presErrCode(err))})
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{})
			return
		}
		v := url.Values{}
		if msg != "" {
			v.Set("msg", msg)
		}
		if err != nil {
			v.Set("error", presErrCode(err))
		}
		to := here
		if len(v) > 0 {
			to += "?" + v.Encode()
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		s.presUpload(w, r, id, back)
		return
	}
	slide, _ := strconv.Atoi(r.PostFormValue("slide"))
	var err error
	msg := "saved"
	switch op := r.PostFormValue("op"); op {
	case "save":
		var sec float64
		if t := strings.TrimSpace(r.PostFormValue("seconds")); t != "" {
			sec, err = strconv.ParseFloat(t, 64)
			if err != nil || sec < 1 {
				back("", errSeconds)
				return
			}
		}
		err = s.o.Presentations.EditLocal(id, r.PostFormValue("name"), sec, r.PostFormValue("transition"), r.PostFormValue("advance"))
		if err == nil {
			err = s.o.Presentations.SetFit(id, r.PostFormValue("fit"))
		}
	case "fit":
		err = s.o.Presentations.SetSlideFit(id, slide, r.PostFormValue("fit"))
		msg = ""
	case "sound":
		err = s.o.Presentations.SetSlideSound(id, slide, r.PostFormValue("sound") != "")
		msg = ""
	case "placeholder":
		err = s.o.Presentations.AddPlaceholder(id, r.PostFormValue("note"))
	case "stream":
		err = s.o.Presentations.AddStream(id, r.PostFormValue("url"))
	case "off":
		err = s.o.Presentations.SlideOff(id, slide, r.PostFormValue("on") == "")
		msg = ""
	case "up", "down":
		step := -1
		if op == "down" {
			step = 1
		}
		err = s.o.Presentations.MoveSlide(id, slide, step)
		msg = ""
	case "remove":
		err = s.o.Presentations.RemoveSlide(id, slide)
		msg = "deleted"
	case "delete":
		if err = s.o.Presentations.DeleteLocal(id); err == nil {
			s.log.Info("presentation deleted", "id", id, "ip", auth.ClientIP(r))
			http.Redirect(w, r, presentationsPath+"?msg=deleted", http.StatusSeeOther)
			return
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if err != nil {
		s.log.Warn("presentation change refused", "id", id, "err", err)
		msg = ""
	}
	back(msg, err)
}

var errSeconds = errors.New("seconds per picture must be between 1 and 86400")

// presUpload adds uploaded pictures to presentation id, in the order sent.
func (s *Server) presUpload(w http.ResponseWriter, r *http.Request, id string, back func(string, error)) {
	if s.o.Media == nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			back("", errTooMuch)
			return
		}
		back("", errNoFiles)
		return
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		back("", errNoFiles)
		return
	}
	if fill := r.MultipartForm.Value["fill"]; len(fill) == 1 {
		// One picture in place of a placeholder.
		at, err := strconv.Atoi(fill[0])
		if err != nil || len(files) != 1 {
			back("", errNoFiles)
			return
		}
		f, err := files[0].Open()
		if err != nil {
			back("", errNoFiles)
			return
		}
		saved, err := s.o.Media.Save(media.Presentations, files[0].Filename, f)
		f.Close()
		if err == nil {
			err = s.o.Presentations.FillPlaceholder(id, at, saved.Path, saved.Name)
		}
		if err != nil {
			s.log.Warn("picture upload refused", "file", files[0].Filename, "err", err)
			back("", err)
			return
		}
		s.log.Info("placeholder filled", "presentation", id, "slide", at+1, "ip", auth.ClientIP(r))
		back("uploaded", nil)
		return
	}
	n := 0
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			continue
		}
		saved, err := s.o.Media.Save(media.Presentations, fh.Filename, f)
		f.Close()
		if err == nil {
			err = s.o.Presentations.AddPicture(id, saved.Path, saved.Name)
		}
		if err != nil {
			s.log.Warn("picture upload refused", "file", fh.Filename, "err", err)
			back(map[bool]string{true: "uploaded"}[n > 0], err)
			return
		}
		n++
	}
	s.log.Info("pictures uploaded", "presentation", id, "files", n, "ip", auth.ClientIP(r))
	back("uploaded", nil)
}

var (
	errTooMuch = errors.New("too much at once")
	errNoFiles = errors.New("no files")
)

func presErrCode(err error) string {
	var se *presentation.ScheduleError
	if errors.As(err, &se) {
		return "pres-sched-" + strconv.Itoa(se.Line)
	}
	switch {
	case errors.Is(err, errTooMuch):
		return "media-too-much"
	case errors.Is(err, errNoFiles):
		return "media-none"
	case errors.Is(err, errSeconds):
		return "pres-seconds"
	case errors.Is(err, presentation.ErrName):
		return "pres-name"
	case errors.Is(err, presentation.ErrNote):
		return "pres-note"
	case errors.Is(err, presentation.ErrStreamURL):
		return "pres-stream"
	case errors.Is(err, presentation.ErrTooMany):
		return "pres-many"
	case errors.Is(err, presentation.ErrFull):
		return "pres-full"
	case errors.Is(err, presentation.ErrNotLocal), errors.Is(err, presentation.ErrNoSlide):
		return "pres-missing"
	}
	if c := mediaErrCode(err); c != "media" {
		return c
	}
	return "pres"
}

// presentationMedia serves a presentation's picture as a thumbnail,
// sandboxed like mediaFile.
func (s *Server) presentationMedia(w http.ResponseWriter, r *http.Request) {
	if s.o.Presentations == nil {
		http.NotFound(w, r)
		return
	}
	path, ok := s.o.Presentations.MediaPath(r.PathValue("sum"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	longTransfer(w) // videos too
	http.ServeFile(w, r, path)
}

// presErrorText is the text for the Presentations pages' error codes.
func presErrorText(code string) (string, bool) {
	if n, ok := strings.CutPrefix(code, "pres-sched-"); ok {
		if _, err := strconv.Atoi(n); err == nil {
			return "Nothing was saved. Check schedule line " + n + ": its days or dates, and a start and end time.", true
		}
	}
	switch code {
	case "pres-name":
		return "A presentation needs a name (up to 100 characters).", true
	case "pres-stream":
		return sentence(presentation.ErrStreamURL.Error()), true
	case "pres-note":
		return "A placeholder needs a note (up to 100 characters).", true
	case "pres-seconds":
		return "Seconds per picture must be between 1 and 86400.", true
	case "pres-many":
		return sentence(presentation.ErrTooMany.Error()), true
	case "pres-keep":
		return "Keep free must be a number of GB from 0 to 1024.", true
	case "pres-full":
		return sentence(presentation.ErrFull.Error()), true
	case "pres-missing":
		return "That presentation or picture is already gone.", true
	case "pres":
		return "Couldn't save that. Try again.", true
	}
	return "", false
}
