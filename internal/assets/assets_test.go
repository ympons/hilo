package assets

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/config"
)

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReadMap(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "map.yaml")
	write(t, p, "__Z__: Z_VAR\n__A__: A_VAR\n\"__M__\": M_VAR\n", 0o644)
	m, err := ReadMap(p)
	if err != nil {
		t.Fatal(err)
	}
	want := config.OrderedMap{{Key: "__Z__", Value: "Z_VAR"}, {Key: "__A__", Value: "A_VAR"}, {Key: "__M__", Value: "M_VAR"}}
	if len(m) != len(want) {
		t.Fatalf("m = %v", m)
	}
	for i := range want {
		if m[i] != want[i] {
			t.Fatalf("m[%d] = %v, want %v", i, m[i], want[i])
		}
	}
}

func TestReadMapErrors(t *testing.T) {
	cases := map[string]string{
		"duplicate":   "A: X\nA: Y\n",
		"no variable": "A: \"\"\n",
		"empty key":   "\"\": X\n",
		"list":        "- a\n",
		"bad yaml":    "a: [\n",
	}
	for name, content := range cases {
		p := filepath.Join(t.TempDir(), "map.yaml")
		write(t, p, content, 0o644)
		if _, err := ReadMap(p); err == nil {
			t.Errorf("%s: %q accepted", name, content)
		}
	}
	if _, err := ReadMap(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestResolve(t *testing.T) {
	m := config.OrderedMap{{Key: "__A__", Value: "A"}, {Key: "__B__", Value: "B"}, {Key: "__E__", Value: "E"}}
	reps, err := Resolve(m, map[string]string{"A": "from-file"}, env(map[string]string{"A": "from-env", "B": "env-b", "E": ""}))
	if err != nil {
		t.Fatal(err)
	}
	want := []Replacement{{"__A__", "A", "from-file"}, {"__B__", "B", "env-b"}, {"__E__", "E", ""}}
	if len(reps) != len(want) {
		t.Fatalf("reps = %v", reps)
	}
	for i := range want {
		if reps[i] != want[i] {
			t.Errorf("reps[%d] = %v, want %v", i, reps[i], want[i])
		}
	}

	m = append(m, config.KV{Key: "__Z__", Value: "Z"}, config.KV{Key: "__C__", Value: "C"})
	_, err = Resolve(m, nil, env(map[string]string{"A": "a", "B": "b", "E": "e"}))
	if err == nil || err.Error() != "variables not set: C, Z" {
		t.Fatalf("err = %v", err)
	}
}

func TestInject(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "index.html"), "<a href=\"__API__/x\">__API__</a> __KEY__", 0o644)
	write(t, filepath.Join(dir, "js", "app.js"), "const k='__KEY__';", 0o755)
	write(t, filepath.Join(dir, "js", "untouched.js"), "nothing here", 0o600)
	write(t, filepath.Join(dir, "img.bin"), "\x00\xff__KEY__\x00\x01", 0o644)
	write(t, filepath.Join(dir, "skip.js"), "__KEY__", 0o644)
	if runtime.GOOS != "windows" {
		if err := os.Symlink("index.html", filepath.Join(dir, "link.html")); err != nil {
			t.Fatal(err)
		}
	}
	reps := []Replacement{{"__API__", "API", "https://api.example.test"}, {"__KEY__", "KEY", "k$1&\\"}}

	before := map[string]string{}
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if d.Type().IsRegular() {
			before[p] = read(t, p)
		}
		return nil
	})

	res, err := Inject(dir, reps, []string{filepath.Join(dir, "skip.js")}, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 4 || res.Changed != 3 || res.Replacements["API"] != 2 || res.Replacements["KEY"] != 3 {
		t.Fatalf("dry run = %+v", res)
	}
	for p, content := range before {
		if read(t, p) != content {
			t.Fatalf("dry run changed %s", p)
		}
	}

	res, err = Inject(dir, reps, []string{filepath.Join(dir, "skip.js")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 4 || res.Changed != 3 || res.Replacements["API"] != 2 || res.Replacements["KEY"] != 3 {
		t.Fatalf("result = %+v", res)
	}
	checks := map[string]string{
		"index.html":      `<a href="https://api.example.test/x">https://api.example.test</a> k$1&\`,
		"js/app.js":       `const k='k$1&\';`,
		"js/untouched.js": "nothing here",
		"img.bin":         "\x00\xffk$1&\\\x00\x01",
		"skip.js":         "__KEY__",
	}
	for rel, want := range checks {
		if got := read(t, filepath.Join(dir, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	modes := map[string]os.FileMode{"index.html": 0o644, "js/app.js": 0o755, "js/untouched.js": 0o600}
	for rel, want := range modes {
		st, err := os.Stat(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", rel, st.Mode().Perm(), want)
		}
	}
	if runtime.GOOS != "windows" {
		if l, err := os.Readlink(filepath.Join(dir, "link.html")); err != nil || l != "index.html" {
			t.Fatalf("link replaced: %q %v", l, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".hilo-inject-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}

	res, err = Inject(dir, reps, nil, false)
	if err != nil || res.Changed != 1 || res.Replacements["KEY"] != 1 {
		t.Fatalf("second run = %+v, %v", res, err)
	}
}

func TestInjectOrder(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"), "__A__ __B__", 0o644)
	reps := []Replacement{{"__A__", "A", "x__B__"}, {"__B__", "B", "y"}}
	res, err := Inject(dir, reps, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(dir, "f")); got != "xy y" {
		t.Fatalf("got %q", got)
	}
	if res.Replacements["A"] != 1 || res.Replacements["B"] != 2 {
		t.Fatalf("res = %+v", res)
	}
}

func TestInjectSkipRelative(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "keep.txt"), "__X__", 0o644)
	t.Chdir(dir)
	res, err := Inject(".", []Replacement{{"__X__", "X", "y"}}, []string{"keep.txt"}, false)
	if err != nil || res.Files != 0 || res.Changed != 0 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if read(t, filepath.Join(dir, "keep.txt")) != "__X__" {
		t.Fatal("skipped file changed")
	}
}

func TestInjectMissingDir(t *testing.T) {
	if _, err := Inject(filepath.Join(t.TempDir(), "nope"), nil, nil, false); err == nil {
		t.Fatal("missing dir accepted")
	}
}

func TestInjectReadOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions not enforced")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "ro")
	write(t, filepath.Join(sub, "f"), "__X__", 0o644)
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sub, 0o755) })
	if _, err := Inject(dir, []Replacement{{"__X__", "X", "y"}}, nil, false); err == nil {
		t.Fatal("write into read-only dir succeeded")
	}
	if read(t, filepath.Join(sub, "f")) != "__X__" {
		t.Fatal("file changed")
	}
}
