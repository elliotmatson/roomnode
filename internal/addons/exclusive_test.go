package addons

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/store"
)

// Companion and Satellite share the Stream Decks, so only one may be on,
// whether the change comes from the dashboard (Set) or the fleet (Import).
func TestCompanionAndSatelliteAreExclusive(t *testing.T) {
	r := newRig()
	st := store.New(filepath.Join(t.TempDir(), "config.json"), nil)
	secs := All(r.env)
	if err := st.Register(secs...); err != nil {
		t.Fatal(err)
	}
	if err := st.Set("companion", json.RawMessage(`{"enabled":true}`)); err != nil {
		t.Fatal(err)
	}
	r.svc.Reset()
	r.inst.Calls = nil

	err := st.Set("satellite", json.RawMessage(`{"enabled":true,"host":"10.0.0.9"}`))
	if err == nil || !strings.Contains(err.Error(), "turn the other one off first") {
		t.Fatalf("err = %v", err)
	}
	if len(r.svc.Calls) != 0 || len(r.inst.Calls) != 0 {
		t.Errorf("refused change had side effects: %v %v", r.svc.Calls, r.inst.Calls)
	}
	// The dashboard explains why Satellite is off.
	sat, _ := st.Section("satellite")
	if b := sat.Status().(Status).Blocked; !strings.Contains(b, "Bitfocus Companion is on") {
		t.Errorf("blocked = %q", b)
	}
	// Other Satellite settings can still be saved while it is off.
	if err := st.Set("satellite", json.RawMessage(`{"host":"10.0.0.9"}`)); err != nil {
		t.Errorf("saving an off Satellite: %v", err)
	}

	// A fleet import that turns both on fails before anything is applied.
	r.svc.Reset()
	if err := st.Set("companion", json.RawMessage(`{"enabled":false}`)); err != nil {
		t.Fatal(err)
	}
	r.svc.Reset()
	err = st.Import(map[string]json.RawMessage{
		"companion": json.RawMessage(`{"enabled":true}`),
		"satellite": json.RawMessage(`{"enabled":true,"host":"10.0.0.9"}`),
	})
	if err == nil {
		t.Fatal("import turning both on succeeded")
	}
	if len(r.svc.Calls) != 0 {
		t.Errorf("import half-applied: %v", r.svc.Calls)
	}
	comp, _ := st.Section("companion")
	if comp.(*Addon[CompanionSettings]).Settings().Enabled {
		t.Error("companion left on")
	}

	// Switching over in one import is fine.
	if err := st.Import(map[string]json.RawMessage{
		"companion": json.RawMessage(`{"enabled":false}`),
		"satellite": json.RawMessage(`{"enabled":true,"host":"10.0.0.9"}`),
	}); err != nil {
		t.Fatalf("switch-over import: %v", err)
	}
	if !sat.(*Addon[SatelliteSettings]).Settings().Enabled {
		t.Error("satellite not on")
	}
	// And now Companion is the one refused.
	if err := st.Set("companion", json.RawMessage(`{"enabled":true}`)); err == nil {
		t.Error("companion turned on alongside satellite")
	}
}
