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

// Field describes one setting for auto-generated dashboard forms.
type Field struct {
	Key      string   `json:"key"` // JSON key inside the section
	Label    string   `json:"label"`
	Type     string   `json:"type"` // "bool", "string", "int", "select", "password", "text"
	Help     string   `json:"help,omitempty"`
	Options  []string `json:"options,omitempty"` // for "select"
	Required bool     `json:"required,omitempty"`
}
