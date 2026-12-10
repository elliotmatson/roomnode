package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/osupdate"
)

// maxUpload bounds one upload request (several pictures at once).
const maxUpload = 256 << 20

// limitBody caps request bodies: small for forms, larger for uploads.
func limitBody(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxBody)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/media/upload":
			limit = maxUpload
		case r.Method == http.MethodPut && r.URL.Path == "/system/update/bundle":
			limit = osupdate.MaxBundle
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		h.ServeHTTP(w, r)
	})
}

type mediaFileView struct {
	media.File
	Size string
}

type mediaArea struct {
	Area, Title, Help string
	Files             []mediaFileView
}

type mediaPage struct {
	Used, Free, Quota string
	Percent           int
	Areas             []mediaArea
}

// mediaAreaData is one area of mp for the "media-area" template.
func mediaAreaData(mp *mediaPage, area, csrf string) map[string]any {
	for _, a := range mp.Areas {
		if a.Area == area {
			return map[string]any{"Area": a, "CSRF": csrf}
		}
	}
	return map[string]any{"Area": nil, "CSRF": csrf}
}

// mediaPagePath is the page that holds area's pictures.
func mediaPagePath(area string) string {
	if area == media.Logos || area == media.Backgrounds {
		return "/display/idle"
	}
	return "/display/slides"
}

func (s *Server) mediaView() *mediaPage {
	l := s.o.Media
	if l == nil {
		return nil
	}
	u := l.Usage()
	mp := &mediaPage{Used: humanBytes(float64(u.Used)), Quota: humanBytes(float64(u.Quota)), Free: humanBytes(float64(u.Free))}
	if u.Quota > 0 {
		mp.Percent = int(u.Used * 100 / u.Quota)
		if u.Used > 0 && mp.Percent == 0 {
			mp.Percent = 1
		}
	}
	for _, a := range []mediaArea{
		{Area: media.Slides, Title: "Pictures", Help: "Shown in name order. Turn one off to skip it without deleting it."},
	} {
		fs, _ := l.List(a.Area)
		for _, f := range fs {
			a.Files = append(a.Files, mediaFileView{File: f, Size: humanBytes(float64(f.Size))})
		}
		mp.Areas = append(mp.Areas, a)
	}
	return mp
}

func (s *Server) mediaUpload(w http.ResponseWriter, r *http.Request) {
	if s.o.Media == nil {
		http.NotFound(w, r)
		return
	}
	wantJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
	back := func(msg, code string) {
		if wantJSON {
			st := http.StatusOK
			if code != "" {
				st = http.StatusBadRequest
			}
			writeJSON(w, st, map[string]string{"error": errorText(code)})
			return
		}
		v := url.Values{}
		if msg != "" {
			v.Set("msg", msg)
		}
		if code != "" {
			v.Set("error", code)
		}
		http.Redirect(w, r, mediaPagePath(r.FormValue("area"))+"?"+v.Encode(), http.StatusSeeOther)
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			back("", "media-too-much")
			return
		}
		back("", "media-none")
		return
	}
	defer r.MultipartForm.RemoveAll()
	area := r.FormValue("area")
	files := r.MultipartForm.File["files"]
	if len(files) == 0 {
		back("", "media-none")
		return
	}
	n := 0
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			continue
		}
		saved, err := s.o.Media.Save(area, fh.Filename, f)
		f.Close()
		if err != nil {
			s.log.Warn("media upload refused", "file", fh.Filename, "err", err)
			back(map[bool]string{true: "uploaded"}[n > 0], mediaErrCode(err))
			return
		}
		n++
		if wantJSON {
			s.log.Info("media uploaded", "area", area, "file", saved.Name, "ip", auth.ClientIP(r))
			writeJSON(w, http.StatusOK, map[string]string{"path": saved.Path, "name": saved.Name})
			return
		}
	}
	s.log.Info("media uploaded", "area", area, "files", n, "ip", auth.ClientIP(r))
	back("uploaded", "")
}

func (s *Server) mediaDelete(w http.ResponseWriter, r *http.Request) {
	if s.o.Media == nil {
		http.NotFound(w, r)
		return
	}
	area, name := r.PostFormValue("area"), r.PostFormValue("name")
	if err := s.o.Media.Delete(area, name); err != nil {
		http.Redirect(w, r, mediaPagePath(area)+"?error="+mediaErrCode(err), http.StatusSeeOther)
		return
	}
	s.log.Info("media deleted", "area", area, "file", name, "ip", auth.ClientIP(r))
	http.Redirect(w, r, mediaPagePath(area)+"?msg=deleted", http.StatusSeeOther)
}

// mediaOff turns a slide off (kept, but left out of the slideshow) or back
// on: "on" set means on. Answers JSON to the dashboard's switch, or goes
// back to the page.
func (s *Server) mediaOff(w http.ResponseWriter, r *http.Request) {
	if s.o.Media == nil {
		http.NotFound(w, r)
		return
	}
	area, name := r.PostFormValue("area"), r.PostFormValue("name")
	off := r.PostFormValue("on") == ""
	err := s.o.Media.SetOff(area, name, off)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": errorText(mediaErrCode(err))})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"off": off})
	} else if err != nil {
		http.Redirect(w, r, mediaPagePath(area)+"?error="+mediaErrCode(err), http.StatusSeeOther)
		return
	} else {
		http.Redirect(w, r, mediaPagePath(area), http.StatusSeeOther)
	}
	if err == nil {
		s.log.Info("slide turned "+map[bool]string{true: "off", false: "on"}[off], "area", area, "file", name, "ip", auth.ClientIP(r))
	}
}

// mediaFile serves a stored picture as a thumbnail, sandboxed so a script
// in a (hand-copied) SVG can't run on the dashboard's origin.
func (s *Server) mediaFile(w http.ResponseWriter, r *http.Request) {
	if s.o.Media == nil {
		http.NotFound(w, r)
		return
	}
	p, err := s.o.Media.Path(r.PathValue("area"), r.PathValue("name"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeFile(w, r, p)
}

func mediaErrCode(err error) string {
	switch {
	case errors.Is(err, media.ErrType):
		return "media-type"
	case errors.Is(err, media.ErrTooBig):
		return "media-big"
	case errors.Is(err, media.ErrFull):
		return "media-full"
	case errors.Is(err, media.ErrNoFile):
		return "media-missing"
	}
	return "media"
}
