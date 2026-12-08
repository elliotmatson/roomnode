package server

// The settings form renderer: []config.Field + values -> form controls
// (templates/fields.html, template "fields"), and a submitted form back into
// values. It is kept in this file and that template on purpose so it can be
// swapped for the shared renderer in internal/ui when the two UIs merge.
//
// Secrets: a password field is never filled in. The view only says whether
// one is stored (SecretSet); an empty submission means "unchanged".

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/elliotmatson/roomnode/internal/config"
	"github.com/elliotmatson/roomnode/internal/fleet/fleetapi"
)

// fieldView is one form control.
type fieldView struct {
	config.Field
	Name      string // input name
	ID        string // element id
	Value     string // current value as text (never a secret)
	Checked   bool   // bool fields
	SecretSet bool   // password fields: a secret is stored
	// Layer editor only: whether this layer sets the field, and the name of
	// the "set here" switch.
	Layer        bool
	Override     bool
	OverrideName string
}

// fieldsForm is what the "fields" template renders.
type fieldsForm struct {
	Fields []fieldView
}

func fieldName(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return "f|" + prefix + "|" + key
}

func overrideName(prefix, key string) string { return "o|" + prefix + "|" + key }

// fieldViews builds the controls for fields with the given values. With a
// prefix (layer editor), names are namespaced and each field gets a "set
// here" switch that is on when the key is present in vals.
func fieldViews(prefix string, fields []config.Field, vals map[string]any, layer bool) []fieldView {
	out := make([]fieldView, 0, len(fields))
	for _, f := range fields {
		fv := fieldView{Field: f, Name: fieldName(prefix, f.Key), Layer: layer}
		fv.ID = "f-" + strings.NewReplacer("|", "-", " ", "-", ".", "-").Replace(fv.Name)
		if layer {
			fv.OverrideName = overrideName(prefix, f.Key)
		}
		v, present := vals[f.Key]
		fv.Override = present
		switch f.Type {
		case "password":
			s, _ := v.(string)
			fv.SecretSet = present && v != nil && s != ""
		case "bool":
			b, _ := v.(bool)
			fv.Checked = b
		default:
			if present && v != nil {
				fv.Value = valueString(v)
			}
		}
		out = append(out, fv)
	}
	return out
}

func valueString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	case nil:
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// errUnchanged means the field was left empty and keeps its value.
var errUnchanged = errors.New("unchanged")

// parseField reads one submitted field. It returns errUnchanged for an
// empty password (or an empty number), meaning "keep what's there".
func parseField(f config.Field, form url.Values, name string) (any, error) {
	v := form.Get(name)
	if f.Type != "text" && f.Type != "password" {
		v = strings.TrimSpace(v)
	}
	switch f.Type {
	case "bool":
		return v == "on" || v == "true", nil
	case "int":
		if v == "" {
			if f.Required {
				return nil, fmt.Errorf("%s is required", f.Label)
			}
			return nil, errUnchanged
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%s must be a whole number", f.Label)
		}
		return n, nil
	case "password":
		if v == "" || v == fleetapi.Masked {
			return nil, errUnchanged
		}
		return v, nil
	case "select":
		if v != "" && len(f.Options) > 0 && !slices.Contains(f.Options, v) {
			return nil, fmt.Errorf("%s: pick one of the listed choices", f.Label)
		}
	}
	if f.Required && v == "" {
		return nil, fmt.Errorf("%s is required", f.Label)
	}
	return v, nil
}

// parseSettingsForm turns a device settings form into the values of a
// set_section command: one entry per field, except unchanged secrets.
func parseSettingsForm(fields []config.Field, form url.Values) (map[string]any, error) {
	out := map[string]any{}
	var errs []error
	for _, f := range fields {
		v, err := parseField(f, form, fieldName("", f.Key))
		if errors.Is(err, errUnchanged) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out[f.Key] = v
	}
	return out, errors.Join(errs...)
}

// submittedValues is the form as the user typed it, to show again after a
// rejected save (secrets are never echoed back).
func submittedValues(fields []config.Field, form url.Values, prefix string) map[string]any {
	out := map[string]any{}
	for _, f := range fields {
		n := fieldName(prefix, f.Key)
		switch f.Type {
		case "bool":
			out[f.Key] = form.Get(n) == "on"
		case "password":
		default:
			out[f.Key] = form.Get(n)
		}
	}
	return out
}

// applyLayerForm updates one section of a config layer from the layer
// editor: fields whose "set here" switch is off are removed from the layer,
// the others take the submitted value (an empty password keeps the stored
// one). Keys the schema doesn't know are left alone.
func applyLayerForm(sec map[string]any, prefix string, fields []config.Field, form url.Values) error {
	var errs []error
	for _, f := range fields {
		if !form.Has(overrideName(prefix, f.Key)) {
			delete(sec, f.Key)
			continue
		}
		v, err := parseField(f, form, fieldName(prefix, f.Key))
		if errors.Is(err, errUnchanged) {
			if _, ok := sec[f.Key]; ok {
				continue // keep the stored secret / number
			}
			if f.Type == "password" {
				errs = append(errs, fmt.Errorf("%s: type the value to set, or turn off \"set here\"", f.Label))
			} else {
				errs = append(errs, fmt.Errorf("%s: enter a number, or turn off \"set here\"", f.Label))
			}
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sec[f.Key] = v
	}
	return errors.Join(errs...)
}
