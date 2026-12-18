package envfile

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const manifests = `# Source: web/templates/service.yaml
apiVersion: v1
kind: Service
metadata:
  name: web
---
# Source: web/templates/configmap.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: web-env
  namespace: stg
data:
  ZED: "1"
  ALPHA: two
  EMPTY:
  QUOTED: "a 'b' \"c\""
  MULTI: |
    line1
    line2
---
---
- not
- a mapping
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: other
`

func TestConfigMaps(t *testing.T) {
	cms, err := ConfigMaps(manifests)
	if err != nil {
		t.Fatal(err)
	}
	if len(cms) != 2 || cms[0].Name != "web-env" || cms[0].Namespace != "stg" || cms[1].Name != "other" {
		t.Fatalf("cms = %+v", cms)
	}
	want := []KV{{"ZED", "1"}, {"ALPHA", "two"}, {"EMPTY", ""}, {"QUOTED", `a 'b' "c"`}, {"MULTI", "line1\nline2\n"}}
	if len(cms[0].Data) != len(want) {
		t.Fatalf("data = %+v", cms[0].Data)
	}
	for i, kv := range want {
		if cms[0].Data[i] != kv {
			t.Errorf("data[%d] = %+v, want %+v", i, cms[0].Data[i], kv)
		}
	}
	if len(cms[1].Data) != 0 {
		t.Fatalf("other data = %+v", cms[1].Data)
	}
	if !strings.Contains(cms[0].Manifest, "name: web-env") || strings.Contains(cms[0].Manifest, "kind: Service") {
		t.Fatalf("manifest = %q", cms[0].Manifest)
	}
}

func TestConfigMapsErrors(t *testing.T) {
	if _, err := ConfigMaps("kind: ConfigMap\nmetadata: {name: x}\ndata:\n  K: [1, 2]\n"); err == nil || !strings.Contains(err.Error(), "data.K is not a string") {
		t.Fatalf("err = %v", err)
	}
	if _, err := ConfigMaps("a: [\n"); err == nil {
		t.Fatal("want a YAML error")
	}
	cms, err := ConfigMaps("")
	if err != nil || len(cms) != 0 {
		t.Fatalf("empty: %v %v", cms, err)
	}
}

func TestPick(t *testing.T) {
	a, b := ConfigMap{Name: "a"}, ConfigMap{Name: "b"}
	cases := []struct {
		cms  []ConfigMap
		name string
		want string
		err  string
	}{
		{[]ConfigMap{a}, "", "a", ""},
		{[]ConfigMap{a, b}, "b", "b", ""},
		{[]ConfigMap{a, b}, "", "", "several ConfigMaps (a, b)"},
		{nil, "", "", "renders no ConfigMap"},
		{[]ConfigMap{a}, "c", "", `no ConfigMap named "c"`},
	}
	for _, tc := range cases {
		got, err := Pick(tc.cms, tc.name)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("Pick(%v, %q) err = %v, want %q", tc.cms, tc.name, err, tc.err)
			}
			continue
		}
		if err != nil || got.Name != tc.want {
			t.Errorf("Pick(%v, %q) = %v, %v", tc.cms, tc.name, got, err)
		}
	}
}

var tricky = []KV{
	{"PLAIN", "abc-1.2_3:/x@y%z+w=v,u"},
	{"EMPTY", ""},
	{"SPACE", "a b"},
	{"SQ", "it's"},
	{"DQ", `say "hi"`},
	{"DOLLAR", "$HOME ${X} $(id)"},
	{"BACKTICK", "`id`"},
	{"BACKSLASH", `a\b\\c\`},
	{"BS_N", `literal\n`},
	{"NEWLINE", "l1\nl2\n"},
	{"CR", "a\r\nb\r"},
	{"TAB", "a\tb"},
	{"UNICODE", "héllo ✓ 日本"},
	{"HASH", "#not-a-comment"},
	{"LEADING", "  padded  "},
	{"QUOTES_ONLY", `'"'"`},
	{"BANG", "a!b"},
	{"TILDE", "~/x"},
	{"SEMI", "a;b|c&d<e>f"},
	{"GLOB", "*?[a]"},
}

func TestWriteDotenv(t *testing.T) {
	var b bytes.Buffer
	if err := Write(&b, Dotenv, tricky[:10]); err != nil {
		t.Fatal(err)
	}
	want := `PLAIN=abc-1.2_3:/x@y%z+w=v,u
EMPTY=
SPACE="a b"
SQ="it's"
DQ="say \"hi\""
DOLLAR="\$HOME \${X} \$(id)"
BACKTICK="\` + "`" + `id\` + "`" + `"
BACKSLASH="a\\b\\\\c\\"
BS_N="literal\\n"
NEWLINE="l1\nl2\n"
`
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
}

func TestWriteExport(t *testing.T) {
	var b bytes.Buffer
	if err := Write(&b, Export, []KV{{"A", "x"}, {"B", ""}, {"C", "it's $x"}, {"D", "l1\nl2"}}); err != nil {
		t.Fatal(err)
	}
	want := "export A=x\nexport B=\nexport C='it'\\''s $x'\nexport D='l1\nl2'\n"
	if b.String() != want {
		t.Fatalf("got %q, want %q", b.String(), want)
	}
}

func TestWriteJSON(t *testing.T) {
	var b bytes.Buffer
	if err := Write(&b, JSON, []KV{{"Z", "1"}, {"A", "\"\n<>&"}, {"not a var", "ok"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.String(), "{\n  \"Z\": \"1\",\n  \"A\":") {
		t.Fatalf("order not kept: %s", b.String())
	}
	var m map[string]string
	if err := json.Unmarshal(b.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["A"] != "\"\n<>&" || m["not a var"] != "ok" || len(m) != 3 {
		t.Fatalf("m = %v", m)
	}
	b.Reset()
	if err := Write(&b, JSON, nil); err != nil || b.String() != "{}\n" {
		t.Fatalf("empty = %q, %v", b.String(), err)
	}
}

func TestWriteErrors(t *testing.T) {
	for _, f := range []string{Dotenv, Export} {
		for _, k := range []string{"1A", "A-B", "", "A B", "É"} {
			if err := Write(&bytes.Buffer{}, f, []KV{{k, "v"}}); err == nil {
				t.Errorf("%s: key %q accepted", f, k)
			}
		}
	}
	if err := Write(&bytes.Buffer{}, "yaml", nil); err == nil || !strings.Contains(err.Error(), "unknown env format") {
		t.Fatalf("err = %v", err)
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"":         "",
		"abc":      "abc",
		"a b":      "'a b'",
		"it's":     `'it'\''s'`,
		"'":        `''\'''`,
		"$x":       "'$x'",
		"a\nb":     "'a\nb'",
		"--flag=1": "--flag=1",
	}
	for in, want := range cases {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func roundTrip(t testing.TB, format string, vars []KV) {
	t.Helper()
	var b bytes.Buffer
	if err := Write(&b, format, vars); err != nil {
		t.Fatal(err)
	}
	got, err := Parse(&b)
	if err != nil {
		t.Fatalf("%s: Parse(%q): %v", format, b.String(), err)
	}
	want := map[string]string{}
	for _, kv := range vars {
		want[kv.Key] = kv.Value
	}
	if !maps.Equal(got, want) {
		t.Fatalf("%s round trip of %q:\n got %q\nwant %q", format, b.String(), got, want)
	}
}

func TestRoundTrip(t *testing.T) {
	for _, f := range []string{Dotenv, Export} {
		roundTrip(t, f, tricky)
		for _, kv := range tricky {
			roundTrip(t, f, []KV{kv})
		}
	}
}

func TestExportEvaluatesInShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	var b bytes.Buffer
	if err := Write(&b, Export, tricky); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(file, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, kv := range tricky {
		cmd := exec.Command(sh, "-c", `. "$1"; printf %s "$`+kv.Key+`"`, "sh", file)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", kv.Key, err)
		}
		if string(out) != kv.Value {
			t.Errorf("%s: shell sees %q, want %q", kv.Key, out, kv.Value)
		}
	}
}

func TestParse(t *testing.T) {
	in := "# comment\n\n  export A=1\nB='x y'\r\nC=\"q\\\"\\n\"\nexport  D='multi\nline '  \nE=\n   # indented comment\nF=a=b\n"
	got, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"A": "1", "B": "x y", "C": "q\"\n", "D": "multi\nline ", "E": "", "F": "a=b"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"no equals":       "A\n",
		"bad key":         "1A=x\n",
		"open single":     "A='x\n",
		"open double":     "A=\"x\n",
		"text after":      "A='x'y\n",
		"lone dq":         "A=\"\n",
		"open at the end": "A=1\nB='x\ny\n",
	}
	for name, in := range cases {
		if _, err := Parse(strings.NewReader(in)); err == nil {
			t.Errorf("%s: %q parsed", name, in)
		}
	}
	if _, err := Parse(strings.NewReader("A=1\nB\n")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("err = %v", err)
	}
}

func FuzzRoundTrip(f *testing.F) {
	for _, kv := range tricky {
		f.Add(kv.Value, kv.Value+"'\n")
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		vars := []KV{{"A", a}, {"B_2", b}}
		roundTrip(t, Dotenv, vars)
		roundTrip(t, Export, vars)
	})
}

func TestParseLongMultiline(t *testing.T) {
	v := strings.Repeat("x'\n", 200000)
	roundTrip(t, Export, []KV{{"BIG", v}})
	roundTrip(t, Dotenv, []KV{{"BIG", v}})
}
