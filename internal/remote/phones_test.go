package remote

import (
	"testing"
	"time"
)

func TestPhones(t *testing.T) {
	path := t.TempDir() + "/phones.json"
	zone := time.FixedZone("room", -6*3600)
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, zone)
	p := NewPhones(path, func() *time.Location { return zone })
	p.SetNow(func() time.Time { return now })

	if _, _, err := p.Redeem("123456"); err != ErrNoCode {
		t.Fatalf("no code: %v", err)
	}
	code, until := p.Start()
	if len(code) != 6 || !until.Equal(now.Add(PairFor)) {
		t.Fatalf("code %q until %v", code, until)
	}
	tok, end, err := p.Redeem(code)
	if err != nil || !end.Equal(time.Date(2026, 12, 14, 0, 0, 0, 0, zone)) {
		t.Fatalf("redeem: %v %v", end, err)
	}
	if _, _, err := p.Redeem(code); err != ErrNoCode {
		t.Fatal("a code works twice")
	}
	if _, ok := p.Check(tok); !ok {
		t.Fatal("session not valid")
	}
	// Kept across a restart, hashed.
	q := NewPhones(path, func() *time.Location { return zone })
	q.SetNow(func() time.Time { return now })
	if _, ok := q.Check(tok); !ok || q.Count() != 1 {
		t.Fatal("session lost on restart")
	}
	// Ends at midnight.
	now = now.Add(15 * time.Hour)
	if _, ok := p.Check(tok); ok {
		t.Fatal("session outlived the day")
	}

	// Five wrong codes cancel it; an old code runs out.
	code, _ = p.Start()
	bad := "000000"
	if code == bad {
		bad = "111111"
	}
	for i := 0; i < pairTries; i++ {
		p.Redeem(bad)
	}
	if _, _, err := p.Redeem(code); err != ErrNoCode {
		t.Fatal("code survived guessing")
	}
	code, _ = p.Start()
	now = now.Add(PairFor)
	if _, _, err := p.Redeem(code); err != ErrNoCode {
		t.Fatal("code outlived its time")
	}
}
