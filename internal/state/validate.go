package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"frmnt/internal/model"
)

// Check the JSON representation before decoding into Go zero values. Every
// field written by our encoder must be present, including explicitly null slices.
func checkShape(b []byte, typ reflect.Type) error {
	if err := uniqueKeys(json.NewDecoder(bytes.NewReader(b))); err != nil {
		return err
	}
	return shape(b, typ)
}
func uniqueKeys(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return e
			}
			key, ok := k.(string)
			if !ok {
				return errors.New("invalid object key")
			}
			folded := strings.ToLower(key)
			if seen[folded] {
				return fmt.Errorf("duplicate field %q", key)
			}
			seen[folded] = true
			if e = uniqueKeys(d); e != nil {
				return e
			}
		}
	case '[':
		for d.More() {
			if e := uniqueKeys(d); e != nil {
				return e
			}
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	_, err = d.Token()
	return err
}

var timeType = reflect.TypeOf(time.Time{})

func shape(b []byte, typ reflect.Type) error {
	if typ == timeType {
		return nil
	}
	switch typ.Kind() {
	case reflect.Struct:
		if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
			return errors.New("null object")
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" {
				name = f.Name
			}
			raw, ok := m[name]
			if !ok {
				return fmt.Errorf("missing field %q", name)
			}
			delete(m, name)
			if err := shape(raw, f.Type); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		if len(m) != 0 {
			return errors.New("unexpected object fields")
		}
	case reflect.Slice:
		if typ.Elem().Kind() == reflect.Uint8 {
			return nil
		}
		var a []json.RawMessage
		if err := json.Unmarshal(b, &a); err != nil {
			return err
		}
		for _, raw := range a {
			if err := shape(raw, typ.Elem()); err != nil {
				return err
			}
		}
	default:
		if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
			return errors.New("null scalar")
		}
	}
	return nil
}

var componentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+_.@-]*$`)

func validID(id model.ID) bool {
	parts := strings.Split(id.Name, "/")
	switch id.Kind {
	case model.Formula, model.Cask:
		if len(parts) != 1 && len(parts) != 3 {
			return false
		}
	case model.Tap:
		if len(parts) != 2 {
			return false
		}
	default:
		return false
	}
	for _, part := range parts {
		if !componentPattern.MatchString(part) {
			return false
		}
	}
	return true
}
func checkIDs(ids []model.ID) error {
	seen := map[model.ID]bool{}
	for _, id := range ids {
		if !validID(id) || seen[id] {
			return fmt.Errorf("invalid or duplicate package ID %+v", id)
		}
		seen[id] = true
	}
	return nil
}
func validateData(d Data) error {
	if err := checkIDs(d.Managed); err != nil {
		return err
	}
	if err := checkIDs(d.Exempt); err != nil {
		return err
	}
	claims := map[model.ID]bool{}
	for _, c := range d.Claims {
		if !validID(c.ID) || c.Expires.IsZero() || claims[c.ID] {
			return errors.New("invalid or duplicate claim")
		}
		claims[c.ID] = true
	}
	tokens := map[string]bool{}
	for _, l := range d.Leases {
		if strings.TrimSpace(l.Token) == "" || tokens[l.Token] || l.PID <= 0 || strings.TrimSpace(l.ProcessStart) == "" || l.Started.IsZero() || len(l.IDs) == 0 {
			return errors.New("invalid or duplicate lease")
		}
		if err := checkIDs(l.IDs); err != nil {
			return err
		}
		tokens[l.Token] = true
	}
	paths := map[string]bool{}
	for _, p := range d.Projects {
		if !filepath.IsAbs(p.Path) || filepath.Clean(p.Path) != p.Path || paths[p.Path] {
			return errors.New("invalid or duplicate project path")
		}
		if err := checkIDs(p.Roots); err != nil {
			return err
		}
		paths[p.Path] = true
	}
	return nil
}
func validateOperation(op Operation) error {
	if strings.TrimSpace(op.ID) == "" || strings.TrimSpace(op.Kind) == "" || strings.TrimSpace(op.Status) == "" || op.Started.IsZero() {
		return errors.New("incomplete operation")
	}
	return nil
}
