package display

import (
	"testing"
	"time"

	"github.com/elliotmatson/roomnode/internal/sources"
)

func TestParseRules(t *testing.T) {
	rs, err := ParseRules(DefaultRules + "\n\n# comment\nCAM1 (Studio) lost after 2s -> Slides  # trailing\nAirPlay overrides all")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"AirPlay overrides web, slides, idle",
		"ndi lost after 5s -> Idle",
		"airplay lost -> Idle",
		"CAM1 (Studio) lost after 2s -> Slides",
		"AirPlay overrides all",
	}
	if len(rs) != len(want) {
		t.Fatalf("got %d rules", len(rs))
	}
	for i, r := range rs {
		if r.String() != want[i] {
			t.Errorf("rule %d = %q, want %q", i, r.String(), want[i])
		}
	}
	if rs[3].Source != "CAM1 (Studio)" || rs[3].Kind != "" || rs[1].Kind != sources.KindNDI {
		t.Fatalf("%+v %+v", rs[3], rs[1])
	}
	for _, bad := range []string{
		"AirPlay overrides",
		"AirPlay overrides tv",
		"ndi lost after soon -> Idle",
		"ndi lost ->",
		"ndi goes away -> Idle",
		"ndi lost quickly -> Idle",
	} {
		if _, err := ParseRules(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestDecide(t *testing.T) {
	rules, _ := ParseRules(DefaultRules)
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	web := sources.Source{Name: "Web", Kind: sources.KindWeb}
	idle := sources.Source{Name: "Idle", Kind: sources.KindIdle}
	airplay := sources.Source{Name: "AirPlay", Kind: sources.KindAirPlay}
	cam := sources.Source{Name: "CAM1", Kind: sources.KindNDI, Target: "CAM1"}
	on := Signal{Connected: true, Since: t0}
	off := Signal{Since: t0}

	for _, tc := range []struct {
		name     string
		mode     string
		sel      sources.Source
		selAt    time.Duration // after t0
		now      time.Duration // after t0
		live     map[string]Signal
		want     string
		wantRule int
		recheck  time.Duration
	}{
		{name: "nothing live shows selection", sel: web, live: nil, want: "Web", wantRule: -1},
		{name: "airplay connected overrides web", sel: web, live: map[string]Signal{"AirPlay": on}, want: "AirPlay", wantRule: 0},
		{name: "airplay connected overrides idle", sel: idle, live: map[string]Signal{"AirPlay": on}, want: "AirPlay", wantRule: 0},
		{name: "airplay does not override NDI", sel: cam, live: map[string]Signal{"AirPlay": on, "CAM1": on}, want: "CAM1", wantRule: -1},
		{name: "manual mode ignores rules", mode: ModeManual, sel: web, live: map[string]Signal{"AirPlay": on}, want: "Web", wantRule: -1},
		{name: "ndi lost within grace keeps ndi", sel: cam, now: 3 * time.Second, live: map[string]Signal{"CAM1": off}, want: "CAM1", wantRule: -1, recheck: 2 * time.Second},
		{name: "ndi lost past grace falls back", sel: cam, now: 6 * time.Second, live: map[string]Signal{"CAM1": off}, want: "Idle", wantRule: 1},
		{name: "ndi grace counts from selection", sel: cam, selAt: 4 * time.Second, now: 6 * time.Second, live: map[string]Signal{"CAM1": off}, want: "CAM1", wantRule: -1, recheck: 3 * time.Second},
		{name: "ndi never seen falls back", sel: cam, now: 10 * time.Second, live: nil, want: "Idle", wantRule: 1},
		{name: "ndi with signal stays", sel: cam, now: time.Hour, live: map[string]Signal{"CAM1": on}, want: "CAM1", wantRule: -1},
		{name: "airplay selected, no phone shows idle", sel: airplay, live: map[string]Signal{"AirPlay": off}, want: "Idle", wantRule: 2},
		{name: "airplay selected, phone connected", sel: airplay, live: map[string]Signal{"AirPlay": on}, want: "AirPlay", wantRule: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			if mode == "" {
				mode = ModeAuto
			}
			d := Decide(Input{Mode: mode, Selected: tc.sel, SelectedAt: t0.Add(tc.selAt), Now: t0.Add(tc.now), Live: tc.live, Rules: rules})
			if d.Show != tc.want || d.Rule != tc.wantRule || d.Recheck != tc.recheck {
				t.Fatalf("got %+v, want show=%s rule=%d recheck=%v", d, tc.want, tc.wantRule, tc.recheck)
			}
		})
	}
}

func TestDecideRuleOrder(t *testing.T) {
	// The first matching rule wins: with the fallback first, a lost NDI
	// source goes to Slides even though AirPlay overrides everything.
	rules, _ := ParseRules("ndi lost -> Slides\nAirPlay overrides all")
	in := Input{Mode: ModeAuto, Selected: sources.Source{Name: "CAM1", Kind: sources.KindNDI},
		Live: map[string]Signal{"AirPlay": {Connected: true}}, Rules: rules, Now: time.Unix(100, 0)}
	if d := Decide(in); d.Show != "Slides" || d.Rule != 0 {
		t.Fatalf("%+v", d)
	}
	rules, _ = ParseRules("AirPlay overrides all\nndi lost -> Slides")
	in.Rules = rules
	if d := Decide(in); d.Show != "AirPlay" || d.Rule != 0 {
		t.Fatalf("%+v", d)
	}
}
