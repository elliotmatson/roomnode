package players

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// devtools talks to Chromium over --remote-debugging-pipe: Chromium reads
// commands on its fd 3 and writes replies on fd 4, each a JSON message
// ended by a NUL byte. No network port is opened.
type devtools struct {
	mu     sync.Mutex
	w      *os.File // our end of Chromium's fd 3
	r      *os.File // our end of Chromium's fd 4
	nextID int
	wait   map[int]chan devtoolsReply
}

type devtoolsReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// files makes the pipes for one Chromium start and returns Chromium's
// ends (fd 3, fd 4). Pipes of an earlier start are closed.
func (d *devtools) files() ([]*os.File, error) {
	toR, toW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromR, fromW, err := os.Pipe()
	if err != nil {
		toR.Close()
		toW.Close()
		return nil, err
	}
	d.mu.Lock()
	if d.w != nil {
		d.w.Close()
		d.r.Close()
	}
	d.w, d.r = toW, fromR
	d.wait = map[int]chan devtoolsReply{}
	d.mu.Unlock()
	go d.read(fromR)
	return []*os.File{toR, fromW}, nil
}

// read routes replies to their callers until the pipe closes.
func (d *devtools) read(r io.Reader) {
	br := bufio.NewReader(r)
	for {
		msg, err := br.ReadBytes(0)
		if err != nil {
			return
		}
		var m struct {
			ID int `json:"id"`
			devtoolsReply
		}
		if json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &m) != nil || m.ID == 0 {
			continue // an event
		}
		d.mu.Lock()
		ch := d.wait[m.ID]
		delete(d.wait, m.ID)
		d.mu.Unlock()
		if ch != nil {
			ch <- m.devtoolsReply
		}
	}
}

// call sends one command and waits for its reply.
func (d *devtools) call(session, method string, params any) (json.RawMessage, error) {
	d.mu.Lock()
	if d.w == nil {
		d.mu.Unlock()
		return nil, errors.New("devtools: browser not started")
	}
	d.nextID++
	id := d.nextID
	ch := make(chan devtoolsReply, 1)
	d.wait[id] = ch
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	b, _ := json.Marshal(msg)
	_, err := d.w.Write(append(b, 0))
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case rep := <-ch:
		if rep.Error != nil {
			return nil, fmt.Errorf("devtools %s: %s", method, rep.Error.Message)
		}
		return rep.Result, nil
	case <-time.After(5 * time.Second):
		d.mu.Lock()
		delete(d.wait, id)
		d.mu.Unlock()
		return nil, fmt.Errorf("devtools %s: no reply", method)
	}
}

// pageSession attaches to the browser's page and returns the session, to
// be detached with detach.
func (d *devtools) pageSession() (string, error) {
	res, err := d.call("", "Target.getTargets", nil)
	if err != nil {
		return "", err
	}
	var t struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(res, &t); err != nil {
		return "", err
	}
	for _, ti := range t.TargetInfos {
		if ti.Type != "page" {
			continue
		}
		res, err := d.call("", "Target.attachToTarget", map[string]any{"targetId": ti.TargetID, "flatten": true})
		if err != nil {
			return "", err
		}
		var a struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(res, &a); err != nil {
			return "", err
		}
		return a.SessionID, nil
	}
	return "", errors.New("devtools: no page")
}

func (d *devtools) detach(session string) {
	d.call("", "Target.detachFromTarget", map[string]any{"sessionId": session})
}

// loaded reports whether the page has finished loading the URL it was
// opened with (not the blank page Chromium starts on).
func (d *devtools) loaded() (bool, error) {
	s, err := d.pageSession()
	if err != nil {
		return false, err
	}
	defer d.detach(s)
	res, err := d.call(s, "Runtime.evaluate", map[string]any{
		"expression":    `document.readyState === "complete" && location.href !== "about:blank"`,
		"returnByValue": true,
	})
	if err != nil {
		return false, err
	}
	var r struct {
		Result struct {
			Value bool `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return false, err
	}
	return r.Result.Value, nil
}

// reload reloads the browser's page, as F5 would.
func (d *devtools) reload() error {
	res, err := d.call("", "Target.getTargets", nil)
	if err != nil {
		return err
	}
	var t struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(res, &t); err != nil {
		return err
	}
	for _, ti := range t.TargetInfos {
		if ti.Type != "page" {
			continue
		}
		res, err := d.call("", "Target.attachToTarget", map[string]any{"targetId": ti.TargetID, "flatten": true})
		if err != nil {
			return err
		}
		var a struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(res, &a); err != nil {
			return err
		}
		_, err = d.call(a.SessionID, "Page.reload", map[string]any{"ignoreCache": true})
		d.call("", "Target.detachFromTarget", map[string]any{"sessionId": a.SessionID})
		return err
	}
	return errors.New("devtools: no page to reload")
}
