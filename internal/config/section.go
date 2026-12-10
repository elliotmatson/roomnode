// Package config defines how roomnode features expose their settings to the
// dashboard, the orchestrator and the on-disk config store.
//
// Every feature (display, each add-on, network, auth...) implements Section.
// The store keeps one JSON document per device:
//
//	{ "display": {...}, "satellite": {...}, "nut": {...}, ... }
//
// keyed by Section.Name(), and calls Set on startup and whenever a value
// changes from the dashboard or the orchestrator.
package config

import "encoding/json"

// Section is one configurable feature.
type Section interface {
	// Name is the stable JSON key, lower-case, e.g. "satellite".
	Name() string
	// Title is the human label shown in the dashboard, e.g. "Companion Satellite".
	Title() string
	// Get returns the current settings as a JSON-serialisable value.
	Get() any
	// Set validates and applies new settings. It must reject invalid input
	// without changing anything, and be safe to call with the same value twice.
	Set(raw json.RawMessage) error
	// Status reports live state for the dashboard (running, errors, versions).
	Status() any
}

// Schema is optional: a Section that implements it can describe its fields
// so the dashboard can render a form without custom UI code.
type Schema interface {
	Fields() []Field
}

// Field describes one setting for auto-generated dashboard forms
// (rendered by internal/ui). Types:
//
//	"bool"      on/off switch
//	"string"    one line of text
//	"int"       whole number (Min/Max optional)
//	"select"    one of Choices (or Options)
//	"password"  secret; left blank it keeps the stored value
//	"text"      several lines of free text
//	"list"      one item per line; submitted as a JSON array of strings
//	"checklist" any number of Choices, ticked; a JSON array of their values
//	"table"     rows of Columns; submitted as a JSON array of objects
type Field struct {
	Key      string   `json:"key"` // JSON key inside the section
	Label    string   `json:"label"`
	Type     string   `json:"type"`
	Help     string   `json:"help,omitempty"`
	Options  []string `json:"options,omitempty"` // for "select" when values are their own labels
	Required bool     `json:"required,omitempty"`

	// Choices are labelled options for "select"; they take precedence
	// over Options.
	Choices []Option `json:"choices,omitempty"`
	// Placeholder is shown in an empty input.
	Placeholder string `json:"placeholder,omitempty"`
	// Min and Max bound "int" fields.
	Min *int `json:"min,omitempty"`
	Max *int `json:"max,omitempty"`
	// Group splits a large section into dashboard pages, e.g. the display
	// section's "airplay" and "slides" fields. Empty: the section's main page.
	Group string `json:"group,omitempty"`
	// Columns describe one row of a "table" field.
	Columns []Field `json:"columns,omitempty"`
	// Advanced fields are tucked away under "More settings".
	Advanced bool `json:"advanced,omitempty"`
	// Upload, on a "select" or "picture" field of pictures, adds an Upload
	// button that saves a picture to this media area and picks it.
	Upload string `json:"upload,omitempty"`
	// ShowIf, "key=value" or "key=v1|v2", shows the field only while
	// another field of the same form has one of those values.
	ShowIf string `json:"show_if,omitempty"`
	// Hidden fields are left out of the dashboard's settings forms: a
	// page sets them with its own controls (Tailscale's Connect button).
	Hidden bool `json:"hidden,omitempty"`
}

// Option is one labelled choice of a "select" field.
type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
	// Image (a picture's URL) or Swatch (a CSS colour) is shown for the
	// choice in a "picture" field.
	Image  string `json:"image,omitempty"`
	Swatch string `json:"swatch,omitempty"`
}

// Int returns a pointer to n, for Field.Min and Field.Max.
func Int(n int) *int { return &n }

// ChoiceList returns the field's choices: Choices, or Options as
// value=label pairs.
func (f Field) ChoiceList() []Option {
	if len(f.Choices) > 0 {
		return f.Choices
	}
	out := make([]Option, len(f.Options))
	for i, o := range f.Options {
		out[i] = Option{Value: o, Label: o}
	}
	return out
}
