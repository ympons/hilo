package yamlx

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"go.yaml.in/yaml/v3"
)

type Error struct {
	File string
	Line int
	Msg  string
}

func (e *Error) Error() string {
	switch {
	case e.File != "" && e.Line > 0:
		return fmt.Sprintf("%s:%d: %s", e.File, e.Line, e.Msg)
	case e.File != "":
		return fmt.Sprintf("%s: %s", e.File, e.Msg)
	case e.Line > 0:
		return fmt.Sprintf("line %d: %s", e.Line, e.Msg)
	}
	return e.Msg
}

func Documents(data []byte) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []*yaml.Node
	for {
		var n yaml.Node
		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, &n)
	}
}

func Decode(data []byte, file string) (any, error) {
	v, err := DecodeOrdered(data, file)
	if err != nil {
		return nil, err
	}
	return Plain(v), nil
}

func DecodeOrdered(data []byte, file string) (any, error) {
	docs, err := Documents(data)
	if err != nil {
		return nil, &Error{File: file, Msg: err.Error()}
	}
	if len(docs) == 0 {
		return nil, nil
	}
	return Value(docs[0], file)
}

func DecodeFile(path string) (any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Decode(data, path)
}

func DecodeMapFile(path string) (map[string]any, error) {
	v, err := DecodeFile(path)
	if err != nil {
		return nil, err
	}
	return AsMap(v, path)
}

func AsMap(v any, file string) (map[string]any, error) {
	v = Plain(v)
	switch m := v.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return m, nil
	}
	return nil, &Error{File: file, Msg: fmt.Sprintf("top level must be a mapping, found %s", TypeName(v))}
}

func Value(n *yaml.Node, file string) (any, error) {
	c := converter{file: file}
	return c.value(n)
}

type converter struct {
	file       string
	depth      int
	count      int
	aliasCount int
	aliasDepth int
}

func allowedAliasRatio(count int) float64 {
	const low, high = 400000, 4000000
	switch {
	case count <= low:
		return 0.99
	case count >= high:
		return 0.10
	}
	return 0.99 - 0.89*float64(count-low)/float64(high-low)
}

func (c *converter) errorf(n *yaml.Node, format string, args ...any) error {
	return &Error{File: c.file, Line: n.Line, Msg: fmt.Sprintf(format, args...)}
}

func (c *converter) value(n *yaml.Node) (any, error) {
	c.depth++
	defer func() { c.depth-- }()
	if c.depth > 10000 {
		return nil, c.errorf(n, "document nested too deeply")
	}
	c.count++
	if c.aliasDepth > 0 {
		c.aliasCount++
	}
	if c.aliasCount > 100 && c.count > 1000 && float64(c.aliasCount)/float64(c.count) > allowedAliasRatio(c.count) {
		return nil, c.errorf(n, "document contains excessive aliasing")
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return c.value(n.Content[0])
	case yaml.AliasNode:
		c.aliasDepth++
		defer func() { c.aliasDepth-- }()
		return c.value(n.Alias)
	case yaml.ScalarNode:
		return scalar(n, c.file)
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			v, err := c.value(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.MappingNode:
		return c.mapping(n)
	}
	return nil, c.errorf(n, "unsupported YAML node")
}

func (c *converter) mapping(n *yaml.Node) (*Map, error) {
	out := NewMap(len(n.Content) / 2)
	explicit := map[string]int{}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind == yaml.ScalarNode && k.Tag == "!!merge" {
			merges = append(merges, v)
			continue
		}
		key, err := c.key(k)
		if err != nil {
			return nil, err
		}
		if line, dup := explicit[key]; dup {
			return nil, c.errorf(k, "duplicate key %q (first defined on line %d)", key, line)
		}
		explicit[key] = k.Line
		val, err := c.value(v)
		if err != nil {
			return nil, err
		}
		out.Set(key, val)
	}
	for _, m := range merges {
		target := m
		if target.Kind == yaml.AliasNode {
			target = target.Alias
		}
		sources := []*yaml.Node{m}
		if target.Kind == yaml.SequenceNode {
			sources = target.Content
		}
		for _, s := range sources {
			sv, err := c.value(s)
			if err != nil {
				return nil, err
			}
			sm, ok := sv.(*Map)
			if !ok {
				return nil, c.errorf(s, "merge key value must be a mapping")
			}
			for _, k := range sm.Keys {
				if _, exists := out.Get(k); !exists {
					v, _ := sm.Get(k)
					out.Set(k, v)
				}
			}
		}
	}
	return out, nil
}

func (c *converter) key(k *yaml.Node) (string, error) {
	if k.Kind == yaml.AliasNode {
		k = k.Alias
	}
	if k.Kind != yaml.ScalarNode {
		return "", c.errorf(k, "mapping keys must be scalars")
	}
	v, err := scalar(k, c.file)
	if err != nil {
		return "", err
	}
	if v == nil {
		return "", nil
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	return k.Value, nil
}

func scalar(n *yaml.Node, file string) (any, error) {
	switch n.Tag {
	case "!!str", "!!binary", "!":
		if n.Tag == "!!binary" {
			var b string
			if err := n.Decode(&b); err != nil {
				return nil, &Error{File: file, Line: n.Line, Msg: err.Error()}
			}
			return b, nil
		}
		return n.Value, nil
	case "!!timestamp":
		return n.Value, nil
	}
	var v any
	if err := n.Decode(&v); err != nil {
		return nil, &Error{File: file, Line: n.Line, Msg: err.Error()}
	}
	switch t := v.(type) {
	case time.Time:
		return n.Value, nil
	case int:
		return t, nil
	case int64:
		return int(t), nil
	case uint64:
		if t <= uint64(^uint(0)>>1) {
			return int(t), nil
		}
		f, _ := strconv.ParseFloat(n.Value, 64)
		return f, nil
	}
	return v, nil
}

func TypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any, *Map:
		return "map"
	case []any:
		return "list"
	case string:
		return "string"
	case bool:
		return "boolean"
	case int, int64, uint64:
		return "integer"
	case float64:
		return "float"
	}
	return fmt.Sprintf("%T", v)
}

// DecodeOrderedMapFile decodes a file whose top level must be a mapping,
// keeping key order.
func DecodeOrderedMapFile(path string) (*Map, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v, err := DecodeOrdered(data, path)
	if err != nil {
		return nil, err
	}
	switch m := v.(type) {
	case nil:
		return NewMap(0), nil
	case *Map:
		return m, nil
	}
	return nil, &Error{File: path, Msg: fmt.Sprintf("top level must be a mapping, found %s", TypeName(v))}
}
