package ui

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
)

// Settings forms, driven by config.Field, shared by the device dashboard and
// the orchestrator so a device's settings look the same in both.
//
//	views := ui.Views("", fields, currentValues, nil)
//	{{template "rn-fields" .Fields}}       // inside a <form>
//	next, errs := ui.Parse("", fields, currentValues, r.PostForm)
//
// Prefix namespaces input names when one HTML form holds several sections.
// Password fields left blank keep the stored secret: Parse sends back the
// current (masked) value, which every section treats as "unchanged".

// Masked is the placeholder sections use for stored secrets.
const Masked = "********"

// FieldView is one field ready to render.
type FieldView struct {
	config.Field
	Name    string // input name (prefix + key)
	ID      string // input id
	Value   string
	Checked bool
	Choices []config.Option
	// Pick is set for a "select" that offers "Choose…" while nothing is
	// picked: not required, and no choice of its own has the empty value.
	Pick bool
	// Checks are the boxes of a "checklist" field.
	Checks []Check
	// HasSecret is set for password fields with a stored value.
	HasSecret bool
	MinS      string
	MaxS      string
	Error     string
	// Rows and Blank are set for "table" fields: one []FieldView per row,
	// and an empty row for adding another.
	Rows  [][]FieldView
	Blank []FieldView
}

// Check is one box of a "checklist" field.
type Check struct {
	Value, Label, ID string
	Checked          bool
}

// FieldErrors maps a field key to a plain-language problem.
type FieldErrors map[string]string

func (e FieldErrors) Error() string {
	keys := make([]string, 0, len(e))
	for k := range e {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	msgs := make([]string, len(keys))
	for i, k := range keys {
		msgs[i] = e[k]
	}
	return strings.Join(msgs, " ")
}

// Views builds the views for fields from the section's current values
// (decoded JSON, numbers as json.Number or float64). errs, if any, are
// attached to their fields.
func Views(prefix string, fields []config.Field, values map[string]any, errs FieldErrors) []FieldView {
	out := make([]FieldView, 0, len(fields))
	for _, f := range fields {
		out = append(out, view(prefix, f, values[f.Key], errs[f.Key]))
	}
	return out
}

func view(prefix string, f config.Field, v any, errMsg string) FieldView {
	fv := FieldView{Field: f, Name: prefix + f.Key, Error: errMsg}
	fv.ID = "f-" + strings.NewReplacer(".", "-", " ", "-").Replace(fv.Name)
	if f.Min != nil {
		fv.MinS = strconv.Itoa(*f.Min)
	}
	if f.Max != nil {
		fv.MaxS = strconv.Itoa(*f.Max)
	}
	switch f.Type {
	case "bool":
		fv.Checked, _ = v.(bool)
	case "picture":
		fv.Choices = f.ChoiceList()
		fv.Value = scalar(v)
	case "select":
		fv.Choices = f.ChoiceList()
		fv.Value = scalar(v)
		fv.Pick = !f.Required && fv.Value == ""
		for _, c := range fv.Choices {
			if c.Value == "" {
				fv.Pick = false
			}
		}
	case "string", "":
		// Suggestions (a <datalist>); any other value can still be typed.
		fv.Choices = f.Choices
		fv.Value = scalar(v)
	case "password":
		s, _ := v.(string)
		fv.HasSecret = s != ""
	case "list":
		switch x := v.(type) {
		case []any:
			lines := make([]string, 0, len(x))
			for _, e := range x {
				lines = append(lines, scalar(e))
			}
			fv.Value = strings.Join(lines, "\n")
		default:
			fv.Value = scalar(v)
		}
	case "checklist":
		picked := map[string]bool{}
		if x, ok := v.([]any); ok {
			for _, e := range x {
				picked[scalar(e)] = true
			}
		}
		for i, c := range f.ChoiceList() {
			fv.Checks = append(fv.Checks, Check{Value: c.Value, Label: c.Label, ID: fmt.Sprintf("%s-%d", fv.ID, i), Checked: picked[c.Value]})
		}
	case "chips":
		// The suggestions, then values typed in earlier, all as chips.
		picked := map[string]bool{}
		var order []string
		if x, ok := v.([]any); ok {
			for _, e := range x {
				if s := scalar(e); s != "" && !picked[s] {
					picked[s] = true
					order = append(order, s)
				}
			}
		}
		offered := map[string]bool{}
		for i, c := range f.ChoiceList() {
			offered[c.Value] = true
			fv.Checks = append(fv.Checks, Check{Value: c.Value, Label: c.Label, ID: fmt.Sprintf("%s-%d", fv.ID, i), Checked: picked[c.Value]})
		}
		for _, s := range order {
			if !offered[s] {
				fv.Checks = append(fv.Checks, Check{Value: s, Label: s, ID: fmt.Sprintf("%s-%d", fv.ID, len(fv.Checks)), Checked: true})
			}
		}
	case "table":
		rows, _ := v.([]any)
		for i, r := range rows {
			m, _ := r.(map[string]any)
			fv.Rows = append(fv.Rows, rowViews(fv.Name, i, f.Columns, m))
		}
		fv.Blank = rowViews(fv.Name, len(rows), f.Columns, nil)
	default:
		fv.Value = scalar(v)
	}
	return fv
}

func rowViews(name string, i int, cols []config.Field, m map[string]any) []FieldView {
	out := make([]FieldView, 0, len(cols))
	for _, c := range cols {
		out = append(out, view(name+"."+strconv.Itoa(i)+".", c, m[c.Key], ""))
	}
	return out
}

func scalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// Parse reads the submitted form for fields and overlays it on cur (the
// section's current values) so keys the form doesn't cover are kept. The
// result is ready to json.Marshal and pass to the section's Set. Problems
// are returned per field, in plain language; the returned map still holds
// what was submitted so the form can be shown again.
func Parse(prefix string, fields []config.Field, cur map[string]any, form url.Values) (map[string]any, FieldErrors) {
	next := map[string]any{}
	for k, v := range cur {
		next[k] = v
	}
	errs := FieldErrors{}
	for _, f := range fields {
		v, keep, msg := parseField(prefix+f.Key, f, cur[f.Key], form)
		if msg != "" {
			errs[f.Key] = msg
		}
		if keep {
			next[f.Key] = v
		} else {
			delete(next, f.Key)
		}
	}
	if len(errs) == 0 {
		return next, nil
	}
	return next, errs
}

// parseField returns the value, whether to set it (false: leave the key
// out so the section keeps its default), and an error message.
func parseField(name string, f config.Field, cur any, form url.Values) (any, bool, string) {
	raw := form.Get(name)
	v := strings.TrimSpace(raw)
	label := f.Label
	if label == "" {
		label = f.Key
	}
	switch f.Type {
	case "bool":
		return raw == "on" || raw == "true", true, ""
	case "int":
		if v == "" {
			if f.Required {
				return v, true, label + " is required."
			}
			return nil, false, ""
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return v, true, label + ": please enter a whole number."
		}
		if f.Min != nil && n < *f.Min || f.Max != nil && n > *f.Max {
			switch {
			case f.Min != nil && f.Max != nil:
				return n, true, fmt.Sprintf("%s must be between %d and %d.", label, *f.Min, *f.Max)
			case f.Min != nil:
				return n, true, fmt.Sprintf("%s must be at least %d.", label, *f.Min)
			default:
				return n, true, fmt.Sprintf("%s must be at most %d.", label, *f.Max)
			}
		}
		return n, true, ""
	case "password":
		if raw == "" {
			if cur == nil {
				return nil, false, ""
			}
			return cur, true, "" // unchanged: the stored (masked) value
		}
		return raw, true, ""
	case "select", "picture":
		if v == "" && !f.Required {
			return v, true, ""
		}
		for _, c := range f.ChoiceList() {
			if c.Value == v {
				if isNumber(cur) {
					if n, err := strconv.Atoi(v); err == nil {
						return n, true, "" // numeric setting offered as choices
					}
				}
				return v, true, ""
			}
		}
		return v, true, label + ": please pick one of the choices."
	case "checklist":
		items := []string{}
		valid := map[string]bool{}
		for _, c := range f.ChoiceList() {
			valid[c.Value] = true
		}
		for _, x := range form[name] {
			if valid[x] {
				items = append(items, x)
			}
		}
		if f.Required && len(items) == 0 {
			return items, true, label + ": tick at least one."
		}
		return items, true, ""
	case "chips":
		// Ticked chips, plus anything typed in the add box (several may be
		// separated by spaces or commas). The section checks the values.
		items := []string{}
		seen := map[string]bool{}
		for _, x := range form[name] {
			for _, s := range strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
				if !seen[s] {
					seen[s] = true
					items = append(items, s)
				}
			}
		}
		if f.Required && len(items) == 0 {
			return items, true, label + ": add at least one."
		}
		return items, true, ""
	case "list":
		items := []string{}
		for _, l := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' }) {
			if l = strings.TrimSpace(l); l != "" {
				items = append(items, l)
			}
		}
		if f.Required && len(items) == 0 {
			return items, true, label + " needs at least one entry."
		}
		return items, true, ""
	case "table":
		return parseTable(name, f, cur, form)
	default: // string, text
		if f.Type == "text" {
			v = strings.TrimRight(raw, " \t\r\n")
		}
		if f.Required && v == "" {
			return v, true, label + " is required."
		}
		return v, true, ""
	}
}

func isNumber(v any) bool {
	switch v.(type) {
	case json.Number, float64, int:
		return true
	}
	return false
}

// Table rows posted as name.<i>.<column>: indexes up to maxRowIndex (rows
// added in the browser get indexes after the existing ones), at most
// maxRows rows.
const (
	maxRowIndex = 100_000
	maxRows     = 1000
)

func parseTable(name string, f config.Field, cur any, form url.Values) (any, bool, string) {
	idx := map[int]bool{}
	for k := range form {
		rest, ok := strings.CutPrefix(k, name+".")
		if !ok {
			continue
		}
		n, _, ok := strings.Cut(rest, ".")
		if i, err := strconv.Atoi(n); ok && err == nil && i >= 0 && i < maxRowIndex && len(idx) < maxRows {
			idx[i] = true
		}
	}
	order := make([]int, 0, len(idx))
	for i := range idx {
		order = append(order, i)
	}
	sort.Ints(order)
	curRows, _ := cur.([]any)
	rows := []any{}
	var msgs []string
	for _, i := range order {
		var old map[string]any
		if i < len(curRows) {
			old, _ = curRows[i].(map[string]any)
		}
		prefix := name + "." + strconv.Itoa(i) + "."
		row := map[string]any{}
		empty := true
		for _, c := range f.Columns {
			// Toggles, secrets and drop-downs always have a value, so only
			// typed-in columns decide whether a row is blank.
			if c.Type != "bool" && c.Type != "password" && c.Type != "select" && strings.TrimSpace(form.Get(prefix+c.Key)) != "" {
				empty = false
			}
		}
		if empty {
			continue // blank or removed row
		}
		for _, c := range f.Columns {
			v, keep, msg := parseField(prefix+c.Key, c, old[c.Key], form)
			if c.Type == "password" && !keep {
				v, keep = Masked, true // new row, no password typed: let the section complain
			}
			if keep {
				row[c.Key] = v
			}
			if msg != "" {
				msgs = append(msgs, fmt.Sprintf("Row %d: %s", len(rows)+1, msg))
			}
		}
		rows = append(rows, row)
	}
	if f.Required && len(rows) == 0 {
		msgs = append(msgs, f.Label+" needs at least one row.")
	}
	return rows, true, strings.Join(msgs, " ")
}

// FormTemplates defines "rn-fields" (a list of FieldView) and "rn-field"
// (one FieldView). Add them to a template set with Templates.
const FormTemplates = `
{{define "rn-fields"}}{{$adv := false}}{{range .}}{{if not .Advanced}}{{template "rn-field" .}}{{else}}{{$adv = true}}{{end}}{{end}}
{{if $adv}}<details class="rn-more"><summary>More settings</summary>{{range .}}{{if .Advanced}}{{template "rn-field" .}}{{end}}{{end}}</details>{{end}}{{end}}

{{define "rn-field"}}<div class="rn-field{{if .Error}} rn-invalid{{end}}"{{if .ShowIf}} data-show-if="{{.ShowIf}}"{{end}}>
{{- if eq .Type "bool"}}
<label class="rn-switch"><input type="checkbox" id="{{.ID}}" name="{{.Name}}" value="on"{{if .Checked}} checked{{end}}><span></span> {{.Label}}</label>
{{- else if or (eq .Type "table") (eq .Type "checklist") (eq .Type "picture") (eq .Type "chips")}}
<fieldset><legend>{{.Label}}{{if and .Required (ne .Type "picture")}} <span class="rn-muted">(required)</span>{{end}}</legend>
{{- if eq .Type "table"}}{{template "rn-table" .}}{{else if eq .Type "picture"}}{{template "rn-input" .}}{{else if eq .Type "chips"}}{{template "rn-chips" .}}{{else}}{{template "rn-checks" .}}{{end}}
{{if .Error}}<small class="rn-error" role="alert">{{.Error}}</small>{{end}}
{{if .Help}}<small>{{.Help}}</small>{{end}}
</fieldset>
{{- else}}
<label for="{{.ID}}">{{.Label}}{{if and .Required (ne .Type "select")}} <span class="rn-muted">(required)</span>{{end}}</label>
{{- template "rn-input" .}}
{{- end}}
{{if and .Error (ne .Type "table") (ne .Type "checklist") (ne .Type "picture") (ne .Type "chips")}}<small class="rn-error" role="alert">{{.Error}}</small>{{end}}
{{if and .Help (ne .Type "table") (ne .Type "checklist") (ne .Type "picture") (ne .Type "chips")}}<small>{{.Help}}</small>{{end}}
</div>{{end}}

{{define "rn-input"}}
{{- if eq .Type "bool"}}<label class="rn-switch"><input type="checkbox" id="{{.ID}}" name="{{.Name}}" value="on"{{if .Checked}} checked{{end}} aria-label="{{.Label}}"><span></span></label>
{{- else if eq .Type "select"}}<select id="{{.ID}}" name="{{.Name}}" aria-label="{{.Label}}"{{if .Required}} required{{end}}>{{$v := .Value}}{{if .Pick}}<option value="" selected>Choose…</option>{{end}}{{range .Choices}}<option value="{{.Value}}"{{if eq .Value $v}} selected{{end}}>{{.Label}}</option>{{end}}</select>{{if .Upload}}<label class="rn-pick-upload secondary small">Upload…<input type="file" accept="image/jpeg,image/png,image/webp,image/gif" data-upload-area="{{.Upload}}" data-upload-for="{{.ID}}" hidden></label><small class="rn-muted" data-upload-note></small>{{end}}
{{- else if eq .Type "picture"}}<div class="rn-pictures" id="{{.ID}}">{{$v := .Value}}{{$n := .Name}}
{{- range .Choices}}<label class="rn-picture" title="{{.Label}}"><input type="radio" name="{{$n}}" value="{{.Value}}"{{if eq .Value $v}} checked{{end}}><span class="rn-picture-thumb"{{with .Swatch}} data-swatch="{{.}}"{{end}}>{{with .Image}}<img src="{{.}}" alt="" loading="lazy">{{end}}</span><span class="rn-picture-label">{{.Label}}</span></label>{{end}}
{{- if .Upload}}<label class="rn-picture rn-picture-add"><input type="file" accept="image/jpeg,image/png,image/webp,image/gif" data-upload-area="{{.Upload}}" data-upload-for="{{.ID}}" data-upload-name="{{.Name}}" hidden><span class="rn-picture-thumb" aria-hidden="true">+</span><span class="rn-picture-label">Upload</span></label>{{end}}
</div>{{if .Upload}}<small class="rn-muted" data-upload-note></small>{{end}}
{{- else if eq .Type "text"}}<textarea id="{{.ID}}" name="{{.Name}}" rows="4"{{if .Placeholder}} placeholder="{{.Placeholder}}"{{end}}{{if .Required}} required{{end}}>{{.Value}}</textarea>
{{- else if eq .Type "list"}}<textarea id="{{.ID}}" name="{{.Name}}" rows="4"{{if .Placeholder}} placeholder="{{.Placeholder}}"{{end}}>{{.Value}}</textarea>
{{- else if eq .Type "password"}}<input id="{{.ID}}" type="password" name="{{.Name}}" aria-label="{{.Label}}" autocomplete="new-password" placeholder="{{if .HasSecret}}Saved. Leave blank to keep it{{else if .Placeholder}}{{.Placeholder}}{{else}}Not set{{end}}">
{{- else if eq .Type "int"}}<input id="{{.ID}}" type="number" inputmode="numeric" name="{{.Name}}" aria-label="{{.Label}}" value="{{.Value}}"{{if .MinS}} min="{{.MinS}}"{{end}}{{if .MaxS}} max="{{.MaxS}}"{{end}}{{if .Placeholder}} placeholder="{{.Placeholder}}"{{end}}{{if .Required}} required{{end}}>
{{- else}}<input id="{{.ID}}" type="text" name="{{.Name}}" aria-label="{{.Label}}" value="{{.Value}}"{{if .Placeholder}} placeholder="{{.Placeholder}}"{{end}}{{if .Required}} required{{end}}{{if .Choices}} list="{{.ID}}-list"{{end}}>{{if .Choices}}<datalist id="{{.ID}}-list">{{range .Choices}}<option value="{{.Value}}">{{.Label}}</option>{{end}}</datalist>{{end}}
{{- end}}{{end}}

{{define "rn-checks"}}<div class="rn-checks" id="{{.ID}}">{{$n := .Name}}
{{range .Checks}}<label class="rn-check"><input type="checkbox" id="{{.ID}}" name="{{$n}}" value="{{.Value}}"{{if .Checked}} checked{{end}}> {{.Label}}</label>
{{else}}<p class="rn-muted">Nothing detected. Plug something in and reload this page.</p>{{end}}
<input type="hidden" name="{{$n}}" value=""></div>{{end}}

{{define "rn-chips"}}<div class="rn-chips" id="{{.ID}}">{{$n := .Name}}
{{range .Checks}}<label class="rn-chip"><input type="checkbox" id="{{.ID}}" name="{{$n}}" value="{{.Value}}"{{if .Checked}} checked{{end}}><span>{{.Label}}</span></label>
{{end}}<span class="rn-chip-add"><input type="text" name="{{$n}}" aria-label="Add to {{.Label}}"{{if .Placeholder}} placeholder="{{.Placeholder}}"{{end}} data-rn-chip-input><button type="button" class="secondary small" data-rn-chip-add hidden>Add</button></span>
<input type="hidden" name="{{$n}}" value=""></div>{{end}}

{{define "rn-table"}}<div class="rn-rows" id="{{.ID}}">
<div class="rn-scroll"><table class="rn-table"><thead><tr>{{range .Columns}}<th>{{.Label}}</th>{{end}}<th></th></tr></thead>
<tbody>{{range .Rows}}<tr>{{range .}}<td>{{template "rn-input" .}}</td>{{end}}<td><button type="button" class="secondary small" data-rn-remove>Remove</button></td></tr>{{end}}
<tr data-rn-blank>{{range .Blank}}<td>{{template "rn-input" .}}</td>{{end}}<td></td></tr></tbody></table></div>
<button type="button" class="secondary small" data-rn-add hidden>Add another</button>
</div>{{end}}
`

// Templates adds FormTemplates to t.
func Templates(t *template.Template) (*template.Template, error) {
	return t.New("rn-form").Parse(FormTemplates)
}

// FormScript is optional JavaScript for "table" fields (add and remove
// rows), also served as /ui-static/form.js. Without it a table still
// works: one blank row is always shown, and clearing a row's fields
// removes it.
//
//go:embed static/form.js
var FormScript string
