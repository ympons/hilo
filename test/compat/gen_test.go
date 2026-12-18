package compat

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
)

type LookupReq struct {
	Key             string `json:"key"`
	Strategy        string `json:"strategy"`
	MergeHashArrays bool   `json:"mergeHashArrays"`
}

type Result struct {
	Found bool   `json:"found,omitempty"`
	Value any    `json:"value,omitempty"`
	Error string `json:"error,omitempty"`
}

type Case struct {
	Backend   string            `json:"backend"`
	Hierarchy []string          `json:"hierarchy"`
	Scope     map[string]string `json:"scope"`
	Files     map[string]string `json:"files"`
	Lookups   []LookupReq       `json:"lookups"`
	Expect    []Result          `json:"expect,omitempty"`
}

type gen struct {
	r       *rand.Rand
	encrypt bool
}

var (
	topKeys    = []string{"a", "b", "c", "t::m", "t::n", "num", "s", "flag", "x.y"}
	nestedKeys = []string{"p", "q", "r", "s"}
	words      = []string{"alpha", "beta", "gamma", "delta", "a b", "", "x:y", "#hash", "50%", "q\"uote", "multi\nline"}
	floats     = []string{"0.5", "2.0", "-1.25", "100.0", "1.0e+20", "1.5e-05", "3.14159", "0.1", "12345678901234567.0"}
	hierTpls   = []string{
		"env/%{environment}/%{namespace}/%{app}",
		"env/%{environment}/%{namespace}/_default",
		"env/%{environment}/%{region}/_default",
		"env/%{environment}/_default",
		"app/%{app}",
		"app/%{scope('app')}/extra",
		"%{missing}/oops",
		"lit/%{literal('fixed')}",
		"region/%{region}",
		"_default/%{app}",
		"_default/_global",
	}
)

func newGen(seed uint64, encrypt bool) *gen {
	return &gen{r: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), encrypt: encrypt}
}

func (g *gen) pick(xs []string) string { return xs[g.r.IntN(len(xs))] }
func (g *gen) chance(p float64) bool   { return g.r.Float64() < p }

func (g *gen) Case() Case {
	c := Case{Backend: "dual", Files: map[string]string{}}
	if g.chance(0.4) {
		c.Backend = "yaml"
	}
	if g.encrypt {
		c.Backend = "eyaml"
	}
	c.Scope = map[string]string{
		"environment": g.pick([]string{"prod", "stg"}),
		"namespace":   g.pick([]string{"ns1", "ns2"}),
		"app":         g.pick([]string{"api", "web"}),
	}
	if g.chance(0.6) {
		c.Scope["region"] = g.pick([]string{"us", "eu"})
	} else if g.chance(0.5) {
		c.Scope["region"] = ""
	}
	if g.chance(0.5) {
		c.Scope["image"] = g.pick([]string{"repo/app:1", "x%{app}y", "%{literal('z')}"})
	}

	tpls := append([]string(nil), hierTpls...)
	g.r.Shuffle(len(tpls), func(i, j int) { tpls[i], tpls[j] = tpls[j], tpls[i] })
	c.Hierarchy = tpls[:2+g.r.IntN(5)]

	for _, tpl := range c.Hierarchy {
		for _, src := range expandAll(tpl) {
			if g.chance(0.8) {
				c.Files[src] = g.file()
			}
		}
	}

	keys := append([]string{}, topKeys...)
	keys = append(keys, "a.p", "a.0", "a.0.p", "t::m.p", "'x.y'", "\"a\"", "a..b", "missing", "c.q.r")
	for _, k := range keys {
		c.Lookups = append(c.Lookups, LookupReq{Key: k, Strategy: "first"})
		if !g.encrypt && g.chance(0.5) {
			c.Lookups = append(c.Lookups, LookupReq{Key: k, Strategy: "deep", MergeHashArrays: g.chance(0.5)})
		}
	}
	return c
}

func expandAll(tpl string) []string {
	out := []string{}
	for _, env := range []string{"prod", "stg"} {
		for _, ns := range []string{"ns1", "ns2"} {
			for _, app := range []string{"api", "web"} {
				for _, region := range []string{"us", "eu"} {
					s := tpl
					s = strings.ReplaceAll(s, "%{environment}", env)
					s = strings.ReplaceAll(s, "%{namespace}", ns)
					s = strings.ReplaceAll(s, "%{app}", app)
					s = strings.ReplaceAll(s, "%{scope('app')}", app)
					s = strings.ReplaceAll(s, "%{literal('fixed')}", "fixed")
					s = strings.ReplaceAll(s, "%{region}", region)
					if strings.Contains(s, "%{") {
						continue
					}
					out = append(out, s)
				}
			}
		}
	}
	sort.Strings(out)
	uniq := out[:0]
	for i, s := range out {
		if i == 0 || s != out[i-1] {
			uniq = append(uniq, s)
		}
	}
	return uniq
}

func (g *gen) file() string {
	var b strings.Builder
	n := g.r.IntN(len(topKeys) + 1)
	keys := append([]string{}, topKeys...)
	g.r.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	for _, k := range keys[:n] {
		var v any
		switch {
		case strings.HasPrefix(k, "t::") || k == "c":
			if g.chance(0.85) {
				v = g.mapValue(0)
			} else {
				v = g.scalar()
			}
		default:
			v = g.value(0)
		}
		emitEntry(&b, quote(k), v, 0)
	}
	return b.String()
}

func (g *gen) value(depth int) any {
	if depth >= 3 {
		return g.scalar()
	}
	switch g.r.IntN(6) {
	case 0:
		return g.mapValue(depth)
	case 1:
		return g.listValue(depth)
	default:
		return g.scalar()
	}
}

type omap struct {
	keys []string
	vals []any
}

func (g *gen) mapValue(depth int) omap {
	n := g.r.IntN(4)
	keys := append([]string{}, nestedKeys...)
	g.r.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	m := omap{}
	for _, k := range keys[:n] {
		m.keys = append(m.keys, k)
		m.vals = append(m.vals, g.value(depth+1))
	}
	if depth == 0 && g.chance(0.1) {
		m.keys = append(m.keys, "k_%{app}")
		m.vals = append(m.vals, g.scalar())
	}
	return m
}

func (g *gen) listValue(depth int) []any {
	n := g.r.IntN(5)
	out := make([]any, 0, n)
	maps := g.chance(0.4)
	for i := 0; i < n; i++ {
		if maps {
			out = append(out, g.mapValue(depth+1))
		} else if g.chance(0.7) {
			out = append(out, g.smallScalar())
		} else {
			out = append(out, g.scalar())
		}
	}
	return out
}

func (g *gen) smallScalar() any {
	switch g.r.IntN(4) {
	case 0:
		return rawInt(g.r.IntN(3))
	case 1:
		return rawFloat("1.0")
	}
	return g.pick([]string{"x", "y", "z"})
}

type rawInt int
type rawFloat string
type rawBool bool
type rawNull struct{}

func (g *gen) scalar() any {
	switch g.r.IntN(10) {
	case 0:
		return rawInt(g.r.IntN(2000) - 1000)
	case 1:
		return rawFloat(g.pick(floats))
	case 2:
		return rawBool(g.chance(0.5))
	case 3:
		return rawNull{}
	}
	return g.str()
}

func (g *gen) str() string {
	n := 1 + g.r.IntN(3)
	var parts []string
	for i := 0; i < n; i++ {
		parts = append(parts, g.fragment())
	}
	if g.chance(0.15) {
		return g.pick([]string{"%{alias('a')}", "%{alias('t::m')}", "%{alias('num')}", "%{alias('missing')}", "%{alias('b')}"})
	}
	return strings.Join(parts, g.pick([]string{"", "-", " ", "/"}))
}

func (g *gen) fragment() string {
	opts := []func() string{
		func() string { return g.pick(words) },
		func() string { return "%{environment}" },
		func() string { return "%{app}" },
		func() string { return "%{region}" },
		func() string { return "%{image}" },
		func() string { return "%{nope}" },
		func() string { return "%{scope('namespace')}" },
		func() string { return "%{scope(\"app\")}" },
		func() string { return "%{hiera('s')}" },
		func() string { return "%{hiera('num')}" },
		func() string { return "%{hiera('flag')}" },
		func() string { return "%{hiera('a')}" },
		func() string { return "%{hiera('a.p')}" },
		func() string { return "%{hiera('missing')}" },
		func() string { return "%{literal('%')}" },
		func() string { return "%{literal('%')}{app}" },
		func() string { return "%{}" },
		func() string { return "%{::}" },
		func() string { return "%{''}" },
		func() string { return "%{bogus('x')}" },
		func() string { return "%{hiera(s)}" },
		func() string { return "%{alias('s')}" },
		func() string { return "%{a.b}" },
		func() string { return "%{app.x}" },
	}
	if g.encrypt {
		opts = append(opts,
			func() string { return g.token("plain") },
			func() string { return g.token("with %{app} inside") },
			func() string { return g.token("trailing\n") },
			func() string { return g.token("two\nlines\n") },
			func() string { return g.token("%{hiera('s')}") },
			func() string { return g.wrappedToken("wrapped secret value that is long") },
			func() string { return "ENC[" + b64("noscheme") + "]" },
		)
	}
	return opts[g.r.IntN(len(opts))]()
}

func (g *gen) token(plain string) string { return "ENC[TEST," + b64(plain) + "]" }

func (g *gen) wrappedToken(plain string) string {
	t := g.token(plain)
	return t[:12] + "\n" + t[12:20] + " " + t[20:]
}

func quote(s string) string { return strconv.Quote(s) }

func scalarText(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return quote(t), true
	case rawInt:
		return strconv.Itoa(int(t)), true
	case rawFloat:
		return string(t), true
	case rawBool:
		return strconv.FormatBool(bool(t)), true
	case rawNull:
		return "null", true
	}
	return "", false
}

func emitEntry(b *strings.Builder, key string, v any, indent int) {
	pad := strings.Repeat(" ", indent)
	if s, ok := scalarText(v); ok {
		fmt.Fprintf(b, "%s%s: %s\n", pad, key, s)
		return
	}
	switch t := v.(type) {
	case omap:
		if len(t.keys) == 0 {
			fmt.Fprintf(b, "%s%s: {}\n", pad, key)
			return
		}
		fmt.Fprintf(b, "%s%s:\n", pad, key)
		for i, k := range t.keys {
			emitEntry(b, quote(k), t.vals[i], indent+2)
		}
	case []any:
		if len(t) == 0 {
			fmt.Fprintf(b, "%s%s: []\n", pad, key)
			return
		}
		fmt.Fprintf(b, "%s%s:\n", pad, key)
		emitList(b, t, indent+2)
	}
}

func emitList(b *strings.Builder, l []any, indent int) {
	pad := strings.Repeat(" ", indent)
	for _, item := range l {
		if s, ok := scalarText(item); ok {
			fmt.Fprintf(b, "%s- %s\n", pad, s)
			continue
		}
		switch t := item.(type) {
		case omap:
			if len(t.keys) == 0 {
				fmt.Fprintf(b, "%s- {}\n", pad)
				continue
			}
			fmt.Fprintf(b, "%s-\n", pad)
			for i, k := range t.keys {
				emitEntry(b, quote(k), t.vals[i], indent+2)
			}
		case []any:
			if len(t) == 0 {
				fmt.Fprintf(b, "%s- []\n", pad)
				continue
			}
			fmt.Fprintf(b, "%s-\n", pad)
			emitList(b, t, indent+2)
		}
	}
}

func sortStrings(s []string) { sort.Strings(s) }
