package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

const minimal = "apiVersion: hilo/v1\npaths: {data: data}\nhierarchy: [common]\n"

func parse(t *testing.T, doc string) (*Config, error) {
	t.Helper()
	return Parse([]byte(doc), filepath.Join(t.TempDir(), FileName))
}

func TestParseMinimalAndDefaults(t *testing.T) {
	c, err := parse(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(c.File) || c.Dir != filepath.Dir(c.File) {
		t.Fatalf("file %q dir %q", c.File, c.Dir)
	}
	o := c.ReleaseOptions()
	want := ReleaseOptions{Name: "%{app}", Wait: "watcher", RollbackOnFailure: true, CleanupOnFail: true, Timeout: 10 * time.Minute, HistoryMax: 10, Apply: "auto"}
	if o != want {
		t.Fatalf("release options %+v", o)
	}
	out, shared := c.ChartFiles()
	if out != "hilo-output.yaml" || shared != "hilo-shared.yaml" {
		t.Fatalf("chart files %s %s", out, shared)
	}
	if c.ValuesKey() != "values" || c.TargetsKey() != "targets" || c.ClusterDomain() != "cluster.local" {
		t.Fatal("defaults")
	}
	if strings.Join(c.LintRules(), ",") != "yaml" {
		t.Fatal("lint default")
	}
}

func TestReleaseOptionsOverrides(t *testing.T) {
	c, err := parse(t, minimal+`release:
  name: "%{app}-%{environment}"
  wait: legacy
  rollbackOnFailure: false
  cleanupOnFail: false
  timeout: 90s
  historyMax: 0
  createNamespace: true
  apply: client
render: {valuesKey: config}
targets: {key: envs}
lint: {rules: [yaml, fqdn], fqdn: {clusterDomain: k8s.example}}
`)
	if err != nil {
		t.Fatal(err)
	}
	o := c.ReleaseOptions()
	want := ReleaseOptions{Name: "%{app}-%{environment}", Wait: "legacy", Timeout: 90 * time.Second, HistoryMax: 0, CreateNamespace: true, Apply: "client"}
	if o != want {
		t.Fatalf("got %+v", o)
	}
	if c.ValuesKey() != "config" || c.TargetsKey() != "envs" || c.ClusterDomain() != "k8s.example" || strings.Join(c.LintRules(), ",") != "yaml,fqdn" {
		t.Fatal("overrides")
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name, doc, want string
	}{
		{"empty", "", "empty configuration"},
		{"unknown field", minimal + "bogus: 1\n", "field bogus not found"},
		{"api version", "apiVersion: v2\npaths: {data: d}\nhierarchy: [x]\n", `apiVersion must be "hilo/v1"`},
		{"data", "apiVersion: hilo/v1\nhierarchy: [x]\n", "paths.data is required"},
		{"hierarchy", "apiVersion: hilo/v1\npaths: {data: d}\n", "hierarchy needs at least one entry"},
		{"fact name", minimal + "facts: [{name: 1x, value: a}]\n", `facts[0]: invalid name "1x"`},
		{"fact builtin", minimal + "facts: [{name: app, value: a}]\n", `facts[0]: "app" is already defined`},
		{"fact twice", minimal + "facts: [{name: r, value: a}, {name: r, value: b}]\n", `facts[1]: "r" is already defined`},
		{"fact regex", minimal + "facts: [{name: r, value: a, match: '('}]\n", "facts[0].match:"},
		{"fact group", minimal + "facts: [{name: r, value: a, match: 'a'}]\n", "facts[0].match needs a capture group"},
		{"lookup default", minimal + "lookup: {default: wide}\n", `lookup.default: unknown strategy "wide"`},
		{"lookup rule regex", minimal + "lookup: {rules: [{match: '(', strategy: deep}]}\n", "lookup.rules[0].match"},
		{"lookup rule strategy", minimal + "lookup: {rules: [{match: a, strategy: x}]}\n", `lookup.rules[0].strategy: unknown strategy "x"`},
		{"lookup rule options", minimal + "lookup: {rules: [{match: a, strategy: first, shallowOverlay: true}]}\n", "need strategy deep"},
		{"chart api", minimal + "chart: {apiVersion: v3}\n", "chart.apiVersion must be v1 or v2"},
		{"chart ignore", minimal + "chart: {ignore: ['[']}\n", "chart.ignore[0]"},
		{"chart output", minimal + "chart: {outputFile: out.txt}\n", `chart file "out.txt" must be a .yaml base name`},
		{"chart output dir", minimal + "chart: {outputFile: a/out.yaml}\n", "must be a .yaml base name"},
		{"chart output underscore", minimal + "chart: {outputFile: _out.yaml}\n", "must be a .yaml base name"},
		{"chart order", minimal + "chart: {outputFile: z.yaml, sharedFile: a.yaml}\n", "chart.outputFile must sort before chart.sharedFile"},
		{"wait", minimal + "release: {wait: forever}\n", "release.wait must be"},
		{"apply", minimal + "release: {apply: magic}\n", "release.apply must be"},
		{"history", minimal + "release: {historyMax: -1}\n", "release.historyMax must not be negative"},
		{"timeout negative", minimal + "release: {timeout: -1s}\n", "release.timeout must not be negative"},
		{"timeout syntax", minimal + "release: {timeout: soon}\n", "invalid duration"},
		{"image key", minimal + "deploy: {image: {fallback: x}}\n", "deploy.image.key is required"},
		{"target field", minimal + "targets: {fields: {zone: z}}\n", `targets.fields: unknown field "zone"`},
		{"branch regex", minimal + "targets: {branches: [{match: '(', targets: [a]}]}\n", "targets.branches[0].match"},
		{"branch both", minimal + "targets: {groups: {g: [a]}, branches: [{match: a, targets: [a], group: g}]}\n", "set exactly one of targets or group"},
		{"branch none", minimal + "targets: {branches: [{match: a}]}\n", "set exactly one of targets or group"},
		{"branch group", minimal + "targets: {branches: [{match: a, group: nope}]}\n", `unknown group "nope"`},
		{"group glob", minimal + "targets: {groups: {g: ['[']}}\n", "targets.groups.g"},
		{"export text", minimal + "targets: {export: {A: [x]}}\n", `value of "A" must be text`},
		{"export dup", minimal + "targets: {export: {A: x, A: y}}\n", `duplicate key "A"`},
		{"export map", minimal + "targets: {export: [a]}\n", "expected a mapping"},
		{"ops kinds", minimal + "ops: {groups: {w: {match: x}}}\n", "ops.groups.w.kinds is required"},
		{"ops kind", minimal + "ops: {groups: {w: {kinds: [Pod]}}}\n", `unsupported kind "Pod"`},
		{"ops regex", minimal + "ops: {groups: {w: {kinds: [Deployment], exclude: ['(']}}}\n", "ops.groups.w"},
		{"health regex", minimal + "ops: {health: {exclude: ['(']}}\n", "ops.health.exclude"},
		{"lint rule", minimal + "lint: {rules: [spelling]}\n", `lint.rules: unknown rule "spelling"`},
		{"plugin name", minimal + "plugins: [{name: Bad, path: p}]\n", `plugins[0]: invalid name "Bad"`},
		{"plugin dup", minimal + "plugins: [{name: a, path: p}, {name: a, path: q}]\n", `plugins[1]: duplicate name "a"`},
		{"plugin none", minimal + "plugins: [{name: a}]\n", "set exactly one of source or path"},
		{"plugin both", minimal + "plugins: [{name: a, path: p, source: 'https://x', sha256: " + strings.Repeat("a", 64) + "}]\n", "set exactly one of source or path"},
		{"plugin sha", minimal + "plugins: [{name: a, source: 'https://x'}]\n", "sha256 is required with source"},
		{"plugin sha hex", minimal + "plugins: [{name: a, source: 'https://x', sha256: abc}]\n", "not a sha256 hex digest"},
		{"plugin scheme", minimal + "plugins: [{name: a, source: 'http://x', sha256: " + strings.Repeat("a", 64) + "}]\n", "must be an https:// or file:// URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse(t, tt.doc)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), FileName) {
				t.Fatalf("error must name the file: %v", err)
			}
		})
	}
}

func TestParseCollectsAllErrors(t *testing.T) {
	_, err := parse(t, "apiVersion: x\n")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"apiVersion", "paths.data", "hierarchy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestChecksum(t *testing.T) {
	sum := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	c, err := parse(t, minimal+"plugins:\n  - {name: one, source: 'https://x', sha256: "+sum+"}\n  - name: two\n    source: 'file:///x'\n    sha256: {linux/amd64: "+sum+", \"*\": "+other+"}\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.Plugins[0].SHA256.For("linux", "arm64") != sum {
		t.Fatal("scalar checksum applies everywhere")
	}
	if c.Plugins[1].SHA256.For("linux", "amd64") != sum || c.Plugins[1].SHA256.For("darwin", "arm64") != other {
		t.Fatal("per-platform checksum")
	}
	if (Checksum{"linux/amd64": sum}).For("darwin", "arm64") != "" {
		t.Fatal("no match must be empty")
	}
}

func TestOrderedMapRoundTrip(t *testing.T) {
	c, err := parse(t, minimal+"targets:\n  export:\n    ZED: '%{name}'\n    ALPHA: x\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Targets.Export) != 2 || c.Targets.Export[0].Key != "ZED" || c.Targets.Export[1] != (KV{"ALPHA", "x"}) {
		t.Fatalf("got %+v", c.Targets.Export)
	}
	n, err := c.Targets.Export.MarshalYAML()
	if err != nil || n == nil {
		t.Fatal(err)
	}
}

func TestPath(t *testing.T) {
	c := &Config{Dir: filepath.FromSlash("/repo")}
	if got := c.Path("data/x"); got != filepath.Join("/repo", "data", "x") {
		t.Fatal(got)
	}
	abs, _ := filepath.Abs("/abs")
	if c.Path(abs) != abs || c.Path("") != "" {
		t.Fatal("absolute and empty paths are kept")
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, FileName)
	if err := os.WriteFile(p, []byte(minimal), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil || c.Dir != dir {
		t.Fatalf("%v %v", c, err)
	}
	if _, err := Load(filepath.Join(dir, "nope.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestExpand(t *testing.T) {
	env := map[string]string{"HOME_X": "/h"}
	getenv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	now := time.Date(2024, 2, 3, 4, 5, 6, 0, time.FixedZone("X", 3600))
	ctx := Context{Vars: map[string]string{"app": "web", "empty": ""}, Now: now, Match: []string{"feature/abc", "abc"}, Getenv: getenv}
	tests := []struct{ tpl, want string }{
		{"plain", "plain"},
		{"%{app}-%{empty}-x", "web--x"},
		{"%{env:HOME_X}/bin", "/h/bin"},
		{"%{time:2006-01-02T15:04:05Z07:00}", "2024-02-03T03:05:06Z"},
		{"%{match:1}/%{match:0}", "abc/feature/abc"},
		{"%{os}/%{arch}", runtime.GOOS + "/" + runtime.GOARCH},
		{"100%", "100%"},
		{"%{", "%{"},
	}
	for _, tt := range tests {
		got, err := Expand(tt.tpl, ctx)
		if err != nil || got != tt.want {
			t.Errorf("%q: got %q %v want %q", tt.tpl, got, err, tt.want)
		}
	}
	for _, tpl := range []string{"%{nope}", "%{env:UNSET}", "%{match:2}", "%{match:x}", "%{match:-1}"} {
		if _, err := Expand(tpl, ctx); err == nil || !strings.Contains(err.Error(), tpl) {
			t.Errorf("%q: got %v", tpl, err)
		}
	}
	lenient := ctx
	lenient.Lenient = true
	if got, err := Expand("a%{nope}b", lenient); err != nil || got != "ab" {
		t.Errorf("lenient: %q %v", got, err)
	}
	if _, err := Expand("%{env:UNSET}", lenient); err == nil {
		t.Error("lenient must still require environment variables")
	}
	_, err := Expand("%{a}%{b}", Context{})
	if err == nil || !strings.Contains(err.Error(), "%{a}") {
		t.Errorf("first error wins: %v", err)
	}
}

func TestExpandDefaultsToProcessEnvAndClock(t *testing.T) {
	t.Setenv("HILO_TEST_EXPAND", "yes")
	got, err := Expand("%{env:HILO_TEST_EXPAND}", Context{})
	if err != nil || got != "yes" {
		t.Fatalf("%q %v", got, err)
	}
	got, err = Expand("%{time:2006}", Context{})
	if err != nil || len(got) != 4 {
		t.Fatalf("%q %v", got, err)
	}
}

func TestFind(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HILO_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	project := filepath.Join(root, "project")
	deep := filepath.Join(project, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(project, FileName)
	if err := os.WriteFile(cfg, []byte(minimal), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := Find("flag.yaml", deep, User{}); err != nil || got != "flag.yaml" {
		t.Fatalf("flag: %s %v", got, err)
	}
	t.Setenv("HILO_CONFIG", "env.yaml")
	if got, _ := Find("", deep, User{}); got != "env.yaml" {
		t.Fatalf("env: %s", got)
	}
	t.Setenv("HILO_CONFIG", "")
	if got, err := Find("", deep, User{}); err != nil || got != cfg {
		t.Fatalf("walk up: %s %v", got, err)
	}
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := Find("", elsewhere, User{Root: project}); err != nil || got != cfg {
		t.Fatalf("user root: %s %v", got, err)
	}
	_, err := Find("", elsewhere, User{Root: filepath.Join(root, "missing")})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user root: %v", err)
	}
	_, err = Find("", elsewhere, User{})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("not found: %v", err)
	}
}

func TestFindUserRootHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HILO_CONFIG", "")
	if err := os.WriteFile(filepath.Join(home, FileName), []byte(minimal), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Find("", t.TempDir(), User{Root: "~/"})
	if err != nil || got != filepath.Join(home, FileName) {
		t.Fatalf("%s %v", got, err)
	}
}

func TestLoadUser(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if p := UserConfigPath(); p != filepath.Join(xdg, "hilo", "config.yaml") {
		t.Fatal(p)
	}
	u, err := LoadUser()
	if err != nil || u != (User{}) {
		t.Fatalf("missing file: %+v %v", u, err)
	}
	if err := os.MkdirAll(filepath.Join(xdg, "hilo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(UserConfigPath(), []byte("root: /r\nlog: {level: debug, format: json}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	u, err = LoadUser()
	if err != nil || u.Root != "/r" || u.Log.Level != "debug" || u.Log.Format != "json" {
		t.Fatalf("%+v %v", u, err)
	}
	if err := os.WriteFile(UserConfigPath(), []byte("root: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUser(); err == nil {
		t.Fatal("bad user config accepted")
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", xdg)
	if p := UserConfigPath(); p != filepath.Join(xdg, ".config", "hilo", "config.yaml") {
		t.Fatal(p)
	}
}

func TestSchema(t *testing.T) {
	b, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	props := s["properties"].(map[string]any)
	for _, k := range []string{"apiVersion", "paths", "facts", "hierarchy", "lookup", "secrets", "chart", "render", "release", "deploy", "targets", "env", "lint", "ops", "plugins"} {
		if _, ok := props[k]; !ok {
			t.Errorf("missing property %s", k)
		}
	}
	if len(props) != 15 {
		t.Errorf("%d properties", len(props))
	}
	if props["apiVersion"].(map[string]any)["const"] != APIVersion {
		t.Error("apiVersion const")
	}
	req := s["required"].([]any)
	if len(req) != 3 || req[0] != "apiVersion" || req[1] != "paths" || req[2] != "hierarchy" {
		t.Errorf("required %v", req)
	}
	if s["additionalProperties"] != false {
		t.Error("closed schema")
	}
	release := props["release"].(map[string]any)["properties"].(map[string]any)
	if got := release["wait"].(map[string]any)["enum"]; len(got.([]any)) != 3 {
		t.Errorf("wait enum %v", got)
	}
	if release["historyMax"].(map[string]any)["type"] != "integer" || release["createNamespace"].(map[string]any)["type"] != "boolean" {
		t.Error("pointer fields")
	}
	plugin := props["plugins"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	if _, ok := plugin["sha256"].(map[string]any)["oneOf"]; !ok {
		t.Error("checksum schema")
	}
	if !bytes.HasSuffix(b, []byte("}\n")) {
		t.Error("trailing newline")
	}
}

func TestSchemaUpToDate(t *testing.T) {
	b, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join("..", "..", "schema", "hilo.schema.json")
	if os.Getenv("HILO_UPDATE_SCHEMA") != "" {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (run HILO_UPDATE_SCHEMA=1 go test ./internal/config)", err)
	}
	if !bytes.Equal(b, want) {
		t.Fatal("schema/hilo.schema.json is out of date; run HILO_UPDATE_SCHEMA=1 go test ./internal/config")
	}
}

func TestDurationPatternMatchesParser(t *testing.T) {
	b, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties struct {
			Release struct {
				Properties struct {
					Timeout struct {
						Pattern string `json:"pattern"`
					} `json:"timeout"`
				} `json:"properties"`
			} `json:"release"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	rx := s.Properties.Release.Properties.Timeout.Pattern
	for _, v := range []string{"0", "90s", "1h30m", "1.5h", "250ms", "10us", "10µs"} {
		if _, err := time.ParseDuration(v); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if !matches(t, rx, v) {
			t.Errorf("pattern rejects %q", v)
		}
	}
	for _, v := range []string{"", "soon", "-1s", "10"} {
		if matches(t, rx, v) {
			t.Errorf("pattern accepts %q", v)
		}
	}
}

func matches(t *testing.T, pattern, s string) bool {
	t.Helper()
	return regexp.MustCompile(pattern).MatchString(s)
}
