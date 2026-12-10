package players

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// fakeChromium answers DevTools messages the way Chromium does on fds 3/4.
func fakeChromium(t *testing.T, in, out *os.File, reloaded chan<- string) {
	br := bufio.NewReader(in)
	for {
		msg, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID        int            `json:"id"`
			Method    string         `json:"method"`
			SessionID string         `json:"sessionId"`
			Params    map[string]any `json:"params"`
		}
		if err := json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &m); err != nil {
			t.Errorf("bad message %q", msg)
			return
		}
		var res any = map[string]any{}
		switch m.Method {
		case "Target.getTargets":
			res = map[string]any{"targetInfos": []map[string]any{
				{"targetId": "w1", "type": "service_worker"}, {"targetId": "p1", "type": "page"}}}
		case "Target.attachToTarget":
			res = map[string]any{"sessionId": "s-" + m.Params["targetId"].(string)}
		case "Page.reload":
			reloaded <- m.SessionID
		}
		// An event first, as Chromium sends them unasked.
		out.Write(append([]byte(`{"method":"Target.targetCreated","params":{}}`), 0))
		b, _ := json.Marshal(map[string]any{"id": m.ID, "result": res})
		out.Write(append(b, 0))
	}
}

func TestDevToolsReload(t *testing.T) {
	var d devtools
	fs, err := d.files()
	if err != nil {
		t.Fatal(err)
	}
	reloaded := make(chan string, 1)
	go fakeChromium(t, fs[0], fs[1], reloaded)
	if err := d.reload(); err != nil {
		t.Fatal(err)
	}
	if got := <-reloaded; got != "s-p1" {
		t.Errorf("reloaded session %q, want the page's (s-p1)", got)
	}
}

func TestDevToolsArgs(t *testing.T) {
	c := NewChromium("web", ChromiumConfig{DevTools: true}, Common{})
	if a := c.Args("https://example.com/"); !contains(a, "--remote-debugging-pipe") {
		t.Errorf("args %v lack --remote-debugging-pipe", a)
	}
	if err := NewChromium("web", ChromiumConfig{}, Common{}).Reload(); err == nil {
		t.Error("Reload without DevTools should fail")
	}
}

