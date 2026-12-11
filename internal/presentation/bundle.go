package presentation

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// A bundle is one presentation in a zip, the same for rooms and the
// orchestrator: presentation.json (BundleManifest) and media/<sha256><ext>
// for each picture and video its slides use.
const (
	BundleFormat   = "roomnode-presentation"
	bundleVersion  = 1
	bundleManifest = "presentation.json"
	// MaxBundle bounds a bundle's unpacked media (4 GB).
	MaxBundle        int64 = 4 << 30
	maxBundleEntries       = maxLocalSlides + 10
)

// BundleManifest is presentation.json.
type BundleManifest struct {
	Format       string       `json:"format"`
	Version      int          `json:"version"`
	Presentation Presentation `json:"presentation"`
}

// Errors importing a bundle.
var (
	ErrBundle  = errors.New("not a roomnode presentation file")
	ErrMissing = errors.New("not all of its pictures and videos are downloaded yet")
)

// mediaExt are the file types a bundle may carry.
var mediaExt = map[string]string{
	".jpg": TypeImage, ".jpeg": TypeImage, ".png": TypeImage, ".webp": TypeImage, ".gif": TypeImage,
	".mp4": TypeVideo, ".webm": TypeVideo, ".mov": TypeVideo, ".m4v": TypeVideo, ".mkv": TypeVideo,
}

// WriteBundle writes pr as a bundle. file gives a picture or video's
// local path by checksum.
func WriteBundle(w io.Writer, pr Presentation, file func(sum string) (string, bool)) error {
	pr.ID = ""
	zw := zip.NewWriter(w)
	mw, err := zw.Create(bundleManifest)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(mw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(BundleManifest{Format: BundleFormat, Version: bundleVersion, Presentation: pr}); err != nil {
		return err
	}
	done := map[string]bool{}
	for _, sl := range pr.Slides {
		if (sl.Type != TypeImage && sl.Type != TypeVideo) || done[sl.SHA256] {
			continue
		}
		done[sl.SHA256] = true
		src, ok := file(sl.SHA256)
		if !ok {
			return ErrMissing
		}
		// Media is already compressed: stored, not deflated.
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: "media/" + sl.SHA256 + bundleExt(sl), Method: zip.Store})
		if err != nil {
			return err
		}
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		_, err = io.Copy(fw, f)
		f.Close()
		if err != nil {
			return err
		}
	}
	return zw.Close()
}

func bundleExt(sl Slide) string {
	ext := strings.ToLower(filepath.Ext(sl.Content))
	if _, ok := mediaExt[ext]; ok {
		return ext
	}
	if sl.Type == TypeVideo {
		return ".mp4"
	}
	return ".jpg"
}

// Bundle is a bundle read and checked: its presentation, and its media
// unpacked into a folder, by checksum.
type Bundle struct {
	Presentation Presentation
	Files        map[string]string // sha256 -> unpacked file
	Size         int64             // of the unpacked media
	// Skipped lists slides left out, for people ("Slide 3: its picture is
	// missing from the file").
	Skipped []string
}

// ReadBundle checks the bundle in zipPath and unpacks its media into dir
// (made if missing). Slides whose media is missing or wrong are left out
// and listed in Skipped; unknown slide types too.
func ReadBundle(zipPath, dir string) (*Bundle, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, ErrBundle
	}
	defer zr.Close()
	if len(zr.File) > maxBundleEntries {
		return nil, fmt.Errorf("%w: too many files in it", ErrBundle)
	}
	var man BundleManifest
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}
	mf := entries[bundleManifest]
	if mf == nil || mf.UncompressedSize64 > 4<<20 {
		return nil, ErrBundle
	}
	rc, err := mf.Open()
	if err != nil {
		return nil, ErrBundle
	}
	err = json.NewDecoder(io.LimitReader(rc, 4<<20)).Decode(&man)
	rc.Close()
	if err != nil || man.Format != BundleFormat {
		return nil, ErrBundle
	}
	if man.Version > bundleVersion {
		return nil, fmt.Errorf("%w: it's from newer software (format %d)", ErrBundle, man.Version)
	}
	// The slides go through the same checks as the orchestrator's, as a
	// presentation of their own.
	pr := man.Presentation
	if len(pr.Slides) > maxLocalSlides {
		return nil, ErrFull
	}
	b := &Bundle{Files: map[string]string{}}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	kept := []Slide{}
	for i, sl := range pr.Slides {
		skip := func(why string) { b.Skipped = append(b.Skipped, fmt.Sprintf("Slide %d: %s", i+1, why)) }
		sl.Fit = CleanFit(sl.Fit)
		if sl.Seconds < 0 || sl.Seconds > maxSeconds {
			sl.Seconds = 0
		}
		switch sl.Type {
		case TypeImage, TypeVideo:
			if !shaRE.MatchString(sl.SHA256) {
				skip("its picture or video is named wrongly")
				continue
			}
			if _, ok := b.Files[sl.SHA256]; !ok {
				name := "media/" + sl.SHA256 + bundleExt(sl)
				f := entries[name]
				if f == nil {
					skip("its picture or video is missing from the file")
					continue
				}
				if b.Size+int64(f.UncompressedSize64) > MaxBundle {
					return nil, fmt.Errorf("%w: its media is over %d GB", ErrBundle, MaxBundle>>30)
				}
				dst := filepath.Join(dir, path.Base(name))
				n, err := unpack(f, dst, sl.SHA256)
				if err != nil {
					skip(err.Error())
					continue
				}
				b.Size += n
				b.Files[sl.SHA256] = dst
			}
			if !contentRE.MatchString(sl.Content) {
				sl.Content = sl.SHA256[:12] + bundleExt(sl)
			}
			sl.URL, sl.Source = "", ""
		case TypeWeb, TypeStream:
			u, err := streamURL(sl.URL)
			if err != nil {
				skip("its address isn't a web address")
				continue
			}
			sl.URL, sl.Content, sl.SHA256, sl.Source = u, "", "", ""
		case TypeNDI:
			if strings.TrimSpace(sl.Source) == "" {
				skip("it has no NDI source")
				continue
			}
			sl.Content, sl.SHA256, sl.URL = "", "", ""
		case TypePlaceholder:
			if strings.TrimSpace(sl.Content) == "" {
				sl.Content = "To come"
			}
			sl.SHA256, sl.URL, sl.Source = "", "", ""
		default:
			skip(fmt.Sprintf("this software can't show %q slides", sl.Type))
			continue
		}
		sl.Size, sl.LengthMS = 0, max(sl.LengthMS, 0)
		kept = append(kept, sl)
	}
	pr.Slides = kept
	pr.Fit = CleanFit(pr.Fit)
	if pr.Transition != TransitionNone {
		pr.Transition = TransitionFade
	}
	if pr.Advance != AdvanceManual {
		pr.Advance = ""
	}
	if pr.Seconds < 0 || pr.Seconds > maxSeconds {
		pr.Seconds = 0
	}
	if name, err := cleanName(pr.Name); err == nil {
		pr.Name = name
	} else {
		pr.Name = "Imported"
	}
	b.Presentation = pr
	return b, nil
}

// unpack writes f to dst, checking it against sum.
func unpack(f *zip.File, dst, sum string) (int64, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, errors.New("its picture or video can't be read")
	}
	defer rc.Close()
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(rc, MaxBundle+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil || hex.EncodeToString(h.Sum(nil)) != sum {
		os.Remove(dst)
		return 0, errors.New("its picture or video is damaged")
	}
	return n, nil
}

// Export writes presentation id (the room's own, or one the orchestrator
// sent) as a bundle.
func (p *Player) Export(id string, w io.Writer) (string, error) {
	p.mu.Lock()
	pr := p.byIDLocked(id)
	if pr == nil {
		p.mu.Unlock()
		return "", ErrNotLocal
	}
	cp := *pr
	cp.Slides = append([]Slide(nil), pr.Slides...)
	files := map[string]string{}
	for k, v := range p.have {
		files[k] = v
	}
	p.mu.Unlock()
	err := WriteBundle(w, cp, func(sum string) (string, bool) { f, ok := files[sum]; return f, ok })
	return cp.Name, err
}

// HasAllMedia reports whether every picture and video of presentation id
// is on this room, so it can be exported.
func (p *Player) HasAllMedia(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pr := p.byIDLocked(id)
	if pr == nil {
		return false
	}
	for _, sl := range pr.Slides {
		if _, ok := p.have[sl.SHA256]; (sl.Type == TypeImage || sl.Type == TypeVideo) && !ok {
			return false
		}
	}
	return true
}

// ImportBundle makes a presentation of the room's own from the bundle at
// zipPath. It returns its ID and the slides left out.
func (p *Player) ImportBundle(zipPath string) (string, []string, error) {
	if err := os.MkdirAll(p.opt.Dir, 0o755); err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp(p.opt.Dir, ".import-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(tmp)
	b, err := ReadBundle(zipPath, tmp)
	if err != nil {
		return "", nil, err
	}
	// The media is already unpacked on this disk: it must leave Keep free.
	if !p.room(0) {
		return "", nil, ErrNoSpace
	}
	p.mu.Lock()
	if len(p.local.Presentations) >= maxLocal {
		p.mu.Unlock()
		return "", nil, ErrTooMany
	}
	var videos []string
	for sum, src := range b.Files {
		if _, ok := p.have[sum]; ok {
			continue
		}
		dst := filepath.Join(p.opt.Dir, filepath.Base(src))
		if err := os.Rename(src, dst); err != nil {
			p.mu.Unlock()
			return "", nil, err
		}
		p.have[sum] = dst
		if isVideoExt(dst) {
			videos = append(videos, sum)
		}
	}
	pr := b.Presentation
	pr.ID = newLocalID()
	p.local.Presentations = append(p.local.Presentations, pr)
	err = p.saveLocalLocked()
	paths := map[string]string{}
	for _, sum := range videos {
		paths[sum] = p.have[sum]
	}
	p.mu.Unlock()
	for sum, path := range paths {
		p.probe(context.Background(), sum, path)
	}
	p.changed()
	return pr.ID, b.Skipped, err
}

// ErrNoSpace: an import would leave less than Keep free.
var ErrNoSpace = errors.New("not enough space: delete some presentations or lower Keep free")

// ImportReader imports a bundle read from r (an upload).
func (p *Player) ImportReader(r io.Reader) (string, []string, error) {
	if err := os.MkdirAll(p.opt.Dir, 0o755); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(p.opt.Dir, ".bundle-*.zip")
	if err != nil {
		return "", nil, err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(r, MaxBundle+(64<<20)+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", nil, err
	}
	if n > MaxBundle+(64<<20) {
		return "", nil, fmt.Errorf("%w: over %d GB", ErrBundle, MaxBundle>>30)
	}
	return p.ImportBundle(f.Name())
}
