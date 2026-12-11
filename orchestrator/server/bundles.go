package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	roompres "github.com/elliotmatson/roomnode/internal/presentation"
)

// A presentation exports as a bundle (internal/presentation's format, the
// same rooms use) and a bundle imports as a new presentation, its media
// added to Content.

// uiPresentationExport sends presentation id as a .zip.
func (s *Server) uiPresentationExport(w http.ResponseWriter, r *http.Request, ss session) {
	p, err := s.loadPresentation(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	files, err := s.listContent(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	byName := map[string]contentInfo{}
	bySum := map[string]string{}
	for _, f := range files {
		byName[f.Name] = f
		bySum[f.SHA256] = filepath.Join(s.opts.ContentDir, f.Name)
	}
	rp := roompres.Presentation{Name: p.Name, Seconds: p.Options.Seconds, Transition: p.Options.Transition,
		Advance: p.Options.Advance, Fit: p.Options.Fit}
	b, _ := json.Marshal(deviceSlides(p, byName))
	if err := json.Unmarshal(b, &rp.Slides); err != nil {
		s.internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": bundleFileName(p.Name) + ".zip"}))
	if err := roompres.WriteBundle(w, rp, func(sum string) (string, bool) { f, ok := bySum[sum]; return f, ok }); err != nil {
		s.log.Warn("presentation export", "id", p.ID, "err", err)
		return
	}
	s.log.Info("presentation exported", "id", p.ID, "by", ss.User)
}

func bundleFileName(name string) string {
	out := strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`/\\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, name)
	if out = strings.Trim(out, " .-"); out == "" {
		out = "presentation"
	}
	return out
}

// uiPresentationImport takes a bundle as the request body (PUT, with
// X-CSRF-Token) and answers {"next": the new presentation's page}, or the
// reason it can't as text.
func (s *Server) uiPresentationImport(w http.ResponseWriter, r *http.Request, ss session) {
	fail := func(msg string) { http.Error(w, msg, http.StatusBadRequest) }
	var n int
	s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM presentations`).Scan(&n)
	if n >= maxPresentations {
		fail(fmt.Sprintf("There can be %d presentations at most.", maxPresentations))
		return
	}
	tmp, err := os.MkdirTemp(s.opts.ContentDir, ".import-")
	if err != nil {
		s.internal(w, err)
		return
	}
	defer os.RemoveAll(tmp)
	zipPath := filepath.Join(tmp, "bundle.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		s.internal(w, err)
		return
	}
	_, err = io.Copy(zf, r.Body)
	zf.Close()
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(fmt.Sprintf("The file is too big: %d GB at most.", roompres.MaxBundle>>30))
			return
		}
		fail("The upload didn't finish. Try again.")
		return
	}
	b, err := roompres.ReadBundle(zipPath, filepath.Join(tmp, "media"))
	if err != nil {
		fail(sentenceCase(err.Error()) + ".")
		return
	}
	files, err := s.listContent(r.Context())
	if err != nil {
		s.internal(w, err)
		return
	}
	nameOf := map[string]string{} // sha256 -> content name
	taken := map[string]bool{}
	for _, f := range files {
		taken[f.Name] = true
		if _, ok := nameOf[f.SHA256]; !ok {
			nameOf[f.SHA256] = f.Name
		}
	}
	skipped := b.Skipped
	rp := b.Presentation
	p := presentation{ID: newPresentationID(), Name: rp.Name,
		Options: presOptions{Seconds: rp.Seconds, Transition: rp.Transition, Advance: rp.Advance, Fit: rp.Fit}}
	if p.Options.Transition == roompres.TransitionFade {
		p.Options.Transition = ""
	}
	if p.Options.Fit == roompres.FitFit {
		p.Options.Fit = ""
	}
	added := 0
	for i, sl := range rp.Slides {
		ps := presSlide{Seconds: sl.Seconds, Fit: sl.Fit}
		switch sl.Type {
		case roompres.TypeImage, roompres.TypeVideo:
			name, ok := nameOf[sl.SHA256]
			if !ok {
				// A new file for Content, under a name not yet used.
				name = freeName(sl.Content, taken)
				f, err := os.Open(b.Files[sl.SHA256])
				if err != nil {
					s.internal(w, err)
					return
				}
				_, err = s.storeContent(r.Context(), name, mimeByName(name), f)
				f.Close()
				if err != nil {
					s.internal(w, err)
					return
				}
				taken[name], nameOf[sl.SHA256] = true, name
				added++
			}
			ps.Type, ps.Content = slideMedia, name
		case roompres.TypeWeb:
			ps.Type, ps.URL = slideWeb, sl.URL
		case roompres.TypeStream:
			ps.Type, ps.URL, ps.Sound = slideStream, sl.URL, sl.Sound
		case roompres.TypeNDI:
			ps.Type, ps.Source = slideNDI, sl.Source
		case roompres.TypePlaceholder:
			ps.Type, ps.Content, ps.Seconds = slidePlaceholder, sl.Content, 0
		}
		if ps.Type != slideMedia && ps.Type != slideStream {
			ps.Fit = ""
		}
		if err := validSlide(ps); err != nil {
			skipped = append(skipped, fmt.Sprintf("Slide %d: %v", i+1, err))
			continue
		}
		p.Slides = append(p.Slides, ps)
	}
	if err := s.savePresentation(r.Context(), p); err != nil {
		s.internal(w, err)
		return
	}
	s.log.Info("presentation imported", "id", p.ID, "files_added", added, "skipped", len(skipped), "by", ss.User)
	notice := "Imported."
	if added == 1 {
		notice = "Imported. 1 file added to Content."
	} else if added > 1 {
		notice = fmt.Sprintf("Imported. %d files added to Content.", added)
	}
	if len(skipped) > 10 {
		skipped = append(skipped[:10], fmt.Sprintf("and %d more", len(skipped)-10))
	}
	if len(skipped) > 0 {
		notice += " Left out: " + strings.Join(skipped, "; ") + "."
	}
	writeJSON(w, http.StatusOK, map[string]string{"next": "/ui/presentations/" + p.ID + "?" + url.Values{"notice": {notice}}.Encode()})
}

// freeName returns name, or "name (2).ext" and so on if it's taken.
func freeName(name string, taken map[string]bool) string {
	if !validContentName(name) {
		name = "imported" + filepath.Ext(name)
	}
	if !taken[name] {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		if c := fmt.Sprintf("%s (%d)%s", base, i, ext); !taken[c] {
			return c
		}
	}
}

func sentenceCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
