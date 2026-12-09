package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/osupdate"
)

type secretSection struct{ key string }

func (s *secretSection) Name() string              { return "secret" }
func (s *secretSection) Title() string             { return "Secret" }
func (s *secretSection) Get() any                  { return map[string]string{"key": s.key} }
func (s *secretSection) Public() any               { return map[string]string{"key": "********"} }
func (s *secretSection) Set(json.RawMessage) error { return nil }
func (s *secretSection) Status() any               { return nil }
func (s *secretSection) Fields() []config.Field {
	return []config.Field{{Key: "key", Type: "password"}}
}

func TestMaskSecrets(t *testing.T) {
	secs := maskSecrets([]config.Section{&secretSection{key: "tskey-123"}})
	m, ok := secs[0].(masked)
	if !ok {
		t.Fatalf("section not wrapped: %T", secs[0])
	}
	if got := m.Get().(map[string]string)["key"]; got != "********" {
		t.Errorf("Get leaked secret: %q", got)
	}
	if got := m.Persist().(map[string]string)["key"]; got != "tskey-123" {
		t.Errorf("Persist lost secret: %q", got)
	}
	if len(m.Fields()) != 1 {
		t.Errorf("schema not forwarded")
	}
}

func TestUpdateNotice(t *testing.T) {
	if n := updateNotice(osupdate.Status{State: osupdate.StateDownloading, Version: "0.2.0", Percent: 40}); n == nil ||
		n.Title != "Updating" || n.Percent != 40 || !strings.Contains(n.Detail, "Downloading 0.2.0") {
		t.Fatalf("downloading: %+v", n)
	}
	if n := updateNotice(osupdate.Status{State: osupdate.StateInstalling, Version: "roomnode-nuc-x.raucb"}); n == nil ||
		strings.Contains(n.Detail, ".raucb") || n.Percent != -1 {
		t.Fatalf("installing from a file: %+v", n)
	}
	if n := updateNotice(osupdate.Status{State: osupdate.StateInstalled}); n == nil || n.Title != "Restarting" {
		t.Fatalf("installed: %+v", n)
	}
	for _, s := range []string{osupdate.StateFailed, osupdate.StateIdle} {
		if n := updateNotice(osupdate.Status{State: s}); n != nil {
			t.Fatalf("%s: %+v", s, n)
		}
	}
}
