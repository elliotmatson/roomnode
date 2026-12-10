package media

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pngBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.White)
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newLib(t *testing.T, free int64) *Library {
	d := t.TempDir()
	l := New(filepath.Join(d, "slides"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
	l.freeSpace = func(string) (int64, error) { return free, nil }
	return l
}

func TestSaveListDelete(t *testing.T) {
	l := newLib(t, 10<<30)
	f, err := l.Save(Slides, "../My Welcome Slide!.PNG", bytes.NewReader(pngBytes(t)))
	if err != nil {
		t.Fatal(err)
	}
	if f.Name != "My-Welcome-Slide.png" {
		t.Fatalf("name %q", f.Name)
	}
	f2, err := l.Save(Slides, "My Welcome Slide.png", bytes.NewReader(pngBytes(t)))
	if err != nil || f2.Name != "My-Welcome-Slide-2.png" {
		t.Fatalf("second: %v %q", err, f2.Name)
	}
	list, _ := l.List(Slides)
	if len(list) != 2 {
		t.Fatalf("list %v", list)
	}
	if u := l.Usage(); u.Files != 2 || u.Used == 0 {
		t.Fatalf("usage %+v", u)
	}
	if err := l.Delete(Slides, "../x.png"); !errors.Is(err, ErrNoFile) {
		t.Fatalf("traversal: %v", err)
	}
	if err := l.Delete(Slides, f.Name); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Dir(f.Path))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".upload") {
			t.Fatal("temp file left behind")
		}
	}
}

func TestSaveRejects(t *testing.T) {
	l := newLib(t, 10<<30)
	if _, err := l.Save(Logos, "x.svg", strings.NewReader(`<svg onload="alert(1)"/>`)); !errors.Is(err, ErrType) {
		t.Fatalf("svg: %v", err)
	}
	old := MaxFile
	MaxFile = 10
	defer func() { MaxFile = old }()
	if _, err := l.Save(Logos, "big.png", bytes.NewReader(pngBytes(t))); !errors.Is(err, ErrTooBig) {
		t.Fatalf("big: %v", err)
	}
	MaxFile = old
	full := newLib(t, KeepFree)
	if _, err := full.Save(Logos, "a.png", bytes.NewReader(pngBytes(t))); !errors.Is(err, ErrFull) {
		t.Fatalf("full: %v", err)
	}
}

func TestSetOff(t *testing.T) {
	l := newLib(t, 10<<30)
	for _, n := range []string{"a.png", "b.png"} {
		if _, err := l.Save(Slides, n, bytes.NewReader(pngBytes(t))); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.SetOff(Slides, "b.png", true); err != nil {
		t.Fatal(err)
	}
	fs, _ := l.List(Slides)
	if len(fs) != 2 || fs[0].Off || !fs[1].Off {
		t.Fatalf("%+v", fs)
	}
	dir, _ := l.Dir(Slides)
	if !Hidden(dir)["b.png"] {
		t.Fatal("b.png not in the off list")
	}
	if err := l.SetOff(Slides, "missing.png", true); !errors.Is(err, ErrNoFile) {
		t.Fatalf("missing: %v", err)
	}
	if err := l.SetOff(Slides, "../x.png", true); err == nil {
		t.Fatal("path accepted")
	}
	// Deleting a picture drops it from the list; an empty list removes the file.
	if err := l.Delete(Slides, "b.png"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, HiddenFile)); !os.IsNotExist(err) {
		t.Fatalf("off list left behind: %v", err)
	}
	if err := l.SetOff(Slides, "a.png", true); err != nil {
		t.Fatal(err)
	}
	if err := l.SetOff(Slides, "a.png", false); err != nil {
		t.Fatal(err)
	}
	if fs, _ := l.List(Slides); fs[0].Off {
		t.Fatal("a.png still off")
	}
}

// Pictures from the shared folder get a copy in each new folder; deleting
// one leaves the other.
func TestSplitPictures(t *testing.T) {
	old := t.TempDir()
	logos, bgs := filepath.Join(old, "logos"), filepath.Join(old, "backgrounds")
	os.WriteFile(filepath.Join(old, "crest.png"), []byte("png"), 0o644)
	os.WriteFile(filepath.Join(old, ".off.json"), []byte("[]"), 0o644)
	os.WriteFile(filepath.Join(old, "notes.txt"), []byte("x"), 0o644)
	moved, err := SplitPictures(old, logos, bgs)
	if err != nil {
		t.Fatal(err)
	}
	to, ok := moved[filepath.Join(old, "crest.png")]
	if len(moved) != 1 || !ok || to[0] != filepath.Join(logos, "crest.png") || to[1] != filepath.Join(bgs, "crest.png") {
		t.Fatalf("%v", moved)
	}
	if _, err := os.Stat(filepath.Join(old, "crest.png")); !os.IsNotExist(err) {
		t.Fatal("old copy left behind")
	}
	l := New(t.TempDir(), logos, bgs)
	if err := l.Delete(Backgrounds, "crest.png"); err != nil {
		t.Fatal(err)
	}
	if fs, _ := l.List(Logos); len(fs) != 1 {
		t.Fatalf("logo went too: %v", fs)
	}
	if again, err := SplitPictures(old, logos, bgs); err != nil || len(again) != 0 {
		t.Fatalf("second run moved %v (%v)", again, err)
	}
}
