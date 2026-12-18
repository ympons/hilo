package lint

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/secrets"
)

func TestYAML(t *testing.T) {
	tests := []struct {
		name, doc string
		line      int
		msg       string
	}{
		{"valid", "a: 1\nb: [x]\n", 0, ""},
		{"empty", "", 0, ""},
		{"comments only", "# nothing\n", 0, ""},
		{"duplicate", "a: 1\nb: 2\na: 3\n", 3, `duplicate key "a" (first defined on line 1)`},
		{"list top", "- a\n- b\n", 1, "top level must be a mapping, found list"},
		{"scalar top", "hello\n", 1, "top level must be a mapping, found string"},
		{"syntax flow", "a: 1\nb: [2\n", 2, "did not find expected ',' or ']'"},
		{"syntax block", "a: 1\n- b\n", 2, "did not find expected key"},
		{"syntax scanner", "a: 1\nb: c: d\n", 2, "mapping values are not allowed in this context"},
		{"syntax first line", "a: !<x\n", 1, "did not find the expected '>'"},
		{"unknown anchor", "a: 1\nb: *nope\n", 2, "unknown anchor 'nope' referenced"},
		{"tab", "a:\n\tb: 1\n", 2, "found character that cannot start any token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := YAML("f.yaml", []byte(tt.doc))
			if tt.msg == "" {
				if len(fs) != 0 {
					t.Fatalf("unexpected %v", fs)
				}
				return
			}
			if len(fs) != 1 {
				t.Fatalf("got %v", fs)
			}
			f := fs[0]
			if f.File != "f.yaml" || f.Rule != RuleYAML || f.Line != tt.line || !strings.Contains(f.Message, tt.msg) {
				t.Fatalf("got %+v", f)
			}
			if strings.HasPrefix(f.Message, "yaml: ") || strings.HasPrefix(f.Message, "line ") {
				t.Fatalf("prefix kept: %q", f.Message)
			}
		})
	}
}

func TestYAML11(t *testing.T) {
	tests := []struct{ value, kind string }{
		{"yes", "boolean"}, {"No", "boolean"}, {"on", "boolean"}, {"OFF", "boolean"}, {"y", "boolean"}, {"N", "boolean"},
		{"true", ""}, {"False", ""}, {`"yes"`, ""}, {"'on'", ""},
		{"0755", "octal"}, {"-0700", "octal"}, {"00", "octal"}, {"0", ""}, {"755", ""},
		{"08540", "as text"}, {"09", "as text"}, {"0o17", "as text"},
		{"1e3", "as text"}, {"1E+3", "as text"}, {"1.0e3", "as text"}, {"-1e3", "as text"}, {".5e+3", ""},
		{"1.0e+3", ""}, {"1.5", ""}, {".5", ""},
		{"1,000", "commas"}, {"1,2", "commas"}, {"1,000.5", "commas"}, {"a,b", ""},
		{"1:30", "base-60"}, {"12:30:45", "base-60"}, {"190:20:30.15", "base-60"}, {`"1:30"`, ""},
		{"1_000", "underscores"}, {"0x_FF", "underscores"}, {"0b1010_1010", "underscores"}, {"1.2_3", "underscores"},
		{"snake_case", ""}, {"1.2.3", ""}, {"0x1F", ""},
	}
	for _, tt := range tests {
		fs := YAML11("f.yaml", []byte("k: "+tt.value+"\n"))
		if tt.kind == "" {
			if len(fs) != 0 {
				t.Errorf("%s: unexpected %v", tt.value, fs)
			}
			continue
		}
		if len(fs) != 1 || fs[0].Rule != RuleYAML11 || fs[0].Line != 1 || fs[0].File != "f.yaml" || !strings.Contains(fs[0].Message, tt.kind) {
			t.Errorf("%s: got %v want %s", tt.value, fs, tt.kind)
		}
	}
}

func TestYAML11Structure(t *testing.T) {
	doc := "a:\n  b: yes\n  block: |\n    yes\nlist: [yes, no, 'y']\nyes: key\n---\nc: off\n"
	var lines []int
	for _, f := range YAML11("f.yaml", []byte(doc)) {
		lines = append(lines, f.Line)
	}
	if !reflect.DeepEqual(lines, []int{2, 5, 5, 6, 8}) {
		t.Fatalf("lines %v", lines)
	}
	if fs := YAML11("f.yaml", []byte("a: [\n")); fs != nil {
		t.Fatalf("unparseable files are left to the yaml rule: %v", fs)
	}
}

func TestFQDN(t *testing.T) {
	doc := `url: http://api.payments.svc:8080/x
ok: http://api.payments.svc.cluster.local:8080
short: redis.svc
plain: svc
other: my.svcs.example
inword: foo.svc_name
twice: a.svc b.svc
bare: .svc
custom: db.svc.k8s.example
`
	fs := FQDN("f.yaml", []byte(doc), "cluster.local")
	want := []Finding{
		{"f.yaml", 1, RuleFQDN, "api.payments.svc: use the fully qualified name api.payments.svc.cluster.local"},
		{"f.yaml", 3, RuleFQDN, "redis.svc: use the fully qualified name redis.svc.cluster.local"},
		{"f.yaml", 7, RuleFQDN, "a.svc: use the fully qualified name a.svc.cluster.local"},
		{"f.yaml", 9, RuleFQDN, "db.svc: use the fully qualified name db.svc.cluster.local"},
	}
	if !reflect.DeepEqual(fs, want) {
		t.Fatalf("got\n%v\nwant\n%v", fs, want)
	}
	fs = FQDN("f.yaml", []byte("custom: db.svc.k8s.example\n"), "k8s.example")
	if len(fs) != 0 {
		t.Fatalf("custom domain: %v", fs)
	}
	long := "x: " + strings.Repeat("a", 200000) + " web.svc\n"
	if fs := FQDN("f.yaml", []byte(long), "cluster.local"); len(fs) != 1 {
		t.Fatalf("long lines: %v", fs)
	}
}

func TestFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.yaml")
	b := filepath.Join(dir, "b.yaml")
	if err := os.WriteFile(a, []byte("x: yes\nurl: web.svc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("- 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	all := map[string]bool{RuleYAML: true, RuleYAML11: true, RuleFQDN: true}
	fs, err := Files([]string{a, b}, all, "cluster.local")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fs {
		got = append(got, filepath.Base(f.File)+":"+f.Rule)
	}
	if strings.Join(got, ",") != "a.yaml:yaml11,a.yaml:fqdn,b.yaml:yaml" {
		t.Fatal(got)
	}
	fs, err = Files([]string{a, b}, map[string]bool{RuleYAML: true}, "cluster.local")
	if err != nil || len(fs) != 1 {
		t.Fatalf("only enabled rules: %v %v", fs, err)
	}
	if _, err := Files([]string{filepath.Join(dir, "missing.yaml")}, all, ""); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestSortAndString(t *testing.T) {
	fs := []Finding{
		{"b.yaml", 1, "yaml", "m"},
		{"a.yaml", 9, "yaml11", "m"},
		{"a.yaml", 2, "yaml11", "m"},
		{"a.yaml", 2, "fqdn", "m"},
	}
	Sort(fs)
	var got []string
	for _, f := range fs {
		got = append(got, f.String())
	}
	want := []string{"a.yaml:2: fqdn: m", "a.yaml:2: yaml11: m", "a.yaml:9: yaml11: m", "b.yaml:1: yaml: m"}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

type prefixScheme struct{}

func (prefixScheme) Name() string { return "TEST" }
func (prefixScheme) Decrypt(_ context.Context, ct []byte) ([]byte, error) {
	s, ok := strings.CutPrefix(string(ct), "ok:")
	if !ok {
		return nil, errors.New("bad ciphertext")
	}
	return []byte(s), nil
}
func (prefixScheme) Encrypt(_ context.Context, pt []byte) ([]byte, error) {
	return append([]byte("ok:"), pt...), nil
}

func TestSecrets(t *testing.T) {
	reg := secrets.NewRegistry("TEST", output.NewRedactor())
	if err := reg.Register("TEST", func(context.Context) (secrets.Scheme, error) { return prefixScheme{}, nil }); err != nil {
		t.Fatal(err)
	}
	good := base64.StdEncoding.EncodeToString([]byte("ok:pw"))
	bad := base64.StdEncoding.EncodeToString([]byte("nope"))
	f := filepath.Join(t.TempDir(), "s.yaml")
	doc := "a: ENC[TEST," + good + "]\nb: ENC[" + good + "]\nc: ENC[OTHER," + good + "]\nd: ENC[TEST,a]\ne: ENC[TEST," + bad + "]\n"
	if err := os.WriteFile(f, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	fs, err := Secrets(context.Background(), reg, []string{f}, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range fs {
		if x.Rule != RuleSecrets || x.File != f {
			t.Fatalf("bad finding %+v", x)
		}
		got = append(got, x.String()[len(f)+1:])
	}
	want := []string{
		`3: secrets: unknown scheme "OTHER"`,
		"4: secrets: invalid base64 payload: illegal base64 data at input byte 0",
		"5: secrets: decrypt with TEST: bad ciphertext",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got\n%v\nwant\n%v", got, want)
	}
	fs, err = Secrets(context.Background(), reg, []string{f}, true)
	if err != nil || len(fs) != 2 {
		t.Fatalf("offline skips decryption: %v %v", fs, err)
	}
	if _, err := Secrets(context.Background(), reg, []string{f + ".missing"}, true); err == nil {
		t.Fatal("missing file")
	}
}
