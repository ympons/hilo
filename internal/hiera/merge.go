package hiera

import "github.com/ympons/hilo/internal/yamlx"

// DeepMerge merges src (the more specific value) into dst following the
// deep_merge "deeper" rules with preserve_unmergeables off. dst is modified
// and returned; callers pass values they own.
func DeepMerge(src, dst any, mergeHashArrays bool) any {
	if src == nil {
		return dst
	}
	if falsy(dst) {
		return src
	}
	switch s := src.(type) {
	case *yamlx.Map:
		d, isMap := dst.(*yamlx.Map)
		for _, k := range s.Keys {
			if !isMap {
				d, isMap = s, true
				continue
			}
			sv := s.Vals[k]
			if dv, ok := d.Get(k); ok && !falsy(dv) {
				d.Set(k, DeepMerge(sv, dv, mergeHashArrays))
			} else {
				d.Set(k, DeepMerge(sv, Clone(sv), mergeHashArrays))
			}
		}
		if !isMap {
			return dst
		}
		return d
	case []any:
		d, ok := dst.([]any)
		if !ok {
			return src
		}
		if mergeHashArrays && allMaps(s) && allMaps(d) {
			out := make([]any, len(d), max(len(d), len(s)))
			for i := range d {
				var si any = yamlx.NewMap(0)
				if i < len(s) {
					si = s[i]
				}
				out[i] = DeepMerge(si, d[i], mergeHashArrays)
			}
			if len(s) > len(d) {
				out = append(out, s[len(d):]...)
			}
			return out
		}
		return union(d, s)
	}
	return src
}

func falsy(v any) bool {
	if v == nil {
		return true
	}
	b, ok := v.(bool)
	return ok && !b
}

func allMaps(l []any) bool {
	for _, v := range l {
		if _, ok := v.(*yamlx.Map); !ok {
			return false
		}
	}
	return true
}

func union(a, b []any) []any {
	out := make([]any, 0, len(a)+len(b))
	add := func(v any) {
		for _, o := range out {
			if Equal(o, v) {
				return
			}
		}
		out = append(out, v)
	}
	for _, v := range a {
		add(v)
	}
	for _, v := range b {
		add(v)
	}
	return out
}

// Equal is strict deep equality: an integer never equals a float, and map
// key order is ignored.
func Equal(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case *yamlx.Map:
		y, ok := b.(*yamlx.Map)
		if !ok || x.Len() != y.Len() {
			return false
		}
		for k, v := range x.Vals {
			w, ok := y.Vals[k]
			if !ok || !Equal(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !Equal(x[i], y[i]) {
				return false
			}
		}
		return true
	case float64:
		y, ok := b.(float64)
		return ok && x == y
	}
	return a == b
}

// Clone returns a deep copy of maps and lists.
func Clone(v any) any {
	switch t := v.(type) {
	case *yamlx.Map:
		out := yamlx.NewMap(t.Len())
		for _, k := range t.Keys {
			out.Set(k, Clone(t.Vals[k]))
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = Clone(e)
		}
		return out
	}
	return v
}
