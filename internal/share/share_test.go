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
	const ip = "10.0.0.2"
	code, _, err := s.Start(hall, ip)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Start(hall, ip); err != ErrBusy {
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
	code, _, _ = s.Start(hall, ip)
	for i := 0; i < pairTries; i++ {
		s.Redeem(hall, "x")
	}
	if _, err := s.Redeem(hall, code); err != ErrNoCode {
		t.Fatalf("after %d wrong codes: %v", pairTries, err)
	}
	now = now.Add(time.Minute)
	code, _, _ = s.Start(hall, ip)
	now = now.Add(PairFor)
	if _, err := s.Redeem(hall, code); err != ErrNoCode {
		t.Fatalf("an old code: %v", err)
	}
	s.SetShared(false)
	now = now.Add(time.Minute)
	if _, _, err := s.Start(hall, ip); err != ErrOff {
		t.Fatalf("sharing off: %v", err)
	}
	s.RemoveReader("hall")
	if _, ok := s.Reader(tok); ok {
		t.Fatal("a removed room still reads")
	}
}

// A code that's showing isn't replaced, so a stranger can't keep
// swapping the room name on the screen; a room that asked again gets the
// same code, and once it runs out anyone may ask.
func TestPairingNotReplaced(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	s := New("")
	s.SetNow(func() time.Time { return now })
	hall := Room{ID: "hall", Name: "Hall"}
	code, until, err := s.Start(hall, "10.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	if _, _, err := s.Start(Room{ID: "evil", Name: "Call 555-0100"}, "10.0.0.9"); err != ErrPairing {
		t.Fatalf("another room while a code shows: %v", err)
	}
	if _, from, _, _ := s.Pending(); from != hall {
		t.Fatalf("the code is now for %+v", from)
	}
	again, until2, err := s.Start(hall, "10.0.0.2")
	if err != nil || again != code || !until2.Equal(until) {
		t.Fatalf("Hall asking again: %q %v %v (want %q %v)", again, until2, err, code, until)
	}
	// It ran out: a room retrying gets a new code.
	now = until
	code2, _, err := s.Start(Room{ID: "chapel", Name: "Chapel"}, "10.0.0.3")
	if err != nil || code2 == "" {
		t.Fatalf("after the code ran out: %v", err)
	}
	if _, from, _, ok := s.Pending(); !ok || from.ID != "chapel" {
		t.Fatalf("pending: %v %+v", ok, from)
	}
}

// Codes are capped per address and overall.
func TestPairingCaps(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	s := New("")
	s.SetNow(func() time.Time { return now })
	start := func(id, ip string) error {
		_, _, err := s.Start(Room{ID: id, Name: id}, ip)
		if err == nil {
			s.Cancel() // as if it ran out or was cancelled
		}
		now = now.Add(startEvery)
		return err
	}
	for i := 0; i < perIP; i++ {
		if err := start("evil", "10.0.0.9"); err != nil {
			t.Fatalf("code %d: %v", i+1, err)
		}
	}
	if err := start("evil", "10.0.0.9"); err != ErrTooMany {
		t.Fatalf("code %d from one address: %v", perIP+1, err)
	}
	if err := start("hall", "10.0.0.2"); err != nil {
		t.Fatalf("another address: %v", err)
	}
	now = now.Add(startWindow)
	if err := start("evil", "10.0.0.9"); err != nil {
		t.Fatalf("after %v: %v", startWindow, err)
	}
	// Overall: many addresses together get allIPs within allWindow.
	s = New("")
	s.SetNow(func() time.Time { return now })
	for i := 0; i < allIPs; i++ {
		if err := start("r", "10.0.1."+string(rune('a'+i))); err != nil {
			t.Fatalf("code %d overall: %v", i+1, err)
		}
	}
	if err := start("r", "10.0.2.1"); err != ErrTooMany {
		t.Fatalf("code %d overall: %v", allIPs+1, err)
	}
	now = now.Add(allWindow)
	if err := start("r", "10.0.2.1"); err != nil {
		t.Fatalf("after %v: %v", allWindow, err)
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
