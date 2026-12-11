package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/remote"
	"github.com/elliotmatson/roomnode/internal/remoteui"
)

func TestPhoneRemote(t *testing.T) {
	set := &remote.Settings{}
	phones := remote.NewPhones(t.TempDir()+"/phones.json", nil)
	var shown string
	var actions []remote.Action
	e := newEnv(t, func(e *env, o *Options) {
		if err := e.store.Register(set); err != nil {
			t.Fatal(err)
		}
		o.Remote = func(a remote.Action) error { actions = append(actions, a); return nil }
		o.Phone = &PhoneRemote{
			Phones: phones, On: set.On,
			State:    func() remoteui.State { return remoteui.State{Live: true, Can: true, Source: "Idle"} },
			Media:    func(string) (string, bool) { return "", false },
			ShowCode: func(code string, _ time.Time) error { shown = code; return nil },
			HideCode: func() { shown = "" },
			Zone:     func() *time.Location { return time.UTC },
		}
	})
	jar, _ := cookiejar.New(nil)
	phone := &http.Client{Jar: jar}
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := phone.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var m map[string]any
		json.Unmarshal(b, &m)
		return resp.StatusCode, m
	}

	// The page loads without a login; the API says the remote is off.
	resp, body := e.do("GET", "/remote/", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "remote.js") || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "connect-src 'self'") {
		t.Fatalf("page: %d", resp.StatusCode)
	}
	if code, _ := call("GET", "/remote/api/state", ""); code != http.StatusForbidden {
		t.Fatalf("off: %d", code)
	}

	// Staff turn it on and pair a phone.
	csrf := e.setupAndLogin()
	resp, _ = e.postForm("/display/remote", map[string][]string{"csrf_token": {csrf}, "section": {"remote"}, "enabled": {"on"}})
	if !set.On() {
		t.Fatalf("setting not saved: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if code, m := call("GET", "/remote/api/state", ""); code != http.StatusUnauthorized || m["pair"] != true {
		t.Fatalf("unpaired: %d %v", code, m)
	}
	e.postForm("/display/remote/pair", map[string][]string{"csrf_token": {csrf}, "op": {"start"}})
	if len(shown) != 6 {
		t.Fatalf("code on the TV: %q", shown)
	}
	_, page := e.do("GET", "/display/remote", nil, nil)
	if !strings.Contains(page, shown) || !strings.Contains(page, "Stop") {
		t.Fatal("page doesn't show the code")
	}
	wrong := "000000"
	if shown == wrong {
		wrong = "111111"
	}
	if code, _ := call("POST", "/remote/api/pair", `{"code":"`+wrong+`"}`); code != http.StatusUnauthorized {
		t.Fatalf("wrong code: %d", code)
	}
	if code, m := call("POST", "/remote/api/pair", `{"code":"`+shown+`"}`); code != 200 {
		t.Fatalf("pair: %d %v", code, m)
	}
	if shown != "" {
		t.Fatal("code still on the TV")
	}
	code, m := call("GET", "/remote/api/state", "")
	if code != 200 || m["room"] != "room-101" || !strings.HasPrefix(m["until"].(string), "Until") {
		t.Fatalf("state: %d %v", code, m)
	}
	if code, m := call("POST", "/remote/api/do", `{"action":"play","id":"x","for":"30"}`); code != 200 || m["ok"] != true {
		t.Fatalf("do: %d %v", code, m)
	}
	if len(actions) != 1 || actions[0].By != "phone" || actions[0].Minutes != 30 || actions[0].ID != "x" {
		t.Fatalf("action: %+v", actions)
	}
	// A form post (no JSON) is refused: other sites can't send it.
	req, _ := http.NewRequest("POST", e.srv.URL+"/remote/api/do", strings.NewReader("action=next"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if r, _ := phone.Do(req); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("form post: %d", r.StatusCode)
	}

	// Signed in to the dashboard, no pairing is needed.
	resp, _ = e.do("GET", "/remote/api/state", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("dashboard user: %d", resp.StatusCode)
	}

	// Sign out phones, or turn the remote off: the phone is refused.
	e.postForm("/display/remote/pair", map[string][]string{"csrf_token": {csrf}, "op": {"signout"}})
	if code, _ := call("GET", "/remote/api/state", ""); code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d", code)
	}
}
