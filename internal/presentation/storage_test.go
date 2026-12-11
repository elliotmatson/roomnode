package presentation

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDisk is a disk of cap bytes holding only dir's files.
func fakeDisk(cap int64) FreeFunc {
	return func(dir string) (int64, int64, error) {
		var used int64
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if fi, err := e.Info(); err == nil {
				used += fi.Size()
			}
		}
		return cap - used, cap, nil
	}
}

func TestStorageOrderAndEviction(t *testing.T) {
	body := func(c string) string { return strings.Repeat(c, 300) }
	files := map[string]string{"a1.jpg": body("a"), "a2.jpg": body("b"), "b1.jpg": body("c"), "b2.jpg": body("d")}
	slide := func(name string, sized bool) Slide {
		sl := Slide{Type: TypeImage, Content: name, SHA256: sum(files[name])}
		if sized {
			sl.Size = 300
		}
		return sl
	}
	dir := t.TempDir()
	p := New(Options{Dir: dir, Fetch: &fakeFetch{files: files}, Free: fakeDisk(1000)})
	if err := p.SetReserve(100); err != nil {
		t.Fatal(err)
	}
	// B is listed first, but A plays: A's pictures come first. The last
	// of B's has no size, so it's found not to fit once downloaded.
	set := func(playing string) {
		t.Helper()
		if err := p.Set(settings(t, Settings{Playing: playing, Presentations: []Presentation{
			{ID: "b", Name: "Later", Slides: []Slide{slide("b1.jpg", true), slide("b2.jpg", false)}},
			{ID: "a", Name: "Now", Slides: []Slide{slide("a1.jpg", true), slide("a2.jpg", true)}},
		}})); err != nil {
			t.Fatal(err)
		}
		p.sync(context.Background())
	}
	has := func(name string) bool {
		_, ok := p.MediaPath(sum(files[name]))
		return ok
	}
	set("a")
	st := p.Status().(Status)
	if !has("a1.jpg") || !has("a2.jpg") || !has("b1.jpg") || has("b2.jpg") {
		t.Fatalf("downloaded the wrong files: %+v", st)
	}
	if len(st.Problems) != 1 || st.Problems[0] != "Not enough space to download Later." {
		t.Fatalf("problems: %q", st.Problems)
	}
	if st.Storage.Used != 900 || st.Storage.Free != 100 || st.Storage.Reserve != 100 {
		t.Fatalf("storage: %+v", st.Storage)
	}
	// Now B plays: A's pictures make room for it.
	set("b")
	st = p.Status().(Status)
	if !has("b1.jpg") || !has("b2.jpg") || has("a2.jpg") && has("a1.jpg") {
		t.Fatalf("didn't make room: %+v", st)
	}
	if len(st.Problems) != 1 || st.Problems[0] != "Not enough space to download Now." {
		t.Fatalf("problems: %q", st.Problems)
	}
	// A failed download is a problem too, not an error.
	q := New(Options{Dir: filepath.Join(t.TempDir(), "q"), Fetch: &fakeFetch{files: files}, Free: fakeDisk(1 << 40)})
	q.Set(settings(t, Settings{Playing: "c", Presentations: []Presentation{
		{ID: "c", Name: "Gone", Slides: []Slide{{Type: TypeImage, Content: "gone.jpg", SHA256: sum("gone")}}}}}))
	q.sync(context.Background())
	st = q.Status().(Status)
	if st.Error != "" || len(st.Problems) != 2 || !strings.HasPrefix(st.Problems[0], "Couldn't download gone.jpg for Gone") ||
		st.Problems[1] != "Gone is playing but has no slides that can play." {
		t.Fatalf("status: %+v", st)
	}
}
