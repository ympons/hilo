package yamlx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestDecodeScalars(t *testing.T) {
	v, err := Decode([]byte(`
s: text
q: "123"
i: 42
neg: -7
big: 18446744073709551615
f: 1.5
b: true
yes11: yes
n: ~
ts: 2024-01-02T03:04:05Z
date: 2024-01-02
bin: !!binary aGVsbG8=
oct: 0o17
`), "f.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"s": "text", "q": "123", "i": 42, "neg": -7, "big": 18446744073709551615.0,
		"f": 1.5, "b": true, "yes11": "yes", "n": nil,
		"ts": "2024-01-02T03:04:05Z", "date": "2024-01-02", "bin": "hello", "oct": 15,
	}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("got %#v\nwant %#v", v, want)
	}
}

func TestDecodeOrderKept(t *testing.T) {
	v, err := DecodeOrdered([]byte("z: 1\na: 2\nm:\n  y: 1\n  b: 2\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	m := v.(*Map)
	if got := strings.Join(m.Keys, ","); got != "z,a,m" {
		t.Fatalf("keys %s", got)
	}
	inner := m.Vals["m"].(*Map)
	if got := strings.Join(inner.Keys, ","); got != "y,b" {
		t.Fatalf("inner keys %s", got)
	}
	j, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if string(j) != `{"z":1,"a":2,"m":{"y":1,"b":2}}` {
		t.Fatalf("json %s", j)
	}
}

func TestDecodeErrors(t *testing.T) {
	tests := []struct {
		name, doc, want string
		line            int
	}{
		{"duplicate", "a: 1\nb: 2\na: 3\n", `duplicate key "a" (first defined on line 1)`, 3},
		{"nested duplicate", "a:\n  x: 1\n  x: 2\n", `duplicate key "x"`, 3},
		{"complex key", "? [a, b]\n: 1\n", "mapping keys must be scalars", 1},
		{"bad merge", "a: &a 1\nb:\n  <<: *a\n", "merge key value must be a mapping", 3},
		{"syntax", "a: [1, 2\n", "did not find expected", 0},
		{"bad binary", "a: !!binary '%%%'\n", "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeOrdered([]byte(tt.doc), "f.yaml")
			var ye *Error
			if !errors.As(err, &ye) {
				t.Fatalf("got %v, want *Error", err)
			}
			if !strings.Contains(ye.Msg, tt.want) {
				t.Fatalf("message %q, want %q", ye.Msg, tt.want)
			}
			if tt.line > 0 && ye.Line != tt.line {
				t.Fatalf("line %d, want %d", ye.Line, tt.line)
			}
			if ye.File != "f.yaml" {
				t.Fatalf("file %q", ye.File)
			}
		})
	}
}

func TestErrorString(t *testing.T) {
	tests := []struct {
		e    Error
		want string
	}{
		{Error{File: "f", Line: 3, Msg: "m"}, "f:3: m"},
		{Error{File: "f", Msg: "m"}, "f: m"},
		{Error{Line: 3, Msg: "m"}, "line 3: m"},
		{Error{Msg: "m"}, "m"},
	}
	for _, tt := range tests {
		if got := tt.e.Error(); got != tt.want {
			t.Errorf("%+v: got %q want %q", tt.e, got, tt.want)
		}
	}
}

func TestMergeKeys(t *testing.T) {
	v, err := Decode([]byte(`
base: &base {a: 1, b: 2}
other: &other {b: 20, c: 30}
one:
  <<: *base
  a: 10
many:
  <<: [*base, *other]
  d: 4
`), "")
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if got := m["one"]; !reflect.DeepEqual(got, map[string]any{"a": 10, "b": 2}) {
		t.Fatalf("one: %v", got)
	}
	if got := m["many"]; !reflect.DeepEqual(got, map[string]any{"a": 1, "b": 2, "c": 30, "d": 4}) {
		t.Fatalf("many: %v", got)
	}
}

func TestAliases(t *testing.T) {
	v, err := Decode([]byte("a: &x [1, 2]\nb: *x\n&k key: 1\nc: {*k : 2}\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if !reflect.DeepEqual(m["b"], []any{1, 2}) {
		t.Fatalf("b: %v", m["b"])
	}
	if !reflect.DeepEqual(m["c"], map[string]any{"key": 2}) {
		t.Fatalf("c: %v", m["c"])
	}
}

func TestExcessiveAliasing(t *testing.T) {
	doc := `a: &a ["lol","lol","lol","lol","lol","lol","lol","lol","lol"]
b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]
c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b]
d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c]
e: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d]
f: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e]
g: &g [*f,*f,*f,*f,*f,*f,*f,*f,*f]
h: &h [*g,*g,*g,*g,*g,*g,*g,*g,*g]
i: &i [*h,*h,*h,*h,*h,*h,*h,*h,*h]
`
	_, err := DecodeOrdered([]byte(doc), "bomb.yaml")
	if err == nil || !strings.Contains(err.Error(), "excessive aliasing") {
		t.Fatalf("got %v", err)
	}
}

func TestRecursiveAlias(t *testing.T) {
	_, err := DecodeOrdered([]byte("a: &a [*a]\n"), "")
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestModerateAliasingAllowed(t *testing.T) {
	var b strings.Builder
	b.WriteString("base: &base {a: 1, b: 2, c: 3}\n")
	for i := 0; i < 500; i++ {
		b.WriteString("k")
		b.WriteString(strings.Repeat("x", i%7))
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString(strings.Repeat("y", i/26))
		b.WriteString(": *base\n")
	}
	if _, err := DecodeOrdered([]byte(b.String()), ""); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyAndMultiDocument(t *testing.T) {
	v, err := DecodeOrdered(nil, "")
	if err != nil || v != nil {
		t.Fatalf("empty: %v %v", v, err)
	}
	v, err = Decode([]byte("a: 1\n---\nb: 2\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v, map[string]any{"a": 1}) {
		t.Fatalf("first document only: %v", v)
	}
	docs, err := Documents([]byte("a: 1\n---\nb: 2\n"))
	if err != nil || len(docs) != 2 {
		t.Fatalf("documents: %d %v", len(docs), err)
	}
}

func TestAsMap(t *testing.T) {
	m, err := AsMap(nil, "f")
	if err != nil || len(m) != 0 {
		t.Fatalf("nil: %v %v", m, err)
	}
	if _, err := AsMap([]any{1}, "f"); err == nil || !strings.Contains(err.Error(), "top level must be a mapping, found list") {
		t.Fatalf("list: %v", err)
	}
	om := NewMap(1)
	om.Set("a", 1)
	m, err = AsMap(om, "f")
	if err != nil || m["a"] != 1 {
		t.Fatalf("ordered: %v %v", m, err)
	}
}

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	m, err := DecodeMapFile(write("a.yaml", "x: 1\n"))
	if err != nil || m["x"] != 1 {
		t.Fatalf("%v %v", m, err)
	}
	om, err := DecodeOrderedMapFile(write("b.yaml", "b: 1\na: 2\n"))
	if err != nil || strings.Join(om.Keys, ",") != "b,a" {
		t.Fatalf("%v %v", om, err)
	}
	om, err = DecodeOrderedMapFile(write("c.yaml", ""))
	if err != nil || om.Len() != 0 {
		t.Fatalf("empty: %v %v", om, err)
	}
	if _, err := DecodeOrderedMapFile(write("d.yaml", "- 1\n")); err == nil {
		t.Fatal("list top level accepted")
	}
	if _, err := DecodeMapFile(filepath.Join(dir, "missing.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

func TestMapSetKeepsPosition(t *testing.T) {
	m := NewMap(0)
	m.Set("a", 1)
	m.Set("b", 2)
	m.Set("a", 3)
	if strings.Join(m.Keys, ",") != "a,b" || m.Vals["a"] != 3 {
		t.Fatalf("%v %v", m.Keys, m.Vals)
	}
}

func TestPlainAndOrdered(t *testing.T) {
	plain := map[string]any{"b": []any{map[string]any{"z": 1, "y": 2}}, "a": 1}
	o := Ordered(plain).(*Map)
	if strings.Join(o.Keys, ",") != "a,b" {
		t.Fatalf("keys %v", o.Keys)
	}
	inner := o.Vals["b"].([]any)[0].(*Map)
	if strings.Join(inner.Keys, ",") != "y,z" {
		t.Fatalf("inner keys %v", inner.Keys)
	}
	if !reflect.DeepEqual(Plain(o), plain) {
		t.Fatalf("round trip: %v", Plain(o))
	}
	again := Ordered(o).(*Map)
	again.Set("c", 3)
	if o.Len() != 2 {
		t.Fatal("Ordered must copy")
	}
}

func TestMarshalYAMLKeepsOrderAndQuotesKeys(t *testing.T) {
	m := NewMap(0)
	m.Set("z", 1)
	m.Set("true", "x")
	m.Set("a", []any{"1", 2})
	b, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	want := "z: 1\n\"true\": x\na:\n    - \"1\"\n    - 2\n"
	if string(b) != want {
		t.Fatalf("got\n%s\nwant\n%s", b, want)
	}
}

func TestTypeName(t *testing.T) {
	tests := map[string]any{
		"null": nil, "map": map[string]any{}, "list": []any{}, "string": "",
		"boolean": true, "integer": 1, "float": 1.0,
	}
	for want, v := range tests {
		if got := TypeName(v); got != want {
			t.Errorf("%T: got %s want %s", v, got, want)
		}
	}
	if got := TypeName(NewMap(0)); got != "map" {
		t.Errorf("*Map: %s", got)
	}
	if got := TypeName(int64(1)); got != "integer" {
		t.Errorf("int64: %s", got)
	}
	if got := TypeName(struct{}{}); got != "struct {}" {
		t.Errorf("struct: %s", got)
	}
}

func TestDeepNesting(t *testing.T) {
	doc := strings.Repeat("[", 20000) + strings.Repeat("]", 20000)
	if _, err := DecodeOrdered([]byte(doc), ""); err == nil {
		t.Fatal("want an error for deep nesting")
	}
}
