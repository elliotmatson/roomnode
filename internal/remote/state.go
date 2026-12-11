package remote

import (
	"fmt"
	"net/url"
	"time"

	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/remoteui"
	"github.com/elliotmatson/roomnode/internal/sources"
)

// State fills in what the phone remote shows about the room: sources,
// what plays, the slide on screen and the next one, and the presentations
// it can play (all it has). The caller adds the room's name, when access
// ends and whether there's a picture. Thumbnails are relative URLs,
// api/media/<sha256>, which the caller serves (MediaPath).
func (c *Controller) State(zone *time.Location) remoteui.State {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	st := remoteui.State{Live: true, Can: true, Presentations: []remoteui.Pres{}}
	cur := c.Sources.Status().Current
	st.Source = cur
	for _, s := range c.Sources.List() {
		if s.Kind == sources.KindPresentation || s.Kind == sources.KindSlides {
			continue
		}
		st.Sources = append(st.Sources, remoteui.Source{Name: s.Name, Label: remoteui.KindLabel(string(s.Kind))})
	}
	if c.Pres == nil {
		return st
	}
	for _, p := range c.Pres.List() {
		if p.Slides > 0 {
			st.Presentations = append(st.Presentations, remoteui.Pres{ID: p.ID, Name: p.Name})
		}
	}
	ps, _ := c.Pres.Status().(presentation.Status)
	st.Playing, st.Paused = ps.Playing, ps.Paused
	if ps.Override != "" {
		st.Override = remoteui.OverrideText(ps.Override, ps.By, ps.Until, zone)
	}
	st.Back = ps.Override != "" || ps.Paused || ps.OwnPlace ||
		(ps.Playing != "" && cur != sources.Presentation.Name && cur != "Idle")
	if n, ok := c.Pres.At(now()); ok {
		count := ps.Slides
		st.Slide = slideView(n.Item, n.Index, count)
		if n.Next != nil {
			st.Next = slideView(*n.Next, (n.Index+1)%max(count, 1), count)
		}
	}
	return st
}

func slideView(it presentation.Item, i, count int) *remoteui.Slide {
	s := &remoteui.Slide{Number: i + 1, Count: count}
	what := ""
	switch it.Type {
	case presentation.TypeImage:
		what = "Picture"
		if it.SHA256 != "" {
			s.Thumb = "api/media/" + it.SHA256
		}
	case presentation.TypeVideo:
		what = "Video"
	case presentation.TypeWeb:
		what = "Web page"
		if u, err := url.Parse(it.URL); err == nil && u.Host != "" {
			what = u.Host
		}
	case presentation.TypeNDI:
		what = it.Source
	case presentation.TypeStream:
		what = "Stream · " + presentation.StreamHost(it.URL)
	}
	if count > 0 {
		s.Label = fmt.Sprintf("%d of %d · %s", s.Number, count, what)
	} else {
		s.Label = what
	}
	return s
}

// MayShowMedia says whether a picture may be served to a phone: only one
// in a presentation the room has.
func (c *Controller) MayShowMedia(sum string) (string, bool) {
	if c.Pres == nil {
		return "", false
	}
	return c.Pres.MediaPath(sum)
}
