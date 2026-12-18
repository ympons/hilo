package output

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"

	"go.yaml.in/yaml/v3"
)

const (
	FormatText = "text"
	FormatJSON = "json"
	FormatYAML = "yaml"
)

func ValidateFormat(f string) error {
	switch f {
	case FormatText, FormatJSON, FormatYAML:
		return nil
	}
	return UsageError("unknown output format %q (want text, json or yaml)", f)
}

func Write(w io.Writer, format string, v any, text func(io.Writer) error) error {
	switch format {
	case FormatJSON:
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	case FormatYAML:
		if structured(reflect.TypeOf(v)) {
			n, err := viaJSON(v)
			if err != nil {
				return err
			}
			v = n
		}
		enc := yaml.NewEncoder(w)
		enc.SetIndent(2)
		if err := enc.Encode(v); err != nil {
			return err
		}
		return enc.Close()
	case FormatText, "":
		if text == nil {
			return Write(w, FormatYAML, v, nil)
		}
		return text(w)
	}
	return fmt.Errorf("unknown output format %q", format)
}

var yamlMarshaler = reflect.TypeFor[yaml.Marshaler]()

// structured reports whether t holds Go structs, whose YAML form should
// use the same keys as their JSON form.
func structured(t reflect.Type) bool {
	for t != nil {
		if t.Implements(yamlMarshaler) {
			return false
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			t = t.Elem()
		case reflect.Struct:
			return true
		default:
			return false
		}
	}
	return false
}

// viaJSON converts v to a YAML node through its JSON form, keeping the
// key order.
func viaJSON(v any) (*yaml.Node, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var n yaml.Node
	if err := yaml.Unmarshal(b, &n); err != nil {
		return nil, err
	}
	var plain func(*yaml.Node)
	plain = func(n *yaml.Node) {
		n.Style = 0
		if n.Kind == yaml.ScalarNode && n.Tag == "!!str" && oldBool[n.Value] {
			n.Style = yaml.DoubleQuotedStyle
		}
		for _, c := range n.Content {
			plain(c)
		}
	}
	plain(&n)
	return &n, nil
}

// oldBool holds the YAML 1.1 booleans, quoted as strings like yaml.v3
// quotes Go strings.
var oldBool = map[string]bool{
	"y": true, "Y": true, "yes": true, "Yes": true, "YES": true,
	"n": true, "N": true, "no": true, "No": true, "NO": true,
	"on": true, "On": true, "ON": true, "off": true, "Off": true, "OFF": true,
}
