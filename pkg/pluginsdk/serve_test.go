package pluginsdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type handler struct {
	decrypt func(scheme string, ct []byte) ([]byte, error)
	encrypt func(scheme string, pt []byte) ([]byte, error)
}

func (h handler) Decrypt(_ context.Context, scheme string, ct []byte) ([]byte, error) {
	return h.decrypt(scheme, ct)
}

func (h handler) Encrypt(_ context.Context, scheme string, pt []byte) ([]byte, error) {
	return h.encrypt(scheme, pt)
}

var echo = handler{
	decrypt: func(s string, ct []byte) ([]byte, error) { return append([]byte(s+":"), ct...), nil },
	encrypt: func(s string, pt []byte) ([]byte, error) { return append([]byte(s+"!"), pt...), nil },
}

func lines(vs ...any) string {
	var b strings.Builder
	for _, v := range vs {
		switch v := v.(type) {
		case string:
			b.WriteString(v)
		default:
			j, _ := json.Marshal(v)
			b.Write(j)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

var hello = Hello{Type: "hello", Protocol: Protocol, Hilo: "test"}

func serve(t *testing.T, in string, h SecretsHandler) (Hello, map[string]Response, []Response) {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(context.Background(), strings.NewReader(in), &out, []string{"A", "B"}, []string{OpDecrypt, OpEncrypt}, h); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	sc := bufio.NewScanner(&out)
	if !sc.Scan() {
		t.Fatal("no hello")
	}
	var got Hello
	if err := json.Unmarshal(sc.Bytes(), &got); err != nil {
		t.Fatalf("hello: %v", err)
	}
	byID := map[string]Response{}
	var all []Response
	for sc.Scan() {
		var r Response
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("response %q: %v", sc.Text(), err)
		}
		byID[r.ID] = r
		all = append(all, r)
	}
	return got, byID, all
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestServeHandshake(t *testing.T) {
	got, _, all := serve(t, lines(hello), echo)
	if got.Type != "hello" || got.Protocol != Protocol {
		t.Fatalf("hello = %+v", got)
	}
	if strings.Join(got.Schemes, ",") != "A,B" || strings.Join(got.Ops, ",") != "decrypt,encrypt" {
		t.Fatalf("hello = %+v", got)
	}
	if len(all) != 0 {
		t.Fatalf("responses = %+v", all)
	}
}

func TestServeHandshakeErrors(t *testing.T) {
	cases := map[string]struct {
		in   string
		want string
	}{
		"eof":       {"", "read hello"},
		"no-eol":    {`{"type":"hello","protocol":1}`, "read hello"},
		"not json":  {"hi\n", "expected hello"},
		"wrong typ": {lines(Request{ID: "1", Op: OpDecrypt}), "expected hello"},
		"protocol":  {lines(Hello{Type: "hello", Protocol: 2}), "hilo speaks plugin protocol 2, this plugin speaks 1"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			err := Serve(context.Background(), strings.NewReader(tc.in), &out, []string{"A"}, nil, echo)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Fatalf("wrote %q before a valid hello", out.String())
			}
		})
	}
}

func TestServeRequests(t *testing.T) {
	h := handler{
		decrypt: func(s string, ct []byte) ([]byte, error) {
			switch string(ct) {
			case "deny":
				return nil, &Error{Code: CodeDenied, Message: "no"}
			case "boom":
				return nil, errors.New("kaput")
			}
			return echo.decrypt(s, ct)
		},
		encrypt: func(s string, pt []byte) ([]byte, error) {
			if string(pt) == "wrapped" {
				return nil, errors.Join(errors.New("ctx"), &Error{Code: CodeUnavailable, Message: "later"})
			}
			return echo.encrypt(s, pt)
		},
	}
	in := lines(hello,
		Request{ID: "1", Op: OpDecrypt, Scheme: "A", Ciphertext: b64("x\ny")},
		Request{ID: "2", Op: OpEncrypt, Scheme: "B", Plaintext: "héllo"},
		Request{ID: "3", Op: OpDecrypt, Scheme: "C", Ciphertext: b64("x")},
		Request{ID: "4", Op: OpDecrypt, Scheme: "A", Ciphertext: "%%%"},
		Request{ID: "5", Op: "rotate", Scheme: "A"},
		Request{ID: "6", Op: OpDecrypt, Scheme: "A", Ciphertext: b64("deny")},
		Request{ID: "7", Op: OpDecrypt, Scheme: "A", Ciphertext: b64("boom")},
		Request{ID: "8", Op: OpEncrypt, Scheme: "A", Plaintext: "wrapped"},
		Request{ID: "9", Op: OpDecrypt, Scheme: "A", Ciphertext: ""},
		"{not json",
	)
	_, res, all := serve(t, in, h)
	if len(all) != 10 {
		t.Fatalf("got %d responses: %+v", len(all), all)
	}
	if p := res["1"].Plaintext; p == nil || *p != "A:x\ny" || res["1"].Error != nil {
		t.Fatalf("1 = %+v", res["1"])
	}
	if c := res["2"].Ciphertext; c == nil || *c != b64("B!héllo") {
		t.Fatalf("2 = %+v", res["2"])
	}
	if p := res["9"].Plaintext; p == nil || *p != "A:" {
		t.Fatalf("9 = %+v", res["9"])
	}
	errs := map[string]Error{
		"3": {CodeInvalid, `unknown scheme "C"`},
		"4": {CodeInvalid, "ciphertext is not base64"},
		"5": {CodeInvalid, `unknown op "rotate"`},
		"6": {CodeDenied, "no"},
		"7": {CodeInternal, "kaput"},
		"8": {CodeUnavailable, "later"},
		"":  {CodeInvalid, "malformed request"},
	}
	for id, want := range errs {
		r := res[id]
		if r.Error == nil || *r.Error != want || r.Plaintext != nil || r.Ciphertext != nil {
			t.Errorf("%q = %+v, want error %+v", id, r, want)
		}
	}
}

func TestServeConcurrent(t *testing.T) {
	second := make(chan struct{})
	h := handler{decrypt: func(s string, ct []byte) ([]byte, error) {
		switch string(ct) {
		case "first":
			select {
			case <-second:
			case <-time.After(10 * time.Second):
				return nil, errors.New("requests were handled one at a time")
			}
		case "second":
			close(second)
		}
		return ct, nil
	}}
	in := lines(hello,
		Request{ID: "a", Op: OpDecrypt, Scheme: "A", Ciphertext: b64("first")},
		Request{ID: "b", Op: OpDecrypt, Scheme: "A", Ciphertext: b64("second")},
	)
	_, res, all := serve(t, in, h)
	a, b := res["a"], res["b"]
	if len(all) != 2 || a.Error != nil || a.Plaintext == nil || *a.Plaintext != "first" ||
		b.Error != nil || b.Plaintext == nil || *b.Plaintext != "second" {
		t.Fatalf("responses = %+v", all)
	}
}

func TestServeManyConcurrent(t *testing.T) {
	var reqs []any
	reqs = append(reqs, hello)
	for i := range 200 {
		id := string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		reqs = append(reqs, Request{ID: id, Op: OpDecrypt, Scheme: "B", Ciphertext: b64(id)})
	}
	_, res, all := serve(t, lines(reqs...), echo)
	if len(all) != 200 {
		t.Fatalf("got %d responses", len(all))
	}
	for id, r := range res {
		if r.Plaintext == nil || *r.Plaintext != "B:"+id {
			t.Fatalf("%s = %+v", id, r)
		}
	}
}

type errReader struct{ r io.Reader }

func (e errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, errors.New("broken pipe")
	}
	return n, err
}

func TestServeReadError(t *testing.T) {
	var out bytes.Buffer
	err := Serve(context.Background(), errReader{strings.NewReader(lines(hello))}, &out, []string{"A"}, nil, echo)
	if err == nil || err.Error() != "broken pipe" {
		t.Fatalf("err = %v", err)
	}
}

func TestServeWritesWholeLines(t *testing.T) {
	pr, pw := io.Pipe()
	var mu sync.Mutex
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- Serve(context.Background(), pr, writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			if len(p) == 0 || p[len(p)-1] != '\n' {
				t.Errorf("partial line %q", p)
			}
			return out.Write(p)
		}), []string{"A"}, []string{OpDecrypt}, echo)
	}()
	io.WriteString(pw, lines(hello))
	for range 50 {
		io.WriteString(pw, lines(Request{ID: "1", Op: OpDecrypt, Scheme: "A", Ciphertext: b64(strings.Repeat("z", 4096))}))
	}
	pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "\n"); n != 51 {
		t.Fatalf("got %d lines", n)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestReadEvent(t *testing.T) {
	ev := Event{Protocol: Protocol, Event: EventPostDeploy, DryRun: true, Status: "failed", Error: "x",
		Release: Release{Name: "web", Namespace: "ns", Chart: "web-stg", Version: "1.0.0", AppVersion: "2"},
		Target:  map[string]string{"name": "stg"}}
	b, _ := json.Marshal(ev)
	got, err := ReadEvent(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if got.Event != ev.Event || got.Release != ev.Release || got.Target["name"] != "stg" || !got.DryRun || got.Status != "failed" || got.Error != "x" {
		t.Fatalf("got %+v", got)
	}
	if _, err := ReadEvent(strings.NewReader(`{"protocol":2,"event":"pre-deploy"}`)); err == nil || !strings.Contains(err.Error(), "protocol 2") {
		t.Fatalf("protocol mismatch: %v", err)
	}
	if _, err := ReadEvent(strings.NewReader(`{`)); err == nil {
		t.Fatal("want decode error")
	}
	if _, err := ReadEvent(strings.NewReader(``)); err == nil {
		t.Fatal("want error on empty input")
	}
}

func TestReadEnv(t *testing.T) {
	t.Setenv(EnvBin, "/bin/hilo")
	t.Setenv(EnvConfig, "/repo/hilo.yaml")
	t.Setenv(EnvRoot, "/repo")
	t.Setenv(EnvProtocol, "1")
	t.Setenv(EnvLogLevel, "debug")
	t.Setenv(EnvTarget, `{"name":"stg","vars":{"region":"us-east-1"}}`)
	e, err := ReadEnv()
	if err != nil {
		t.Fatal(err)
	}
	if e.Bin != "/bin/hilo" || e.Config != "/repo/hilo.yaml" || e.Root != "/repo" || e.Protocol != 1 || e.LogLevel != "debug" {
		t.Fatalf("env = %+v", e)
	}
	if e.Target["name"] != "stg" || e.Target["vars"].(map[string]any)["region"] != "us-east-1" {
		t.Fatalf("target = %+v", e.Target)
	}

	t.Setenv(EnvTarget, "")
	t.Setenv(EnvProtocol, "")
	e, err = ReadEnv()
	if err != nil || e.Target != nil || e.Protocol != 0 {
		t.Fatalf("empty: %+v, %v", e, err)
	}

	t.Setenv(EnvProtocol, "one")
	if _, err := ReadEnv(); err == nil || !strings.Contains(err.Error(), EnvProtocol) {
		t.Fatalf("bad protocol: %v", err)
	}
	t.Setenv(EnvProtocol, "1")
	t.Setenv(EnvTarget, "{")
	if _, err := ReadEnv(); err == nil || !strings.Contains(err.Error(), EnvTarget) {
		t.Fatalf("bad target: %v", err)
	}
}

func TestErrorString(t *testing.T) {
	if s := (&Error{Code: CodeDenied, Message: "nope"}).Error(); s != "denied: nope" {
		t.Fatal(s)
	}
}
