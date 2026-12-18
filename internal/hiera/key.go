package hiera

import (
	"fmt"
	"regexp"

	"github.com/ympons/hilo/internal/yamlx"
)

// SplitKey splits a dotted key into segments. A segment is either quoted
// ('…' or "…", may contain dots) or a run of characters other than quotes
// and dots.
func SplitKey(key string) ([]string, error) {
	if key == "" {
		return []string{""}, nil
	}
	var segs []string
	i := 0
	for {
		if i >= len(key) {
			return nil, errSyntax
		}
		switch c := key[i]; c {
		case '"', '\'':
			j := i + 1
			for j < len(key) && key[j] != c {
				j++
			}
			if j >= len(key) || j == i+1 {
				return nil, errSyntax
			}
			segs = append(segs, key[i+1:j])
			i = j + 1
		case '.':
			return nil, errSyntax
		default:
			j := i
			for j < len(key) && key[j] != '.' && key[j] != '"' && key[j] != '\'' {
				j++
			}
			segs = append(segs, key[i:j])
			i = j
		}
		if i == len(key) {
			return segs, nil
		}
		if key[i] != '.' {
			return nil, errSyntax
		}
		i++
	}
}

var errSyntax = fmt.Errorf("syntax error")

var rxNumeric = regexp.MustCompile(`(?m)^[0-9]+$`)

type notFound struct{}

func (notFound) Error() string { return "not found" }

// qualifiedLookup digs into value along segments. It returns notFound when a
// segment is missing.
func qualifiedLookup(segments []string, value any, fullKey string) (any, error) {
	for _, seg := range segments {
		if value == nil {
			return nil, notFound{}
		}
		if rxNumeric.MatchString(seg) {
			list, ok := value.([]any)
			if !ok {
				return nil, fmt.Errorf("type mismatch: got %s when a list was expected to access value using %q from key %q", yamlx.TypeName(value), seg, fullKey)
			}
			var idx int
			if _, err := fmt.Sscan(seg, &idx); err != nil || idx >= len(list) {
				return nil, notFound{}
			}
			value = list[idx]
			continue
		}
		m, ok := value.(*yamlx.Map)
		if !ok {
			return nil, fmt.Errorf("type mismatch: got %s when a map was expected to access value using %q from key %q", yamlx.TypeName(value), seg, fullKey)
		}
		v, ok := m.Get(seg)
		if !ok {
			return nil, notFound{}
		}
		value = v
	}
	return value, nil
}
