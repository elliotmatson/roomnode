package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/media"
	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/share"
)

// remoteSection stands in for the phone remote's settings.
type remoteSection struct {
	mu sync.Mutex
	v  json.RawMessage
}

func (r *remoteSection) Name() string  { return "remote" }
func (r *remoteSection) Title() string { return "Phone remote" }
func (r *remoteSection) Status() any   { return nil }
func (r *remoteSection) Get() any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.v
}
func (r *remoteSection) Set(raw json.RawMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.v = append(json.RawMessage(nil), raw...)
	return nil
}

type shareRoom struct {
	*env
	pres   *presentation.Player
	share  *share.Store
	remote *remoteSection
	shown  string // the code on its TV
	csrf   string
}

func newShareRoom(t *testing.T, name string, remoteOn bool, find func() []share.Nearby) *shareRoom {
	rm := &shareRoom{remote: &remoteSection{v: json.RawMessage(`{"enabled":` + map[bool]string{true: "true", false: "false"}[remoteOn] + `}`)}}
	rm.env = newEnv(t, func(e *env, o *Options) {
		d := t.TempDir()
		o.Media = media.New(filepath.Join(d, "presentations"), filepath.Join(d, "logos"), filepath.Join(d, "backgrounds"))
		rm.pres = presentation.New(presentation.Options{Dir: filepath.Join(d, "presentations"), LocalPath: filepath.Join(d, "local.json")})
		o.Presentations = rm.pres
		if err := e.store.Register(rm.remote); err != nil {
			t.Fatal(err)
		}
		o.Device = func() DeviceInfo { return DeviceInfo{Hostname: name} }
		rm.share = share.New(filepath.Join(d, "nearby.json"))
		o.Share = &Share{Store: rm.share, Client: &share.Client{},
			ShowCode: func(code, from string, until time.Time) error { rm.shown = code + " for " + from; return nil },
			HideCode: func() { rm.shown = "" },
			Browse:   func(context.Context, string) ([]share.Nearby, error) { return find(), nil },
		}
	})
	rm.csrf = rm.setupAndLogin()
	return rm
}

func TestNearbyRooms(t *testing.T) {
	var lobby *shareRoom
	lobby = newShareRoom(t, "Lobby", true, func() []share.Nearby { return nil })
	hall := newShareRoom(t, "Hall", false, func() []share.Nearby {
		return []share.Nearby{{Info: share.Info{ID: lobby.share.ID(), Name: "Lobby", Shared: true}, Addr: strings.TrimPrefix(lobby.srv.URL, "http://")}}
	})
	id, _ := lobby.pres.CreateLocal("Welcome")
	lobby.pres.AddStream(id, "https://live.example/hls/live.m3u8")

	// Hall finds Lobby and asks it for a code.
	_, page := hall.do("GET", nearbyPath, nil, nil)
	if !strings.Contains(page, "Lobby") || !strings.Contains(page, `value="pair-start"`) {
		t.Fatal("Hall doesn't list Lobby with Pair")
	}
	resp, _ := hall.postForm(nearbyPath, url.Values{"csrf_token": {hall.csrf}, "op": {"pair-start"}, "id": {lobby.share.ID()}})
	if loc := resp.Header.Get("Location"); loc != nearbyPath {
		t.Fatalf("pair-start: %s", loc)
	}
	code, from, _, ok := lobby.share.Pending()
	if !ok || from.Name != "Hall" || lobby.shown != code+" for Hall" {
		t.Fatalf("Lobby's code: %v %+v %q", ok, from, lobby.shown)
	}
	// Lobby's dashboard shows it too; Hall asks for it.
	if _, page := lobby.do("GET", nearbyPath, nil, nil); !strings.Contains(page, code) {
		t.Fatal("Lobby's dashboard doesn't show the code")
	}
	if _, page := hall.do("GET", nearbyPath, nil, nil); !strings.Contains(page, "Pair with Lobby") {
		t.Fatal("Hall doesn't ask for the code")
	}
	resp, _ = hall.postForm(nearbyPath, url.Values{"csrf_token": {hall.csrf}, "op": {"pair"}, "code": {"000000"}})
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "isn%27t+right") && !strings.Contains(loc, "code") {
		t.Fatalf("a wrong code: %s", loc)
	}
	resp, _ = hall.postForm(nearbyPath, url.Values{"csrf_token": {hall.csrf}, "op": {"pair"}, "code": {code}})
	room := nearbyPath + "/" + lobby.share.ID()
	if loc := resp.Header.Get("Location"); loc != room {
		t.Fatalf("pair: %s", loc)
	}
	if lobby.shown != "" || len(lobby.share.Readers()) != 1 {
		t.Fatal("Lobby didn't take the code off and keep Hall")
	}

	// Hall copies Lobby's presentation and its phone remote setting.
	_, page = hall.do("GET", room, nil, nil)
	if !strings.Contains(page, "Welcome") || !strings.Contains(page, `value="remote"`) {
		t.Fatalf("Hall's copy page:\n%s", page)
	}
	resp, _ = hall.postForm(room, url.Values{"csrf_token": {hall.csrf}, "op": {"copy"}, "pres": {id}, "group": {"remote"}})
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "Copied+1+presentation+and+1+setting+group") {
		t.Fatalf("copy: %s", loc)
	}
	if l := hall.pres.List(); len(l) != 1 || l[0].Name != "Welcome" || !l[0].Local {
		t.Fatalf("Hall's presentations: %+v", l)
	}
	if got := string(hall.remote.Get().(json.RawMessage)); got != `{"enabled":true}` {
		t.Fatalf("Hall's remote: %s", got)
	}

	// Nearby rooms can't read without the token, or once removed.
	c := &share.Client{}
	addr := strings.TrimPrefix(lobby.srv.URL, "http://")
	if _, err := c.Offer(context.Background(), share.Source{Addr: addr, Token: "nope"}); err == nil {
		t.Fatal("a wrong token was let in")
	}
	lobby.postForm(nearbyPath, url.Values{"csrf_token": {lobby.csrf}, "op": {"remove-reader"}, "id": {hall.share.ID()}})
	if _, page := hall.do("GET", room, nil, nil); !strings.Contains(page, "isn") {
		t.Fatal("Hall still reads Lobby after it was removed")
	}
	// Sharing off: no more codes.
	lobby.postForm(nearbyPath, url.Values{"csrf_token": {lobby.csrf}, "op": {"shared"}})
	if err := c.StartPair(context.Background(), addr, share.Room{ID: "x", Name: "X"}); err == nil {
		t.Fatal("Lobby gave a code with sharing off")
	}
}

// A stranger can't swap the code on the screen for its own, or keep
// asking for codes.
func TestSharePairStartLimits(t *testing.T) {
	lobby := newShareRoom(t, "Lobby", true, func() []share.Nearby { return nil })
	addr := strings.TrimPrefix(lobby.srv.URL, "http://")
	c := &share.Client{}
	if err := c.StartPair(context.Background(), addr, share.Room{ID: "hall", Name: "Hall"}); err != nil {
		t.Fatal(err)
	}
	err := c.StartPair(context.Background(), addr, share.Room{ID: "evil", Name: "Call 555-0100"})
	var re *share.RemoteError
	if !errors.As(err, &re) || re.Status != http.StatusTooManyRequests || !strings.Contains(re.Msg, "pairing with another room") {
		t.Fatalf("a second room while Hall's code shows: %v", err)
	}
	if lobby.shown == "" || !strings.HasSuffix(lobby.shown, " for Hall") {
		t.Fatalf("the screen shows %q", lobby.shown)
	}
}
