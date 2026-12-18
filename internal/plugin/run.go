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
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/version"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

// Timeouts for plugin processes.
var (
	RequestTimeout = 30 * time.Second
	GracePeriod    = 5 * time.Second
)

func (p *Plugin) command(ctx context.Context, env Env, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.Exec, args...)
	cmd.Env = p.Environ(env)
	cmd.Dir = env.Root
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = GracePeriod
	return cmd
}

// RunCommand runs a command plugin attached to the terminal and returns
// its exit code.
func (p *Plugin) RunCommand(ctx context.Context, env Env, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd := p.command(ctx, env, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode(), nil
	}
	return 0, fmt.Errorf("plugin %s: %w", p.Decl.Name, err)
}

// logLines logs each line written to it.
type logLines struct {
	log    *slog.Logger
	level  slog.Level
	msg    string
	redact *output.Redactor
	buf    bytes.Buffer
	mu     sync.Mutex
}

func (l *logLines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Write(b)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil {
			l.buf.WriteString(line)
			return len(b), nil
		}
		l.emit(line[:len(line)-1])
	}
}

func (l *logLines) emit(s string) {
	if s != "" {
		l.log.Log(context.Background(), l.level, l.msg, "line", l.redact.Redact(s))
	}
}

func (l *logLines) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.emit(l.buf.String())
	l.buf.Reset()
}

// Hook runs a hook plugin once for event with input on stdin.
func (p *Plugin) Hook(ctx context.Context, env Env, event string, input []byte, log *slog.Logger, redact *output.Redactor) ([]byte, error) {
	cmd := p.command(ctx, env, event)
	cmd.Stdin = bytes.NewReader(input)
	var stdout bytes.Buffer
	stderr := &logLines{log: log, level: slog.LevelInfo, msg: p.Decl.Name, redact: redact}
	cmd.Stderr = stderr
	if event == pluginsdk.EventPostRender {
		cmd.Stdout = &stdout
	} else {
		cmd.Stdout = stderr
	}
	err := cmd.Run()
	stderr.Flush()
	if err != nil {
		return nil, fmt.Errorf("%s hook %s: %w", event, p.Decl.Name, err)
	}
	return stdout.Bytes(), nil
}

// Session is a running secrets plugin.
type Session struct {
	p      *Plugin
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	ops    []string
	log    *slog.Logger
	stderr *logLines

	mu      sync.Mutex
	pending map[string]chan pluginsdk.Response
	closed  bool
	err     error
	done    chan struct{}
	writeMu sync.Mutex
	next    atomic.Uint64
}

// Start launches a secrets plugin and completes the handshake.
func (p *Plugin) Start(ctx context.Context, env Env, log *slog.Logger, redact *output.Redactor) (*Session, error) {
	cmd := exec.Command(p.Exec)
	cmd.Env = p.Environ(env)
	cmd.Dir = env.Root
	cmd.WaitDelay = GracePeriod
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	s := &Session{
		p: p, cmd: cmd, stdin: stdin, log: log,
		stderr:  &logLines{log: log, level: slog.LevelDebug, msg: p.Decl.Name, redact: redact},
		pending: map[string]chan pluginsdk.Response{},
		done:    make(chan struct{}),
	}
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("plugin %s: %w", p.Decl.Name, err)
	}
	r := bufio.NewReaderSize(stdout, 64<<10)
	hello := make(chan error, 1)
	go func() {
		hello <- s.handshake(r)
	}()
	select {
	case err = <-hello:
	case <-time.After(RequestTimeout):
		err = errors.New("no hello within " + RequestTimeout.String())
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		s.kill()
		go func() { _ = cmd.Wait() }()
		return nil, fmt.Errorf("plugin %s: %w", p.Decl.Name, err)
	}
	go s.read(r)
	return s, nil
}

func (s *Session) handshake(r *bufio.Reader) error {
	if err := s.send(pluginsdk.Hello{Type: "hello", Protocol: pluginsdk.Protocol, Hilo: version.Version}); err != nil {
		return err
	}
	line, err := r.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read hello: %w", err)
	}
	var h pluginsdk.Hello
	if err := json.Unmarshal(line, &h); err != nil || h.Type != "hello" {
		return fmt.Errorf("expected hello, got %.200q", line)
	}
	if h.Protocol != pluginsdk.Protocol {
		return fmt.Errorf("plugin speaks protocol %d, hilo speaks %d", h.Protocol, pluginsdk.Protocol)
	}
	for _, sc := range s.p.Manifest.Schemes {
		if !slices.Contains(h.Schemes, sc) {
			return fmt.Errorf("manifest lists scheme %s but the plugin does not provide it", sc)
		}
	}
	s.ops = h.Ops
	if len(s.ops) == 0 {
		s.ops = []string{pluginsdk.OpDecrypt}
	}
	return nil
}

func (s *Session) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.stdin.Write(append(b, '\n'))
	return err
}

func (s *Session) read(r *bufio.Reader) {
	var err error
	for {
		var line []byte
		line, err = r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var res pluginsdk.Response
			if jerr := json.Unmarshal(line, &res); jerr != nil {
				s.log.Warn("ignoring malformed line from plugin", "plugin", s.p.Decl.Name)
			} else {
				s.mu.Lock()
				ch := s.pending[res.ID]
				delete(s.pending, res.ID)
				s.mu.Unlock()
				if ch != nil {
					ch <- res
				}
			}
		}
		if err != nil {
			break
		}
	}
	s.mu.Lock()
	s.closed = true
	if errors.Is(err, io.EOF) {
		err = errors.New("plugin exited")
	}
	s.err = err
	for id, ch := range s.pending {
		close(ch)
		delete(s.pending, id)
	}
	s.mu.Unlock()
	close(s.done)
}

func (s *Session) call(ctx context.Context, req pluginsdk.Request) (pluginsdk.Response, error) {
	if !slices.Contains(s.ops, req.Op) {
		return pluginsdk.Response{}, fmt.Errorf("plugin %s does not support %s", s.p.Decl.Name, req.Op)
	}
	req.ID = strconv.FormatUint(s.next.Add(1), 10)
	ch := make(chan pluginsdk.Response, 1)
	s.mu.Lock()
	if s.closed {
		err := s.err
		s.mu.Unlock()
		return pluginsdk.Response{}, fmt.Errorf("plugin %s: %w", s.p.Decl.Name, err)
	}
	s.pending[req.ID] = ch
	s.mu.Unlock()
	drop := func() {
		s.mu.Lock()
		delete(s.pending, req.ID)
		s.mu.Unlock()
	}
	if err := s.send(req); err != nil {
		drop()
		return pluginsdk.Response{}, fmt.Errorf("plugin %s: %w", s.p.Decl.Name, err)
	}
	t := time.NewTimer(RequestTimeout)
	defer t.Stop()
	select {
	case res, ok := <-ch:
		if !ok {
			return res, fmt.Errorf("plugin %s exited before answering", s.p.Decl.Name)
		}
		if res.Error != nil {
			return res, fmt.Errorf("plugin %s: %s: %s", s.p.Decl.Name, res.Error.Code, res.Error.Message)
		}
		return res, nil
	case <-t.C:
		drop()
		return pluginsdk.Response{}, fmt.Errorf("plugin %s: %s timed out after %s", s.p.Decl.Name, req.Op, RequestTimeout)
	case <-ctx.Done():
		drop()
		return pluginsdk.Response{}, ctx.Err()
	}
}

// Decrypt asks the plugin to decrypt ciphertext with scheme.
func (s *Session) Decrypt(ctx context.Context, scheme string, ciphertext []byte) ([]byte, error) {
	res, err := s.call(ctx, pluginsdk.Request{Op: pluginsdk.OpDecrypt, Scheme: scheme, Ciphertext: base64.StdEncoding.EncodeToString(ciphertext)})
	if err != nil {
		return nil, err
	}
	if res.Plaintext == nil {
		return nil, fmt.Errorf("plugin %s: response has no plaintext", s.p.Decl.Name)
	}
	return []byte(*res.Plaintext), nil
}

// Encrypt asks the plugin to encrypt plaintext with scheme.
func (s *Session) Encrypt(ctx context.Context, scheme string, plaintext []byte) ([]byte, error) {
	res, err := s.call(ctx, pluginsdk.Request{Op: pluginsdk.OpEncrypt, Scheme: scheme, Plaintext: string(plaintext)})
	if err != nil {
		return nil, err
	}
	if res.Ciphertext == nil {
		return nil, fmt.Errorf("plugin %s: response has no ciphertext", s.p.Decl.Name)
	}
	ct, err := base64.StdEncoding.DecodeString(*res.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: ciphertext is not base64", s.p.Decl.Name)
	}
	return ct, nil
}

// Close ends the session: stdin is closed, and the process is killed if
// it hasn't exited after the grace period.
func (s *Session) Close() error {
	s.stdin.Close()
	exited := make(chan error, 1)
	go func() { exited <- s.cmd.Wait() }()
	var err error
	select {
	case err = <-exited:
	case <-time.After(GracePeriod):
		s.kill()
		err = <-exited
	}
	s.stderr.Flush()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		return fmt.Errorf("plugin %s exited with status %d", s.p.Decl.Name, ee.ExitCode())
	}
	return nil
}

func (s *Session) kill() {
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(os.Kill)
	}
}

// SchemeFor adapts a session to one scheme name.
type SchemeFor struct {
	Session *Session
	Scheme  string
}

func (f SchemeFor) Name() string { return f.Scheme }
func (f SchemeFor) Decrypt(ctx context.Context, ct []byte) ([]byte, error) {
	return f.Session.Decrypt(ctx, f.Scheme, ct)
}
func (f SchemeFor) Encrypt(ctx context.Context, pt []byte) ([]byte, error) {
	return f.Session.Encrypt(ctx, f.Scheme, pt)
}
