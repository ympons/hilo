package target

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/config"
)

const targetsFile = `targets:
  - name: stg-blue
    environment: staging
    namespace: stg-blue-1
    region: us-east-1
    replicas: 2
    tags: [a, b]
    greeting: hello blue
  - name: stg-green
    environment: staging
    namespace: stg-green-1
    region: us-east-1
  - name: sbx-alice
    environment: sandbox
    namespace: sbx-alice-1
    region: us-west-2
  - name: prod
    environment: production
    namespace: prod-east-1
    region: us-east-1
    cluster_name: acme-prod
    role: arn:aws:iam::000000000000:role/deploy
`

const projectFile = `apiVersion: hilo/v1
paths: {data: data}
hierarchy: [common]
targets:
  file: targets.yaml
  fields: {cluster: cluster_name}
  protect: {environment: [production], region: ["eu-*"]}
  groups:
    staging: ["stg-*"]
    empty: ["nothing-*"]
  lowercaseBranch: true
  branches:
    - match: '^main$'
      group: staging
    - match: '^sandbox/([a-z]+)'
      targets: ["sbx-%{match:1}"]
    - match: '^release/'
      targets: [prod, stg-blue]
    - match: '^env/'
      targets: ["%{env:HILO_TEST_TARGET}"]
    - match: '^ghost$'
      group: empty
`

func load(t *testing.T, project, targets string) *Set {
	t.Helper()
	s, err := loadErr(t, project, targets)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func loadErr(t *testing.T, project, targets string) (*Set, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "targets.yaml"), []byte(targets), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(project), filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	return Load(cfg)
}

func TestLoad(t *testing.T) {
	s := load(t, projectFile, targetsFile)
	if got := strings.Join(s.Names(), ","); got != "stg-blue,stg-green,sbx-alice,prod" {
		t.Fatal(got)
	}
	var sorted []string
	for _, x := range s.Sorted() {
		sorted = append(sorted, x.Name)
	}
	if strings.Join(sorted, ",") != "prod,sbx-alice,stg-blue,stg-green" {
		t.Fatal(sorted)
	}
	if strings.Join(s.Names(), ",") != "stg-blue,stg-green,sbx-alice,prod" {
		t.Fatal("Sorted must not reorder the set")
	}
	prod, err := s.Get("prod")
	if err != nil {
		t.Fatal(err)
	}
	if !prod.Protected {
		t.Fatal("prod must be protected")
	}
	blue, _ := s.Get("stg-blue")
	if blue.Protected {
		t.Fatal("stg-blue must not be protected")
	}
	if _, err := s.Get("nope"); err == nil || !strings.Contains(err.Error(), `unknown target "nope"`) {
		t.Fatal(err)
	}
}

func TestFieldsAndVars(t *testing.T) {
	s := load(t, projectFile, targetsFile)
	prod, _ := s.Get("prod")
	if prod.Field("cluster") != "acme-prod" || prod.Field("cluster_name") != "acme-prod" {
		t.Fatal("mapped field")
	}
	if prod.Field("context") != "" || prod.Field("missing") != "" {
		t.Fatal("missing fields are empty")
	}
	blue, _ := s.Get("stg-blue")
	if blue.Field("replicas") != "2" || blue.Field("tags") != "" {
		t.Fatal("scalars are text and lists have no text form")
	}
	vars := prod.Vars()
	want := map[string]string{
		"name": "prod", "environment": "production", "namespace": "prod-east-1", "region": "us-east-1",
		"cluster_name": "acme-prod", "cluster": "acme-prod", "context": "",
		"role": "arn:aws:iam::000000000000:role/deploy",
	}
	if !reflect.DeepEqual(vars, want) {
		t.Fatalf("got %v", vars)
	}
	if _, ok := blue.Vars()["tags"]; ok {
		t.Fatal("lists are not vars")
	}
}

func TestMarshal(t *testing.T) {
	s := load(t, projectFile, targetsFile)
	prod, _ := s.Get("prod")
	b, err := prod.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), `{"name":"prod","environment":"production"`) {
		t.Fatal(string(b))
	}
	if _, err := prod.MarshalYAML(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct{ name, targets, want string }{
		{"no key", "other: []\n", `no "targets" key`},
		{"not list", "targets: {a: 1}\n", `"targets" must be a list`},
		{"not mapping", "targets: [x]\n", "targets[0] must be a mapping"},
		{"no name", "targets: [{environment: x}]\n", "targets[0] has no name"},
		{"duplicate", "targets: [{name: a}, {name: a}]\n", `target "a" is defined twice`},
		{"yaml", "targets: [\n", "targets.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadErr(t, projectFile, tt.targets)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v want %q", err, tt.want)
			}
		})
	}
	cfg, err := config.Parse([]byte("apiVersion: hilo/v1\npaths: {data: d}\nhierarchy: [x]\n"), filepath.Join(t.TempDir(), config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfg); !errors.Is(err, ErrNoTargets) {
		t.Fatal(err)
	}
}

func TestCustomKey(t *testing.T) {
	project := strings.Replace(projectFile, "  file: targets.yaml\n", "  file: targets.yaml\n  key: envs\n", 1)
	s := load(t, project, "envs: [{name: one}]\n")
	if strings.Join(s.Names(), ",") != "one" {
		t.Fatal(s.Names())
	}
}

func TestProtectGlobOnAnyField(t *testing.T) {
	s := load(t, projectFile, "targets: [{name: eu, region: eu-west-1}, {name: us, region: us-east-1}]\n")
	eu, _ := s.Get("eu")
	us, _ := s.Get("us")
	if !eu.Protected || us.Protected {
		t.Fatal("protect by region glob")
	}
}

func TestGroup(t *testing.T) {
	s := load(t, projectFile, targetsFile)
	ts, err := s.Group("staging")
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 2 || ts[0].Name != "stg-blue" || ts[1].Name != "stg-green" {
		t.Fatal(ts)
	}
	if _, err := s.Group("nope"); err == nil || !strings.Contains(err.Error(), `unknown target group "nope"`) {
		t.Fatal(err)
	}
	if _, err := s.Group("empty"); err == nil || !strings.Contains(err.Error(), "matches no targets") {
		t.Fatal(err)
	}
}

func TestFromBranch(t *testing.T) {
	s := load(t, projectFile, targetsFile)
	env := map[string]string{"HILO_TEST_TARGET": "prod"}
	getenv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	tests := []struct {
		branch string
		want   []string
		err    string
	}{
		{"main", []string{"stg-blue", "stg-green"}, ""},
		{"MAIN", []string{"stg-blue", "stg-green"}, ""},
		{"sandbox/alice", []string{"sbx-alice"}, ""},
		{"Sandbox/Alice-feature", []string{"sbx-alice"}, ""},
		{"release/1.2", []string{"prod", "stg-blue"}, ""},
		{"env/x", []string{"prod"}, ""},
		{"feature/x", nil, ""},
		{"sandbox/bob", nil, `branch "sandbox/bob" (rule "^sandbox/([a-z]+)"): unknown target "sbx-bob"`},
		{"ghost", nil, "matches no targets"},
	}
	for _, tt := range tests {
		got, err := s.FromBranch(tt.branch, getenv)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s: got %v want %q", tt.branch, err, tt.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: got %v %v want %v", tt.branch, got, err, tt.want)
		}
	}
	delete(env, "HILO_TEST_TARGET")
	if _, err := s.FromBranch("env/x", getenv); err == nil || !strings.Contains(err.Error(), "HILO_TEST_TARGET is not set") {
		t.Fatal(err)
	}
}

func TestFromBranchCaseSensitiveByDefault(t *testing.T) {
	project := strings.Replace(projectFile, "  lowercaseBranch: true\n", "", 1)
	s := load(t, project, targetsFile)
	got, err := s.FromBranch("MAIN", nil)
	if err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
}

func TestExport(t *testing.T) {
	project := strings.Replace(projectFile, "targets:\n  file", "targets:\n  export:\n    ENVIRONMENT: \"%{environment}\"\n    WHERE: \"%{namespace}@%{cluster}\"\n    GREETING: \"%{greeting}\"\n    HOME_DIR: \"%{env:HILO_HOME}\"\n  file", 1)
	s := load(t, project, targetsFile)
	getenv := func(k string) (string, bool) {
		if k == "HILO_HOME" {
			return "/h", true
		}
		return "", false
	}
	blue, _ := s.Get("stg-blue")
	got, err := s.Export(blue, getenv)
	if err != nil {
		t.Fatal(err)
	}
	want := config.OrderedMap{{Key: "ENVIRONMENT", Value: "staging"}, {Key: "WHERE", Value: "stg-blue-1@"}, {Key: "GREETING", Value: "hello blue"}, {Key: "HOME_DIR", Value: "/h"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	green, _ := s.Get("stg-green")
	got, err = s.Export(green, getenv)
	if err != nil || got[2] != (config.KV{Key: "GREETING", Value: ""}) {
		t.Fatalf("unknown fields are empty: %v %v", got, err)
	}
	if _, err := s.Export(blue, func(string) (string, bool) { return "", false }); err == nil || !strings.Contains(err.Error(), "targets.export.HOME_DIR") {
		t.Fatal(err)
	}
}

func TestExportDefault(t *testing.T) {
	s := load(t, projectFile, "targets:\n  - name: a\n    cluster-name: c1\n    replicas: 3\n    tags: [x]\n    \"some.key\": v\n")
	a, _ := s.Get("a")
	got, err := s.Export(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := config.OrderedMap{{Key: "NAME", Value: "a"}, {Key: "CLUSTER_NAME", Value: "c1"}, {Key: "REPLICAS", Value: "3"}, {Key: "SOME_KEY", Value: "v"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestEnvName(t *testing.T) {
	tests := map[string]string{
		"name": "NAME", "cluster_name": "CLUSTER_NAME", "cluster-name": "CLUSTER_NAME",
		"a.b.c": "A_B_C", "--x--": "X", "aB9": "AB9", "a  b": "A_B",
	}
	for in, want := range tests {
		if got := EnvName(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestQuote(t *testing.T) {
	tests := map[string]string{
		"":                  "",
		"plain":             "plain",
		"a/b:c,d=e@f%g+h.i": "a/b:c,d=e@f%g+h.i",
		"two words":         "'two words'",
		"it's":              `'it'\''s'`,
		"$HOME":             "'$HOME'",
		"a\nb":              "'a\nb'",
		"`x`":               "'`x`'",
	}
	for in, want := range tests {
		if got := Quote(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestWithNamespace(t *testing.T) {
	s := load(t, projectFile, targetsFile)
	blue, _ := s.Get("stg-blue")
	c := blue.WithNamespace("other")
	if c.Field("namespace") != "other" || c.Name != "stg-blue" || c.Protected != blue.Protected {
		t.Fatal("copy")
	}
	if blue.Field("namespace") != "stg-blue-1" {
		t.Fatal("original changed")
	}
	if strings.Join(c.Fields.Keys, ",") != strings.Join(blue.Fields.Keys, ",") {
		t.Fatal("key order")
	}

	project := strings.Replace(projectFile, "fields: {cluster: cluster_name}", "fields: {cluster: cluster_name, namespace: ns}", 1)
	s = load(t, project, "targets: [{name: a, ns: one}]\n")
	a, _ := s.Get("a")
	c = a.WithNamespace("two")
	if c.Field("namespace") != "two" {
		t.Fatal(c.Field("namespace"))
	}
	if v, _ := c.Fields.Get("ns"); v != "two" {
		t.Fatal("mapped namespace field")
	}
	if _, ok := c.Fields.Get("namespace"); ok {
		t.Fatal("must set the mapped field only")
	}
}
