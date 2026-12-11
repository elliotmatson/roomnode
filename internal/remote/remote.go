// Package remote carries out the room controls that the dashboard, the
// orchestrator and the phone remote share: Previous, Pause, Next, play a
// presentation for a while, pick a source, and back to schedule
// (docs/design/remote.md).
package remote

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/elliotmatson/roomnode/internal/presentation"
	"github.com/elliotmatson/roomnode/internal/sources"
)

// Action is one control. Action is next, previous, pause, resume, play,
// source or schedule.
type Action struct {
	Action string `json:"action"`
	// play: the presentation ("" for nothing), for Minutes (0: until
	// changed) or until the schedule's next change.
	ID        string `json:"id,omitempty"`
	Minutes   int    `json:"minutes,omitempty"`
	UntilNext bool   `json:"until_next,omitempty"`
	// source: the source's name.
	Source string `json:"source,omitempty"`
	// By says who asked: "dashboard", "orchestrator", "link: Sam".
	By string `json:"by,omitempty"`
}

// Controller acts on the room's presentation player and sources.
type Controller struct {
	Pres    *presentation.Player
	Sources *sources.Manager
	Log     *slog.Logger
	Now     func() time.Time // default time.Now
	// Remote is the Phone remote setting: while it's off, actions from a
	// phone (FromPhone) are refused. nil: off.
	Remote *Settings
}

// ErrUnknownAction is an action name this room doesn't know.
var ErrUnknownAction = errors.New("unknown action")

// Do carries out a.
func (c *Controller) Do(a Action) error {
	if c.Pres == nil || c.Sources == nil {
		return errors.New("remote: not wired")
	}
	if FromPhone(a.By) && !c.Remote.On() {
		if c.Log != nil {
			c.Log.Warn("room control refused: phone remote is off", "action", a.Action, "by", a.By)
		}
		return ErrRemoteOff
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	var err error
	switch a.Action {
	case "next":
		err = c.Pres.Next()
	case "previous":
		err = c.Pres.Previous()
	case "pause":
		err = c.Pres.Pause()
	case "resume":
		err = c.Pres.Resume()
	case "play":
		var until time.Time
		switch {
		case a.UntilNext:
			until = c.Pres.NextChange()
		case a.Minutes > 0:
			until = now().Add(time.Duration(a.Minutes) * time.Minute)
		}
		if err = c.Pres.Play(a.ID, until, a.By); err == nil {
			c.Sources.SetPresentation(true)
			err = c.show(sources.Presentation.Name)
		}
	case "source":
		if a.Source == "" {
			return errors.New("no source given")
		}
		err = c.show(a.Source)
	case "schedule":
		c.Pres.BackToSchedule()
		name := "Idle"
		if c.Pres.PlayingID() != "" {
			name = sources.Presentation.Name
		}
		err = c.show(name)
	default:
		return fmt.Errorf("%w: %q", ErrUnknownAction, a.Action)
	}
	if c.Log != nil {
		c.Log.Info("room control", "action", a.Action, "id", a.ID, "source", a.Source, "by", a.By, "err", err)
	}
	return err
}

func (c *Controller) show(name string) error {
	if c.Sources.Status().Current == name {
		return nil
	}
	return c.Sources.Select(name)
}

// ScheduleMayShow says whether the schedule may put the Presentation
// source on screen: only over Idle. Any other source was picked by hand
// and holds until someone picks again or goes back to schedule.
func ScheduleMayShow(current string) bool {
	return current == "" || current == "Idle"
}
