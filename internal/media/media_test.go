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
	l := New(filepath.Join(d, "slides"), filepath.Join(d, "media"))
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
	if _, err := l.Save(Pictures, "x.svg", strings.NewReader(`<svg onload="alert(1)"/>`)); !errors.Is(err, ErrType) {
		t.Fatalf("svg: %v", err)
	}
	old := MaxFile
	MaxFile = 10
	defer func() { MaxFile = old }()
	if _, err := l.Save(Pictures, "big.png", bytes.NewReader(pngBytes(t))); !errors.Is(err, ErrTooBig) {
		t.Fatalf("big: %v", err)
	}
	MaxFile = old
	full := newLib(t, KeepFree)
	if _, err := full.Save(Pictures, "a.png", bytes.NewReader(pngBytes(t))); !errors.Is(err, ErrFull) {
		t.Fatalf("full: %v", err)
	}
}
