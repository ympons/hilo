package facts

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/ympons/hilo/internal/config"
)

var rxValue = regexp.MustCompile(`^[A-Za-z0-9._-]*$`)

// Input holds the built-in facts as given on the command line or by a target.
type Input struct {
	App         string
	Chart       string
	Environment string
	Namespace   string
	Version     string
	Set         map[string]string
}

type Facts struct {
	names  []string
	values map[string]string
}

// Resolve computes built-in and derived facts. Facts referenced by a
// hierarchy entry are restricted to a safe character set.
func Resolve(defs []config.Fact, in Input, hierarchy []string) (*Facts, error) {
	f := &Facts{values: map[string]string{}}
	chart := in.Chart
	if chart == "" {
		chart = in.App
	}
	f.put("app", in.App)
	f.put("chart", chart)
	f.put("environment", in.Environment)
	f.put("namespace", in.Namespace)
	f.put("version", in.Version)
	declared := map[string]bool{}
	for _, d := range defs {
		declared[d.Name] = true
	}
	for name := range in.Set {
		if !declared[name] {
			return nil, fmt.Errorf("--fact %s: not a derived fact in the configuration", name)
		}
	}
	for _, d := range defs {
		if v, ok := in.Set[d.Name]; ok {
			f.put(d.Name, v)
			continue
		}
		v, err := config.Expand(d.Value, config.Context{Vars: f.values})
		if err != nil {
			return nil, fmt.Errorf("fact %s: %w", d.Name, err)
		}
		if d.Match != "" {
			if m := regexp.MustCompile(d.Match).FindStringSubmatch(v); m != nil {
				v = m[1]
			}
		}
		f.put(d.Name, v)
	}
	for _, n := range PathFacts(hierarchy) {
		if err := Check(n, f.values[n]); err != nil {
			return nil, err
		}
	}
	return f, nil
}

var rxRef = regexp.MustCompile(`%\{([^}]*)\}`)

// PathFacts lists the names referenced by hierarchy entries.
func PathFacts(hierarchy []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range hierarchy {
		for _, m := range rxRef.FindAllStringSubmatch(h, -1) {
			n := strings.TrimSpace(m[1])
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	return out
}

func Check(name, v string) error {
	if !rxValue.MatchString(v) || v == "." || v == ".." {
		return fmt.Errorf("fact %s=%q: only letters, digits, '.', '_' and '-' are allowed, and not '.' or '..'", name, v)
	}
	return nil
}

func (f *Facts) put(name, v string) {
	if _, ok := f.values[name]; !ok {
		f.names = append(f.names, name)
	}
	f.values[name] = v
}

func (f *Facts) Get(name string) (string, bool) {
	v, ok := f.values[name]
	return v, ok
}

func (f *Facts) Value(name string) string { return f.values[name] }

// Names returns fact names in definition order.
func (f *Facts) Names() []string { return append([]string(nil), f.names...) }

func (f *Facts) Map() map[string]string {
	m := make(map[string]string, len(f.values))
	for k, v := range f.values {
		m[k] = v
	}
	return m
}

func (f *Facts) String() string {
	names := f.Names()
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = n + "=" + f.values[n]
	}
	return strings.Join(parts, " ")
}

// ParsePairs parses NAME=VALUE pairs, splitting at the first '='.
func ParsePairs(flag string, pairs []string) (map[string]string, []string, error) {
	m := map[string]string{}
	var order []string
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, nil, fmt.Errorf("%s %q: want NAME=VALUE", flag, p)
		}
		if _, dup := m[k]; !dup {
			order = append(order, k)
		}
		m[k] = v
	}
	return m, order, nil
}
