package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

const fakeMode = "HILO_FAKE_PLUGIN"

func TestMain(m *testing.M) {
	if mode, ok := os.LookupEnv(fakeMode); ok && mode != "" {
		os.Exit(fake(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fake(mode string, args []string) int {
	if f := os.Getenv("HILO_FAKE_STARTS"); f != "" {
		fh, err := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintln(fh, os.Getpid())
			fh.Close()
		}
	}
	if s := os.Getenv("HILO_FAKE_STDERR"); s != "" {
		fmt.Fprint(os.Stderr, s)
	}
	switch mode {
	case "sdk":
		schemes := strings.Fields(os.Getenv("HILO_FAKE_SCHEMES"))
		if len(schemes) == 0 {
			schemes = []string{"T"}
		}
		if err := pluginsdk.ServeSecrets(context.Background(), schemes, sdkHandler{}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if code := os.Getenv("HILO_FAKE_EXIT"); code != "" {
			var n int
			fmt.Sscan(code, &n)
			return n
		}
		return 0
	case "raw":
		return rawSecrets()
	case "hello":
		in := bufio.NewReader(os.Stdin)
		if _, err := in.ReadBytes('\n'); err != nil {
			return 1
		}
		os.Stdout.WriteString(os.Getenv("HILO_FAKE_HELLO") + "\n")
		io.Copy(io.Discard, in)
		return 0
	case "orphan":
		child := exec.Command("sleep", "30")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		os.WriteFile(os.Getenv("HILO_FAKE_CHILD"), []byte(fmt.Sprint(child.Process.Pid)), 0o644)
		pluginsdk.ServeSecrets(context.Background(), []string{"T"}, sdkHandler{})
		return 0
	case "silent":
		time.Sleep(time.Hour)
		return 0
	case "stubborn":
		signal.Ignore(syscall.SIGTERM)
		in := bufio.NewReader(os.Stdin)
		in.ReadBytes('\n')
		os.Stdout.WriteString(`{"type":"hello","protocol":1,"schemes":["T"]}` + "\n")
		io.Copy(io.Discard, in)
		time.Sleep(time.Hour)
		return 0
	case "hook":
		return hook(args)
	case "command":
		fmt.Printf("args=%q\n", args)
		in, _ := io.ReadAll(os.Stdin)
		fmt.Printf("stdin=%q\n", in)
		fmt.Fprintln(os.Stderr, "to stderr")
		switch code := os.Getenv("HILO_FAKE_EXIT"); code {
		case "":
			return 0
		case "kill":
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			time.Sleep(time.Hour)
			return 0
		default:
			var n int
			fmt.Sscan(code, &n)
			return n
		}
	}
	fmt.Fprintln(os.Stderr, "unknown mode", mode)
	return 2
}

type sdkHandler struct{}

func (sdkHandler) Decrypt(_ context.Context, scheme string, ct []byte) ([]byte, error) {
	s := string(ct)
	if d, ok := strings.CutPrefix(s, "sleep:"); ok {
		ms, rest, _ := strings.Cut(d, ":")
		dur, _ := time.ParseDuration(ms)
		time.Sleep(dur)
		s = rest
	}
	if s == "deny" {
		return nil, &pluginsdk.Error{Code: pluginsdk.CodeDenied, Message: "not allowed"}
	}
	return []byte(scheme + ":" + s), nil
}

func (sdkHandler) Encrypt(_ context.Context, scheme string, pt []byte) ([]byte, error) {
	return append([]byte("enc-"+scheme+":"), pt...), nil
}

func rawSecrets() int {
	in := bufio.NewReader(os.Stdin)
	if _, err := in.ReadBytes('\n'); err != nil {
		return 1
	}
	var mu sync.Mutex
	write := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		os.Stdout.WriteString(s + "\n")
	}
	ops := `,"ops":["decrypt","encrypt"]`
	if os.Getenv("HILO_FAKE_OPS") == "none" {
		ops = ""
	}
	write(`{"type":"hello","protocol":1,"schemes":["T"]` + ops + `}`)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return 0
		}
		var req pluginsdk.Request
		if err := json.Unmarshal(line, &req); err != nil {
			return 1
		}
		id, _ := json.Marshal(req.ID)
		arg := req.Plaintext
		if req.Op == pluginsdk.OpDecrypt {
			b, _ := base64.StdEncoding.DecodeString(req.Ciphertext)
			arg = string(b)
		}
		switch {
		case arg == "noplain", arg == "noct":
			write(`{"id":` + string(id) + `}`)
		case arg == "badb64":
			write(`{"id":` + string(id) + `,"ciphertext":"%%%"}`)
		case arg == "junk":
			write("this is not json")
			write("")
			write(`{"id":"nope","plaintext":"stray"}`)
			write(`{"id":` + string(id) + `,"plaintext":"ok"}`)
		case arg == "dup":
			write(`{"id":` + string(id) + `,"plaintext":"first"}`)
			write(`{"id":` + string(id) + `,"plaintext":"second"}`)
		case arg == "crash":
			os.Exit(3)
		case arg == "hang":
		case strings.HasPrefix(arg, "error:"):
			write(`{"id":` + string(id) + `,"error":{"code":"` + strings.TrimPrefix(arg, "error:") + `","message":"m"}}`)
		case strings.HasPrefix(arg, "slow:"):
			wg.Add(1)
			go func() {
				defer wg.Done()
				d, _ := time.ParseDuration(strings.TrimPrefix(arg, "slow:"))
				time.Sleep(d)
				write(`{"id":` + string(id) + `,"plaintext":"slow"}`)
			}()
		default:
			write(`{"id":` + string(id) + `,"plaintext":"raw:` + arg + `"}`)
		}
	}
}

func hook(args []string) int {
	if len(args) != 1 {
		return 2
	}
	event := args[0]
	if os.Getenv("HILO_FAKE_FAIL") == event {
		fmt.Fprintln(os.Stderr, "failing with secret s3cr3t-value")
		return 1
	}
	if os.Getenv("HILO_FAKE_SLEEP") != "" {
		time.Sleep(time.Hour)
	}
	env, err := pluginsdk.ReadEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if event == pluginsdk.EventPostRender {
		in, _ := io.ReadAll(os.Stdin)
		os.Stdout.Write(in)
		fmt.Printf("---\nadded-for: %v\n", env.Target["name"])
		fmt.Fprintln(os.Stderr, "rendered with s3cr3t-value")
		return 0
	}
	ev, err := pluginsdk.ReadEvent(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("got %s %s/%s dry=%v status=%s\n", ev.Event, ev.Release.Namespace, ev.Release.Name, ev.DryRun, ev.Status)
	fmt.Fprint(os.Stderr, "no newline at the end")
	return 0
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t      *testing.T
	log    *slog.Logger
	logs   *syncBuffer
	redact *output.Redactor
	env    Env
}

func newHarness(t *testing.T) *harness {
	logs := &syncBuffer{}
	r := output.NewRedactor()
	r.Add("s3cr3t-value")
	return &harness{
		t:      t,
		logs:   logs,
		log:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		redact: r,
		env:    Env{Getenv: os.LookupEnv, Bin: "/bin/hilo", Root: t.TempDir(), LogLevel: "debug"},
	}
}

func fakePlugin(t *testing.T, mode, kind string, schemes ...string) *Plugin {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeMode, mode)
	m := pluginsdk.Manifest{Name: "fake", Kind: kind, Schemes: schemes, Env: []string{"HILO_FAKE_*"}}
	if kind == pluginsdk.KindHook {
		m.Events = []string{pluginsdk.EventPostRender, pluginsdk.EventPreDeploy, pluginsdk.EventPostDeploy}
	}
	return &Plugin{Decl: config.PluginDecl{Name: "fake"}, Manifest: m, Dir: filepath.Dir(exe), Exec: exe}
}

func setTimeouts(t *testing.T, request, grace time.Duration) {
	oldR, oldG := RequestTimeout, GracePeriod
	RequestTimeout, GracePeriod = request, grace
	t.Cleanup(func() { RequestTimeout, GracePeriod = oldR, oldG })
}

func (h *harness) start(p *Plugin) *Session {
	h.t.Helper()
	s, err := p.Start(context.Background(), h.env, h.log, h.redact)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { s.Close() })
	return s
}

func TestSessionSDK(t *testing.T) {
	h := newHarness(t)
	t.Setenv("HILO_FAKE_SCHEMES", "T U")
	s := h.start(fakePlugin(t, "sdk", pluginsdk.KindSecrets, "T", "U"))
	pt, err := s.Decrypt(context.Background(), "U", []byte("abc\x00\n"))
	if err != nil || string(pt) != "U:abc\x00\n" {
		t.Fatalf("Decrypt = %q, %v", pt, err)
	}
	ct, err := s.Encrypt(context.Background(), "T", []byte("héllo"))
	if err != nil || string(ct) != "enc-T:héllo" {
		t.Fatalf("Encrypt = %q, %v", ct, err)
	}
	if _, err := s.Decrypt(context.Background(), "T", []byte("deny")); err == nil || err.Error() != "plugin fake: denied: not allowed" {
		t.Fatalf("deny: %v", err)
	}
	if _, err := s.Decrypt(context.Background(), "V", []byte("x")); err == nil || !strings.Contains(err.Error(), `invalid: unknown scheme "V"`) {
		t.Fatalf("unknown scheme: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			want := fmt.Sprintf("v%d", i)
			ct := fmt.Sprintf("sleep:%dms:%s", (64-i)%7*5, want)
			pt, err := SchemeFor{Session: s, Scheme: "T"}.Decrypt(context.Background(), []byte(ct))
			if err != nil || string(pt) != "T:"+want {
				errs <- fmt.Errorf("%d: %q %w", i, pt, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionOutOfOrder(t *testing.T) {
	h := newHarness(t)
	s := h.start(fakePlugin(t, "raw", pluginsdk.KindSecrets, "T"))
	order := make(chan string, 2)
	var wg sync.WaitGroup
	for _, ct := range []string{"slow:300ms", "fast"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pt, err := s.Decrypt(context.Background(), "T", []byte(ct))
			if err != nil {
				t.Error(err)
			}
			order <- string(pt)
		}()
		time.Sleep(50 * time.Millisecond)
	}
	wg.Wait()
	close(order)
	if a, b := <-order, <-order; a != "raw:fast" || b != "slow" {
		t.Fatalf("order = %q, %q", a, b)
	}
}

func TestSessionResponses(t *testing.T) {
	h := newHarness(t)
	s := h.start(fakePlugin(t, "raw", pluginsdk.KindSecrets, "T"))
	setTimeouts(t, 300*time.Millisecond, time.Second)
	ctx := context.Background()
	cases := map[string]string{
		"noplain":        "plugin fake: response has no plaintext",
		"error:denied":   "plugin fake: denied: m",
		"error:whatever": "plugin fake: whatever: m",
		"hang":           "plugin fake: decrypt timed out after 300ms",
	}
	for ct, want := range cases {
		if _, err := s.Decrypt(ctx, "T", []byte(ct)); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", ct, err, want)
		}
	}
	if _, err := s.Encrypt(ctx, "T", []byte("badb64")); err == nil || err.Error() != "plugin fake: ciphertext is not base64" {
		t.Errorf("badb64: %v", err)
	}
	if _, err := s.Encrypt(ctx, "T", []byte("noct")); err == nil || err.Error() != "plugin fake: response has no ciphertext" {
		t.Errorf("noct: %v", err)
	}
	if pt, err := s.Decrypt(ctx, "T", []byte("junk")); err != nil || string(pt) != "ok" {
		t.Errorf("junk: %q %v", pt, err)
	}
	if !strings.Contains(h.logs.String(), "ignoring malformed line from plugin") {
		t.Errorf("malformed line not logged: %s", h.logs)
	}
	if pt, err := s.Decrypt(ctx, "T", []byte("dup")); err != nil || string(pt) != "first" {
		t.Errorf("dup: %q %v", pt, err)
	}
	if pt, err := s.Decrypt(ctx, "T", []byte("after")); err != nil || string(pt) != "raw:after" {
		t.Errorf("after timeout: %q %v", pt, err)
	}
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s.Decrypt(cctx, "T", []byte("hang")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("canceled: %v", err)
	}
	s.mu.Lock()
	pending := len(s.pending)
	s.mu.Unlock()
	if pending != 0 {
		t.Errorf("%d requests still pending", pending)
	}
}

func TestSessionDefaultOps(t *testing.T) {
	h := newHarness(t)
	t.Setenv("HILO_FAKE_OPS", "none")
	s := h.start(fakePlugin(t, "raw", pluginsdk.KindSecrets, "T"))
	if _, err := s.Encrypt(context.Background(), "T", []byte("x")); err == nil || err.Error() != "plugin fake does not support encrypt" {
		t.Fatalf("encrypt: %v", err)
	}
	if pt, err := s.Decrypt(context.Background(), "T", []byte("x")); err != nil || string(pt) != "raw:x" {
		t.Fatalf("decrypt: %q %v", pt, err)
	}
}

func TestSessionCrash(t *testing.T) {
	h := newHarness(t)
	s := h.start(fakePlugin(t, "raw", pluginsdk.KindSecrets, "T"))
	if _, err := s.Decrypt(context.Background(), "T", []byte("crash")); err == nil || err.Error() != "plugin fake exited before answering" {
		t.Fatalf("crash: %v", err)
	}
	<-s.done
	if _, err := s.Decrypt(context.Background(), "T", []byte("x")); err == nil || err.Error() != "plugin fake: plugin exited" {
		t.Fatalf("after crash: %v", err)
	}
	if err := s.Close(); err == nil || err.Error() != "plugin fake exited with status 3" {
		t.Fatalf("Close: %v", err)
	}
}

func TestSessionHandshake(t *testing.T) {
	cases := []struct {
		name, mode, hello, want string
	}{
		{"protocol", "hello", `{"type":"hello","protocol":2,"schemes":["T"]}`, "plugin fake: plugin speaks protocol 2, hilo speaks 1"},
		{"scheme", "hello", `{"type":"hello","protocol":1,"schemes":["OTHER"]}`, "plugin fake: manifest lists scheme T but the plugin does not provide it"},
		{"not hello", "hello", `{"type":"howdy","protocol":1}`, "plugin fake: expected hello"},
		{"garbage", "hello", `garbage`, "plugin fake: expected hello"},
		{"exits", "unknown-mode", "", "plugin fake: read hello: EOF"},
		{"silent", "silent", "", "plugin fake: no hello within 500ms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mode == "silent" {
				setTimeouts(t, 500*time.Millisecond, time.Second)
			}
			h := newHarness(t)
			t.Setenv("HILO_FAKE_HELLO", tc.hello)
			start := time.Now()
			s, err := fakePlugin(t, tc.mode, pluginsdk.KindSecrets, "T").Start(context.Background(), h.env, h.log, h.redact)
			if err == nil {
				s.Close()
				t.Fatal("started")
			}
			if tc.name == "exits" && strings.Contains(err.Error(), "broken pipe") {
				return
			}
			if !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatalf("took %s", time.Since(start))
			}
		})
	}
	t.Run("canceled", func(t *testing.T) {
		h := newHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := fakePlugin(t, "silent", pluginsdk.KindSecrets, "T").Start(ctx, h.env, h.log, h.redact)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing exec", func(t *testing.T) {
		h := newHarness(t)
		p := fakePlugin(t, "sdk", pluginsdk.KindSecrets, "T")
		p.Exec = filepath.Join(t.TempDir(), "nope")
		if _, err := p.Start(context.Background(), h.env, h.log, h.redact); err == nil {
			t.Fatal("started")
		}
	})
}

func TestSessionCloseKillsAfterGrace(t *testing.T) {
	setTimeouts(t, 5*time.Second, 300*time.Millisecond)
	h := newHarness(t)
	s := h.start(fakePlugin(t, "stubborn", pluginsdk.KindSecrets, "T"))
	start := time.Now()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d < 300*time.Millisecond || d > 5*time.Second {
		t.Fatalf("Close took %s", d)
	}
	if s.cmd.ProcessState == nil || s.cmd.ProcessState.Success() {
		t.Fatalf("process state = %v", s.cmd.ProcessState)
	}
}

func TestSessionCloseExitStatus(t *testing.T) {
	h := newHarness(t)
	t.Setenv("HILO_FAKE_EXIT", "4")
	s := h.start(fakePlugin(t, "sdk", pluginsdk.KindSecrets, "T"))
	if err := s.Close(); err == nil || err.Error() != "plugin fake exited with status 4" {
		t.Fatalf("Close: %v", err)
	}
}

func TestSessionStderrRedacted(t *testing.T) {
	h := newHarness(t)
	t.Setenv("HILO_FAKE_STDERR", "token=s3cr3t-value\nlast line without newline")
	s := h.start(fakePlugin(t, "sdk", pluginsdk.KindSecrets, "T"))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	logs := h.logs.String()
	if strings.Contains(logs, "s3cr3t-value") {
		t.Fatalf("secret logged: %s", logs)
	}
	for _, want := range []string{`level=DEBUG msg=fake line="token=[REDACTED]"`, `line="last line without newline"`} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
}

func TestHookPostRender(t *testing.T) {
	h := newHarness(t)
	p := fakePlugin(t, "hook", pluginsdk.KindHook)
	env := h.env
	env.Target = []byte(`{"name":"stg-blue"}`)
	out, err := p.Hook(context.Background(), env, pluginsdk.EventPostRender, []byte("a: 1\n"), h.log, h.redact)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "a: 1\n---\nadded-for: stg-blue\n" {
		t.Fatalf("out = %q", out)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, `level=INFO msg=fake line="rendered with [REDACTED]"`) || strings.Contains(logs, "s3cr3t") {
		t.Fatalf("logs = %s", logs)
	}
}

func TestHookDeployEvents(t *testing.T) {
	h := newHarness(t)
	p := fakePlugin(t, "hook", pluginsdk.KindHook)
	for _, event := range []string{pluginsdk.EventPreDeploy, pluginsdk.EventPostDeploy} {
		ev := pluginsdk.Event{Protocol: 1, Event: event, DryRun: true, Status: "deployed", Release: pluginsdk.Release{Name: "web", Namespace: "stg"}}
		in, _ := json.Marshal(ev)
		out, err := p.Hook(context.Background(), h.env, event, in, h.log, h.redact)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 0 {
			t.Fatalf("out = %q", out)
		}
		want := fmt.Sprintf(`line="got %s stg/web dry=true status=deployed"`, event)
		if !strings.Contains(h.logs.String(), want) {
			t.Fatalf("logs lack %q:\n%s", want, h.logs)
		}
	}
	if !strings.Contains(h.logs.String(), `line="no newline at the end"`) {
		t.Fatalf("partial line not flushed:\n%s", h.logs)
	}
}

func TestHookFailure(t *testing.T) {
	h := newHarness(t)
	t.Setenv("HILO_FAKE_FAIL", pluginsdk.EventPreDeploy)
	p := fakePlugin(t, "hook", pluginsdk.KindHook)
	_, err := p.Hook(context.Background(), h.env, pluginsdk.EventPreDeploy, []byte(`{"protocol":1}`), h.log, h.redact)
	if err == nil || err.Error() != "pre-deploy hook fake: exit status 1" {
		t.Fatalf("err = %v", err)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, `line="failing with secret [REDACTED]"`) || strings.Contains(logs, "s3cr3t") {
		t.Fatalf("logs = %s", logs)
	}
	_, err = p.Hook(context.Background(), h.env, pluginsdk.EventPostDeploy, []byte(`{"protocol":7}`), h.log, h.redact)
	if err == nil || !strings.Contains(h.logs.String(), "protocol 7") {
		t.Fatalf("bad event: %v\n%s", err, h.logs)
	}
}

func TestHookCanceled(t *testing.T) {
	setTimeouts(t, time.Second, time.Second)
	h := newHarness(t)
	t.Setenv("HILO_FAKE_SLEEP", "1")
	p := fakePlugin(t, "hook", pluginsdk.KindHook)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Hook(ctx, h.env, pluginsdk.EventPostRender, nil, h.log, h.redact)
	if err == nil {
		t.Fatal("canceled hook succeeded")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestRunCommand(t *testing.T) {
	h := newHarness(t)
	p := fakePlugin(t, "command", pluginsdk.KindCommand)
	for _, tc := range []struct {
		exit string
		code int
	}{{"", 0}, {"7", 7}, {"1", 1}} {
		t.Setenv("HILO_FAKE_EXIT", tc.exit)
		var stdout, stderr bytes.Buffer
		code, err := p.RunCommand(context.Background(), h.env, []string{"a b", "--flag"}, strings.NewReader("input"), &stdout, &stderr)
		if err != nil || code != tc.code {
			t.Fatalf("exit %q: code %d, err %v", tc.exit, code, err)
		}
		if stdout.String() != "args=[\"a b\" \"--flag\"]\nstdin=\"input\"\n" || stderr.String() != "to stderr\n" {
			t.Fatalf("stdout %q stderr %q", stdout.String(), stderr.String())
		}
	}
	t.Setenv("HILO_FAKE_EXIT", "kill")
	if _, err := p.RunCommand(context.Background(), h.env, nil, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "plugin fake: signal: killed") {
		t.Fatalf("killed: %v", err)
	}
	p.Exec = filepath.Join(t.TempDir(), "nope")
	if _, err := p.RunCommand(context.Background(), h.env, nil, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("missing exec ran")
	}
}

func TestRunCommandDir(t *testing.T) {
	h := newHarness(t)
	p := fakePlugin(t, "command", pluginsdk.KindCommand)
	cmd := p.command(context.Background(), h.env, "x")
	if cmd.Dir != h.env.Root || cmd.WaitDelay != GracePeriod {
		t.Fatalf("cmd = %+v", cmd)
	}
	got := envMap(cmd.Env)
	if got[fakeMode] != "command" || got["HILO_BIN"] != "/bin/hilo" {
		t.Fatalf("env = %v", got)
	}
}

func TestSessionCloseWithOrphanHoldingPipes(t *testing.T) {
	setTimeouts(t, 5*time.Second, 300*time.Millisecond)
	h := newHarness(t)
	pidFile := filepath.Join(t.TempDir(), "child")
	t.Setenv("HILO_FAKE_CHILD", pidFile)
	s := h.start(fakePlugin(t, "orphan", pluginsdk.KindSecrets, "T"))
	t.Cleanup(func() {
		var pid int
		if b, err := os.ReadFile(pidFile); err == nil {
			fmt.Sscan(string(b), &pid)
		}
		if pid > 0 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if pt, err := s.Decrypt(context.Background(), "T", []byte("x")); err != nil || string(pt) != "T:x" {
		t.Fatalf("Decrypt = %q, %v", pt, err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close hangs while a child of the plugin holds its pipes")
	}
}
