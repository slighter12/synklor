package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"unicode/utf8"
)

// normalizeSchema round-trips a schema through JSON and rejects every keyword
// ValidateJSON does not enforce, so no constraint is ever silently ignored.
func normalizeSchema(schema map[string]any) (map[string]any, error) {
	b, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return out, checkSchema(out, "$")
}

func checkSchema(s map[string]any, at string) error {
	typ, _ := s["type"].(string)
	if !slices.Contains([]string{"object", "array", "string", "integer", "number", "boolean"}, typ) {
		return fmt.Errorf("schema %s: missing or unsupported type %v", at, s["type"])
	}
	for key, v := range s {
		ok := true
		switch key {
		case "type", "description":
		case "additionalProperties":
			_, ok = v.(bool)
		case "minItems", "minLength", "minimum", "maximum":
			_, ok = v.(float64)
		case "enum", "required":
			_, ok = v.([]any)
		case "items":
			sub, isMap := v.(map[string]any)
			if !isMap {
				return fmt.Errorf("schema %s: items must be a schema", at)
			}
			if err := checkSchema(sub, at+"[]"); err != nil {
				return err
			}
		case "properties":
			props, isMap := v.(map[string]any)
			if !isMap {
				return fmt.Errorf("schema %s: properties must be an object", at)
			}
			for name, p := range props {
				sub, isMap := p.(map[string]any)
				if !isMap {
					return fmt.Errorf("schema %s.%s: must be a schema", at, name)
				}
				if err := checkSchema(sub, at+"."+name); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("schema %s: unsupported keyword %q", at, key)
		}
		if !ok {
			return fmt.Errorf("schema %s: invalid value for %q", at, key)
		}
	}
	return nil
}

// ValidateJSON checks data against a normalized schema and reports every
// violation at once, so a model can fix them in one attempt.
func ValidateJSON(schema map[string]any, data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return validate(schema, v, "$")
}

func validate(s map[string]any, v any, at string) error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(at+": "+format, args...))
	}
	num := func(key string) (float64, bool) { f, ok := s[key].(float64); return f, ok }

	if enum, ok := s["enum"].([]any); ok && !slices.ContainsFunc(enum, func(e any) bool { return reflect.DeepEqual(e, v) }) {
		fail("must be one of %v", enum)
	}
	switch typ := s["type"]; typ {
	case "object":
		obj, ok := v.(map[string]any)
		if !ok {
			fail("must be an object")
			break
		}
		required, _ := s["required"].([]any)
		for _, r := range required {
			if name, _ := r.(string); name != "" {
				if _, ok := obj[name]; !ok {
					fail("missing required field %q", name)
				}
			}
		}
		props, _ := s["properties"].(map[string]any)
		names := make([]string, 0, len(obj))
		for name := range obj {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if sub, ok := props[name].(map[string]any); ok {
				if err := validate(sub, obj[name], at+"."+name); err != nil {
					errs = append(errs, err)
				}
			} else if s["additionalProperties"] == false {
				fail("unknown field %q", name)
			}
		}
	case "array":
		arr, ok := v.([]any)
		if !ok {
			fail("must be an array")
			break
		}
		if n, ok := num("minItems"); ok && float64(len(arr)) < n {
			fail("needs at least %v items", n)
		}
		if sub, ok := s["items"].(map[string]any); ok {
			for i, item := range arr {
				if err := validate(sub, item, fmt.Sprintf("%s[%d]", at, i)); err != nil {
					errs = append(errs, err)
				}
			}
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			fail("must be a string")
		} else if n, ok := num("minLength"); ok && float64(utf8.RuneCountInString(str)) < n {
			fail("needs at least %v characters", n)
		}
	case "integer", "number":
		f, ok := v.(float64)
		if !ok || (typ == "integer" && f != math.Trunc(f)) {
			fail("must be of type %v", typ)
			break
		}
		if n, ok := num("minimum"); ok && f < n {
			fail("must be at least %v", n)
		}
		if n, ok := num("maximum"); ok && f > n {
			fail("must be at most %v", n)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			fail("must be a boolean")
		}
	}
	return errors.Join(errs...)
}
