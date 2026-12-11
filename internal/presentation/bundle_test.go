package presentation

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := New(Options{Dir: filepath.Join(dir, "a"), Free: fakeDisk(1 << 40)})
	id, _ := a.CreateLocal("Christmas")
	a.EditLocal(id, "Christmas", 7, TransitionNone, AdvanceManual)
	a.SetFit(id, FitFill)
	stage := t.TempDir()
	a.AddPicture(id, picture(t, stage, "star.png", "star"), "star.png")
	a.AddPlaceholder(id, "Service times")
	a.AddStream(id, "https://live.example/hls/live.m3u8")
	var buf bytes.Buffer
	if _, err := a.Export(id, &buf); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(stage, "c.zip")
	os.WriteFile(zipPath, buf.Bytes(), 0o644)

	b := New(Options{Dir: filepath.Join(dir, "b"), Free: fakeDisk(1 << 40)})
	nid, skipped, err := b.ImportBundle(zipPath)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("import: %v %v", err, skipped)
	}
	got, _ := b.Local(nid)
	want, _ := a.Local(id)
	if got.Name != "Christmas" || got.Seconds != 7 || got.Transition != TransitionNone || !got.Manual() || got.Fit != FitFill || len(got.Slides) != 3 {
		t.Fatalf("imported: %+v", got)
	}
	for i := range want.Slides {
		if got.Slides[i].Type != want.Slides[i].Type || got.Slides[i].SHA256 != want.Slides[i].SHA256 || got.Slides[i].URL != want.Slides[i].URL {
			t.Errorf("slide %d: %+v, want %+v", i+1, got.Slides[i], want.Slides[i])
		}
	}
	if _, ok := b.MediaPath(want.Slides[0].SHA256); !ok {
		t.Fatal("the picture didn't come along")
	}

	// A damaged picture and an unknown slide are left out and listed.
	var bad bytes.Buffer
	zw := zip.NewWriter(&bad)
	w, _ := zw.Create("presentation.json")
	w.Write([]byte(`{"format":"roomnode-presentation","version":1,"presentation":{"name":"Bad","slides":[
		{"type":"image","content":"x.png","sha256":"` + sum("x") + `"},
		{"type":"hologram"},
		{"type":"web","url":"https://example.org/"}]}}`))
	w, _ = zw.Create("media/" + sum("x") + ".png")
	w.Write([]byte("not x"))
	zw.Close()
	os.WriteFile(zipPath, bad.Bytes(), 0o644)
	nid, skipped, err = b.ImportBundle(zipPath)
	got, _ = b.Local(nid)
	if err != nil || len(got.Slides) != 1 || len(skipped) != 2 || !strings.Contains(skipped[0], "damaged") || !strings.Contains(skipped[1], "hologram") {
		t.Fatalf("bad import: %v %+v %q", err, got.Slides, skipped)
	}
	os.WriteFile(zipPath, []byte("hello"), 0o644)
	if _, _, err := b.ImportBundle(zipPath); err != ErrBundle {
		t.Fatalf("not a zip: %v", err)
	}
}
