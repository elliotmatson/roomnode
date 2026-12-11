// Package media keeps the pictures the device shows (presentations' pictures,
// logos, backgrounds) in folders it owns, and keeps them from filling the disk.
//
// Uploads are checked by content, renamed to a safe file name, written to a
// temporary file and moved into place, so a half-written upload never
// appears in a slideshow.
package media

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Areas.
const (
	// Presentations is the presentations' media folder: uploads land
	// there and the presentation player renames them by checksum.
	Presentations = "presentations"
	Logos         = "logos"       // the idle screen's logo
	Backgrounds   = "backgrounds" // the idle screen's background
)

// Upload limits.
var (
	// MaxFile is the largest picture accepted.
	MaxFile int64 = 40 << 20
	// Quota is the most all media may take together.
	Quota int64 = 4 << 30
	// KeepFree is the disk space an upload must leave free.
	KeepFree int64 = 1 << 30
)

// Errors a person can act on.
var (
	ErrType   = errors.New("only JPG, PNG, WebP and GIF pictures can be uploaded")
	ErrTooBig = fmt.Errorf("pictures can be at most %d MB", 40)
	ErrFull   = errors.New("not enough space on the device: delete some pictures first")
	ErrArea   = errors.New("unknown media folder")
	ErrNoFile = errors.New("no such file")
)

// File is one stored picture.
type File struct {
	Area     string    `json:"area"`
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	// Off: kept but left out of the slideshow (HiddenFile).
	Off bool `json:"off,omitempty"`
}

// Usage is how much space media uses.
type Usage struct {
	Used  int64 `json:"used"`
	Free  int64 `json:"free"` // free on the disk
	Quota int64 `json:"quota"`
	Files int   `json:"files"`
}

// Library is the device's media folders.
type Library struct {
	dirs map[string]string
	mu   sync.Mutex // serializes uploads (space checks)
	// statfs is replaced in tests.
	freeSpace func(dir string) (int64, error)
	// keepFree, when set, replaces KeepFree (the room's Keep free).
	keepFree func() int64
}

// SetKeepFree makes uploads leave f() free instead of KeepFree.
func (l *Library) SetKeepFree(f func() int64) { l.keepFree = f }

func (l *Library) keep() int64 {
	if l.keepFree != nil {
		return l.keepFree()
	}
	return KeepFree
}

// New returns a library with the presentations', logos and backgrounds
// folders.
func New(presentationsDir, logosDir, backgroundsDir string) *Library {
	return &Library{dirs: map[string]string{Presentations: presentationsDir, Logos: logosDir, Backgrounds: backgroundsDir}, freeSpace: diskFree}
}

// SplitPictures moves the pictures of the folder logos and backgrounds
// once shared (oldDir, its own files only) into a logos and a backgrounds
// folder, a copy in each, so deleting one from either list leaves the
// other. It returns each moved picture's new paths, by old path.
func SplitPictures(oldDir, logosDir, backgroundsDir string) (map[string][2]string, error) {
	entries, err := os.ReadDir(oldDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	moved := map[string][2]string{}
	var errs []error
	for _, e := range entries {
		n := e.Name()
		if !e.Type().IsRegular() || strings.HasPrefix(n, ".") || !showExt[strings.ToLower(filepath.Ext(n))] {
			continue
		}
		old := filepath.Join(oldDir, n)
		var to [2]string
		ok := true
		for i, dir := range []string{logosDir, backgroundsDir} {
			p, err := copyInto(old, dir)
			if err != nil {
				errs = append(errs, err)
				ok = false
				break
			}
			to[i] = p
		}
		if !ok {
			continue
		}
		if err := os.Remove(old); err != nil {
			errs = append(errs, err)
		}
		moved[old] = to
	}
	return moved, errors.Join(errs...)
}

// copyInto copies a file into dir under an unused name and returns its path.
func copyInto(src, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	ext := filepath.Ext(src)
	p := filepath.Join(dir, uniqueName(dir, strings.TrimSuffix(filepath.Base(src), ext), ext))
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(p)
		return "", err
	}
	return p, out.Close()
}

// Dir returns an area's folder.
func (l *Library) Dir(area string) (string, bool) {
	d, ok := l.dirs[area]
	return d, ok
}

var showExt = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true, ".svg": true}

// List returns an area's pictures in name order (the slide order).
func (l *Library) List(area string) ([]File, error) {
	dir, ok := l.dirs[area]
	if !ok {
		return nil, ErrArea
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	off := Hidden(dir)
	var out []File
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || strings.HasPrefix(n, ".") || !showExt[strings.ToLower(filepath.Ext(n))] {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, File{Area: area, Name: n, Path: filepath.Join(dir, n), Size: info.Size(), Modified: info.ModTime(), Off: off[n]})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// Path returns the file's path if it exists in the area.
func (l *Library) Path(area, name string) (string, error) {
	dir, ok := l.dirs[area]
	if !ok {
		return "", ErrArea
	}
	if name != filepath.Base(name) || strings.HasPrefix(name, ".") || !showExt[strings.ToLower(filepath.Ext(name))] {
		return "", ErrNoFile
	}
	p := filepath.Join(dir, name)
	if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
		return "", ErrNoFile
	}
	return p, nil
}

// Usage adds up the media and the disk's free space.
func (l *Library) Usage() Usage {
	u := Usage{Quota: Quota}
	for area, dir := range l.dirs {
		fs, _ := l.List(area)
		for _, f := range fs {
			u.Used += f.Size
			u.Files++
		}
		if u.Free == 0 {
			if f, err := l.freeSpace(dir); err == nil {
				u.Free = f
			} else if f, err := l.freeSpace(filepath.Dir(dir)); err == nil {
				u.Free = f
			}
		}
	}
	return u
}

// Save stores an uploaded picture under a safe, unused name and returns it.
func (l *Library) Save(area, name string, r io.Reader) (File, error) {
	dir, ok := l.dirs[area]
	if !ok {
		return File{}, ErrArea
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(r, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return File{}, err
	}
	head = head[:n]
	ext, ok := pictureExt(head)
	if !ok {
		return File{}, ErrType
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return File{}, err
	}
	u := l.Usage()
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return File{}, err
	}
	defer os.Remove(tmp.Name())
	// Write at most MaxFile+1 bytes, so an oversize file is noticed.
	written, err := io.Copy(tmp, io.LimitReader(io.MultiReader(bytes.NewReader(head), r), MaxFile+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return File{}, err
	}
	if written > MaxFile {
		return File{}, ErrTooBig
	}
	if u.Used+written > Quota || (u.Free > 0 && u.Free-written < l.keep()) {
		return File{}, ErrFull
	}
	final := uniqueName(dir, cleanName(name), ext)
	p := filepath.Join(dir, final)
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return File{}, err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return File{}, err
	}
	return File{Area: area, Name: final, Path: p, Size: written, Modified: time.Now()}, nil
}

// Delete removes a picture.
func (l *Library) Delete(area, name string) error {
	p, err := l.Path(area, name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		return err
	}
	return l.SetOff(area, name, false)
}

// HiddenFile, in a folder, lists the pictures turned off there: one JSON
// array of names. The dot keeps it out of List and the slideshow.
const HiddenFile = ".off.json"

// Hidden returns the names turned off in dir.
func Hidden(dir string) map[string]bool {
	b, err := os.ReadFile(filepath.Join(dir, HiddenFile))
	if err != nil {
		return nil
	}
	var names []string
	if json.Unmarshal(b, &names) != nil {
		return nil
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// SetOff turns a picture off (left out of the slideshow) or back on. Names
// of pictures that are gone are dropped from the list on the way.
func (l *Library) SetOff(area, name string, off bool) error {
	dir, ok := l.dirs[area]
	if !ok {
		return ErrArea
	}
	if off {
		if _, err := l.Path(area, name); err != nil {
			return err
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	m := Hidden(dir)
	if m == nil {
		m = map[string]bool{}
	}
	if off {
		m[name] = true
	} else {
		delete(m, name)
	}
	var names []string
	for n := range m {
		if fi, err := os.Stat(filepath.Join(dir, n)); err == nil && fi.Mode().IsRegular() {
			names = append(names, n)
		}
	}
	p := filepath.Join(dir, HiddenFile)
	if len(names) == 0 {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	sort.Strings(names)
	b, _ := json.Marshal(names)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func pictureExt(head []byte) (string, bool) {
	switch http.DetectContentType(head) {
	case "image/jpeg":
		return ".jpg", true
	case "image/png":
		return ".png", true
	case "image/gif":
		return ".gif", true
	case "image/webp":
		return ".webp", true
	}
	return "", false
}

// cleanName keeps letters, digits, dashes and underscores of the base name.
func cleanName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSuffix(name, filepath.Ext(name))
	var b strings.Builder
	dash := false
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "picture"
	}
	return out
}

func uniqueName(dir, base, ext string) string {
	name := base + ext
	for i := 2; ; i++ {
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			return name
		}
		name = fmt.Sprintf("%s-%d%s", base, i, ext)
	}
}

func diskFree(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}
