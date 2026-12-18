package hiera

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ympons/hilo/internal/yamlx"
)

var (
	rxInterpolation     = regexp.MustCompile(`%\{([^}]*)\}`)
	rxOnlyInterpolation = regexp.MustCompile(`(?m)^%\{([^}]*)\}$`)
	rxMethodAndArg      = regexp.MustCompile(`(?m)^(\w+)\(([^)]*)\)$`)
	rxQuotedKey         = regexp.MustCompile(`(?m)^(?:"([^"]+)"|'([^']+)')$`)
)

var emptyInterpolations = map[string]bool{
	"": true, "::": true, `""`: true, "''": true, `"::"`: true, "'::'": true,
}

const (
	methodScope   = "scope"
	methodHiera   = "hiera"
	methodLiteral = "literal"
	methodAlias   = "alias"
)

type guard struct{ seen []string }

func (g *guard) push(expr string) error {
	for _, s := range g.seen {
		if s == expr {
			return fmt.Errorf("interpolation cycle detected in [%s]", strings.Join(g.seen, ", "))
		}
	}
	g.seen = append(g.seen, expr)
	return nil
}

func (g *guard) pop() { g.seen = g.seen[:len(g.seen)-1] }

// interpolateString replaces every %{…} expression in s.
func (r *resolution) interpolateString(ctx context.Context, s string, g *guard) (any, error) {
	if g == nil {
		g = &guard{}
	}
	locs := rxInterpolation.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, nil
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		val, method, err := r.doInterpolation(ctx, s[loc[0]:loc[1]], g)
		if err != nil {
			return nil, err
		}
		if method == methodAlias {
			if _, isString := val.(string); !isString {
				if rxOnlyInterpolation.MatchString(s) {
					return val, nil
				}
				return nil, fmt.Errorf("alias() returns a %s and cannot be used inside text: %s", yamlx.TypeName(val), s)
			}
		}
		text, err := ToString(val)
		if err != nil {
			return nil, fmt.Errorf("%s in %q: %w", s[loc[0]:loc[1]], s, err)
		}
		b.WriteString(s[last:loc[0]])
		b.WriteString(text)
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

func (r *resolution) doInterpolation(ctx context.Context, data any, g *guard) (any, string, error) {
	s, ok := data.(string)
	if !ok {
		return data, "", nil
	}
	m := rxInterpolation.FindStringSubmatch(s)
	if m == nil {
		return data, "", nil
	}
	variable := m[1]
	if emptyInterpolations[strings.TrimSpace(variable)] {
		return "", "", nil
	}
	if err := g.push(variable); err != nil {
		return nil, "", err
	}
	method, key, err := methodAndKey(variable)
	if err != nil {
		return nil, "", err
	}
	if method == methodLiteral {
		// Hiera returns from inside its recursion guard here without
		// releasing the expression, so a repeated literal() in the same
		// resolution is reported as a cycle. Kept for compatibility.
		return key, method, nil
	}
	defer g.pop()
	var val any
	switch method {
	case methodScope:
		val, err = r.scopeLookup(key, m[0])
	case methodHiera, methodAlias:
		val, _, err = r.lookup(ctx, key, Spec{Strategy: First})
	}
	if err != nil {
		return nil, "", err
	}
	again, _, err := r.doInterpolation(ctx, val, g)
	if err != nil {
		return nil, "", err
	}
	return again, method, nil
}

func methodAndKey(variable string) (string, string, error) {
	m := rxMethodAndArg.FindStringSubmatch(variable)
	if m == nil {
		return methodScope, variable, nil
	}
	method := m[1]
	switch method {
	case methodHiera, methodScope, methodLiteral, methodAlias:
	default:
		return "", "", fmt.Errorf("invalid interpolation method %q", method)
	}
	q := rxQuotedKey.FindStringSubmatch(m[2])
	if q == nil {
		return "", "", fmt.Errorf("argument to interpolation method %q must be quoted, got %q", method, m[2])
	}
	if q[1] != "" {
		return method, q[1], nil
	}
	return method, q[2], nil
}

func (r *resolution) scopeLookup(key, expr string) (any, error) {
	segs, err := SplitKey(key)
	if err != nil {
		return nil, fmt.Errorf("%w in interpolation expression: %s", err, expr)
	}
	scope := yamlx.NewMap(len(r.e.scope))
	for k, v := range r.e.scope {
		scope.Set(k, v)
	}
	v, err := qualifiedLookup(segs, scope, key)
	if errors.As(err, new(notFound)) {
		return nil, nil
	}
	return v, err
}

// parseAnswer decrypts and interpolates a raw data value, returning a new
// value the caller owns.
func (r *resolution) parseAnswer(ctx context.Context, data any, g *guard) (any, error) {
	switch t := data.(type) {
	case nil:
		return nil, nil
	case bool, int, int64, uint64, float64:
		return t, nil
	case string:
		plain, err := r.e.decrypt(ctx, t)
		if err != nil {
			return nil, err
		}
		return r.interpolateString(ctx, plain, g)
	case *yamlx.Map:
		out := yamlx.NewMap(t.Len())
		origin := map[string]string{}
		for _, k := range t.Keys {
			ik, err := r.interpolateString(ctx, k, g)
			if err != nil {
				return nil, err
			}
			key, ok := ik.(string)
			if !ok {
				return nil, fmt.Errorf("key %q interpolates to a %s; keys must be text", k, yamlx.TypeName(ik))
			}
			if prev, dup := origin[key]; dup {
				return nil, fmt.Errorf("keys %q and %q both interpolate to %q", prev, k, key)
			}
			origin[key] = k
			v, err := r.parseAnswer(ctx, t.Vals[k], g)
			if err != nil {
				return nil, err
			}
			out.Set(key, v)
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			v, err := r.parseAnswer(ctx, item, g)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	}
	return nil, nil
}
