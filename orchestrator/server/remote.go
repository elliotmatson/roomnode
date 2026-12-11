package server

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// presActionLabel names a presentation command in a room's history.
func presActionLabel(a fleetapi.PresentationArgs) string {
	switch a.Action {
	case "next":
		return "Next slide"
	case "previous":
		return "Previous slide"
	case "pause":
		return "Pause the presentation"
	case "resume":
		return "Resume the presentation"
	case "schedule":
		return "Back to schedule"
	case "source":
		return "Show " + a.Source
	case "play":
		what := "nothing"
		if a.ID != "" {
			what = "a presentation"
		}
		switch {
		case a.UntilNext:
			return "Play " + what + " until the schedule changes"
		case a.Minutes > 0:
			return fmt.Sprintf("Play %s for %s", what, minutesText(a.Minutes))
		}
		return "Play " + what + " until changed"
	}
	return "Presentation: " + a.Action
}

func minutesText(m int) string {
	switch {
	case m%60 == 0 && m == 60:
		return "1 hour"
	case m%60 == 0:
		return fmt.Sprintf("%d hours", m/60)
	}
	return fmt.Sprintf("%d minutes", m)
}

// idName is a presentation a room has.
type idName struct{ ID, Name string }

// roomPresentations lists the presentations a room is sent (its "any
// other time" one and every one its schedule names): the ones it can play.
func (s *Server) roomPresentations(ctx context.Context, d fleetapi.Device) []idName {
	raw, _, err := s.desiredConfig(ctx, d)
	if err != nil {
		return nil
	}
	var doc struct {
		Presentation struct {
			Presentations []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"presentations"`
		} `json:"presentation"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []idName
	for _, p := range doc.Presentation.Presentations {
		out = append(out, idName{p.ID, p.Name})
	}
	// The room's own presentations, made on its dashboard.
	if d.Presentation != nil {
		for _, p := range d.Presentation.Local {
			out = append(out, idName{p.ID, p.Name})
		}
	}
	return out
}
