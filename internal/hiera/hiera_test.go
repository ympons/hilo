package hiera

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/yamlx"
)

func dataDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name)+".yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func engine(t *testing.T, files map[string]string, o Options) *Engine {
	t.Helper()
	o.DataDir = dataDir(t, files)
	if o.Hierarchy == nil {
		o.Hierarchy = []string{"env/%{environment}", "app/%{app}", "common"}
	}
	if o.Scope == nil {
		o.Scope = map[string]string{"environment": "stg", "app": "web", "namespace": "ns1"}
	}
	e, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func js(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lookup(t *testing.T, e *Engine, key string, spec Spec) (string, bool) {
	t.Helper()
	v, found, err := e.LookupOrdered(context.Background(), key, spec)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return js(t, v), found
}

var first = Spec{Strategy: First}

func TestNewHierarchy(t *testing.T) {
	e := engine(t, nil, Options{Hierarchy: []string{
		"env/%{environment}/%{namespace}",
		"%{missing}/x",
		"x/%{missing}",
		"a//%{missing}b",
		"lit/%{literal('%')}{app}",
		"sc/%{scope('app')}",
		"%{::environment}",
		"plain",
		"%{''}",
	}})
	var got []string
	for _, l := range e.Levels() {
		got = append(got, l.Source)
		if !strings.HasSuffix(l.File, filepath.FromSlash(l.Source)+".yaml") {
			t.Fatalf("file %s", l.File)
		}
	}
	want := "env/stg/ns1,lit/%{app},sc/web,plain"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v want %s", got, want)
	}
	if e.Scope()["app"] != "web" {
		t.Fatal("scope")
	}
}

func TestNewHierarchyErrors(t *testing.T) {
	dir := t.TempDir()
	for entry, want := range map[string]string{
		"%{hiera('x')}":   "hiera() is not allowed in the hierarchy",
		"%{alias('x')}":   "alias() is not allowed",
		"%{bogus('x')}":   `invalid interpolation method "bogus"`,
		"%{scope(x)}":     "must be quoted",
		"../outside":      "resolves outside the data directory",
		"a/../../outside": "resolves outside the data directory",
	} {
		_, err := New(Options{DataDir: dir, Hierarchy: []string{entry}, Scope: map[string]string{"environment": "x"}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v want %q", entry, err, want)
		}
	}
	if _, err := New(Options{DataDir: dir, Hierarchy: []string{"a/../b"}}); err != nil {
		t.Fatalf("paths that stay inside are allowed: %v", err)
	}
}

func TestFirstLookup(t *testing.T) {
	e := engine(t, map[string]string{
		"env/stg":  "image: stg-image\nflag: false\nempty:\nzero: 0\n",
		"app/web":  "image: web-image\nport: 8080\nflag: true\n",
		"common":   "image: common-image\nonly: here\nlist: [1, 2]\nmap: {a: {b: c}}\n",
		"env/prod": "image: prod-image\n",
	}, Options{})
	tests := []struct {
		key, want string
		found     bool
	}{
		{"image", `"stg-image"`, true},
		{"port", "8080", true},
		{"flag", "false", true},
		{"empty", "null", true},
		{"zero", "0", true},
		{"only", `"here"`, true},
		{"nope", "null", false},
		{"list.1", "2", true},
		{"list.5", "null", false},
		{"map.a.b", `"c"`, true},
		{"map.a.x", "null", false},
		{"map.'a'.\"b\"", `"c"`, true},
	}
	for _, tt := range tests {
		got, found := lookup(t, e, tt.key, first)
		if got != tt.want || found != tt.found {
			t.Errorf("%s: got %s %v want %s %v", tt.key, got, found, tt.want, tt.found)
		}
	}
	for key, want := range map[string]string{
		"map.0":     "type mismatch: got map when a list was expected",
		"list.a":    "type mismatch: got list when a map was expected",
		"image.x":   "type mismatch: got string when a map was expected",
		"a..b":      "syntax error in key: a..b",
		"'unclosed": "syntax error",
	} {
		_, _, err := e.LookupOrdered(context.Background(), key, first)
		var le *LookupError
		if !errors.As(err, &le) || le.Key != key || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v want %q", key, err, want)
		}
	}
}

func TestLookupPlain(t *testing.T) {
	e := engine(t, map[string]string{"common": "m: {b: 1, a: 2}\n"}, Options{})
	v, found, err := e.Lookup(context.Background(), "m")
	if err != nil || !found {
		t.Fatal(err)
	}
	if _, ok := v.(map[string]any); !ok {
		t.Fatalf("Lookup returns plain maps: %T", v)
	}
	v, found, err = e.Lookup(context.Background(), "nope")
	if err != nil || found || v != nil {
		t.Fatal(v, found, err)
	}
}

func TestDeepMergeLookup(t *testing.T) {
	e := engine(t, map[string]string{
		"env/stg": "cfg:\n  a: stg\n  nested: {x: 1}\n  list: [stg]\n  off: false\n",
		"app/web": "cfg:\n  a: web\n  b: web\n  nested: {y: 2}\n  list: [web, stg]\n  off: true\n  gone: null\n",
		"common":  "cfg:\n  c: common\n  nested: {x: 0, z: 3}\n  list: [common]\n",
	}, Options{})
	got, found := lookup(t, e, "cfg", Spec{Strategy: Deep})
	want := `{"c":"common","nested":{"x":1,"z":3,"y":2},"list":["common","web","stg"],"a":"stg","b":"web","off":false,"gone":null}`
	if !found || got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	got, _ = lookup(t, e, "cfg", first)
	if got != `{"a":"stg","nested":{"x":1},"list":["stg"],"off":false}` {
		t.Fatalf("first: %s", got)
	}
}

func TestShallowOverlay(t *testing.T) {
	e := engine(t, map[string]string{
		"env/stg": "cfg:\n  s: [1, 1, y]\n  m: {x: 1}\n",
		"common":  "cfg:\n  s: text\n  m: {y: 2}\n",
	}, Options{})
	deep, _ := lookup(t, e, "cfg", Spec{Strategy: Deep})
	over, _ := lookup(t, e, "cfg", Spec{Strategy: Deep, ShallowOverlay: true})
	if deep != `{"s":[1,1,"y"],"m":{"y":2,"x":1}}` {
		t.Fatalf("deep %s", deep)
	}
	if over != `{"s":[1,"y"],"m":{"y":2,"x":1}}` {
		t.Fatalf("overlay %s", over)
	}
	again, _ := lookup(t, e, "cfg", Spec{Strategy: Deep, ShallowOverlay: true})
	plain, _ := lookup(t, e, "cfg", first)
	if again != over || plain != `{"s":[1,1,"y"],"m":{"x":1}}` {
		t.Fatalf("lookups must not change cached data: %s %s", again, plain)
	}
}

func TestMergeHashArrays(t *testing.T) {
	e := engine(t, map[string]string{
		"env/stg": "cfg:\n  items: [{a: 1}, {b: 2}, {c: 3}]\n",
		"common":  "cfg:\n  items: [{a: 0, z: 9}]\n",
	}, Options{})
	got, _ := lookup(t, e, "cfg", Spec{Strategy: Deep, MergeHashArrays: true})
	if got != `{"items":[{"a":1,"z":9},{"b":2},{"c":3}]}` {
		t.Fatal(got)
	}
	got, _ = lookup(t, e, "cfg", Spec{Strategy: Deep})
	if got != `{"items":[{"a":0,"z":9},{"a":1},{"b":2},{"c":3}]}` {
		t.Fatal(got)
	}
}

func TestDeepErrors(t *testing.T) {
	e := engine(t, map[string]string{"env/stg": "cfg: [1]\n", "common": "cfg: {a: 1}\n"}, Options{})
	_, _, err := e.LookupOrdered(context.Background(), "cfg", Spec{Strategy: Deep})
	if err == nil || !strings.Contains(err.Error(), "strategy deep needs a map, found list") {
		t.Fatal(err)
	}
	_, _, err = e.LookupOrdered(context.Background(), "cfg.a", Spec{Strategy: Deep})
	if err == nil || !strings.Contains(err.Error(), "strategy deep cannot be used with dotted key") {
		t.Fatal(err)
	}
}

func TestSpecFor(t *testing.T) {
	deep := Spec{Strategy: Deep, MergeHashArrays: true}
	e := engine(t, nil, Options{
		Default: Spec{},
		Rules:   []Rule{{Match: regexp.MustCompile(`^template::`), Spec: deep}, {Match: regexp.MustCompile(`.*`), Spec: Spec{Strategy: Deep}}},
	})
	if e.SpecFor("template::x") != deep || e.SpecFor("other").Strategy != Deep {
		t.Fatal("rules in order")
	}
	e = engine(t, nil, Options{})
	if e.SpecFor("x").Strategy != First {
		t.Fatal("default strategy is first")
	}
}

func TestParseStrategy(t *testing.T) {
	for _, s := range []string{"first", "deep"} {
		if got, err := ParseStrategy(s); err != nil || string(got) != s {
			t.Fatal(got, err)
		}
	}
	if _, err := ParseStrategy("hash"); err == nil {
		t.Fatal("unknown strategy accepted")
	}
}

func TestInterpolation(t *testing.T) {
	e := engine(t, map[string]string{
		"common": `name: "%{app}-%{environment}"
scoped: "%{scope('namespace')}/%{scope(\"app\")}/%{::app}"
lit: "%{literal('%')}{app}"
empty: "a%{}b%{::}c%{''}d%{\"\"}e%{'::'}f"
missing: "[%{nope}]"
dotted: "%{app.x}"
ref: "img=%{hiera('image')}"
image: nginx
num: 42
float: 0.5
bool: true
null_ref: "%{hiera('nothing')}"
nested_ref: "%{hiera('cfg.port')}"
cfg: {port: 8080, host: "%{app}.svc"}
list_ref: "%{alias('list')}"
list: [a, "%{app}"]
map_alias: "%{alias('cfg')}"
str_alias: "pre-%{alias('image')}"
bad_alias: "pre-%{alias('cfg')}"
bad_text: "x%{hiera('cfg')}"
multi_alias: "line\n%{alias('cfg')}"
"key_%{app}": keyed
deep:
  - "%{app}"
  - {k: "%{environment}"}
num_text: "%{hiera('num')}/%{hiera('float')}/%{hiera('bool')}"
`,
	}, Options{})
	tests := map[string]string{
		"name":        `"web-stg"`,
		"scoped":      `"ns1/web/"`,
		"lit":         `"%{app}"`,
		"empty":       `"abcdef"`,
		"missing":     `"[]"`,
		"ref":         `"img=nginx"`,
		"null_ref":    `""`,
		"nested_ref":  `"8080"`,
		"list_ref":    `["a","web"]`,
		"map_alias":   `{"port":8080,"host":"web.svc"}`,
		"str_alias":   `"pre-nginx"`,
		"multi_alias": `{"port":8080,"host":"web.svc"}`,
		"key_web":     "null",
		"deep":        `["web",{"k":"stg"}]`,
		"num_text":    `"42/0.5/true"`,
	}
	for key, want := range tests {
		got, _ := lookup(t, e, key, first)
		if got != want {
			t.Errorf("%s: got %s want %s", key, got, want)
		}
	}
	whole, _ := lookup(t, e, "cfg", first)
	if whole != `{"port":8080,"host":"web.svc"}` {
		t.Fatal(whole)
	}
	for key, want := range map[string]string{
		"bad_alias": "alias() returns a map and cannot be used inside text",
		"bad_text":  "a map cannot be used as text",
		"dotted":    `type mismatch: got string when a map was expected to access value using "x" from key "app.x"`,
	} {
		_, _, err := e.LookupOrdered(context.Background(), key, first)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v want %q", key, err, want)
		}
	}
}

func TestInterpolatedKeys(t *testing.T) {
	e := engine(t, map[string]string{"common": "m:\n  \"k_%{app}\": 1\n  other: 2\ndup:\n  \"%{app}\": 1\n  web: 2\nbad:\n  \"%{alias('l')}\": 1\nl: [1]\n"}, Options{})
	got, _ := lookup(t, e, "m", first)
	if got != `{"k_web":1,"other":2}` {
		t.Fatal(got)
	}
	_, _, err := e.LookupOrdered(context.Background(), "dup", first)
	if err == nil || !strings.Contains(err.Error(), `both interpolate to "web"`) {
		t.Fatal(err)
	}
	_, _, err = e.LookupOrdered(context.Background(), "bad", first)
	if err == nil || !strings.Contains(err.Error(), "keys must be text") {
		t.Fatal(err)
	}
}

func TestCycles(t *testing.T) {
	e := engine(t, map[string]string{"common": `a: "%{hiera('b')}"
b: "%{hiera('a')}"
self: "%{hiera('self')}"
twice: "%{literal('%')}%{literal('%')}"
ok_twice: "%{app}%{app}"
via_alias: "%{alias('via_alias')}"
`}, Options{})
	for key, want := range map[string]string{
		"a":         "lookup cycle: a -> b -> a",
		"self":      "lookup cycle: self -> self",
		"twice":     "interpolation cycle detected in [literal('%')]",
		"via_alias": "lookup cycle",
	} {
		_, _, err := e.LookupOrdered(context.Background(), key, first)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v want %q", key, err, want)
		}
	}
	got, _ := lookup(t, e, "ok_twice", first)
	if got != `"webweb"` {
		t.Fatal(got)
	}
}

func TestMaxDepth(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxDepth+5; i++ {
		b.WriteString("k")
		b.WriteString(strings.Repeat("x", i))
		b.WriteString(": \"%{hiera('k")
		b.WriteString(strings.Repeat("x", i+1))
		b.WriteString("')}\"\n")
	}
	e := engine(t, map[string]string{"common": b.String()}, Options{})
	_, _, err := e.LookupOrdered(context.Background(), "k", first)
	if err == nil || !strings.Contains(err.Error(), "nested deeper than") {
		t.Fatal(err)
	}
}

func TestDecrypt(t *testing.T) {
	dec := func(_ context.Context, s string) (string, error) {
		if strings.Contains(s, "FAIL") {
			return "", errors.New("cannot decrypt")
		}
		return strings.ReplaceAll(s, "ENC[x]", "%{app}-secret"), nil
	}
	e := engine(t, map[string]string{"common": "pw: \"ENC[x]\"\nbad: FAIL\nkey_ENC[x]: 1\n"}, Options{Decrypt: dec})
	got, _ := lookup(t, e, "pw", first)
	if got != `"web-secret"` {
		t.Fatalf("decrypted text is interpolated: %s", got)
	}
	_, _, err := e.LookupOrdered(context.Background(), "bad", first)
	if err == nil || !strings.Contains(err.Error(), "cannot decrypt") || !strings.Contains(err.Error(), "common.yaml") {
		t.Fatal(err)
	}
}

func TestTrace(t *testing.T) {
	var events []TraceEvent
	e := engine(t, map[string]string{"env/stg": "a: 1\n", "common": "a: 2\n"}, Options{Trace: func(ev TraceEvent) { events = append(events, ev) }})
	if _, _, err := e.LookupOrdered(context.Background(), "a", Spec{Strategy: Deep}); err == nil || len(events) != 1 {
		t.Fatal("deep needs maps", err, events)
	}
	events = nil
	if _, _, err := e.LookupOrdered(context.Background(), "a", first); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || !events[0].Found || events[0].Level.Source != "env/stg" || events[0].Value != 1 {
		t.Fatalf("%+v", events)
	}
	events = nil
	lookup(t, e, "missing", first)
	if len(events) != 3 || events[0].Found {
		t.Fatalf("%+v", events)
	}
}

func TestContextCancelled(t *testing.T) {
	e := engine(t, map[string]string{"common": "a: 1\n"}, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := e.LookupOrdered(ctx, "a", first); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFileCache(t *testing.T) {
	dir := dataDir(t, map[string]string{"ok": "a: 1\n", "empty": "", "list": "- 1\n", "bad": "a: [\n"})
	c := NewFileCache()
	m, err := c.Load(filepath.Join(dir, "ok.yaml"))
	if err != nil || m.Len() != 1 {
		t.Fatal(m, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ok.yaml"), []byte("b: 2\nc: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if m, _ := c.Load(filepath.Join(dir, "ok.yaml")); m.Len() != 1 {
		t.Fatal("files are read once")
	}
	if m, err := c.Load(filepath.Join(dir, "missing.yaml")); m != nil || err != nil {
		t.Fatal("missing files are empty levels")
	}
	if m, err := c.Load(filepath.Join(dir, "empty.yaml")); err != nil || m.Len() != 0 {
		t.Fatal(m, err)
	}
	if _, err := c.Load(filepath.Join(dir, "list.yaml")); err == nil || !strings.Contains(err.Error(), "top level must be a mapping") {
		t.Fatal(err)
	}
	if _, err := c.Load(filepath.Join(dir, "bad.yaml")); err == nil {
		t.Fatal("syntax error")
	}
	e := engine(t, map[string]string{"common": "- 1\n"}, Options{})
	if _, _, err := e.LookupOrdered(context.Background(), "a", first); err == nil {
		t.Fatal("bad data file must fail the lookup")
	}
}

func TestToString(t *testing.T) {
	tests := []struct {
		v    any
		want string
	}{
		{nil, ""}, {"s", "s"}, {true, "true"}, {false, "false"}, {42, "42"}, {int64(-7), "-7"},
		{uint64(18446744073709551615), "18446744073709551615"}, {1.5, "1.5"}, {2.0, "2.0"},
	}
	for _, tt := range tests {
		got, err := ToString(tt.v)
		if err != nil || got != tt.want {
			t.Errorf("%#v: got %q %v", tt.v, got, err)
		}
	}
	for _, v := range []any{map[string]any{}, yamlx.NewMap(0), []any{}, struct{}{}} {
		if _, err := ToString(v); err == nil {
			t.Errorf("%T accepted", v)
		}
	}
}

func TestFormatFloat(t *testing.T) {
	tests := map[float64]string{
		0: "0.0", math.Copysign(0, -1): "-0.0", 1: "1.0", -1.5: "-1.5", 0.1: "0.1",
		100: "100.0", 1e15: "1000000000000000.0", 1e16: "1.0e+16", 1.5e16: "1.5e+16",
		12345678901234567: "1.2345678901234568e+16", 0.0001: "0.0001", 0.00001: "1.0e-05",
		1.5e-5: "1.5e-05", 1e100: "1.0e+100", 3.14159: "3.14159",
		math.Inf(1): "Infinity", math.Inf(-1): "-Infinity", math.NaN(): "NaN",
	}
	for f, want := range tests {
		if got := FormatFloat(f); got != want {
			t.Errorf("%v: got %s want %s", f, got, want)
		}
	}
}

func TestSplitKey(t *testing.T) {
	tests := map[string][]string{
		"":          {""},
		"a":         {"a"},
		"a.b.0":     {"a", "b", "0"},
		"'a.b'.c":   {"a.b", "c"},
		`"x.y"`:     {"x.y"},
		"t::n.k":    {"t::n", "k"},
		`a."b'c".d`: {"a", "b'c", "d"},
	}
	for key, want := range tests {
		got, err := SplitKey(key)
		if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%q: got %q %v", key, got, err)
		}
	}
	for _, bad := range []string{".", "a.", ".a", "a..b", "''", "'a", "'a'b", "a'b'"} {
		if _, err := SplitKey(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestDeepMerge(t *testing.T) {
	m := func(kv ...any) *yamlx.Map {
		out := yamlx.NewMap(0)
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i].(string), kv[i+1])
		}
		return out
	}
	tests := []struct {
		src, dst any
		want     string
	}{
		{nil, "d", `"d"`},
		{"s", nil, `"s"`},
		{"s", false, `"s"`},
		{"s", "d", `"s"`},
		{m("a", 1), "d", `{"a":1}`},
		{"s", m("a", 1), `"s"`},
		{m("a", 1, "b", m("x", 1)), m("b", m("y", 2), "c", 3), `{"b":{"y":2,"x":1},"c":3,"a":1}`},
		{m("a", nil), m("a", 1), `{"a":1}`},
		{m("a", 2), m("a", false), `{"a":2}`},
		{[]any{1, 2}, []any{2, 3}, `[2,3,1]`},
		{[]any{1}, "d", `[1]`},
		{[]any{1.0}, []any{1}, `[1,1]`},
		{m(), m("a", 1), `{"a":1}`},
	}
	for _, tt := range tests {
		got := js(t, DeepMerge(Clone(tt.src), Clone(tt.dst), false))
		if got != tt.want {
			t.Errorf("DeepMerge(%s, %s) = %s want %s", js(t, tt.src), js(t, tt.dst), got, tt.want)
		}
	}
}

func TestEqualAndClone(t *testing.T) {
	a := yamlx.NewMap(0)
	a.Set("x", []any{1, "s", nil})
	a.Set("y", 1.0)
	b := yamlx.NewMap(0)
	b.Set("y", 1.0)
	b.Set("x", []any{1, "s", nil})
	if !Equal(a, b) {
		t.Fatal("key order is ignored")
	}
	if Equal(1, 1.0) || Equal(1.0, 1) || Equal([]any{1}, []any{1, 2}) || Equal(a, yamlx.NewMap(0)) || Equal(nil, 0) {
		t.Fatal("strict equality")
	}
	c := Clone(a).(*yamlx.Map)
	c.Vals["x"].([]any)[0] = 99
	if a.Vals["x"].([]any)[0] != 1 {
		t.Fatal("Clone must copy deeply")
	}
}
