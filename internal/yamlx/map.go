package yamlx

import (
	"bytes"
	"encoding/json"
	"sort"

	"go.yaml.in/yaml/v3"
)

// Map is a mapping that remembers insertion order. Setting an existing key
// keeps its position.
type Map struct {
	Keys []string
	Vals map[string]any
}

func NewMap(n int) *Map {
	return &Map{Keys: make([]string, 0, n), Vals: make(map[string]any, n)}
}

func (m *Map) Len() int { return len(m.Keys) }

func (m *Map) Get(k string) (any, bool) {
	v, ok := m.Vals[k]
	return v, ok
}

func (m *Map) Set(k string, v any) {
	if _, ok := m.Vals[k]; !ok {
		m.Keys = append(m.Keys, k)
	}
	m.Vals[k] = v
}

// Plain converts ordered maps to map[string]any, recursively.
func Plain(v any) any {
	switch t := v.(type) {
	case *Map:
		out := make(map[string]any, len(t.Keys))
		for _, k := range t.Keys {
			out[k] = Plain(t.Vals[k])
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = Plain(e)
		}
		return out
	}
	return v
}

// Ordered converts plain maps to ordered maps with sorted keys, recursively.
func Ordered(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := NewMap(len(t))
		for _, k := range sortedKeys(t) {
			out.Set(k, Ordered(t[k]))
		}
		return out
	case *Map:
		out := NewMap(t.Len())
		for _, k := range t.Keys {
			out.Set(k, Ordered(t.Vals[k]))
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = Ordered(e)
		}
		return out
	}
	return v
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (m *Map) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range m.Keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		vb, err := json.Marshal(m.Vals[k])
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (m *Map) MarshalYAML() (any, error) {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for _, k := range m.Keys {
		var v yaml.Node
		if err := v.Encode(m.Vals[k]); err != nil {
			return nil, err
		}
		n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, &v)
	}
	return n, nil
}
