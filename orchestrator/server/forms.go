package server

// Settings forms. Both a room's live settings and the fleet layers (every
// room, a group, one room) are drawn with the shared renderer in
// internal/ui (ui.Views, the "rn-field" templates, ui.Parse), so a section
// looks and behaves the same here as on the room's own dashboard.
//
// Only field types the renderer knows are put in a form. A field of any
// other type is left out of the form and out of what the form sends, so a
// newer device's setting can't be overwritten with a text box's string; it
// stays editable in the layer pages' JSON editor.
//
// Secrets: a password field is never filled in. Left blank it keeps the
// stored value (ui.Parse hands back the current value: the real one in a
// layer, the mask on a room's live settings, which the room ignores).

import (
	"fmt"
	"maps"
	"net/url"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
	"github.com/elliotmatson/roomnode/internal/ui"
)

// renderableTypes are the config.Field types ui.Views and ui.Parse handle.
var renderableTypes = map[string]bool{
	"": true, "string": true, "text": true, "int": true, "bool": true,
	"select": true, "password": true, "list": true, "checklist": true, "chips": true, "table": true,
}

func renderable(f config.Field) bool {
	if f.Key == "" || !renderableTypes[f.Type] {
		return false
	}
	if f.Type == "table" {
		if len(f.Columns) == 0 {
			return false
		}
		for _, c := range f.Columns {
			if c.Type == "table" || c.Type == "checklist" || c.Type == "chips" || c.Type == "list" || !renderable(c) {
				return false
			}
		}
	}
	return true
}

// formFields is the part of a section's fields a form can show.
func formFields(fields []config.Field) []config.Field {
	out := make([]config.Field, 0, len(fields))
	for _, f := range fields {
		if renderable(f) {
			out = append(out, f)
		}
	}
	return out
}

// ---- a room's live settings ----

// parseSettingsForm reads a room's settings form into the values of a
// set_section command: only the keys of the given (renderable) fields, and
// no secret left unchanged. vals is what to show again if the save fails.
func parseSettingsForm(fields []config.Field, cur map[string]any, form url.Values) (send, vals map[string]any, errs ui.FieldErrors) {
	vals, errs = ui.Parse("", fields, cur, form)
	send = map[string]any{}
	for _, f := range fields {
		v, ok := vals[f.Key]
		if !ok {
			continue // e.g. an empty number: the room keeps its value
		}
		if s, isStr := v.(string); isStr && f.Type == "password" && (s == "" || s == fleetapi.Masked) {
			continue
		}
		send[f.Key] = v
	}
	return send, vals, errs
}

// errorSummary is the page-level message for a form with field errors.
func errorSummary(errs ui.FieldErrors) string {
	if len(errs) == 1 {
		for _, m := range errs {
			return m
		}
	}
	return "Some settings need fixing. They're marked below."
}

// ---- fleet layers ----

// layerScope is the "Set for ..." wording of each layer.
func layerScope(kind string) string {
	switch kind {
	case "profile":
		return "this profile"
	case "device":
		return "this room"
	}
	return "every room"
}

// layerField is one field of a layer page: the "Set for ..." tick box and
// the shared field control under it.
type layerField struct {
	ui.FieldView
	On     bool   // this layer sets the field
	OnName string // name of the tick box
	OnID   string
	Scope  string // "every room", "this profile", "this room"
}

func layerPrefix(section string) string { return "L." + section + "." }

func layerOnName(section, key string) string { return "on." + section + "." + key }

// layerFields builds the controls for one section of a layer. vals is the
// layer's section; a field is ticked when on says so, or (on == nil) when
// the layer has its key.
func layerFields(kind, section string, fields []config.Field, vals map[string]any, errs ui.FieldErrors, on map[string]bool) []layerField {
	views := ui.Views(layerPrefix(section), fields, vals, errs)
	out := make([]layerField, len(views))
	for i, v := range views {
		set := on[v.Key]
		if on == nil {
			_, set = vals[v.Key]
		}
		out[i] = layerField{FieldView: v, On: set, OnName: layerOnName(section, v.Key), OnID: v.ID + "-on", Scope: layerScope(kind)}
	}
	return out
}

// tickedFields are the fields whose "Set for ..." box is ticked in form.
func tickedFields(section string, fields []config.Field, form url.Values) (ticked []config.Field, on map[string]bool) {
	on = map[string]bool{}
	for _, f := range fields {
		if form.Has(layerOnName(section, f.Key)) {
			ticked = append(ticked, f)
			on[f.Key] = true
		}
	}
	return ticked, on
}

// applyLayerForm updates one section of a config layer from a layer page.
// A field whose tick box is off is removed from the layer; a ticked one
// takes the submitted value (a blank password keeps the stored one). Keys
// the form doesn't cover (other fields, unrenderable types) are left
// alone. On errors sec is not changed; the returned values are what was
// submitted, to show again.
func applyLayerForm(sec map[string]any, section string, fields []config.Field, form url.Values) (map[string]any, ui.FieldErrors) {
	ticked, on := tickedFields(section, fields, form)
	next, errs := ui.Parse(layerPrefix(section), ticked, sec, form)
	if errs == nil {
		errs = ui.FieldErrors{}
	}
	for _, f := range ticked {
		if _, ok := next[f.Key]; ok || errs[f.Key] != "" {
			continue
		}
		label := f.Label
		if label == "" {
			label = f.Key
		}
		if f.Type == "password" {
			errs[f.Key] = label + ": type the value to use, or untick the box above it."
		} else {
			errs[f.Key] = label + ": enter a value, or untick the box above it."
		}
	}
	for _, f := range fields {
		if !on[f.Key] {
			delete(next, f.Key)
		}
	}
	if len(errs) > 0 {
		return next, errs
	}
	clear(sec)
	maps.Copy(sec, next)
	return next, nil
}

// sectionErrorText is a section's field errors for the page summary.
func sectionErrorText(title string, errs ui.FieldErrors) string {
	return fmt.Sprintf("%s: %s", title, errs.Error())
}
