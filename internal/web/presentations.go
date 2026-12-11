package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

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
	EditLocal(id, name string, seconds float64, transition string) error
	DeleteLocal(id string) error
	SetDefault(id string) error
	AddPicture(id, path, name string) error
	SlideOff(id string, i int, off bool) error
	MoveSlide(id string, i, step int) error
	RemoveSlide(id string, i int) error
	MediaPath(sum string) (string, bool)
}

const presentationsPath = "/display/presentations"

// presListView is the Presentations page.
type presListView struct {
	All     []presentation.Info
	Local   []presentation.Info
	Default string
	Playing string
}

func (s *Server) presListView() *presListView {
	v := &presListView{All: s.o.Presentations.List(), Default: s.o.Presentations.Default(), Playing: s.o.Presentations.PlayingID()}
	for _, p := range v.All {
		if p.Local {
			v.Local = append(v.Local, p)
		}
	}
	return v
}

// presSlideView is a slide of the room's own presentation on its page.
type presSlideView struct {
	Index int
	Name  string
	Src   string
	Off   bool
}

// presView is one of the room's own presentations, on its page.
type presView struct {
	ID, Name, Seconds, Transition string
	Default, Playing              bool
	Slides                        []presSlideView
}

func (s *Server) presView(pr presentation.Presentation) *presView {
	v := &presView{ID: pr.ID, Name: pr.Name, Transition: pr.Transition,
		Default: s.o.Presentations.Default() == pr.ID, Playing: s.o.Presentations.PlayingID() == pr.ID}
	if v.Transition == "" {
		v.Transition = presentation.TransitionFade
	}
	if pr.Seconds > 0 {
		v.Seconds = strconv.FormatFloat(pr.Seconds, 'f', -1, 64)
	}
	for i, sl := range pr.Slides {
		v.Slides = append(v.Slides, presSlideView{Index: i, Name: sl.Content, Src: "/presentations/media/" + sl.SHA256, Off: sl.Off})
	}
	return v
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
		err = s.o.Presentations.EditLocal(id, r.PostFormValue("name"), sec, r.PostFormValue("transition"))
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
	switch {
	case errors.Is(err, errTooMuch):
		return "media-too-much"
	case errors.Is(err, errNoFiles):
		return "media-none"
	case errors.Is(err, errSeconds):
		return "pres-seconds"
	case errors.Is(err, presentation.ErrName):
		return "pres-name"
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
	http.ServeFile(w, r, path)
}

// presErrorText is the text for the Presentations pages' error codes.
func presErrorText(code string) (string, bool) {
	switch code {
	case "pres-name":
		return "A presentation needs a name (up to 100 characters).", true
	case "pres-seconds":
		return "Seconds per picture must be between 1 and 86400.", true
	case "pres-many":
		return sentence(presentation.ErrTooMany.Error()), true
	case "pres-full":
		return sentence(presentation.ErrFull.Error()), true
	case "pres-missing":
		return "That presentation or picture is already gone.", true
	case "pres":
		return "Couldn't save that. Try again.", true
	}
	return "", false
}
