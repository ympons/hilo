package subst

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/ympons/hilo/internal/hiera"
	"github.com/ympons/hilo/internal/yamlx"
)

var rxPlaceholder = regexp.MustCompile(`%\{([^}]+)\}`)

// Scanner finds the names a text references.
type Scanner struct {
	values *regexp.Regexp
	index  *regexp.Regexp
}

func NewScanner(valuesKey string) *Scanner {
	k := regexp.QuoteMeta(valuesKey)
	return &Scanner{
		values: regexp.MustCompile(`(?:\.Values)?\.` + k + `\.([^}^\s)]+)`),
		index:  regexp.MustCompile(`(?:\.Values)?\.` + k + ` +["']([^"']+)['"]`),
	}
}

// Names returns referenced names in order of first appearance, line by
// line: %{name} references first, then .Values.K.name, then index forms.
func (s *Scanner) Names(text string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(ms [][]string) {
		for _, m := range ms {
			n := strings.TrimSpace(m[1])
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	for _, line := range strings.SplitAfter(text, "\n") {
		add(rxPlaceholder.FindAllStringSubmatch(line, -1))
		add(s.values.FindAllStringSubmatch(line, -1))
		add(s.index.FindAllStringSubmatch(line, -1))
	}
	return out
}

type Source int

const (
	FromOverride Source = iota
	FromFact
	FromData
	Missing
)

func (s Source) String() string {
	return [...]string{"override", "fact", "data", "missing"}[s]
}

type Entry struct {
	Name   string
	Value  any
	Source Source
}

// LookupFunc looks a name up in data.
type LookupFunc func(ctx context.Context, key string) (any, bool, error)

// Resolver resolves names to values: override, then fact, then data.
type Resolver struct {
	overrides map[string]string
	ovOrder   []string
	facts     map[string]string
	factOrder []string
	lookup    LookupFunc
	entries   map[string]*Entry
	order     []string
}

func NewResolver(factOrder []string, facts map[string]string, ovOrder []string, overrides map[string]string, lookup LookupFunc) *Resolver {
	r := &Resolver{overrides: overrides, ovOrder: ovOrder, facts: facts, factOrder: factOrder, lookup: lookup, entries: map[string]*Entry{}}
	for _, n := range factOrder {
		r.record(&Entry{Name: n, Value: facts[n], Source: FromFact})
	}
	for _, n := range ovOrder {
		r.record(&Entry{Name: n, Value: overrides[n], Source: FromOverride})
	}
	return r
}

func (r *Resolver) record(e *Entry) {
	if _, ok := r.entries[e.Name]; !ok {
		r.order = append(r.order, e.Name)
	}
	r.entries[e.Name] = e
}

// Resolve resolves name once and caches the result.
func (r *Resolver) Resolve(ctx context.Context, name string) (*Entry, error) {
	if e, ok := r.entries[name]; ok {
		return e, nil
	}
	e := &Entry{Name: name, Source: Missing}
	if r.lookup != nil {
		v, found, err := r.lookup(ctx, name)
		if err != nil {
			return nil, err
		}
		if found && v != nil {
			e.Value, e.Source = v, FromData
		}
	}
	r.record(e)
	return e, nil
}

// ResolveAll resolves every name referenced by texts.
func (r *Resolver) ResolveAll(ctx context.Context, sc *Scanner, texts ...string) error {
	for _, t := range texts {
		for _, n := range sc.Names(t) {
			if _, err := r.Resolve(ctx, n); err != nil {
				return err
			}
		}
	}
	return nil
}

// Entries returns every resolved name in resolution order: facts,
// overrides, then names in order of first reference.
func (r *Resolver) Entries() []*Entry {
	out := make([]*Entry, len(r.order))
	for i, n := range r.order {
		out[i] = r.entries[n]
	}
	return out
}

// Values returns the render values as an ordered map.
func (r *Resolver) Values() *yamlx.Map {
	m := yamlx.NewMap(len(r.order))
	for _, e := range r.Entries() {
		m.Set(e.Name, e.Value)
	}
	return m
}

// Missing returns the names that resolved to nothing.
func (r *Resolver) Missing() []string {
	var out []string
	for _, e := range r.Entries() {
		if e.Source == Missing {
			out = append(out, e.Name)
		}
	}
	return out
}

// Substitute replaces each %{name} in text once with the string form of
// its value. Names must have been resolved. It returns the names that
// resolved to nothing, in order of appearance.
func (r *Resolver) Substitute(text string) (string, []string, error) {
	var missing []string
	var firstErr error
	out := rxPlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		name := strings.TrimSpace(m[2 : len(m)-1])
		e, ok := r.entries[name]
		if !ok || e.Source == Missing {
			missing = append(missing, name)
			return ""
		}
		s, err := hiera.ToString(e.Value)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%%{%s}: %w; reference it through .Values instead", name, err)
		}
		return s
	})
	return out, missing, firstErr
}
