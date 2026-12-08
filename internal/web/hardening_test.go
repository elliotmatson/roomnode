package web

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/elliotmatson/roomnode/internal/auth"
	"github.com/elliotmatson/roomnode/internal/store"
)

func TestHostAllowed(t *testing.T) {
	host, _ := os.Hostname()
	ok := []string{"10.0.0.5", "10.0.0.5:8080", "[fd00::5]:80", "localhost", "room-101", "room-101.local",
		"room-101.tail1234.ts.net", "box.lan", host + ".example.org", "extra.example.com"}
	for _, h := range ok {
		if !hostAllowed(h, []string{"extra.example.com"}) {
			t.Errorf("%s refused", h)
		}
	}
	for _, h := range []string{"evil.example", "evil.example:80", "", "attacker.com."} {
		if hostAllowed(h, nil) {
			t.Errorf("%s allowed", h)
		}
	}
}

type failSection struct{}

func (failSection) Name() string              { return "thing" }
func (failSection) Title() string             { return "Thing" }
func (failSection) Get() any                  { return map[string]any{} }
func (failSection) Set(json.RawMessage) error { return errors.New("no") }
func (failSection) Status() any               { return nil }

func TestLoadOrFail(t *testing.T) {
	dir := t.TempDir()
	newStore := func(content string) *store.Store {
		p := filepath.Join(dir, "c.json")
		os.Remove(p)
		if content != "" {
			os.WriteFile(p, []byte(content), 0o600)
		}
		st := store.New(p, nil)
		if err := st.Register(auth.New(nil), failSection{}); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if err := LoadOrFail(newStore("")); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if err := LoadOrFail(newStore("{not json")); err == nil {
		t.Fatal("corrupt file accepted")
	}
	if err := LoadOrFail(newStore(`{"auth":{"password_hash":"garbage"}}`)); err == nil {
		t.Fatal("rejected auth accepted")
	}
	if err := LoadOrFail(newStore(`{"thing":{}}`)); err != nil {
		t.Fatalf("non-critical section: %v", err)
	}
	if err := LoadOrFail(newStore(`{"thing":{}}`), "thing"); err == nil {
		t.Fatal("critical section rejection accepted")
	}
}
