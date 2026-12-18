package chart

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/chart/common"
	hchart "helm.sh/helm/v4/pkg/chart/v2"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/subst"
	"github.com/ympons/hilo/internal/yamlx"
)

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTrimManifests(t *testing.T) {
	in := "---\n# Source: c/templates/a.yaml\na: 1\n\n\n---\n# Source: c/templates/b.yaml\nb: 2\n  \n\t\n---\n# Source: c/templates/c.yaml\nc: 3\n\n"
	want := "---\n# Source: c/templates/a.yaml\na: 1\n---\n# Source: c/templates/b.yaml\nb: 2\n---\n# Source: c/templates/c.yaml\nc: 3\n"
	if got := trimManifests(in); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if strings.Contains(trimManifests(in), "\n\n---") {
		t.Fatal("blank line before a separator")
	}
	inner := "---\n# Source: c/t.yaml\nkey: |\n  line\n\n  more\n"
	if got := trimManifests(inner); got != "---\n# Source: c/t.yaml\nkey: |\n  line\n\n  more\n" {
		t.Fatalf("blank lines inside a document are kept: %q", got)
	}
}

func TestBlocks(t *testing.T) {
	if !blank(" \t\n\x00") || blank(" a ") {
		t.Fatal("blank")
	}
	tests := []struct{ in, want string }{
		{"", ""},
		{"a: 1\n", "---\na: 1\n"},
		{"---\na: 1\n", "---\na: 1\n"},
		{"\n\n", "\n\n"},
	}
	for _, tt := range tests {
		if got := ensureSeparator(tt.in); got != tt.want {
			t.Errorf("ensureSeparator(%q) = %q", tt.in, got)
		}
	}
	if got := concat([]string{"a: 1\n", "---\nb: 2\n", ""}); got != "---\na: 1\n\n---\nb: 2\n\n\n" {
		t.Fatalf("concat %q", got)
	}
	in := "---\n# only a comment\n---\na: 1 # trailing\n---\n\n   \n---\n#c\nb: 2\n"
	if got := removeEmptyBlocks(in); got != "---\na: 1 # trailing\n---\n#c\nb: 2\n" {
		t.Fatalf("removeEmptyBlocks %q", got)
	}
	if got := removeEmptyBlocks("# nothing\n"); got != "" {
		t.Fatalf("all empty: %q", got)
	}
}

func TestCoalesce(t *testing.T) {
	defaults := map[string]any{
		"keep":   nil,
		"drop":   "x",
		"table":  map[string]any{"a": 1, "b": map[string]any{"c": 2}, "n": nil},
		"scalar": 1,
		"list":   []any{1},
	}
	user := map[string]any{
		"drop":   nil,
		"table":  map[string]any{"a": 10, "b": map[string]any{"d": 3}},
		"scalar": map[string]any{"now": "table"},
		"list":   []any{2},
		"new":    "v",
	}
	got := coalesce(user, defaults)
	want := map[string]any{
		"keep":   nil,
		"table":  map[string]any{"a": 10, "b": map[string]any{"c": 2, "d": 3}, "n": nil},
		"scalar": map[string]any{"now": "table"},
		"list":   []any{2},
		"new":    "v",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if got := coalesce(map[string]any{"a": 1}, nil); !reflect.DeepEqual(got, map[string]any{"a": 1}) {
		t.Fatal(got)
	}
	if got := coalesce(nil, map[string]any{"a": nil}); !reflect.DeepEqual(got, map[string]any{"a": nil}) {
		t.Fatal(got)
	}
}

func TestCopyValues(t *testing.T) {
	v := map[string]any{"a": map[string]any{"b": []any{1}}}
	c, err := copyValues(v)
	if err != nil {
		t.Fatal(err)
	}
	c["a"].(map[string]any)["b"].([]any)[0] = 2
	if v["a"].(map[string]any)["b"].([]any)[0] != 1 {
		t.Fatal("deep copy")
	}
	if c, err := copyValues(nil); err != nil || c != nil {
		t.Fatal(c, err)
	}
}

func TestCollect(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"charts/web/Chart.yaml":           "version: 1.0.0\n",
		"charts/web/b.yaml":               "b\n",
		"charts/web/a/z.yaml":             "z\n",
		"charts/web/a/sub/y.yaml":         "y\n",
		"charts/web/.hidden.yaml":         "h\n",
		"charts/web/.git/x.yaml":          "g\n",
		"charts/web/README.md":            "r\n",
		"charts/web/docs/notes.md":        "n\n",
		"charts/other/x.yaml":             "x\n",
		"templates/_helpers.tpl":          "{{/* h */}}\n",
		"templates/b.yaml":                "tb\n",
		"templates/notes.txt":             "skip\n",
		"templates/.hidden/x.tpl":         "skip\n",
		"templates/nested/_more.tpl":      "more\n",
		"charts/archive/dep.tgz":          "x",
		"charts/archive/templates/a.yaml": "a\n",
	})
	o := SourceOptions{ChartsDir: filepath.Join(root, "charts"), Chart: "web", TemplatesDir: filepath.Join(root, "templates"), Ignore: []string{"*.md", "a/sub/*"}}
	s, err := Collect(o)
	if err != nil {
		t.Fatal(err)
	}
	rels := func(fs []File) string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Rel)
		}
		return strings.Join(out, ",")
	}
	if rels(s.Meta) != "Chart.yaml" || rels(s.Files) != "a/z.yaml,b.yaml" || rels(s.Templates) != "_helpers.tpl,b.yaml,nested/_more.tpl" {
		t.Fatalf("meta %s files %s templates %s", rels(s.Meta), rels(s.Files), rels(s.Templates))
	}
	if string(s.Files[0].Data) != "z\n" || !strings.HasSuffix(s.Files[0].Path, filepath.FromSlash("web/a/z.yaml")) {
		t.Fatal(s.Files[0])
	}

	o.File = "b"
	s, err = Collect(o)
	if err != nil || rels(s.Files) != "b.yaml" || rels(s.Meta) != "" {
		t.Fatalf("file filter: %v %v", rels(s.Files), err)
	}
	o.File = "/web/a/"
	s, err = Collect(o)
	if err != nil || rels(s.Files) != "a/z.yaml" {
		t.Fatalf("absolute filter: %v %v", rels(s.Files), err)
	}
	o.File = ".*"
	if s, err = Collect(o); err != nil || len(s.Files) != 0 {
		t.Fatalf("filters are literal: %v %v", rels(s.Files), err)
	}

	for chart, want := range map[string]string{"missing": `chart "missing": no sources at`, "archive": "chart archives are not supported"} {
		_, err := Collect(SourceOptions{ChartsDir: filepath.Join(root, "charts"), Chart: chart})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", chart, err)
		}
	}
	if _, err := Collect(SourceOptions{ChartsDir: filepath.Join(root, "charts"), Chart: "archive", Ignore: []string{"*.tgz"}}); err != nil {
		t.Fatalf("ignored archive: %v", err)
	}
	write(t, root, map[string]string{"charts/file": "x"})
	if _, err := Collect(SourceOptions{ChartsDir: filepath.Join(root, "charts"), Chart: "file"}); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatal(err)
	}
	if _, err := Collect(SourceOptions{TemplatesDir: filepath.Join(root, "nope")}); err == nil || !strings.Contains(err.Error(), "shared templates") {
		t.Fatal(err)
	}
}

func TestCollectFollowsFileLinks(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"real.yaml": "linked\n", "charts/web/x.yaml": "x\n"})
	if err := os.Symlink(filepath.Join(root, "real.yaml"), filepath.Join(root, "charts/web/link.yaml")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(root, "charts/web/dangling.yaml")); err != nil {
		t.Fatal(err)
	}
	s, err := Collect(SourceOptions{ChartsDir: filepath.Join(root, "charts"), Chart: "web"})
	if err != nil || len(s.Files) != 2 || string(s.Files[0].Data) != "linked\n" {
		t.Fatalf("%v %v", s, err)
	}
}

type project struct {
	cfg *config.Config
	in  Input
}

func newProject(t *testing.T, extraConfig string, files map[string]string, data map[string]any) project {
	t.Helper()
	root := t.TempDir()
	write(t, root, files)
	if err := os.MkdirAll(filepath.Join(root, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte("apiVersion: hilo/v1\npaths: {data: data, charts: charts, templates: templates}\nhierarchy: [common]\n"+extraConfig), filepath.Join(root, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	src, err := Collect(SourceOptions{ChartsDir: cfg.Path("charts"), Chart: "web", TemplatesDir: cfg.Path("templates")})
	if err != nil {
		t.Fatal(err)
	}
	factsMap := map[string]string{"app": "web", "chart": "web", "environment": "stg", "namespace": "ns1", "version": "2.0.0"}
	lookup := func(_ context.Context, key string) (any, bool, error) {
		v, ok := data[key]
		return v, ok, nil
	}
	r := subst.NewResolver([]string{"app", "chart", "environment", "namespace", "version"}, factsMap, nil, nil, lookup)
	return project{cfg: cfg, in: Input{
		Config: cfg, Facts: factsMap, Resolver: r, Scanner: subst.NewScanner(cfg.ValuesKey()), Sources: src,
		Namespace: "ns1", Now: time.Unix(1700000000, 0).UTC(),
	}}
}

var webChart = map[string]string{
	"charts/web/Chart.yaml": `description: from chart
version: 9.9.9
annotations:
  team: platform
keywords: [a]
dependencies:
  - name: dep
    version: 1.0.0
`,
	"charts/web/deploy.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ include "web.name" . }}
  annotations:
    team-known: {{ hasKey .Chart.Annotations "team" | quote }}
    chart: {{ .Chart.Name }}-{{ .Chart.Version }}-{{ .Chart.AppVersion }}
    release: {{ .Release.Name }}/{{ .Release.Namespace }}
data:
  image: "%{image}"
  port: {{ .Values.values.port | quote }}
  nullKept: {{ hasKey .Values.values "nothing" | quote }}
  missing: "%{missing}"


`,
	"charts/web/empty.yaml": "# {{ .Values.values.port }} only a comment\n",
	"charts/web/hook.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: hook
  annotations:
    helm.sh/hook: pre-install
data: {}
`,
	"templates/_helpers.tpl": `{{- define "web.name" -}}{{ .Values.values.app }}-cm{{- end -}}`,
}

func TestSubstituteAndRender(t *testing.T) {
	p := newProject(t, "chart:\n  name: \"%{chart}-%{environment}\"\n  version: 1.0.0\n  description: \"%{app} chart\"\n", webChart,
		map[string]any{"image": "nginx:1", "port": 8080, "nothing": nil})
	ctx := context.Background()
	b, err := Substitute(ctx, p.in)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(b.Missing, []string{"missing"}) {
		t.Fatal(b.Missing)
	}
	if !strings.Contains(b.Substituted, `image: "nginx:1"`) || !strings.Contains(b.Substituted, `missing: ""`) {
		t.Fatal(b.Substituted)
	}
	if !strings.HasPrefix(b.Shared, "---\n{{- define") {
		t.Fatalf("shared %q", b.Shared)
	}
	m := b.Metadata
	if m.Name != "web-stg" || m.Version != "1.0.0" || m.AppVersion != "2.0.0" || m.Description != "from chart" || m.APIVersion != "v2" {
		t.Fatalf("metadata %+v", m)
	}
	if len(m.Dependencies) != 0 || m.Annotations["team"] != "platform" || !reflect.DeepEqual(m.Keywords, []string{"a"}) {
		t.Fatalf("metadata %+v", m)
	}
	vals := b.Values["values"].(map[string]any)
	if vals["port"] != int64(8080) && vals["port"] != float64(8080) && vals["port"] != 8080 {
		t.Fatalf("values %#v", vals)
	}
	if v, ok := vals["nothing"]; !ok || v != nil {
		t.Fatal("null values are kept")
	}
	if !bytes.HasPrefix(b.ValuesYAML, []byte("values:\n")) {
		t.Fatalf("values yaml %s", b.ValuesYAML)
	}

	var seen []byte
	p.in.PostRender = []PostRenderer{
		func(_ context.Context, in []byte) ([]byte, error) {
			seen = in
			return append(in, []byte("---\nextra: true\n")...), nil
		},
	}
	if err := b.Render(ctx, p.in); err != nil {
		t.Fatal(err)
	}
	r := b.Rendered
	for _, want := range []string{
		"name: web-cm",
		`team-known: "true"`,
		"chart: web-stg-1.0.0-2.0.0",
		"release: web/ns1",
		`port: "8080"`,
		`nullKept: "true"`,
		"# Source: web-stg/templates/hilo-output.yaml",
		"helm.sh/hook: pre-install",
		"---\nextra: true\n",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("rendered output lacks %q:\n%s", want, r)
		}
	}
	if strings.Contains(r, "only a comment") || strings.Contains(r, "\n\n---") {
		t.Fatalf("empty documents and blank lines before separators are removed:\n%s", r)
	}
	if !bytes.Equal(seen, []byte(r[:len(r)-len("---\nextra: true\n")])) {
		t.Fatal("post-renderers receive the cleaned output")
	}
	if b.Chart == nil || len(b.Chart.Templates) != 1 || b.Chart.Templates[0].Name != "templates/hilo-output.yaml" || string(b.Chart.Templates[0].Data) != r {
		t.Fatal("package chart holds the rendered manifests")
	}
	if b.Chart.Raw[0].Name != "values.yaml" || !b.Chart.Templates[0].ModTime.Equal(p.in.Now) {
		t.Fatal("package chart metadata")
	}
}

func TestRenderUserValuesAndReleaseName(t *testing.T) {
	p := newProject(t, "chart: {version: 1.0.0}\nrender: {releaseName: \"%{app}-%{environment}\"}\n", webChart, map[string]any{"image": "x", "port": 1, "nothing": nil})
	ctx := context.Background()
	b, err := Substitute(ctx, p.in)
	if err != nil {
		t.Fatal(err)
	}
	p.in.UserValues = map[string]any{"values": map[string]any{"port": 9, "nothing": nil}}
	if err := b.Render(ctx, p.in); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.Rendered, `port: "9"`) || !strings.Contains(b.Rendered, `nullKept: "false"`) || !strings.Contains(b.Rendered, "release: web-stg/ns1") {
		t.Fatal(b.Rendered)
	}
	if b.Values["values"].(map[string]any)["port"] == 9 {
		t.Fatal("user values must not change the chart's values")
	}
}

func TestRenderErrors(t *testing.T) {
	files := map[string]string{"charts/web/x.yaml": "a: {{ fail \"boom\" }}\n"}
	p := newProject(t, "chart: {version: 1.0.0}\n", files, nil)
	ctx := context.Background()
	b, err := Substitute(ctx, p.in)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Render(ctx, p.in); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
	p = newProject(t, "chart: {version: 1.0.0}\n", map[string]string{"charts/web/x.yaml": "a: 1\n"}, nil)
	b, _ = Substitute(ctx, p.in)
	p.in.PostRender = []PostRenderer{func(context.Context, []byte) ([]byte, error) { return nil, errors.New("hook failed") }}
	if err := b.Render(ctx, p.in); err == nil || !strings.Contains(err.Error(), "post-render: hook failed") {
		t.Fatal(err)
	}
	p = newProject(t, "chart: {version: 1.0.0}\nrender: {releaseName: \"%{nope}\"}\n", map[string]string{"charts/web/x.yaml": "a: 1\n"}, nil)
	b, _ = Substitute(ctx, p.in)
	if err := b.Render(ctx, p.in); err == nil || !strings.Contains(err.Error(), "render.releaseName") {
		t.Fatal(err)
	}
}

func TestMetadataErrors(t *testing.T) {
	ctx := context.Background()
	tests := []struct{ config, chartYAML, want string }{
		{"", "name: x\n", "chart version: set chart.version"},
		{"chart: {version: \"%{nope}\"}\n", "", "chart.version"},
		{"chart: {version: 1.0.0, name: \"%{nope}\"}\n", "", "chart.name"},
		{"chart: {version: 1.0.0, description: \"%{nope}\"}\n", "", "chart.description"},
		{"chart: {version: 1.0.0}\n", "- a\n", "invalid Chart.yaml: the top level must be a mapping"},
		{"chart: {version: 1.0.0}\n", "a: [\n", "Chart.yaml"},
		{"chart: {version: 1.0.0}\n", "type: plugin\n", "Chart.yaml"},
	}
	for _, tt := range tests {
		files := map[string]string{"charts/web/x.yaml": "a: 1\n"}
		if tt.chartYAML != "" {
			files["charts/web/Chart.yaml"] = tt.chartYAML
		}
		p := newProject(t, tt.config, files, nil)
		_, err := Substitute(ctx, p.in)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q / %q: got %v want %q", tt.config, tt.chartYAML, err, tt.want)
		}
	}
	p := newProject(t, "", map[string]string{"charts/web/Chart.yaml": "version: 3.1.4\nappVersion: ignored\n", "charts/web/x.yaml": "a: 1\n"}, nil)
	p.in.Facts["version"] = ""
	b, err := Substitute(ctx, p.in)
	if err != nil || b.Metadata.Version != "3.1.4" || b.Metadata.AppVersion != "3.1.4" {
		t.Fatalf("version from Chart.yaml, appVersion defaults to it: %+v %v", b.Metadata, err)
	}
}

func TestSubstituteMapAsText(t *testing.T) {
	m := yamlx.NewMap(1)
	m.Set("k", "v")
	p := newProject(t, "chart: {version: 1.0.0}\n", map[string]string{"charts/web/x.yaml": "a: %{cfg}\n"}, map[string]any{"cfg": m})
	_, err := Substitute(context.Background(), p.in)
	if err == nil || !strings.Contains(err.Error(), "x.yaml") || !strings.Contains(err.Error(), "through .Values") {
		t.Fatal(err)
	}
}

func TestChartMapCompat(t *testing.T) {
	c := &hchart.Chart{
		Metadata: &hchart.Metadata{APIVersion: "v2", Name: "c", Version: "1.0.0", Annotations: map[string]string{"a": "b"}},
		Templates: []*common.File{{Name: "templates/x.yaml", Data: []byte(
			"keys: {{ keys .Chart.Annotations | sortAlpha | join \",\" }}\nhas: {{ hasKey .Chart.Annotations \"a\" }}\ndict: {{ get .Chart.Annotations \"a\" }}\n")}},
	}
	out, err := renderManifests(context.Background(), c, "r", "ns", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"keys: a", "has: true", "dict: b"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
}

func TestLint(t *testing.T) {
	ctx := context.Background()
	mk := func(version string, templates map[string]string) *hchart.Chart {
		c := &hchart.Chart{Metadata: &hchart.Metadata{APIVersion: "v2", Name: "c", Version: version}}
		for name, body := range templates {
			c.Templates = append(c.Templates, &common.File{Name: name, Data: []byte(body)})
		}
		return c
	}
	good := mk("1.0.0", map[string]string{
		"templates/a.yaml":     "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: d}\nspec:\n  selector:\n    matchLabels: {a: b}\n",
		"templates/_h.tpl":     "{{ define \"x\" }}{{ end }}",
		"templates/notes.txt":  "hi",
		"templates/empty.yaml": "",
	})
	if err := Lint(ctx, good, "ns", nil); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		c    *hchart.Chart
		want string
	}{
		{mk("not-semver", nil), `version "not-semver" is invalid`},
		{mk("0.0.0-0", nil), "version 0.0.0-0 must be greater than 0.0.0-0"},
		{mk("1.0.0", map[string]string{"templates/a.json": "{}"}), `file extension ".json" not valid`},
		{mk("1.0.0", map[string]string{"templates/a.yaml": "a: [\n"}), "unable to parse YAML"},
		{mk("1.0.0", map[string]string{"templates/a.yaml": "apiVersion: apps/v1\nkind: StatefulSet\nmetadata: {name: s}\nspec: {}\n"}), `a StatefulSet must contain matchLabels or matchExpressions, and "s" does not`},
		{mk("1.0.0", map[string]string{"templates/a.yaml": "apiVersion: v1\nkind: List\nitems:\n  - metadata:\n      annotations: {helm.sh/resource-policy: keep}\n"}), "within List objects are ignored"},
		{mk("1.0.0", map[string]string{"templates/a.yaml": "{{ .Values.x"}), "templates/"},
		{&hchart.Chart{Metadata: &hchart.Metadata{APIVersion: "v2"}}, "Chart.yaml"},
	}
	for _, tt := range tests {
		err := Lint(ctx, tt.c, "ns", map[string]any{})
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("got %v want %q", err, tt.want)
		}
	}
}
