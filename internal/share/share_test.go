package share

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestPairing(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "nearby.json")
	s := New(path)
	s.SetNow(func() time.Time { return now })
	hall := Room{ID: "hall", Name: "Hall"}
	code, _, err := s.Start(hall)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Start(hall); err != ErrBusy {
		t.Fatalf("a second code at once: %v", err)
	}
	if _, err := s.Redeem(Room{ID: "other", Name: "Other"}, code); err != ErrWrongCode {
		t.Fatalf("another room used Hall's code: %v", err)
	}
	tok, err := s.Redeem(hall, code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Redeem(hall, code); err != ErrNoCode {
		t.Fatalf("the code worked twice: %v", err)
	}
	if rm, ok := New(path).Reader(tok); !ok || rm.Name != "Hall" {
		t.Fatal("the token didn't survive a restart")
	}
	// Five wrong codes cancel it; an old code runs out.
	now = now.Add(time.Minute)
	code, _, _ = s.Start(hall)
	for i := 0; i < pairTries; i++ {
		s.Redeem(hall, "x")
	}
	if _, err := s.Redeem(hall, code); err != ErrNoCode {
		t.Fatalf("after %d wrong codes: %v", pairTries, err)
	}
	now = now.Add(time.Minute)
	code, _, _ = s.Start(hall)
	now = now.Add(PairFor)
	if _, err := s.Redeem(hall, code); err != ErrNoCode {
		t.Fatalf("an old code: %v", err)
	}
	s.SetShared(false)
	now = now.Add(time.Minute)
	if _, _, err := s.Start(hall); err != ErrOff {
		t.Fatalf("sharing off: %v", err)
	}
	s.RemoveReader("hall")
	if _, ok := s.Reader(tok); ok {
		t.Fatal("a removed room still reads")
	}
}

func TestGroups(t *testing.T) {
	g, _ := GroupByID("web")
	vals, ok := g.Pick(json.RawMessage(`{"web_url":"https://a","web_zoom":"1","airplay_name":"Lobby"}`))
	if !ok || len(vals) != 2 {
		t.Fatalf("pick: %v", vals)
	}
	out, _ := Merge(json.RawMessage(`{"web_url":"https://b","airplay_name":"Hall"}`), vals)
	var m map[string]string
	json.Unmarshal(out, &m)
	if m["web_url"] != "https://a" || m["web_zoom"] != "1" || m["airplay_name"] != "Hall" {
		t.Fatalf("merge: %v", m)
	}
	for _, g := range Groups {
		for _, k := range g.Keys {
			switch k {
			case "name", "airplay_name", "airplay_password", "airplay_pin", "auth_key", "enrollment_token", "device_name":
				t.Errorf("group %s shares %s", g.ID, k)
			}
		}
	}
}
