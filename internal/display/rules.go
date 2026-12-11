package display

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/elliotmatson/roomnode/internal/sources"
)

// Rules decide what is actually on screen given what the operator selected
// and which sources have live signal. They are written one per line:
//
//	AirPlay overrides web, presentation, idle   # when AirPlay is connected and the
//	                                      # selection is one of these kinds, show AirPlay
//	AirPlay overrides all                 # ... whatever is selected
//	ndi lost after 5s -> Idle             # selected NDI source has no signal for 5s: show Idle
//	airplay lost -> Idle                  # AirPlay selected but no phone connected: show Idle
//
// The left side of "lost" is a source kind (ndi, airplay, web, presentation) or a
// source name. Blank lines and "#" comments are ignored.
//
// Order: in "auto" mode the rules are tried top to bottom and the first one
// that matches wins; if none match, the selection is shown. In "manual"
// mode rules are ignored and the selection is always shown.

// RuleType is override or fallback.
type RuleType string

const (
	Override RuleType = "override"
	Fallback RuleType = "fallback"
)

// Rule is one parsed priority rule.
type Rule struct {
	Type RuleType
	// Override: Source is shown when connected and the selected kind is in
	// Over (empty Over = any selection).
	Source string
	Over   []sources.Kind
	// Fallback: applies when the selection has kind Kind (or name Source)
	// and has had no signal for After; then Show is shown.
	Kind  sources.Kind
	Show  string
	After time.Duration
}

func (r Rule) String() string {
	switch r.Type {
	case Override:
		if len(r.Over) == 0 {
			return r.Source + " overrides all"
		}
		ks := make([]string, len(r.Over))
		for i, k := range r.Over {
			ks[i] = string(k)
		}
		return r.Source + " overrides " + strings.Join(ks, ", ")
	default:
		who := string(r.Kind)
		if who == "" {
			who = r.Source
		}
		s := who + " lost"
		if r.After > 0 {
			s += " after " + r.After.String()
		}
		return s + " -> " + r.Show
	}
}

// DefaultRules is the rule set with AirPlay override on.
const DefaultRules = `AirPlay overrides all
ndi lost after 5s -> Idle
airplay lost -> Idle`

// ndiGrace is how long a selected NDI source may have no signal before
// the idle screen is shown. Tests shorten it.
var ndiGrace = 5 * time.Second

// rulesFor builds the fixed rule set from the settings: AirPlay takes the
// screen when airplay_override is on; a selected source without signal
// (NDI after ndiGrace, AirPlay at once) falls back to the idle screen.
// Users don't edit rules any more; older versions' rule text is migrated
// to airplay_override by parseSettings.
func rulesFor(s Settings) []Rule {
	var out []Rule
	if s.AirPlayOverride && s.AirPlayEnabled {
		out = append(out, Rule{Type: Override, Source: "AirPlay"})
	}
	return append(out,
		Rule{Type: Fallback, Kind: sources.KindNDI, Show: "Idle", After: ndiGrace},
		Rule{Type: Fallback, Kind: sources.KindAirPlay, Show: "Idle"},
	)
}

var kinds = []sources.Kind{sources.KindNDI, sources.KindAirPlay, sources.KindWeb, sources.KindIdle, sources.KindPresentation}

func parseKind(s string) (sources.Kind, bool) {
	k := sources.Kind(strings.ToLower(strings.TrimSpace(s)))
	if k == sources.KindSlides {
		k = sources.KindPresentation // Slides became the room's own presentations
	}
	return k, slices.Contains(kinds, k)
}

// ParseRules parses rule text (see package docs above).
func ParseRules(text string) ([]Rule, error) {
	var out []Rule
	for n, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		r, err := parseRule(line)
		if err != nil {
			return nil, fmt.Errorf("rule line %d %q: %w", n+1, line, err)
		}
		out = append(out, r)
	}
	return out, nil
}

func parseRule(line string) (Rule, error) {
	lower := strings.ToLower(line)
	if i := strings.Index(lower, " overrides "); i > 0 {
		r := Rule{Type: Override, Source: strings.TrimSpace(line[:i])}
		rest := strings.TrimSpace(lower[i+len(" overrides "):])
		if rest == "" {
			return r, fmt.Errorf("missing kinds after overrides (use \"all\")")
		}
		if rest != "all" && rest != "*" {
			for _, f := range strings.Split(rest, ",") {
				k, ok := parseKind(f)
				if !ok {
					return r, fmt.Errorf("unknown kind %q (want ndi, airplay, web, presentation, idle)", strings.TrimSpace(f))
				}
				r.Over = append(r.Over, k)
			}
		}
		return r, nil
	}
	arrow := strings.Index(line, "->")
	li := strings.Index(lower, " lost")
	if arrow < 0 || li <= 0 || li > arrow {
		return Rule{}, fmt.Errorf(`want "<source> overrides <kinds>" or "<kind|source> lost [after <dur>] -> <source>"`)
	}
	r := Rule{Type: Fallback, Show: strings.TrimSpace(line[arrow+2:])}
	if r.Show == "" {
		return r, fmt.Errorf("missing source after ->")
	}
	who := strings.TrimSpace(line[:li])
	if k, ok := parseKind(who); ok {
		r.Kind = k
	} else {
		r.Source = who
	}
	mid := strings.Fields(strings.TrimSpace(lower[li+len(" lost") : arrow]))
	switch {
	case len(mid) == 0:
	case len(mid) == 2 && mid[0] == "after":
		d, err := time.ParseDuration(mid[1])
		if err != nil || d < 0 {
			return r, fmt.Errorf("bad duration %q", mid[1])
		}
		r.After = d
	default:
		return r, fmt.Errorf("unexpected %q between lost and ->", strings.Join(mid, " "))
	}
	return r, nil
}

// Signal is whether a source is delivering video, and since when.
type Signal struct {
	Connected bool
	Since     time.Time
}

// Modes.
const (
	ModeAuto   = "auto"
	ModeManual = "manual"
)

// Input is everything the rule engine looks at.
type Input struct {
	Mode       string
	Selected   sources.Source
	SelectedAt time.Time
	Now        time.Time
	Live       map[string]Signal // by source name
	Rules      []Rule
}

// Decision is what to show.
type Decision struct {
	Show   string // source name
	Rule   int    // index of the matching rule, -1 if none
	Reason string
	// Recheck > 0 means a rule may start matching after this long with no
	// other change (a fallback grace period is running).
	Recheck time.Duration
}

// Decide applies the rules. It is pure: same input, same answer.
func Decide(in Input) Decision {
	d := Decision{Show: in.Selected.Name, Rule: -1, Reason: "selected"}
	if in.Mode == ModeManual {
		d.Reason = "manual mode"
		return d
	}
	for i, r := range in.Rules {
		switch r.Type {
		case Override:
			if r.Source == in.Selected.Name || !in.Live[r.Source].Connected {
				continue
			}
			if len(r.Over) > 0 && !slices.Contains(r.Over, in.Selected.Kind) {
				continue
			}
			return Decision{Show: r.Source, Rule: i, Reason: r.String(), Recheck: d.Recheck}
		case Fallback:
			if r.Show == in.Selected.Name {
				continue
			}
			if (r.Kind != "" && r.Kind != in.Selected.Kind) || (r.Kind == "" && r.Source != in.Selected.Name) {
				continue
			}
			sig := in.Live[in.Selected.Name]
			if sig.Connected {
				continue
			}
			since := sig.Since
			if in.SelectedAt.After(since) {
				since = in.SelectedAt
			}
			if lost := in.Now.Sub(since); lost < r.After {
				if wait := r.After - lost; d.Recheck == 0 || wait < d.Recheck {
					d.Recheck = wait
				}
				continue
			}
			return Decision{Show: r.Show, Rule: i, Reason: r.String(), Recheck: d.Recheck}
		}
	}
	return d
}
