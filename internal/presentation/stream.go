package presentation

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

// TypeStream is a live HLS stream (URL, usually ending in .m3u8), played
// in the presentation page: muted unless the slide has Sound.
const TypeStream = "stream"

// ErrStreamURL: a stream needs an http or https address.
var ErrStreamURL = errors.New("a stream needs an http:// or https:// address (usually ending in .m3u8)")

// streamURL checks a stream's address.
func streamURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(raw) > 2000 {
		return "", ErrStreamURL
	}
	return raw, nil
}

// StreamHost is how a stream is named to people: its host.
func StreamHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// AddStream appends a stream slide to presentation id.
func (p *Player) AddStream(id, raw string) error {
	u, err := streamURL(raw)
	if err != nil {
		return err
	}
	return p.updateLocal(id, func(pr *Presentation) error {
		if len(pr.Slides) >= maxLocalSlides {
			return ErrFull
		}
		pr.Slides = append(pr.Slides, Slide{Type: TypeStream, URL: u})
		return nil
	})
}

// streamTrouble is a stream the screen couldn't play, and when it said so.
type streamTrouble struct {
	msg string
	at  time.Time
}

// streamForget is how long a stream's trouble is kept without news: the
// page reports again while it keeps failing.
const streamForget = 2 * time.Minute

// StreamProblem records that the screen couldn't play the stream at raw
// (msg), or ("" msg) that it plays.
func (p *Player) StreamProblem(raw, msg string) {
	if len(msg) > 200 {
		msg = msg[:200]
	}
	p.mu.Lock()
	if p.streams == nil {
		p.streams = map[string]streamTrouble{}
	}
	if msg == "" {
		delete(p.streams, raw)
	} else {
		if _, ok := p.streams[raw]; !ok {
			p.opt.Log.Warn("presentation stream", "url", raw, "err", msg)
		}
		p.streams[raw] = streamTrouble{msg: msg, at: p.opt.Now()}
	}
	p.mu.Unlock()
	p.checkProblems()
}

// checkProblems calls OnProblems when the problems changed since it last
// did.
func (p *Player) checkProblems() {
	st := p.Status().(Status)
	sig := strings.Join(st.Problems, "\n")
	p.mu.Lock()
	changed := sig != p.lastSig
	p.lastSig = sig
	p.mu.Unlock()
	if changed && p.opt.OnProblems != nil {
		p.opt.OnProblems()
	}
}

// streamProblemsLocked lists streams the screen recently couldn't play.
func (p *Player) streamProblemsLocked() []string {
	var out []string
	now := p.opt.Now()
	for raw, t := range p.streams {
		if now.Sub(t.at) > streamForget {
			delete(p.streams, raw)
			continue
		}
		out = append(out, fmt.Sprintf("Can't play the stream from %s: %s.", StreamHost(raw), strings.TrimSuffix(t.msg, ".")))
	}
	sort.Strings(out)
	return out
}
