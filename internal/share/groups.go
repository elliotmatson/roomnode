package share

import "encoding/json"

// Group is a set of settings that can be copied together. A room's name,
// network, passwords, orchestrator enrollment and phone links are never
// in a group.
type Group struct {
	ID      string
	Label   string
	Section string
	Keys    []string
	// Pictures are keys whose value is a picture file in a media area
	// (key -> area); the picture is copied too.
	Pictures map[string]string
}

// Groups are the settings rooms can copy.
var Groups = []Group{
	{ID: "idle", Label: "Idle screen", Section: "display",
		Keys:     []string{"idle_message_on", "idle_message", "idle_calendar_on", "idle_calendar", "idle_calendar_title", "idle_show_info", "idle_logo", "idle_background"},
		Pictures: map[string]string{"idle_logo": "logos", "idle_background": "backgrounds"}},
	{ID: "web", Label: "Web page", Section: "display", Keys: []string{"web_url", "web_zoom", "web_refresh"}},
	{ID: "airplay", Label: "AirPlay", Section: "display", Keys: []string{"airplay_enabled", "airplay_access", "airplay_fps"}},
	{ID: "screen", Label: "Screen output", Section: "display", Keys: []string{"resolution", "rotation", "mirror", "flip_vertical"}},
	{ID: "remote", Label: "Phone remote", Section: "remote", Keys: []string{"enabled"}},
	{ID: "updates", Label: "Software update", Section: "updates", Keys: []string{"channel", "auto", "auto_hour"}},
	{ID: "timezone", Label: "Time zone", Section: "system", Keys: []string{"timezone"}},
	{ID: "satellite", Label: "Companion Satellite", Section: "satellite", Keys: []string{"enabled", "host", "port", "channel", "version", "auto_update"}},
}

// GroupByID finds a group.
func GroupByID(id string) (Group, bool) {
	for _, g := range Groups {
		if g.ID == id {
			return g, true
		}
	}
	return Group{}, false
}

// Pick returns the group's keys from a section's settings (its Get, as
// JSON). ok is false when the section has none of them.
func (g Group) Pick(section json.RawMessage) (map[string]json.RawMessage, bool) {
	var all map[string]json.RawMessage
	if json.Unmarshal(section, &all) != nil {
		return nil, false
	}
	out := map[string]json.RawMessage{}
	for _, k := range g.Keys {
		if v, ok := all[k]; ok {
			out[k] = v
		}
	}
	return out, len(out) > 0
}

// Merge puts values (from Pick) into a section's settings, keeping every
// other key as it is.
func Merge(section json.RawMessage, values map[string]json.RawMessage) (json.RawMessage, error) {
	all := map[string]json.RawMessage{}
	if len(section) > 0 {
		if err := json.Unmarshal(section, &all); err != nil {
			return nil, err
		}
	}
	for k, v := range values {
		all[k] = v
	}
	return json.Marshal(all)
}
