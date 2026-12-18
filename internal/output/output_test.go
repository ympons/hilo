package output

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func TestExitCode(t *testing.T) {
	base := errors.New("boom")
	tests := []struct {
		err  error
		want int
	}{
		{nil, ExitOK},
		{base, ExitFailure},
		{UsageError("bad %s", "flag"), ExitUsage},
		{AsUsage(base), ExitUsage},
		{fmt.Errorf("wrapped: %w", AsUsage(base)), ExitUsage},
		{PartialError("2 of 3 failed"), ExitPartial},
		{Silent(7), 7},
		{fmt.Errorf("x: %w", Silent(4)), 4},
	}
	for _, tt := range tests {
		if got := ExitCode(tt.err); got != tt.want {
			t.Errorf("%v: got %d want %d", tt.err, got, tt.want)
		}
	}
	if AsUsage(nil) != nil {
		t.Fatal("AsUsage(nil) must be nil")
	}
	if !errors.Is(AsUsage(base), base) {
		t.Fatal("AsUsage must wrap")
	}
	if UsageError("bad %s", "flag").Error() != "bad flag" {
		t.Fatal("message")
	}
	if !IsSilent(fmt.Errorf("x: %w", Silent(1))) || IsSilent(base) {
		t.Fatal("IsSilent")
	}
	if Silent(3).Error() != "exit status 3" {
		t.Fatal(Silent(3).Error())
	}
}

func TestValidateFormat(t *testing.T) {
	for _, f := range []string{"text", "json", "yaml"} {
		if err := ValidateFormat(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	err := ValidateFormat("xml")
	if ExitCode(err) != ExitUsage || !strings.Contains(err.Error(), `"xml"`) {
		t.Fatalf("got %v", err)
	}
}

func TestWrite(t *testing.T) {
	v := map[string]any{"b": "<&>", "a": 1}
	tests := []struct {
		format string
		text   func(io.Writer) error
		want   string
	}{
		{FormatJSON, nil, "{\n  \"a\": 1,\n  \"b\": \"<&>\"\n}\n"},
		{FormatYAML, nil, "a: 1\nb: <&>\n"},
		{FormatText, nil, "a: 1\nb: <&>\n"},
		{"", func(w io.Writer) error { _, err := io.WriteString(w, "custom\n"); return err }, "custom\n"},
	}
	for _, tt := range tests {
		var b bytes.Buffer
		if err := Write(&b, tt.format, v, tt.text); err != nil {
			t.Fatal(err)
		}
		if b.String() != tt.want {
			t.Errorf("%q: got %q want %q", tt.format, b.String(), tt.want)
		}
	}
	if err := Write(io.Discard, "xml", v, nil); err == nil {
		t.Fatal("unknown format accepted")
	}
}

func TestParseLevel(t *testing.T) {
	tests := map[string]slog.Level{
		"": slog.LevelInfo, "info": slog.LevelInfo, " DEBUG ": slog.LevelDebug,
		"warn": slog.LevelWarn, "warning": slog.LevelWarn, "error": slog.LevelError,
	}
	for in, want := range tests {
		got, err := ParseLevel(in)
		if err != nil || got != want {
			t.Errorf("%q: got %v %v", in, got, err)
		}
	}
	if _, err := ParseLevel("loud"); err == nil {
		t.Fatal("unknown level accepted")
	}
}

func TestTextLogger(t *testing.T) {
	var b bytes.Buffer
	l, err := NewLogger(&b, LogOptions{Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	l.Debug("d", "k", "v")
	l.Info("hello", "n", 3, "s", "two words", "e", "", "q", `a"b`)
	l.Warn("careful")
	l.Error("bad", "err", errors.New("x=y"))
	l.With("unit", "web").Info("scoped", slog.Attr{})
	l.WithGroup("g").Info("grouped", "k", "v")
	want := `debug: d k=v
hello n=3 s="two words" e="" q="a\"b"
warning: careful
error: bad err="x=y"
scoped unit=web
grouped g.k=v
`
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
}

func TestLoggerLevelFilter(t *testing.T) {
	var b bytes.Buffer
	l, err := NewLogger(&b, LogOptions{Level: "warn"})
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hidden")
	l.Warn("shown")
	if b.String() != "warning: shown\n" {
		t.Fatalf("got %q", b.String())
	}
}

func TestJSONLogger(t *testing.T) {
	var b bytes.Buffer
	l, err := NewLogger(&b, LogOptions{Format: "JSON"})
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hi", "k", "v")
	if !strings.Contains(b.String(), `"msg":"hi"`) || !strings.Contains(b.String(), `"k":"v"`) {
		t.Fatalf("got %s", b.String())
	}
	if _, err := NewLogger(&b, LogOptions{Format: "xml"}); err == nil {
		t.Fatal("unknown format accepted")
	}
	if _, err := NewLogger(&b, LogOptions{Level: "x"}); err == nil {
		t.Fatal("unknown level accepted")
	}
}

func TestNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	if !NoColor() {
		t.Fatal("NO_COLOR set but empty must count")
	}
}

func TestRedactor(t *testing.T) {
	r := NewRedactor()
	if got := r.Redact("nothing yet"); got != "nothing yet" {
		t.Fatal(got)
	}
	r.Add("abc")
	r.Add("hunter2")
	r.Add("  padded-secret \n")
	r.Add("line-one\nline-two\n")
	r.Add("hunter2-long")
	tests := map[string]string{
		"pw=hunter2!":                 "pw=[REDACTED]!",
		"abc stays":                   "abc stays",
		"x padded-secret y":           "x [REDACTED] y",
		"got line-two only":           "got [REDACTED] only",
		"line-one\nline-two\n":        "[REDACTED]",
		"hunter2-long and hunter2":    "[REDACTED] and [REDACTED]",
		"hunter2hunter2":              "[REDACTED][REDACTED]",
		"no secrets here at all, ok!": "no secrets here at all, ok!",
	}
	for in, want := range tests {
		if got := r.Redact(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestRedactorEscapedForms(t *testing.T) {
	secret := "p@ss\"w\\ord\t<x>"
	r := NewRedactor()
	r.Add(secret)
	var text, js bytes.Buffer
	tl, _ := NewLogger(r.Writer(&text), LogOptions{})
	jl, _ := NewLogger(r.Writer(&js), LogOptions{Format: "json"})
	tl.Info("m", "v", secret)
	jl.Info("m", "v", secret)
	tl.Error("failed: " + fmt.Sprintf("%q", secret))
	for _, out := range []string{text.String(), js.String()} {
		if strings.Contains(out, "ss") || !strings.Contains(out, Mask) {
			t.Errorf("leaked: %s", out)
		}
	}
}

func TestRedactorNil(t *testing.T) {
	var r *Redactor
	r.Add("secret")
	if r.Redact("secret") != "secret" {
		t.Fatal("nil redactor must pass through")
	}
}

func TestRedactorConcurrent(t *testing.T) {
	r := NewRedactor()
	var wg sync.WaitGroup
	var b bytes.Buffer
	w := r.Writer(&b)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := fmt.Sprintf("secret-%02d", i)
			r.Add(s)
			fmt.Fprintf(w, "%s\n", s)
		}(i)
	}
	wg.Wait()
	if strings.Contains(b.String(), "secret-") {
		t.Fatalf("leaked: %s", b.String())
	}
	if n := strings.Count(b.String(), Mask); n != 20 {
		t.Fatalf("%d masks", n)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestRedactingWriterError(t *testing.T) {
	if _, err := NewRedactor().Writer(failWriter{}).Write([]byte("x")); err == nil {
		t.Fatal("want error")
	}
}
