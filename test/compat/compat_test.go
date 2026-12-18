// Package compat checks hilo's lookup engine against recorded results of the
// reference implementation (Hiera 3.12, hiera-eyaml 3.4, deep_merge 1.2.2).
//
// Replay (default): go test ./test/compat
// Record:           HILO_COMPAT_RECORD=1 go test ./test/compat -run TestHieraCompat
// Live fuzzing:     HILO_COMPAT_LIVE=500 go test ./test/compat -run TestHieraLive
//
// Recording and live fuzzing need Ruby with the hiera and hiera-eyaml gems;
// HILO_COMPAT_RUBY overrides the command (default "ruby").
package compat

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ympons/hilo/internal/hiera"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/secrets"
	"github.com/ympons/hilo/internal/yamlx"
)

const golden = "testdata/hiera.json.gz"

const (
	recordYAMLCases  = 2500
	recordEYAMLCases = 1000
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

type identity struct{}

func (identity) Name() string                                         { return "TEST" }
func (identity) Decrypt(_ context.Context, ct []byte) ([]byte, error) { return ct, nil }
func (identity) Encrypt(_ context.Context, pt []byte) ([]byte, error) { return pt, nil }

func TestHieraCompat(t *testing.T) {
	var cases []Case
	if os.Getenv("HILO_COMPAT_RECORD") != "" {
		for i := 0; i < recordYAMLCases; i++ {
			cases = append(cases, newGen(uint64(i)+1, false).Case())
		}
		for i := 0; i < recordEYAMLCases; i++ {
			cases = append(cases, newGen(uint64(i)+100000, true).Case())
		}
		runOracle(t, cases)
		saveGolden(t, cases)
	} else {
		cases = loadGolden(t)
	}
	check(t, cases)
}

func TestHieraLive(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("HILO_COMPAT_LIVE"))
	if n <= 0 {
		t.Skip("set HILO_COMPAT_LIVE=<cases> to fuzz against the reference implementation")
	}
	seed := uint64(time.Now().UnixNano())
	if s, err := strconv.ParseUint(os.Getenv("HILO_COMPAT_SEED"), 10, 64); err == nil {
		seed = s
	}
	t.Logf("seed %d", seed)
	var cases []Case
	for i := 0; i < n; i++ {
		cases = append(cases, newGen(seed+uint64(i), i%3 == 0).Case())
	}
	runOracle(t, cases)
	check(t, cases)
}

func check(t *testing.T, cases []Case) {
	t.Helper()
	total, deviations, guardDeviations, fallthroughDeviations := 0, 0, 0, 0
	for i, c := range cases {
		dir := t.TempDir()
		writeFiles(t, dir, c.Files)
		got := evaluate(t, dir, c)
		for j, want := range c.Expect {
			total++
			l := c.Lookups[j]
			g := got[j]
			switch {
			case want.Error != "" && g.Error != "":
			case want.Error == "" && g.Error != "" && strings.Contains(g.Error, "cannot be used as text"):
				deviations++
			case g.Error == "" && strings.Contains(want.Error, "InterpolationLoop") && usesLiteral(c):
				guardDeviations++
			case c.Backend != "yaml" && g.Error == "" && (!g.Found || g.Value == nil) && strings.Contains(want.Error, "string context"):
				fallthroughDeviations++
			case want.Error != "" || g.Error != "":
				t.Errorf("case %d lookup %q (%s): error mismatch\n  reference: %s\n  hilo:      %s\n%s", i, l.Key, l.Strategy, want.Error, g.Error, describe(c))
			case want.Found != g.Found:
				t.Errorf("case %d lookup %q (%s): found mismatch reference=%v hilo=%v\n%s", i, l.Key, l.Strategy, want.Found, g.Found, describe(c))
			case want.Found && canon(t, want.Value) != canon(t, g.Value):
				t.Errorf("case %d lookup %q (%s mergeHashArrays=%v): value mismatch\n  reference: %s\n  hilo:      %s\n%s", i, l.Key, l.Strategy, l.MergeHashArrays, canon(t, want.Value), canon(t, g.Value), describe(c))
			}
			if t.Failed() && testing.Short() {
				return
			}
		}
	}
	t.Logf("%d cases, %d lookups compared; intended deviations: %d map or list used as text, %d literal() guard across nested lookups, %d eyaml miss or nil re-read undecrypted by the yaml backend", len(cases), total, deviations, guardDeviations, fallthroughDeviations)
}

// usesLiteral reports whether any data file calls literal(). Hiera's yaml
// backend shares one recursion guard across nested lookups and literal()
// never pops its entry, so later, unrelated pops leave stale entries that
// raise false loops, also when an eyaml lookup falls through to the yaml
// backend. hilo gives each lookup its own guard, as the eyaml backend does.
//
// With both backends over the same files, a key the eyaml backend misses
// or answers with nil falls through to the yaml backend, which reads
// encrypted values undecrypted and can fail on them; hilo reads each file
// once and keeps the eyaml answer.
func usesLiteral(c Case) bool {
	for _, f := range c.Files {
		if strings.Contains(f, "literal(") {
			return true
		}
	}
	return false
}

func evaluate(t *testing.T, dir string, c Case) []Result {
	t.Helper()
	opts := hiera.Options{DataDir: dir, Hierarchy: c.Hierarchy, Scope: c.Scope}
	if c.Backend == "eyaml" {
		reg := secrets.NewRegistry("TEST", output.NewRedactor())
		if err := reg.Register("TEST", func(context.Context) (secrets.Scheme, error) { return identity{}, nil }); err != nil {
			t.Fatal(err)
		}
		opts.Decrypt = reg.DecryptString
	}
	e, err := hiera.New(opts)
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	out := make([]Result, len(c.Lookups))
	for i, l := range c.Lookups {
		spec := hiera.Spec{Strategy: hiera.Strategy(l.Strategy), MergeHashArrays: l.MergeHashArrays, ShallowOverlay: c.Backend != "yaml"}
		v, found, err := e.LookupOrdered(context.Background(), l.Key, spec)
		switch {
		case err != nil:
			out[i] = Result{Error: err.Error()}
		case found:
			out[i] = Result{Found: true, Value: typed(v)}
		}
	}
	return out
}

func typed(v any) any {
	switch x := v.(type) {
	case nil:
		return map[string]any{"n": nil}
	case bool:
		return map[string]any{"b": x}
	case int:
		return map[string]any{"i": strconv.Itoa(x)}
	case float64:
		return map[string]any{"f": hiera.FormatFloat(x)}
	case string:
		return map[string]any{"s": x}
	case *yamlx.Map:
		pairs := make([]any, 0, x.Len())
		for _, k := range x.Keys {
			pairs = append(pairs, []any{k, typed(x.Vals[k])})
		}
		return map[string]any{"h": pairs}
	case []any:
		items := make([]any, len(x))
		for i, e := range x {
			items[i] = typed(e)
		}
		return map[string]any{"a": items}
	}
	return map[string]any{"x": fmt.Sprintf("%T", v)}
}

func canon(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var x any
	if err := json.Unmarshal(b, &x); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(x)
	return string(b)
}

func describe(c Case) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  backend: %s\n  hierarchy: %q\n  scope: %v\n", c.Backend, c.Hierarchy, c.Scope)
	for _, k := range sortedFileNames(c.Files) {
		fmt.Fprintf(&b, "  --- %s.yaml\n%s", k, indent(c.Files[k]))
	}
	return b.String()
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = "    " + lines[i]
	}
	return strings.Join(lines, "\n") + "\n"
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel)+".yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func runOracle(t *testing.T, cases []Case) {
	t.Helper()
	type oracleCase struct {
		Dir       string            `json:"dir"`
		Backend   string            `json:"backend"`
		Hierarchy []string          `json:"hierarchy"`
		Scope     map[string]string `json:"scope"`
		Lookups   []LookupReq       `json:"lookups"`
	}
	req := struct {
		Cases []oracleCase `json:"cases"`
	}{}
	root := t.TempDir()
	for i, c := range cases {
		dir := filepath.Join(root, strconv.Itoa(i))
		writeFiles(t, dir, c.Files)
		req.Cases = append(req.Cases, oracleCase{Dir: dir, Backend: c.Backend, Hierarchy: c.Hierarchy, Scope: c.Scope, Lookups: c.Lookups})
	}
	in, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ruby := strings.Fields(os.Getenv("HILO_COMPAT_RUBY"))
	if len(ruby) == 0 {
		ruby = []string{"ruby"}
	}
	script, _ := filepath.Abs("oracle.rb")
	cmd := exec.Command(ruby[0], append(ruby[1:], script)...)
	cmd.Stdin = bytes.NewReader(in)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("oracle: %v\n%s", err, stderr.String())
	}
	var resp struct {
		Results [][]Result `json:"results"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("oracle output: %v", err)
	}
	if len(resp.Results) != len(cases) {
		t.Fatalf("oracle returned %d results for %d cases", len(resp.Results), len(cases))
	}
	for i := range cases {
		cases[i].Expect = resp.Results[i]
	}
}

func saveGolden(t *testing.T, cases []Case) {
	t.Helper()
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	enc := json.NewEncoder(zw)
	if err := enc.Encode(cases); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(golden, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func loadGolden(t *testing.T) []Case {
	t.Helper()
	b, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read %s: %v (record it with HILO_COMPAT_RECORD=1)", golden, err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var cases []Case
	if err := json.NewDecoder(zr).Decode(&cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func sortedFileNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}
