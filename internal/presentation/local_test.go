package presentation

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// picture writes a staged upload and returns its path.
func picture(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLocalPresentations(t *testing.T) {
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "local.json")
	now := epoch.Add(time.Hour)
	opt := Options{Dir: dir, LocalPath: state, Now: func() time.Time { return now }}
	p := New(opt)
	if p.Assigned() {
		t.Fatal("assigned with no presentations")
	}
	id, err := p.CreateLocal("  Lobby   loop ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateLocal("   "); err == nil {
		t.Fatal("accepted a blank name")
	}
	stage := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		if err := p.AddPicture(id, picture(t, stage, n+".jpg", n), n+".jpg"); err != nil {
			t.Fatal(err)
		}
	}
	// The same picture twice is stored once.
	if err := p.AddPicture(id, picture(t, stage, "a2.jpg", "a"), "a2.jpg"); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 3 {
		t.Fatalf("media files = %d, want 3", len(ents))
	}
	if err := p.EditLocal(id, "Lobby", 5, TransitionNone, ""); err != nil {
		t.Fatal(err)
	}
	p.SlideOff(id, 1, true) // b skipped
	if !p.Assigned() || p.PlayingID() != "" {
		t.Fatalf("assigned %v, playing %q: want listed, nothing playing", p.Assigned(), p.PlayingID())
	}
	if err := p.SetDefault(id); err != nil {
		t.Fatal(err)
	}
	if p.PlayingID() != id {
		t.Fatalf("default doesn't play: %q", p.PlayingID())
	}
	// a, c, a2 (= a) at 5 s each: a 15 s loop.
	n, ok := p.At(now)
	if !ok || n.Duration != 5*time.Second || n.Transition != TransitionNone {
		t.Fatalf("at: %+v %v", n, ok)
	}
	seen := map[string]bool{}
	for i := range 3 {
		n, _ := p.At(now.Add(time.Duration(i) * 5 * time.Second))
		seen[n.Content] = true
	}
	if seen["b.jpg"] || !seen["a.jpg"] || !seen["c.jpg"] {
		t.Fatalf("slides shown: %v", seen)
	}

	// The orchestrator's settings, then its schedule, leave the room's own
	// presentations and pictures alone; its assignment plays instead of the
	// default.
	f := &fakeFetch{files: map[string]string{"o.jpg": "o"}}
	p.opt.Fetch = f
	orch := Settings{Playing: "o1", Presentations: []Presentation{{ID: "o1", Name: "Orch", Slides: []Slide{{Type: TypeImage, Content: "o.jpg", SHA256: sum("o")}}}}}
	if err := p.Set(settings(t, orch)); err != nil {
		t.Fatal(err)
	}
	if err := p.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.PlayingID() != "o1" {
		t.Fatalf("orchestrator's assignment doesn't play: %q", p.PlayingID())
	}
	for _, b := range []string{"a", "b", "c"} {
		if _, ok := p.MediaPath(sum(b)); !ok {
			t.Fatalf("picture %s pruned", b)
		}
	}
	if err := p.Set(settings(t, Settings{})); err != nil {
		t.Fatal(err)
	}
	p.sync(context.Background())
	if p.PlayingID() != id {
		t.Fatalf("default doesn't come back: %q", p.PlayingID())
	}
	if _, ok := p.MediaPath(sum("o")); ok {
		t.Fatal("the orchestrator's unused picture is kept")
	}
	if l := p.List(); len(l) != 1 || !l[0].Local || l[0].Slides != 4 {
		t.Fatalf("list: %+v", l)
	}

	// Kept across a restart.
	q := New(opt)
	if q.PlayingID() != id {
		t.Fatalf("after restart: playing %q", q.PlayingID())
	}
	if pr, _ := q.Local(id); len(pr.Slides) != 4 || !pr.Slides[1].Off || pr.Seconds != 5 {
		t.Fatalf("after restart: %+v", pr)
	}

	// Removing a slide and deleting the presentation prune its pictures.
	if err := p.RemoveSlide(id, 2); err != nil { // c
		t.Fatal(err)
	}
	p.sync(context.Background())
	if _, ok := p.MediaPath(sum("c")); ok {
		t.Fatal("removed slide's picture kept")
	}
	if err := p.DeleteLocal(id); err != nil {
		t.Fatal(err)
	}
	p.sync(context.Background())
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("media left after delete: %d", len(ents))
	}
	if p.PlayingID() != "" || p.Default() != "" {
		t.Fatal("deleted presentation still plays")
	}
}

func TestImportSlides(t *testing.T) {
	old := t.TempDir()
	a, b := picture(t, old, "1.jpg", "one"), picture(t, old, "2.png", "two")
	p := New(Options{Dir: t.TempDir(), LocalPath: filepath.Join(t.TempDir(), "local.json"), Now: func() time.Time { return epoch }})
	if p.HasLocalFile() {
		t.Fatal("has a file before import")
	}
	if err := p.ImportSlides([]string{a, b}, map[string]bool{"2.png": true}, 7, TransitionFade, true); err != nil {
		t.Fatal(err)
	}
	if !p.HasLocalFile() {
		t.Fatal("no file after import")
	}
	id := p.Default()
	pr, ok := p.Local(id)
	if !ok || pr.Name != "Slides" || len(pr.Slides) != 2 || !pr.Slides[1].Off || pr.Seconds != 7 {
		t.Fatalf("imported: %+v", pr)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatal("old picture left behind")
	}
	// Nothing to import still writes the file, so it runs once.
	q := New(Options{Dir: t.TempDir(), LocalPath: filepath.Join(t.TempDir(), "local.json")})
	if err := q.ImportSlides(nil, nil, 10, TransitionFade, false); err != nil || !q.HasLocalFile() {
		t.Fatalf("empty import: %v", err)
	}
}
