package ui

import (
	"bytes"
	"encoding/json"
	"html/template"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/elliotmatson/roomnode/internal/config"
)

var testFields = []config.Field{
	{Key: "enabled", Label: "Turn on", Type: "bool"},
	{Key: "name", Label: "Name", Type: "string", Required: true},
	{Key: "port", Label: "Port", Type: "int", Min: config.Int(1), Max: config.Int(65535)},
	{Key: "rotation", Label: "Rotation", Type: "select", Choices: []config.Option{{Value: "0", Label: "Normal"}, {Value: "90", Label: "Right"}}},
	{Key: "mode", Label: "Mode", Type: "select", Options: []string{"a", "b"}},
	{Key: "secret", Label: "Key", Type: "password"},
	{Key: "tags", Label: "Tags", Type: "list"},
	{Key: "users", Label: "Users", Type: "table", Columns: []config.Field{
		{Key: "name", Label: "Name", Type: "string"},
		{Key: "password", Label: "Password", Type: "password"},
		{Key: "role", Label: "Role", Type: "select", Options: []string{"primary", "secondary"}},
	}},
	{Key: "debug", Label: "Debug", Type: "bool", Advanced: true},
}

func current(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	d := json.NewDecoder(strings.NewReader(`{"enabled":true,"name":"Hall","port":80,"rotation":90,"mode":"a",
		"secret":"********","tags":["x","y"],"users":[{"name":"mon","password":"********","role":"primary"}],"other":"kept"}`))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRenderForm(t *testing.T) {
	tpl, err := Templates(template.New("x"))
	if err != nil {
		t.Fatal(err)
	}
	views := Views("", testFields, current(t), FieldErrors{"port": "Port must be between 1 and 65535."})
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, "rn-fields", views); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, want := range []string{
		`name="enabled" value="on" checked`,
		`name="name" aria-label="Name" value="Hall"`,
		`type="number" inputmode="numeric" name="port" aria-label="Port" value="80" min="1" max="65535"`,
		`<option value="90" selected>Right</option>`,
		`<option value="a" selected>a</option>`,
		`type="password" name="secret"`,
		`Saved. Leave blank to keep it`,
		">x\ny</textarea>",
		`name="users.0.name" aria-label="Name" value="mon"`,
		`name="users.1.name" aria-label="Name" value=""`, // blank row
		`<option value="primary" selected>primary</option>`,
		`class="rn-error" role="alert">Port must be between 1 and 65535.`,
		`<details class="rn-more">`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(html, "********") {
		t.Error("secret placeholder rendered into the page")
	}
}

func TestParseForm(t *testing.T) {
	cur := current(t)
	form := url.Values{
		"name":           {" Chapel "},
		"port":           {"8080"},
		"rotation":       {"0"},
		"mode":           {"b"},
		"secret":         {""}, // keep
		"tags":           {"one\r\n\r\n two \n"},
		"users.0.name":   {"mon"},
		"users.0.role":   {"primary"},
		"users.1.name":   {"new"},
		"users.1.role":   {"secondary"},
		"users.2.name":   {""}, // blank row
		"users.1000.pwd": {"x"},
	}
	got, errs := Parse("", testFields, cur, form)
	if errs != nil {
		t.Fatal(errs)
	}
	want := map[string]any{
		"enabled": false, "name": "Chapel", "port": 8080, "rotation": 0, "mode": "b",
		"secret": "********", "tags": []string{"one", "two"},
		"users": []any{
			map[string]any{"name": "mon", "password": "********", "role": "primary"},
			map[string]any{"name": "new", "password": "********", "role": "secondary"},
		},
		"debug": false, "other": "kept",
	}
	if !reflect.DeepEqual(got, want) {
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(want)
		t.Fatalf("got  %s\nwant %s", gb, wb)
	}

	// New secret replaces; blank int drops the key (section default).
	got, _ = Parse("", testFields, cur, url.Values{"name": {"x"}, "secret": {"new-key"}, "port": {""}})
	if got["secret"] != "new-key" {
		t.Errorf("secret = %v", got["secret"])
	}
	if _, ok := got["port"]; ok {
		t.Error("blank port kept")
	}
	// No stored secret and nothing typed: key left out.
	got, _ = Parse("", testFields, map[string]any{}, url.Values{"name": {"x"}})
	if _, ok := got["secret"]; ok {
		t.Error("empty secret sent")
	}
}

func TestParseFormErrors(t *testing.T) {
	_, errs := Parse("p.", testFields, current(t), url.Values{
		"p.name": {""}, "p.port": {"99999"}, "p.rotation": {"45"}, "p.users.0.name": {"a"}, "p.users.0.role": {"boss"},
	})
	want := map[string]string{
		"name":     "Name is required.",
		"port":     "Port must be between 1 and 65535.",
		"rotation": "Rotation: please pick one of the choices.",
		"users":    "Row 1: Role: please pick one of the choices.",
	}
	if !reflect.DeepEqual(map[string]string(errs), want) {
		t.Fatalf("errors = %#v", errs)
	}
	if _, errs := Parse("", testFields, nil, url.Values{"name": {"x"}, "port": {"abc"}}); errs["port"] != "Port: please enter a whole number." {
		t.Fatalf("errors = %#v", errs)
	}
}

func TestChecklist(t *testing.T) {
	fields := []config.Field{{Key: "ports", Label: "Ports", Type: "checklist", Choices: []config.Option{
		{Value: "1-1", Label: "Port 1-1"}, {Value: "2-2", Label: "Port 2-2"},
	}}}
	views := Views("", fields, map[string]any{"ports": []any{"2-2"}}, nil)
	if c := views[0].Checks; len(c) != 2 || c[0].Checked || !c[1].Checked {
		t.Fatalf("checks = %+v", c)
	}
	// The hidden empty input is always sent; unknown values are dropped.
	got, errs := Parse("", fields, nil, url.Values{"ports": {"", "1-1", "9-9", "2-2"}})
	if errs != nil || !reflect.DeepEqual(got["ports"], []string{"1-1", "2-2"}) {
		t.Fatalf("got %v, %v", got, errs)
	}
	// Unticking everything saves an empty list rather than keeping the old one.
	got, _ = Parse("", fields, map[string]any{"ports": []any{"2-2"}}, url.Values{"ports": {""}})
	if v, ok := got["ports"].([]string); !ok || len(v) != 0 {
		t.Fatalf("got %#v", got["ports"])
	}
}
