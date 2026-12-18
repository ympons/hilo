package config

import (
	"encoding/json"
	"reflect"
	"strings"
)

// Schema returns the JSON Schema of hilo.yaml, generated from Config.
func Schema() ([]byte, error) {
	s := typeSchema(reflect.TypeOf(Config{}))
	s["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	s["$id"] = "https://github.com/ympons/hilo/schema/hilo.schema.json"
	s["title"] = "hilo project configuration"
	props := s["properties"].(map[string]any)
	props["apiVersion"].(map[string]any)["const"] = APIVersion
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

var (
	tChecksum   = reflect.TypeOf(Checksum{})
	tOrderedMap = reflect.TypeOf(OrderedMap{})
	tDuration   = reflect.TypeOf(Duration{})
)

func typeSchema(t reflect.Type) map[string]any {
	switch t {
	case tChecksum:
		return map[string]any{
			"description": "sha256 hex digest, or a map from os/arch to digest",
			"oneOf": []any{
				map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$"},
				map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$"}},
			},
		}
	case tOrderedMap:
		return map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}
	case tDuration:
		return map[string]any{"type": "string", "description": "Go duration, such as 10m or 90s", "pattern": `^(0|([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$`}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return typeSchema(t.Elem())
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int32, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": typeSchema(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": typeSchema(t.Elem())}
	case reflect.Struct:
		props := map[string]any{}
		var required []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := f.Tag.Get("yaml")
			if tag == "-" || !f.IsExported() {
				continue
			}
			name, opts, _ := strings.Cut(tag, ",")
			if name == "" {
				name = strings.ToLower(f.Name)
			}
			fs := typeSchema(f.Type)
			if d := f.Tag.Get("doc"); d != "" {
				fs["description"] = d
			}
			if e := f.Tag.Get("enum"); e != "" {
				var vals []any
				for _, v := range strings.Split(e, ",") {
					vals = append(vals, v)
				}
				if fs["type"] == "array" {
					fs["items"].(map[string]any)["enum"] = vals
				} else {
					fs["enum"] = vals
				}
			}
			props[name] = fs
			if !strings.Contains(opts, "omitempty") {
				required = append(required, name)
			}
		}
		s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	return map[string]any{}
}
