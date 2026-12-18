package plugin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/ympons/hilo/internal/config"
)

type entry struct {
	name string
	typ  byte
	body string
	link string
	mode int64
}

func file(name, body string) entry {
	return entry{name: name, typ: tar.TypeReg, body: body, mode: 0o644}
}
func exe(name, body string) entry {
	return entry{name: name, typ: tar.TypeReg, body: body, mode: 0o755}
}
func dir(name string) entry { return entry{name: name, typ: tar.TypeDir, mode: 0o755} }
func symlink(name, target string) entry {
	return entry{name: name, typ: tar.TypeSymlink, link: target, mode: 0o777}
}

func manifestYAML(name string) string {
	return "apiVersion: hilo/v1\nname: " + name + "\nversion: 1.0.0\nkind: command\nprotocol: 1\nexec: bin/run\n"
}

func validPlugin(name string) []entry {
	return []entry{file("hilo-plugin.yaml", manifestYAML(name)), dir("bin/"), exe("bin/run", "#!/bin/sh\necho hi\n")}
}

func tgz(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body)), Format: tar.FormatPAX}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipped(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		body := e.body
		switch e.typ {
		case tar.TypeDir:
			h.SetMode(os.ModeDir | 0o755)
		case tar.TypeSymlink:
			h.SetMode(os.ModeSymlink | 0o777)
			body = e.link
		case tar.TypeReg:
			h.SetMode(os.FileMode(e.mode))
		default:
			h.SetMode(os.ModeNamedPipe | 0o644)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type fixture struct {
	t    *testing.T
	root string
	base string
	in   *Installer
}

func newFixture(t *testing.T) *fixture {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	return &fixture{
		t:    t,
		root: root,
		base: filepath.Join(data, "hilo", "plugins"),
		in:   &Installer{Getenv: mapEnv(map[string]string{"XDG_DATA_HOME": data})},
	}
}

func mapEnv(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func (f *fixture) source(name string, archive []byte) string {
	p := filepath.Join(f.root, "src", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, archive, 0o644); err != nil {
		f.t.Fatal(err)
	}
	return "file://" + filepath.ToSlash(p)
}

func (f *fixture) install(name, file string, archive []byte) (string, bool, error) {
	d := config.PluginDecl{Name: name, Source: f.source(file, archive), SHA256: config.Checksum{"*": sum(archive)}}
	return f.in.Install(context.Background(), d)
}

var rxInstalled = regexp.MustCompile(`^data/hilo/plugins/demo/[0-9a-f]{64}$`)

// strays lists what Install left in root besides the sources and the
// installed plugin.
func (f *fixture) strays() []string {
	keep := map[string]bool{".": true, "src": true, "data": true, "data/hilo": true, "data/hilo/plugins": true, "data/hilo/plugins/demo": true}
	var out []string
	filepath.WalkDir(f.root, func(p string, d os.DirEntry, err error) error {
		rel, _ := filepath.Rel(f.root, p)
		rel = filepath.ToSlash(rel)
		switch {
		case err != nil || keep[rel] || strings.HasPrefix(rel, "src/"):
		case rxInstalled.MatchString(rel):
			return filepath.SkipDir
		default:
			out = append(out, rel)
		}
		return nil
	})
	return out
}

func TestInstallTarGz(t *testing.T) {
	f := newFixture(t)
	archive := tgz(t, validPlugin("demo"))
	dest, downloaded, err := f.install("demo", "demo.tar.gz", archive)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(f.base, "demo", sum(archive)); dest != want || !downloaded {
		t.Fatalf("dest = %s (downloaded %v), want %s", dest, downloaded, want)
	}
	st, err := os.Stat(filepath.Join(dest, "bin", "run"))
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("bin/run: %v %v", st, err)
	}
	st, err = os.Stat(filepath.Join(dest, "hilo-plugin.yaml"))
	if err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("manifest: %v %v", st, err)
	}

	again, downloaded, err := f.install("demo", "demo.tar.gz", archive)
	if err != nil || again != dest || downloaded {
		t.Fatalf("reinstall = %s %v %v", again, downloaded, err)
	}

	cfg := &config.Config{Dir: f.root}
	p, err := LoadOne(cfg, config.PluginDecl{Name: "demo", Source: "unused", SHA256: config.Checksum{"*": strings.ToUpper(sum(archive))}}, f.in.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if p.Dir != dest || p.Exec != filepath.Join(dest, "bin", "run") {
		t.Fatalf("loaded %+v", p)
	}
	if s := f.strays(); len(s) > 0 {
		t.Fatalf("left behind: %v", s)
	}
}

func TestInstallFormats(t *testing.T) {
	for _, name := range []string{"p.tgz", "p.zip", "p-v1.2.tar.gz"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			var archive []byte
			if strings.HasSuffix(name, ".zip") {
				archive = zipped(t, append(validPlugin("demo"), symlink("bin/alias", "run")))
			} else {
				archive = tgz(t, append(validPlugin("demo"), symlink("bin/alias", "run")))
			}
			dest, _, err := f.install("demo", name, archive)
			if err != nil {
				t.Fatal(err)
			}
			if l, err := os.Readlink(filepath.Join(dest, "bin", "alias")); err != nil || l != "run" {
				t.Fatalf("link = %q %v", l, err)
			}
			b, err := os.ReadFile(filepath.Join(dest, "bin", "run"))
			if err != nil || string(b) != "#!/bin/sh\necho hi\n" {
				t.Fatalf("bin/run = %q %v", b, err)
			}
		})
	}
}

func TestInstallUnsupportedArchive(t *testing.T) {
	f := newFixture(t)
	_, _, err := f.install("demo", "demo.tar", []byte("not really"))
	if err == nil || !strings.Contains(err.Error(), "unsupported archive") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := f.install("demo", "demo.tgz", []byte("not gzip")); err == nil {
		t.Fatal("corrupt archive accepted")
	}
	if _, _, err := f.install("demo", "demo.zip", []byte("not zip")); err == nil {
		t.Fatal("corrupt zip accepted")
	}
	if s := f.strays(); len(s) > 0 {
		t.Fatalf("left behind: %v", s)
	}
}

func TestInstallChecksumBeforeExtract(t *testing.T) {
	f := newFixture(t)
	archive := tgz(t, append(validPlugin("demo"), file("../../../../pwned", "x")))
	d := config.PluginDecl{Name: "demo", Source: f.source("demo.tgz", archive), SHA256: config.Checksum{"*": strings.Repeat("ab", 32)}}
	_, _, err := f.in.Install(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch: got "+sum(archive)) {
		t.Fatalf("err = %v", err)
	}
	if s := f.strays(); len(s) > 0 {
		t.Fatalf("left behind: %v", s)
	}
	if _, err := os.Stat(filepath.Join(f.base, "demo", strings.Repeat("ab", 32))); !os.IsNotExist(err) {
		t.Fatalf("dest exists: %v", err)
	}
}

func TestInstallChecksumPerPlatform(t *testing.T) {
	f := newFixture(t)
	archive := tgz(t, validPlugin("demo"))
	src := f.source("demo.tgz", archive)
	d := config.PluginDecl{Name: "demo", Source: src, SHA256: config.Checksum{
		runtime.GOOS + "/" + runtime.GOARCH: sum(archive),
		"*":                                 strings.Repeat("0", 64),
	}}
	if _, _, err := f.in.Install(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	d.SHA256 = config.Checksum{"plan9/mips": sum(archive)}
	if _, _, err := f.in.Install(context.Background(), d); err == nil || !strings.Contains(err.Error(), "has no sha256 for "+runtime.GOOS) {
		t.Fatalf("err = %v", err)
	}
}

func TestInstallExpandsPlatform(t *testing.T) {
	f := newFixture(t)
	archive := tgz(t, validPlugin("demo"))
	src := f.source("demo-"+runtime.GOOS+"-"+runtime.GOARCH+".tgz", archive)
	src = strings.Replace(src, runtime.GOOS+"-"+runtime.GOARCH, "%{os}-%{arch}", 1)
	d := config.PluginDecl{Name: "demo", Source: src, SHA256: config.Checksum{"*": sum(archive)}}
	if _, _, err := f.in.Install(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	d.Source = strings.Replace(src, "%{os}", "%{nope}", 1)
	if _, _, err := (&Installer{Getenv: mapEnv(map[string]string{"XDG_DATA_HOME": t.TempDir()})}).Install(context.Background(), d); err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("err = %v", err)
	}
}

func TestInstallSchemes(t *testing.T) {
	f := newFixture(t)
	for _, src := range []string{"http://example.invalid/p.tgz", "ftp://example.invalid/p.tgz", "p.tgz", "s3://bucket/p.tgz"} {
		d := config.PluginDecl{Name: "demo", Source: src, SHA256: config.Checksum{"*": strings.Repeat("0", 64)}}
		_, _, err := f.in.Install(context.Background(), d)
		if err == nil || !strings.Contains(err.Error(), "unsupported source scheme") {
			t.Errorf("%s: err = %v", src, err)
		}
	}
	d := config.PluginDecl{Name: "demo", Path: "plugins/demo"}
	if _, _, err := f.in.Install(context.Background(), d); err == nil || !strings.Contains(err.Error(), "needs no install") {
		t.Fatalf("path plugin: %v", err)
	}
	if s := f.strays(); len(s) > 0 {
		t.Fatalf("left behind: %v", s)
	}
}

func TestInstallHTTPS(t *testing.T) {
	archive := tgz(t, validPlugin("demo"))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/demo.tgz" {
			http.NotFound(w, r)
			return
		}
		w.Write(archive)
	}))
	defer srv.Close()
	f := newFixture(t)
	f.in.Client = srv.Client()
	d := config.PluginDecl{Name: "demo", Source: srv.URL + "/demo.tgz", SHA256: config.Checksum{"*": sum(archive)}}
	dest, downloaded, err := f.in.Install(context.Background(), d)
	if err != nil || !downloaded {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "bin", "run")); err != nil {
		t.Fatal(err)
	}
	d.Source = srv.URL + "/missing.tgz"
	d.SHA256 = config.Checksum{"*": strings.Repeat("1", 64)}
	if _, _, err := f.in.Install(context.Background(), d); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := f.in.Install(ctx, d); err == nil {
		t.Fatal("canceled install succeeded")
	}
}

func TestInstallDownloadLimit(t *testing.T) {
	old := MaxArchiveSize
	MaxArchiveSize = 1 << 10
	t.Cleanup(func() { MaxArchiveSize = old })
	f := newFixture(t)
	archive := append(tgz(t, validPlugin("demo")), make([]byte, 2<<10)...)
	_, _, err := f.install("demo", "demo.tgz", archive)
	if err == nil || !strings.Contains(err.Error(), "download exceeds 1024 bytes") {
		t.Fatalf("err = %v", err)
	}
	if s := f.strays(); len(s) > 0 {
		t.Fatalf("left behind: %v", s)
	}
}

func TestInstallExtractBudget(t *testing.T) {
	old := MaxArchiveSize
	MaxArchiveSize = 4 << 10
	t.Cleanup(func() { MaxArchiveSize = old })
	big := strings.Repeat("0", 3<<10)
	for _, kind := range []string{"tgz", "zip"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			entries := append(validPlugin("demo"), file("a", big), file("b", big))
			var archive []byte
			if kind == "zip" {
				archive = zipped(t, entries)
			} else {
				archive = tgz(t, entries)
			}
			if len(archive) >= int(MaxArchiveSize) {
				t.Fatalf("archive is %d bytes; the test needs it under the limit", len(archive))
			}
			_, _, err := f.install("demo", "demo."+kind, archive)
			if err == nil || !strings.Contains(err.Error(), "archive expands beyond 4096 bytes") {
				t.Fatalf("err = %v", err)
			}
			if s := f.strays(); len(s) > 0 {
				t.Fatalf("left behind: %v", s)
			}
		})
	}
}

func TestBudget(t *testing.T) {
	b := &budget{left: 5}
	var out bytes.Buffer
	if err := b.copy(&out, strings.NewReader("abc")); err != nil || b.left != 2 {
		t.Fatalf("copy: %v left %d", err, b.left)
	}
	if err := b.copy(&out, strings.NewReader("de")); err != nil || b.left != 0 {
		t.Fatalf("copy to the limit: %v left %d", err, b.left)
	}
	if err := b.copy(&out, strings.NewReader("f")); err == nil {
		t.Fatal("copy past the limit succeeded")
	}
}

func TestInstallUnsafeEntries(t *testing.T) {
	cases := map[string][]entry{
		"dotdot":             {file("../evil", "x")},
		"nested dotdot":      {file("a/../../evil", "x")},
		"absolute":           {file("/tmp/hilo-evil", "x")},
		"backslash dotdot":   {file(`..\evil`, "x")},
		"nul":                {file("a\x00b", "x")},
		"absolute link":      {symlink("l", "/etc")},
		"link escape":        {symlink("l", "../outside")},
		"nested link escape": {dir("a/"), symlink("a/l", "../../outside")},
		"write through link": {dir("sub/"), symlink("l", "sub"), file("l/x", "x")},
		"dir through link":   {dir("sub/"), symlink("l", "sub"), dir("l/d/")},
		"file over link":     {file("target", "t"), symlink("l", "target"), file("l", "x")},
		"link over file":     {file("l", "x"), symlink("l", "target")},
		"duplicate file":     {file("x", "1"), file("x", "2")},
		"dangling link":      {symlink("l", "missing")},
		"chained link":       {symlink("a", "."), symlink("b", "a/..")},
		"chained mkdir":      {symlink("a", "."), symlink("b", "a/.."), symlink("c", "b/.."), dir("c/escaped/"), file("c/escaped/x", "x")},
		"chained file":       {symlink("a", "."), symlink("b", "a/.."), file("b/escaped-file", "x")},
		"hardlink":           {file("x", "1"), {name: "h", typ: tar.TypeLink, link: "x"}},
		"fifo":               {{name: "p", typ: tar.TypeFifo, mode: 0o644}},
	}
	for name, bad := range cases {
		for _, kind := range []string{"tgz", "zip"} {
			if kind == "tgz" && name == "nul" {
				continue
			}
			if kind == "zip" && (name == "hardlink" || name == "link over file" || name == "file over link" || name == "duplicate file") {
				continue
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				f := newFixture(t)
				entries := append(validPlugin("demo"), bad...)
				var archive []byte
				if kind == "zip" {
					archive = zipped(t, entries)
				} else {
					archive = tgz(t, entries)
				}
				dest, _, err := f.install("demo", "demo."+kind, archive)
				if err == nil {
					t.Fatalf("installed into %s", dest)
				}
				t.Log(err)
				if s := f.strays(); len(s) > 0 {
					t.Fatalf("err = %v; left behind: %v", err, s)
				}
				if _, err := os.Lstat(filepath.Join(f.base, "demo", sum(archive))); !os.IsNotExist(err) {
					t.Fatalf("dest exists: %v", err)
				}
			})
		}
	}
}

func TestInstallBadManifest(t *testing.T) {
	cases := map[string][]entry{
		"missing":  {exe("bin/run", "x")},
		"invalid":  {file("hilo-plugin.yaml", "apiVersion: hilo/v1\nname: demo\nkind: widget\n"), exe("bin/run", "x")},
		"unknown":  {file("hilo-plugin.yaml", manifestYAML("demo")+"extra: 1\n"), exe("bin/run", "x")},
		"mismatch": validPlugin("other"),
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			_, _, err := f.install("demo", "demo.tgz", tgz(t, entries))
			if err == nil {
				t.Fatal("installed")
			}
			if name == "mismatch" && !strings.Contains(err.Error(), `manifest names it "other"`) {
				t.Fatalf("err = %v", err)
			}
			if s := f.strays(); len(s) > 0 {
				t.Fatalf("left behind: %v", s)
			}
		})
	}
}

func TestInstallConcurrent(t *testing.T) {
	f := newFixture(t)
	archive := tgz(t, validPlugin("demo"))
	d := config.PluginDecl{Name: "demo", Source: f.source("demo.tgz", archive), SHA256: config.Checksum{"*": sum(archive)}}
	var wg sync.WaitGroup
	dests := make([]string, 8)
	errs := make([]error, 8)
	for i := range dests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dests[i], _, errs[i] = f.in.Install(context.Background(), d)
		}()
	}
	wg.Wait()
	for i := range dests {
		if errs[i] != nil || dests[i] != filepath.Join(f.base, "demo", sum(archive)) {
			t.Fatalf("install %d: %s %v", i, dests[i], errs[i])
		}
	}
	if s := f.strays(); len(s) > 0 {
		t.Fatalf("left behind: %v", s)
	}
}
