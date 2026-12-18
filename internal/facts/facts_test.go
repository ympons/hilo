package facts

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/config"
)

var defs = []config.Fact{
	{Name: "region", Value: "%{namespace}", Match: `^[a-z]+-([a-z]+-[a-z]+-[0-9]+)$`},
	{Name: "tier", Value: "%{environment}-%{region}"},
	{Name: "short", Value: "%{app}", Match: `^(web)`},
}

func TestResolve(t *testing.T) {
	f, err := Resolve(defs, Input{App: "web-api", Environment: "staging", Namespace: "stg-us-east-1", Version: "1.2.3"}, []string{"env/%{environment}/%{namespace}", "app/%{app}", "_default"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"app": "web-api", "chart": "web-api", "environment": "staging", "namespace": "stg-us-east-1",
		"version": "1.2.3", "region": "us-east-1", "tier": "staging-us-east-1", "short": "web",
	}
	if !reflect.DeepEqual(f.Map(), want) {
		t.Fatalf("got %v", f.Map())
	}
	if got := strings.Join(f.Names(), ","); got != "app,chart,environment,namespace,version,region,tier,short" {
		t.Fatal(got)
	}
	if v, ok := f.Get("region"); !ok || v != "us-east-1" {
		t.Fatal(v)
	}
	if _, ok := f.Get("nope"); ok || f.Value("nope") != "" {
		t.Fatal("unknown fact")
	}
	if f.String() != "app=web-api chart=web-api environment=staging namespace=stg-us-east-1 region=us-east-1 short=web tier=staging-us-east-1 version=1.2.3" {
		t.Fatal(f.String())
	}
	m := f.Map()
	m["app"] = "changed"
	if f.Value("app") != "web-api" {
		t.Fatal("Map must copy")
	}
	names := f.Names()
	names[0] = "x"
	if f.Names()[0] != "app" {
		t.Fatal("Names must copy")
	}
}

func TestResolveChartAndNoMatch(t *testing.T) {
	f, err := Resolve(defs, Input{App: "api", Chart: "generic", Namespace: "plain"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Value("chart") != "generic" || f.Value("region") != "plain" || f.Value("short") != "api" {
		t.Fatal(f.Map())
	}
}

func TestResolveSet(t *testing.T) {
	f, err := Resolve(defs, Input{App: "web", Namespace: "stg-us-east-1", Set: map[string]string{"region": "eu-west-1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Value("region") != "eu-west-1" || f.Value("tier") != "-eu-west-1" {
		t.Fatal(f.Map())
	}
	if _, err := Resolve(defs, Input{Set: map[string]string{"app": "x"}}, nil); err == nil || !strings.Contains(err.Error(), "--fact app: not a derived fact") {
		t.Fatal(err)
	}
}

func TestResolveErrors(t *testing.T) {
	_, err := Resolve([]config.Fact{{Name: "x", Value: "%{later}"}, {Name: "later", Value: "a"}}, Input{}, nil)
	if err == nil || !strings.Contains(err.Error(), "fact x") || !strings.Contains(err.Error(), `unknown name "later"`) {
		t.Fatal(err)
	}
	for _, ns := range []string{"../etc", "a/b", "..", ".", "a b", "ns%"} {
		_, err := Resolve(nil, Input{Namespace: ns}, []string{"env/%{namespace}"})
		if err == nil || !strings.Contains(err.Error(), "fact namespace=") {
			t.Errorf("%q accepted: %v", ns, err)
		}
	}
	if _, err := Resolve(nil, Input{Namespace: "../x"}, []string{"_default"}); err != nil {
		t.Fatal("facts outside the hierarchy are not restricted:", err)
	}
	if _, err := Resolve(nil, Input{Namespace: "ns.1_a-b"}, []string{"%{ namespace }"}); err != nil {
		t.Fatal(err)
	}
}

func TestPathFacts(t *testing.T) {
	got := PathFacts([]string{"env/%{environment}/%{namespace}", "%{ namespace }/%{app}", "_default", "%{}"})
	if !reflect.DeepEqual(got, []string{"environment", "namespace", "app", ""}) {
		t.Fatal(got)
	}
}

func TestCheck(t *testing.T) {
	for _, ok := range []string{"", "a", "a.b", "A_b-1", "..a", "a.."} {
		if err := Check("f", ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{".", "..", "a/b", `a\b`, "a b", "é", "a\n"} {
		if err := Check("f", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParsePairs(t *testing.T) {
	m, order, err := ParsePairs("--set", []string{"b=1", "a=x=y", "b=2", "e="})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m, map[string]string{"a": "x=y", "b": "2", "e": ""}) || !reflect.DeepEqual(order, []string{"b", "a", "e"}) {
		t.Fatal(m, order)
	}
	for _, bad := range []string{"novalue", "=v"} {
		if _, _, err := ParsePairs("--set", []string{bad}); err == nil || !strings.Contains(err.Error(), "--set") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
