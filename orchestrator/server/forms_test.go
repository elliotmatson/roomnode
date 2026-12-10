package server

import (
	"net/url"
	"testing"

	"github.com/elliotmatson/roomnode/internal/config"
)

func TestFormFieldsOnlyRenderable(t *testing.T) {
	fields := []config.Field{
		{Key: "a", Type: "string"}, {Key: "b"}, {Key: "c", Type: "list"}, {Key: "d", Type: "checklist"},
		{Key: "e", Type: "table", Columns: []config.Field{{Key: "x", Type: "int"}}},
		{Key: "f", Type: "table"}, // no columns
		{Key: "g", Type: "table", Columns: []config.Field{{Key: "x", Type: "matrix"}}},
		{Key: "h", Type: "matrix"}, {Type: "string"}, // unknown type, no key
		{Key: "i", Type: "chips"},
	}
	var got string
	for _, f := range formFields(fields) {
		got += f.Key
	}
	if got != "abcdei" {
		t.Fatalf("formFields kept %q, want abcdei", got)
	}
}

func TestParseSettingsFormDropsUnchangedSecret(t *testing.T) {
	fields := []config.Field{{Key: "k", Label: "Key", Type: "password"}, {Key: "n", Label: "N", Type: "int"}, {Key: "s", Label: "S"}}
	cur := map[string]any{"k": "********", "n": 3.0, "s": "x", "other": true}
	send, _, errs := parseSettingsForm(fields, cur, url.Values{"k": {""}, "n": {""}, "s": {"y"}})
	if errs != nil || len(send) != 1 || send["s"] != "y" {
		t.Fatalf("send = %v, errs = %v", send, errs)
	}
	send, _, _ = parseSettingsForm(fields, cur, url.Values{"k": {"new"}, "n": {"4"}, "s": {"y"}})
	if send["k"] != "new" || send["n"] != 4 || send["other"] != nil {
		t.Fatalf("send = %v", send)
	}
}
