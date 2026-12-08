package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakeCfg struct {
	Volume int    `json:"volume"`
	Label  string `json:"label"`
}

type fakeSection struct {
	name string
	mu   sync.Mutex
	cfg  fakeCfg
	sets int
}

func (f *fakeSection) Name() string  { return f.name }
func (f *fakeSection) Title() string { return strings.ToUpper(f.name) }
func (f *fakeSection) Status() any   { return nil }
func (f *fakeSection) Get() any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg
}
func (f *fakeSection) Set(raw json.RawMessage) error {
	var c fakeCfg
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	if c.Volume < 0 || c.Volume > 100 {
		return errors.New("volume out of range")
	}
	f.mu.Lock()
	f.cfg = c
	f.sets++
	f.mu.Unlock()
	return nil
}

// secretSection hides a secret from Get but persists it.
type secretSection struct {
	fakeSection
	secret string
}

func (s *secretSection) Persist() any {
	return map[string]any{"volume": s.cfg.Volume, "label": s.cfg.Label, "secret": s.secret}
}
func (s *secretSection) Set(raw json.RawMessage) error {
	var v struct{ Secret string }
	json.Unmarshal(raw, &v)
	if err := s.fakeSection.Set(raw); err != nil {
		return err
	}
	if v.Secret != "" {
		s.secret = v.Secret
	}
	return nil
}

func readDoc(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for k, v := range doc {
		var buf bytes.Buffer
		json.Compact(&buf, v)
		doc[k] = buf.Bytes()
	}
	return doc
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	a := &fakeSection{name: "display"}
	s := New(path, nil)
	if err := s.Register(a); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); err != nil { // missing file is fine
		t.Fatal(err)
	}
	if err := s.Set("display", json.RawMessage(`{"volume":42,"label":"lobby"}`)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}

	b := &fakeSection{name: "display"}
	s2 := New(path, nil)
	s2.Register(b)
	if err := s2.Load(); err != nil {
		t.Fatal(err)
	}
	if got := b.Get().(fakeCfg); got != (fakeCfg{42, "lobby"}) {
		t.Errorf("reloaded = %+v", got)
	}
}

func TestInvalidSetLeavesStateUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	a := &fakeSection{name: "display"}
	s := New(path, nil)
	s.Register(a)
	if err := s.Set("display", json.RawMessage(`{"volume":10}`)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if err := s.Set("display", json.RawMessage(`{"volume":500}`)); err == nil {
		t.Fatal("expected error")
	}
	if err := s.Set("display", json.RawMessage(`not json`)); err == nil {
		t.Fatal("expected error")
	}
	if got := a.Get().(fakeCfg).Volume; got != 10 {
		t.Errorf("volume = %d, want 10", got)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("file changed after rejected set")
	}
	if err := s.Set("nope", json.RawMessage(`{}`)); !errors.Is(err, ErrUnknownSection) {
		t.Errorf("err = %v", err)
	}
}

func TestUnknownKeysPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(path, []byte(`{"future":{"x":1},"display":{"volume":5,"label":"a"}}`), 0o600)
	a := &fakeSection{name: "display"}
	s := New(path, nil)
	s.Register(a)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("display", json.RawMessage(`{"volume":6}`)); err != nil {
		t.Fatal(err)
	}
	doc := readDoc(t, path)
	if string(doc["future"]) != `{"x":1}` {
		t.Errorf("future = %s", doc["future"])
	}
	if !strings.Contains(string(doc["display"]), `"volume":6`) {
		t.Errorf("display = %s", doc["display"])
	}
}

func TestRejectedStoredValueKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(path, []byte(`{"display":{"volume":999},"other":{"volume":1}}`), 0o600)
	a := &fakeSection{name: "display"}
	o := &fakeSection{name: "other"}
	s := New(path, nil)
	s.Register(a, o)
	if err := s.Load(); err == nil {
		t.Fatal("expected load error")
	}
	if o.Get().(fakeCfg).Volume != 1 {
		t.Error("other section not loaded")
	}
	if _, bad := s.LoadErrors()["display"]; !bad {
		t.Error("missing load error")
	}
	// Saving another section must not clobber the rejected value.
	if err := s.Set("other", json.RawMessage(`{"volume":2}`)); err != nil {
		t.Fatal(err)
	}
	if got := string(readDoc(t, path)["display"]); got != `{"volume":999}` {
		t.Errorf("display = %s", got)
	}
}

func TestAtomicWriteNoTempLeft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	a := &fakeSection{name: "display"}
	s := New(path, nil)
	s.Register(a)
	for i := 0; i < 5; i++ {
		if err := s.Set("display", json.RawMessage(`{"volume":1}`)); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("dir has %d entries, want just config.json", len(ents))
	}
}

func TestWriteFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	// A directory where the file should be makes rename fail.
	path := filepath.Join(dir, "config.json")
	os.Mkdir(path, 0o700)
	os.WriteFile(filepath.Join(path, "x"), []byte("x"), 0o600)
	a := &fakeSection{name: "display"}
	a.cfg.Volume = 3
	s := New(path, nil)
	s.Register(a)
	if err := s.Set("display", json.RawMessage(`{"volume":50}`)); err == nil {
		t.Fatal("expected write error")
	}
	if got := a.Get().(fakeCfg).Volume; got != 3 {
		t.Errorf("volume = %d, want rollback to 3", got)
	}
}

func TestImportPartialAndAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	a := &fakeSection{name: "a"}
	b := &fakeSection{name: "b"}
	s := New(path, nil)
	s.Register(a, b)
	s.Set("a", json.RawMessage(`{"volume":1}`))
	s.Set("b", json.RawMessage(`{"volume":2}`))

	// b invalid: a must be rolled back.
	err := s.Import(map[string]json.RawMessage{"a": json.RawMessage(`{"volume":11}`), "b": json.RawMessage(`{"volume":-1}`)})
	if err == nil {
		t.Fatal("expected error")
	}
	if a.Get().(fakeCfg).Volume != 1 || b.Get().(fakeCfg).Volume != 2 {
		t.Errorf("not rolled back: a=%v b=%v", a.Get(), b.Get())
	}

	ch, cancel := s.Subscribe()
	defer cancel()
	err = s.Import(map[string]json.RawMessage{"a": json.RawMessage(`{"volume":11}`), "zzz": json.RawMessage(`[1]`)})
	if err != nil {
		t.Fatal(err)
	}
	if a.Get().(fakeCfg).Volume != 11 || b.Get().(fakeCfg).Volume != 2 {
		t.Errorf("a=%v b=%v", a.Get(), b.Get())
	}
	c := <-ch
	if c.Section != "a" {
		t.Errorf("change = %+v", c)
	}
	doc := s.Export()
	if string(doc["zzz"]) != `[1]` {
		t.Errorf("unknown key lost: %s", doc["zzz"])
	}
}

func TestPersisterSecretsStoredNotExportedPublic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	sec := &secretSection{fakeSection: fakeSection{name: "auth"}}
	s := New(path, nil)
	s.Register(sec)
	if err := s.Set("auth", json.RawMessage(`{"volume":1,"secret":"hunter2"}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readDoc(t, path)["auth"]), "hunter2") {
		t.Error("secret not persisted")
	}
	if strings.Contains(string(s.ExportPublic()["auth"]), "hunter2") {
		t.Error("secret leaked in public export")
	}
	sec2 := &secretSection{fakeSection: fakeSection{name: "auth"}}
	s2 := New(path, nil)
	s2.Register(sec2)
	if err := s2.Load(); err != nil {
		t.Fatal(err)
	}
	if sec2.secret != "hunter2" {
		t.Error("secret not reloaded")
	}
}

func TestSubscribeSet(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "c.json"), nil)
	a := &fakeSection{name: "display"}
	s.Register(a)
	ch, cancel := s.Subscribe()
	s.Set("display", json.RawMessage(`{"volume":7}`))
	c := <-ch
	if c.Section != "display" || c.Value.(fakeCfg).Volume != 7 {
		t.Errorf("change = %+v", c)
	}
	cancel()
	if _, ok := <-ch; ok {
		t.Error("channel not closed")
	}
	if err := s.Register(&fakeSection{name: "display"}); err == nil {
		t.Error("duplicate register allowed")
	}
}
