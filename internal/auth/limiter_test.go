package auth

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTakeIsAtomic(t *testing.T) {
	l := NewLimiter(5, time.Minute)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Take("k") {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 5 {
		t.Fatalf("%d attempts allowed, want 5", ok.Load())
	}
	l.Reset("k")
	if !l.Take("k") {
		t.Fatal("reset didn't clear")
	}
}

func TestLimitKey(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.5":                   "10.0.0.5",
		"::ffff:10.0.0.5":            "10.0.0.5",
		"2001:db8:1:2:aaaa::1":       "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:ffff::99": "2001:db8:1:2::/64",
		"not-an-ip":                  "not-an-ip",
	} {
		if got := LimitKey(in); got != want {
			t.Errorf("LimitKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// Logins from one IPv6 /64 share a limit, and a limited client is turned
// away before any password hashing.
func TestLoginLimitIPv6Prefix(t *testing.T) {
	a := New(nil)
	a.Set(json.RawMessage(`{"password":"supersecret"}`))
	for i := 0; i < 5; i++ {
		r := httptest.NewRequest("POST", "/login", nil)
		r.RemoteAddr = "[2001:db8::" + string(rune('a'+i)) + "]:1234"
		if err := a.PasswordLogin(httptest.NewRecorder(), r, "wrong"); !errors.Is(err, ErrBadPassword) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	r := httptest.NewRequest("POST", "/login", nil)
	r.RemoteAddr = "[2001:db8::99]:1234"
	if err := a.PasswordLogin(httptest.NewRecorder(), r, "supersecret"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("same /64: %v", err)
	}
}

func TestSetupCode(t *testing.T) {
	a := New(nil)
	code := a.SetupCode()
	if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(code) || a.SetupCode() != code {
		t.Fatalf("code %q not stable six digits", code)
	}
	r := httptest.NewRequest("POST", "/setup", nil)
	r.RemoteAddr = "10.0.0.9:1"
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if err := a.CheckSetupCode(r, wrong); !errors.Is(err, ErrBadSetupCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if err := a.CheckSetupCode(r, " "+code+" "); err != nil {
		t.Fatalf("right code: %v", err)
	}
	for i := 0; i < 5; i++ {
		a.CheckSetupCode(r, wrong)
	}
	if err := a.CheckSetupCode(r, code); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("after 5 wrong: %v", err)
	}
	// Total cap across clients.
	b := New(nil)
	bc := b.SetupCode()
	bw := "000000"
	if bc == bw {
		bw = "111111"
	}
	for i := 0; i < 30; i++ {
		r := httptest.NewRequest("POST", "/setup", nil)
		r.RemoteAddr = "10.0.1." + string(rune('0'+i%10)) + string(rune('0'+i/10)) + ":1"
		b.CheckSetupCode(r, bw)
	}
	r2 := httptest.NewRequest("POST", "/setup", nil)
	r2.RemoteAddr = "10.9.9.9:1"
	if err := b.CheckSetupCode(r2, bc); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("total cap: %v", err)
	}
	// No code once a password is set.
	a.Set(json.RawMessage(`{"password":"supersecret"}`))
	if a.SetupCode() != "" {
		t.Fatal("code after setup")
	}
}
