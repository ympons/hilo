package subst

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/yamlx"
)

func TestScannerNames(t *testing.T) {
	sc := NewScanner("values")
	text := `image: %{image}:%{ version }
port: {{ .Values.values.port }}
host: {{ .values.host | quote }}
x: {{ index .Values.values "db-url" }} {{ index .values 'other' }}
again: %{image} {{ .Values.values.port }}
nested: {{ .Values.values.deep.key }}
paren: {{ (.Values.values.p) }}
`
	got := sc.Names(text)
	want := []string{"image", "version", "port", "host", "db-url", "other", "deep.key", "p"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if got := NewScanner("cfg.v").Names("{{ .Values.cfg.v.a }} {{ .Values.cfgXv.b }}"); !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("values key is literal: %v", got)
	}
}

func TestScannerOrderPerLine(t *testing.T) {
	got := NewScanner("values").Names("{{ .Values.values.b }} %{a}\n%{c}\n")
	if !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("placeholders come first on each line: %v", got)
	}
}

func lookupFrom(data map[string]any, calls *[]string) LookupFunc {
	return func(_ context.Context, key string) (any, bool, error) {
		*calls = append(*calls, key)
		if key == "broken" {
			return nil, false, errors.New("lookup failed")
		}
		v, ok := data[key]
		return v, ok, nil
	}
}

func TestResolver(t *testing.T) {
	var calls []string
	data := map[string]any{"image": "nginx", "port": 8080, "app": "from-data", "nil": nil, "list": []any{1}}
	r := NewResolver(
		[]string{"app", "environment"}, map[string]string{"app": "web", "environment": "stg"},
		[]string{"port", "extra"}, map[string]string{"port": "9090", "extra": "x"},
		lookupFrom(data, &calls),
	)
	ctx := context.Background()
	if err := r.ResolveAll(ctx, NewScanner("values"), "%{app} %{image} %{port} %{missing} %{nil}", "%{image} %{list}"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []string{"image", "missing", "nil", "list"}) {
		t.Fatalf("lookups %v", calls)
	}
	var got []string
	for _, e := range r.Entries() {
		got = append(got, e.Name+"="+e.Source.String())
	}
	want := []string{"app=fact", "environment=fact", "port=override", "extra=override", "image=data", "missing=missing", "nil=missing", "list=data"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries %v", got)
	}
	if !reflect.DeepEqual(r.Missing(), []string{"missing", "nil"}) {
		t.Fatal(r.Missing())
	}
	vals := r.Values()
	if strings.Join(vals.Keys, ",") != "app,environment,port,extra,image,missing,nil,list" {
		t.Fatal(vals.Keys)
	}
	if v, _ := vals.Get("port"); v != "9090" {
		t.Fatal("override wins over data")
	}
	e, err := r.Resolve(ctx, "image")
	if err != nil || e.Value != "nginx" || len(calls) != 4 {
		t.Fatal("cached")
	}
	if _, err := r.Resolve(ctx, "broken"); err == nil {
		t.Fatal("lookup error")
	}
	if err := r.ResolveAll(ctx, NewScanner("values"), "%{broken}"); err == nil {
		t.Fatal("lookup error from ResolveAll")
	}
}

func TestOverrideBeatsFact(t *testing.T) {
	r := NewResolver([]string{"app"}, map[string]string{"app": "web"}, []string{"app"}, map[string]string{"app": "api"}, nil)
	e, err := r.Resolve(context.Background(), "app")
	if err != nil || e.Value != "api" || e.Source != FromOverride {
		t.Fatalf("%+v %v", e, err)
	}
	if len(r.Entries()) != 1 {
		t.Fatal("one entry per name")
	}
	e, _ = r.Resolve(context.Background(), "unknown")
	if e.Source != Missing {
		t.Fatal("no lookup means missing")
	}
}

func TestSubstitute(t *testing.T) {
	m := yamlx.NewMap(0)
	m.Set("k", "v")
	data := map[string]any{"image": "nginx", "port": 8080, "ratio": 0.5, "on": true, "map": m, "list": []any{1}, "self": "%{image}"}
	var calls []string
	r := NewResolver(nil, nil, nil, nil, lookupFrom(data, &calls))
	text := "%{image}:%{port} %{ratio} %{on} %{missing} %{ self } %{missing}"
	if err := r.ResolveAll(context.Background(), NewScanner("values"), text); err != nil {
		t.Fatal(err)
	}
	out, missing, err := r.Substitute(text)
	if err != nil {
		t.Fatal(err)
	}
	if out != "nginx:8080 0.5 true  %{image} " {
		t.Fatalf("one pass, verbatim: %q", out)
	}
	if !reflect.DeepEqual(missing, []string{"missing", "missing"}) {
		t.Fatal(missing)
	}
	out, missing, err = r.Substitute("%{unresolved}")
	if out != "" || !reflect.DeepEqual(missing, []string{"unresolved"}) || err != nil {
		t.Fatal(out, missing, err)
	}
	for _, name := range []string{"map", "list"} {
		if _, err := r.Resolve(context.Background(), name); err != nil {
			t.Fatal(err)
		}
		_, _, err := r.Substitute("x %{" + name + "} y")
		if err == nil || !strings.Contains(err.Error(), "%{"+name+"}") || !strings.Contains(err.Error(), "through .Values") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestSourceString(t *testing.T) {
	for s, want := range map[Source]string{FromOverride: "override", FromFact: "fact", FromData: "data", Missing: "missing"} {
		if s.String() != want {
			t.Errorf("%d: %s", s, s.String())
		}
	}
}
