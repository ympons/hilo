package secrets

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ympons/hilo/internal/output"
)

type prefixScheme struct {
	name     string
	decrypts *atomic.Int32
}

func (s prefixScheme) Name() string { return s.name }

func (s prefixScheme) Decrypt(_ context.Context, ct []byte) ([]byte, error) {
	if s.decrypts != nil {
		s.decrypts.Add(1)
	}
	pt, ok := strings.CutPrefix(string(ct), s.name+":")
	if !ok {
		return nil, errors.New("not my ciphertext")
	}
	return []byte(pt), nil
}

func (s prefixScheme) Encrypt(_ context.Context, pt []byte) ([]byte, error) {
	return append([]byte(s.name+":"), pt...), nil
}

func newRegistry(t *testing.T, def string, schemes ...string) (*Registry, *output.Redactor, *atomic.Int32) {
	t.Helper()
	red := output.NewRedactor()
	r := NewRegistry(def, red)
	n := &atomic.Int32{}
	for _, name := range schemes {
		s := prefixScheme{name: name, decrypts: n}
		if err := r.Register(name, func(context.Context) (Scheme, error) { return s, nil }); err != nil {
			t.Fatal(err)
		}
	}
	return r, red, n
}

func tok(scheme, pt string) string {
	return Format(scheme, []byte(scheme+":"+pt))
}

func TestFormatAndFindTokens(t *testing.T) {
	if got := Format("KMS", []byte("abc")); got != "ENC[KMS,YWJj]" {
		t.Fatal(got)
	}
	s := "a: ENC[KMS,YWJj]\nb: >\n    ENC[PKCS7,YW\n    Jj]\nc: x ENC[YWJj] y ENC[T_1,YQ==]\nd: ENC[]\ne: ENC[KMS,not valid!]\n"
	got := FindTokens(s)
	type short struct {
		Scheme, Payload string
		Line            int
	}
	var shorts []short
	for _, tk := range got {
		shorts = append(shorts, short{tk.Scheme, tk.Payload, tk.Line})
		if !strings.HasPrefix(s[tk.Start:tk.End], "ENC[") || !strings.HasSuffix(s[tk.Start:tk.End], "]") {
			t.Fatalf("offsets %d:%d", tk.Start, tk.End)
		}
	}
	want := []short{{"KMS", "YWJj", 1}, {"PKCS7", "YW\n    Jj", 3}, {"", "YWJj", 5}, {"T_1", "YQ==", 5}}
	if !reflect.DeepEqual(shorts, want) {
		t.Fatalf("got %+v", shorts)
	}
	if len(FindTokens("no tokens")) != 0 {
		t.Fatal("none")
	}
}

func TestHasToken(t *testing.T) {
	for s, want := range map[string]bool{
		"ENC[KMS,abc]":    true,
		"x ENC[] y":       true,
		"ENC[abc":         false,
		"enc[KMS,abc]":    false,
		"ENC[KMS,a\nbc]":  false,
		"prefix ENC[x] s": true,
	} {
		if HasToken(s) != want {
			t.Errorf("%q: want %v", s, want)
		}
	}
}

func TestCiphertext(t *testing.T) {
	tests := []struct {
		payload string
		want    string
		err     bool
	}{
		{"YWJj", "abc", false},
		{"YWI=", "ab", false},
		{"YWI", "ab", false},
		{"Y W\n  I=", "ab", false},
		{"a", "", true},
		{"YW=I", "", true},
	}
	for _, tt := range tests {
		got, err := Token{Payload: tt.payload}.Ciphertext()
		if tt.err {
			if err == nil || !strings.Contains(err.Error(), "invalid base64 payload") {
				t.Errorf("%q: got %v", tt.payload, err)
			}
			continue
		}
		if err != nil || string(got) != tt.want {
			t.Errorf("%q: got %q %v", tt.payload, got, err)
		}
	}
}

func TestRegister(t *testing.T) {
	r := NewRegistry("", nil)
	f := func(context.Context) (Scheme, error) { return prefixScheme{name: "A"}, nil }
	if err := r.Register("A", f); err != nil {
		t.Fatal(err)
	}
	if err := r.Register("A", f); err == nil || !strings.Contains(err.Error(), "registered twice") {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "a-b", "a,b", "A B"} {
		if err := r.Register(bad, f); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := r.Register("B_2", f); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.Names(), []string{"A", "B_2"}) || !r.Known("A") || r.Known("C") {
		t.Fatal(r.Names())
	}
}

func TestSchemeResolution(t *testing.T) {
	calls := 0
	r := NewRegistry("", nil)
	r.Register("LAZY", func(context.Context) (Scheme, error) {
		calls++
		return nil, errors.New("no credentials")
	})
	if _, err := r.Scheme(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "no default scheme") {
		t.Fatal(err)
	}
	if _, err := r.Scheme(context.Background(), "NOPE"); err == nil || !strings.Contains(err.Error(), `unknown encryption scheme "NOPE"`) {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.Scheme(context.Background(), "LAZY"); err == nil || err.Error() != "scheme LAZY: no credentials" {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("factory called %d times", calls)
	}
}

func TestDecryptString(t *testing.T) {
	r, red, n := newRegistry(t, "A", "A", "B")
	ctx := context.Background()
	tests := []struct{ in, want string }{
		{"plain", "plain"},
		{tok("A", "secret-one"), "secret-one"},
		{"x " + tok("B", "two2") + " y " + tok("A", "secret-one") + "!", "x two2 y secret-one!"},
		{"ENC[" + base64.StdEncoding.EncodeToString([]byte("A:dflt")) + "]", "dflt"},
		{tok("A", "line\n"), "line"},
		{tok("A", "crlf\r\n"), "crlf"},
		{tok("A", "two\n\n"), "two\n"},
		{tok("A", "a") + "\n", "a"},
	}
	for _, tt := range tests {
		got, err := r.DecryptString(ctx, tt.in)
		if err != nil || got != tt.want {
			t.Errorf("%q: got %q %v want %q", tt.in, got, err, tt.want)
		}
	}
	before := n.Load()
	if _, err := r.DecryptString(ctx, tok("A", "secret-one")); err != nil {
		t.Fatal(err)
	}
	if n.Load() != before {
		t.Fatal("decryption must be cached")
	}
	wrapped := strings.Replace(tok("A", "secret-one"), "QT", "Q\n  T", 1)
	if got, err := r.DecryptString(ctx, "k: >\n"+wrapped); err != nil || n.Load() != before {
		t.Fatalf("whitespace in payload shares the cache entry: %q %v", got, err)
	}
	if got := red.Redact("leak secret-one and two2"); got != "leak [REDACTED] and [REDACTED]" {
		t.Fatal(got)
	}
}

func TestDecryptErrors(t *testing.T) {
	r, _, _ := newRegistry(t, "", "A")
	ctx := context.Background()
	if _, err := r.DecryptString(ctx, "ENC[YWJj]"); err == nil || !strings.Contains(err.Error(), "no default scheme") {
		t.Fatal(err)
	}
	if _, err := r.DecryptString(ctx, "ENC[X,YWJj]"); err == nil || !strings.Contains(err.Error(), `unknown encryption scheme "X"`) {
		t.Fatal(err)
	}
	if _, err := r.DecryptString(ctx, "ENC[A,YWJj]"); err == nil || err.Error() != "decrypt with A: not my ciphertext" {
		t.Fatal(err)
	}
	if _, err := r.DecryptString(ctx, "ENC[A,a]"); err == nil || !strings.Contains(err.Error(), "invalid base64") {
		t.Fatal(err)
	}
	if _, err := r.DecryptString(ctx, Format("A", append([]byte("A:"), 0xff, 0xfe))); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
		t.Fatal(err)
	}
}

func TestDecryptConcurrentOnce(t *testing.T) {
	r, _, n := newRegistry(t, "A", "A")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := r.DecryptString(context.Background(), tok("A", "shared")); err != nil || got != "shared" {
				t.Error(got, err)
			}
		}()
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("%d decryptions", n.Load())
	}
}

func TestEncrypt(t *testing.T) {
	r, _, _ := newRegistry(t, "A", "A", "B")
	ctx := context.Background()
	got, err := r.Encrypt(ctx, "", []byte("pt"))
	if err != nil || got != tok("A", "pt") {
		t.Fatal(got, err)
	}
	got, err = r.Encrypt(ctx, "B", []byte("pt"))
	if err != nil || got != tok("B", "pt") {
		t.Fatal(got, err)
	}
	if _, err := r.Encrypt(ctx, "C", []byte("pt")); err == nil {
		t.Fatal("unknown scheme")
	}
	r.Register("EMPTY", func(context.Context) (Scheme, error) { return emptyScheme{}, nil })
	if _, err := r.Encrypt(ctx, "EMPTY", []byte("pt")); err == nil || !strings.Contains(err.Error(), "no ciphertext") {
		t.Fatal(err)
	}
	r.Register("BAD", func(context.Context) (Scheme, error) { return failingScheme{}, nil })
	if _, err := r.Encrypt(ctx, "BAD", []byte("pt")); err == nil || err.Error() != "encrypt with BAD: refused" {
		t.Fatal(err)
	}
}

type emptyScheme struct{ failingScheme }

func (emptyScheme) Encrypt(context.Context, []byte) ([]byte, error) { return nil, nil }

type failingScheme struct{}

func (failingScheme) Name() string { return "BAD" }
func (failingScheme) Decrypt(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("refused")
}
func (failingScheme) Encrypt(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("refused")
}

func TestChomp(t *testing.T) {
	for in, want := range map[string]string{"": "", "a": "a", "a\n": "a", "a\r\n": "a", "a\r": "a", "a\n\n": "a\n", "\n": ""} {
		if got := Chomp(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestWrap(t *testing.T) {
	tests := []struct {
		tok           string
		width, indent int
		want          string
	}{
		{"ENC[A,abcdef]", 0, 4, "ENC[A,abcdef]"},
		{"ENC[A,abcdef]", 20, 4, "ENC[A,abcdef]"},
		{"ENC[A,abcdef]", 13, 4, "ENC[A,abcdef]"},
		{"ENC[A,abcdef]", 5, 2, "ENC[A,\n  abcde\n  f]"},
		{"ENC[A,abcdef]", 4, 0, "ENC[A,\nabcd\nef]"},
		{"ENC[LONGNAME,abcdef]", 5, 2, "ENC[LONGNAME,\n  abcde\n  f]"},
		{"ENC[abcdef]", 2, 0, "ENC[\nab\ncd\nef\n]"},
	}
	for _, tt := range tests {
		got := Wrap(tt.tok, tt.width, tt.indent)
		if got != tt.want {
			t.Errorf("Wrap(%q, %d, %d) = %q want %q", tt.tok, tt.width, tt.indent, got, tt.want)
		}
		joined := strings.ReplaceAll(strings.ReplaceAll(got, "\n", ""), " ", "")
		if joined != tt.tok {
			t.Errorf("wrapped token loses content: %q", joined)
		}
	}
}

func TestRewrap(t *testing.T) {
	if got := rewrap("ENC[B,xyz]", "ENC[A,abc]"); got != "ENC[B,xyz]" {
		t.Fatal(got)
	}
	old := "ENC[A,abcd\n      efgh]"
	got := rewrap("ENC[B,0123456789]", old)
	if got != "ENC[B,0123\n      456789]" {
		t.Fatalf("%q", got)
	}
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRotate(t *testing.T) {
	r, _, _ := newRegistry(t, "A", "A", "B")
	ctx := context.Background()
	dir := t.TempDir()
	long := "a-much-longer-secret-value-that-wraps"
	wrapped := Wrap(tok("A", long), 20, 4)
	body := "# keep me\none: " + tok("A", "s1") + "  # trailing\nblock: >\n    " + wrapped + "\nplain: value\nmixed: pre " + tok("B", "s2") + " post\n"
	f := writeFile(t, dir, "data.yaml", body)
	untouched := writeFile(t, dir, "plain.yaml", "a: 1\n")

	n, err := r.Rotate(ctx, []string{f, untouched}, "B", true)
	if err != nil || n != 3 {
		t.Fatalf("dry run: %d %v", n, err)
	}
	if b, _ := os.ReadFile(f); string(b) != body {
		t.Fatal("dry run must not write")
	}

	n, err = r.Rotate(ctx, []string{f, untouched}, "B", false)
	if err != nil || n != 3 {
		t.Fatalf("rotate: %d %v", n, err)
	}
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	want := "# keep me\none: " + tok("B", "s1") + "  # trailing\nblock: >\n    " + Wrap(tok("B", long), 20, 4) + "\nplain: value\nmixed: pre " + tok("B", "s2") + " post\n"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	for _, line := range strings.Split(got, "\n")[3:5] {
		if len(strings.TrimLeft(line, " ")) > 20 {
			t.Fatalf("line wider than the original: %q", line)
		}
	}
	info, _ := os.Stat(f)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", info.Mode())
	}
	if _, err := os.Stat(f + ".hilo-tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("temporary file left behind")
	}
	for _, tk := range FindTokens(got) {
		if tk.Scheme != "B" {
			t.Fatalf("token not rotated: %s", got[tk.Start:tk.End])
		}
	}
	if v, err := r.DecryptString(ctx, strings.Join(strings.Fields(Wrap(tok("B", long), 20, 4)), "")); err != nil || v != long {
		t.Fatal(v, err)
	}
}

func TestRotateStopsOnError(t *testing.T) {
	r, _, _ := newRegistry(t, "A", "A")
	dir := t.TempDir()
	body := "a: " + tok("A", "ok") + "\nb: ENC[A,YWJj]\n"
	f := writeFile(t, dir, "x.yaml", body)
	_, err := r.Rotate(context.Background(), []string{f}, "A", false)
	if err == nil || !strings.Contains(err.Error(), f+":2:") {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != body {
		t.Fatal("file changed on error")
	}
}

func TestVerify(t *testing.T) {
	r, _, n := newRegistry(t, "A", "A")
	dir := t.TempDir()
	f := writeFile(t, dir, "x.yaml", fmt.Sprintf("a: %s\nb: ENC[Z,YWJj]\nc: ENC[A,a]\nd: ENC[A,YWJj]\ne: %s\n", tok("A", "fine"), "ENC["+base64.StdEncoding.EncodeToString([]byte("A:dflt"))+"]"))
	fs, count, err := r.Verify(context.Background(), []string{f}, false)
	if err != nil || count != 5 {
		t.Fatal(count, err)
	}
	want := []Finding{
		{f, 2, `unknown scheme "Z"`},
		{f, 3, "invalid base64 payload: illegal base64 data at input byte 0"},
		{f, 4, "decrypt with A: not my ciphertext"},
	}
	if !reflect.DeepEqual(fs, want) {
		t.Fatalf("got %+v", fs)
	}
	before := n.Load()
	fs, count, err = r.Verify(context.Background(), []string{f}, true)
	if err != nil || count != 5 || len(fs) != 2 || n.Load() != before {
		t.Fatalf("offline: %v %d %v", fs, count, err)
	}
	if _, _, err := r.Verify(context.Background(), []string{filepath.Join(dir, "missing")}, true); err == nil {
		t.Fatal("missing file")
	}
}

func TestDataFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "b.yaml", "")
	writeFile(t, dir, "a/c.yml", "")
	writeFile(t, dir, "a/d.json", "")
	writeFile(t, dir, ".hidden/e.yaml", "")
	writeFile(t, dir, "a/.git/f.yaml", "")
	single := writeFile(t, t.TempDir(), "single.txt", "")
	got, err := DataFiles([]string{dir, single})
	if err != nil {
		t.Fatal(err)
	}
	var rel []string
	for _, p := range got {
		if p == single {
			rel = append(rel, "single")
			continue
		}
		r, _ := filepath.Rel(dir, p)
		rel = append(rel, filepath.ToSlash(r))
	}
	if strings.Join(rel, ",") != "a/c.yml,b.yaml,single" && strings.Join(rel, ",") != "single,a/c.yml,b.yaml" {
		t.Fatal(rel)
	}
	if _, err := DataFiles([]string{filepath.Join(dir, "missing")}); err == nil {
		t.Fatal("missing path")
	}
	hidden, err := DataFiles([]string{filepath.Join(dir, ".hidden")})
	if err != nil || len(hidden) != 1 {
		t.Fatalf("an explicit hidden root is walked: %v %v", hidden, err)
	}
}
