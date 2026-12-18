package target

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/hiera"
	"github.com/ympons/hilo/internal/yamlx"
)

type Target struct {
	Name      string
	Fields    *yamlx.Map
	Protected bool
	mapping   map[string]string
}

// Field returns a field by its hilo name, as text.
func (t *Target) Field(name string) string {
	src := name
	if m, ok := t.mapping[name]; ok {
		src = m
	}
	v, ok := t.Fields.Get(src)
	if !ok {
		return ""
	}
	s, err := hiera.ToString(v)
	if err != nil {
		return ""
	}
	return s
}

// Vars returns every scalar field under its file name, plus the hilo
// field names.
func (t *Target) Vars() map[string]string {
	vars := map[string]string{}
	for _, k := range t.Fields.Keys {
		if s, err := hiera.ToString(t.Fields.Vals[k]); err == nil {
			vars[k] = s
		}
	}
	for _, f := range config.TargetFields {
		vars[f] = t.Field(f)
	}
	return vars
}

func (t *Target) MarshalJSON() ([]byte, error) { return t.Fields.MarshalJSON() }

func (t *Target) MarshalYAML() (any, error) { return t.Fields.MarshalYAML() }

type Set struct {
	cfg     *config.Config
	Targets []*Target
	byName  map[string]*Target
}

var ErrNoTargets = errors.New("no targets file configured (set targets.file)")

func Load(cfg *config.Config) (*Set, error) {
	if cfg.Targets.File == "" {
		return nil, ErrNoTargets
	}
	file := cfg.Path(cfg.Targets.File)
	m, err := yamlx.DecodeOrderedMapFile(file)
	if err != nil {
		return nil, err
	}
	key := cfg.TargetsKey()
	raw, ok := m.Get(key)
	if !ok {
		return nil, fmt.Errorf("%s: no %q key", file, key)
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: %q must be a list", file, key)
	}
	s := &Set{cfg: cfg, byName: map[string]*Target{}}
	for i, item := range list {
		fields, ok := item.(*yamlx.Map)
		if !ok {
			return nil, fmt.Errorf("%s: %s[%d] must be a mapping", file, key, i)
		}
		t := &Target{Fields: fields, mapping: cfg.Targets.Fields}
		t.Name = t.Field("name")
		if t.Name == "" {
			return nil, fmt.Errorf("%s: %s[%d] has no name", file, key, i)
		}
		if _, dup := s.byName[t.Name]; dup {
			return nil, fmt.Errorf("%s: target %q is defined twice", file, t.Name)
		}
		t.Protected = protected(cfg.Targets.Protect, t)
		s.byName[t.Name] = t
		s.Targets = append(s.Targets, t)
	}
	return s, nil
}

func protected(rules map[string][]string, t *Target) bool {
	for field, globs := range rules {
		v := t.Vars()[field]
		for _, g := range globs {
			if ok, _ := path.Match(g, v); ok {
				return true
			}
		}
	}
	return false
}

func (s *Set) Get(name string) (*Target, error) {
	t, ok := s.byName[name]
	if !ok {
		return nil, fmt.Errorf("unknown target %q", name)
	}
	return t, nil
}

func (s *Set) Names() []string {
	out := make([]string, len(s.Targets))
	for i, t := range s.Targets {
		out[i] = t.Name
	}
	return out
}

// Group returns the targets whose names match the group's globs, in file
// order.
func (s *Set) Group(name string) ([]*Target, error) {
	globs, ok := s.cfg.Targets.Groups[name]
	if !ok {
		return nil, fmt.Errorf("unknown target group %q", name)
	}
	var out []*Target
	for _, t := range s.Targets {
		for _, g := range globs {
			if ok, _ := path.Match(g, t.Name); ok {
				out = append(out, t)
				break
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("target group %q matches no targets", name)
	}
	return out, nil
}

// FromBranch returns the target names the first matching branch rule
// selects, or none when no rule matches.
func (s *Set) FromBranch(branch string, getenv func(string) (string, bool)) ([]string, error) {
	if s.cfg.Targets.LowercaseBranch {
		branch = strings.ToLower(branch)
	}
	for _, r := range s.cfg.Targets.Branches {
		m := regexp.MustCompile(r.Match).FindStringSubmatch(branch)
		if m == nil {
			continue
		}
		if r.Group != "" {
			ts, err := s.Group(r.Group)
			if err != nil {
				return nil, err
			}
			names := make([]string, len(ts))
			for i, t := range ts {
				names[i] = t.Name
			}
			return names, nil
		}
		var names []string
		for _, tpl := range r.Targets {
			n, err := config.Expand(tpl, config.Context{Match: m, Getenv: getenv})
			if err != nil {
				return nil, fmt.Errorf("branch %q (rule %q): %w", branch, r.Match, err)
			}
			if _, err := s.Get(n); err != nil {
				return nil, fmt.Errorf("branch %q (rule %q): %w", branch, r.Match, err)
			}
			names = append(names, n)
		}
		return names, nil
	}
	return nil, nil
}

// Export returns the variables for a target, from targets.export or from
// every field in upper snake case.
func (s *Set) Export(t *Target, getenv func(string) (string, bool)) (config.OrderedMap, error) {
	if len(s.cfg.Targets.Export) == 0 {
		var out config.OrderedMap
		for _, k := range t.Fields.Keys {
			v, err := hiera.ToString(t.Fields.Vals[k])
			if err != nil {
				continue
			}
			out = append(out, config.KV{Key: EnvName(k), Value: v})
		}
		return out, nil
	}
	vars := t.Vars()
	out := make(config.OrderedMap, 0, len(s.cfg.Targets.Export))
	for _, kv := range s.cfg.Targets.Export {
		v, err := config.Expand(kv.Value, config.Context{Vars: vars, Lenient: true, Getenv: getenv})
		if err != nil {
			return nil, fmt.Errorf("targets.export.%s: %w", kv.Key, err)
		}
		out = append(out, config.KV{Key: kv.Key, Value: v})
	}
	return out, nil
}

var rxNonWord = regexp.MustCompile(`[^A-Za-z0-9]+`)

func EnvName(field string) string {
	return strings.ToUpper(strings.Trim(rxNonWord.ReplaceAllString(field, "_"), "_"))
}

var rxShellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]*$`)

// Quote quotes s for a POSIX shell, leaving it bare when that is safe.
func Quote(s string) string {
	if rxShellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (s *Set) Sorted() []*Target {
	out := append([]*Target(nil), s.Targets...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// WithNamespace returns a copy of t whose namespace field is ns.
func (t *Target) WithNamespace(ns string) *Target {
	key := "namespace"
	if m, ok := t.mapping["namespace"]; ok {
		key = m
	}
	f := yamlx.NewMap(t.Fields.Len() + 1)
	for _, k := range t.Fields.Keys {
		f.Set(k, t.Fields.Vals[k])
	}
	f.Set(key, ns)
	c := *t
	c.Fields = f
	return &c
}
