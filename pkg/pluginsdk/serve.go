package pluginsdk

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
)

// SecretsHandler implements the schemes of a secrets plugin. Returning an
// *Error sends its code; any other error is sent as "internal".
type SecretsHandler interface {
	Decrypt(ctx context.Context, scheme string, ciphertext []byte) ([]byte, error)
	Encrypt(ctx context.Context, scheme string, plaintext []byte) ([]byte, error)
}

// ServeSecrets runs a secrets session on stdin and stdout until hilo
// closes stdin.
func ServeSecrets(ctx context.Context, schemes []string, h SecretsHandler) error {
	return Serve(ctx, os.Stdin, os.Stdout, schemes, []string{OpDecrypt, OpEncrypt}, h)
}

// Serve runs a secrets session on r and w. Requests are handled
// concurrently; responses are written as they complete.
func Serve(ctx context.Context, r io.Reader, w io.Writer, schemes, ops []string, h SecretsHandler) error {
	in := bufio.NewReader(r)
	line, err := in.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read hello: %w", err)
	}
	var hello Hello
	if err := json.Unmarshal(line, &hello); err != nil || hello.Type != "hello" {
		return fmt.Errorf("expected hello, got %q", line)
	}
	if hello.Protocol != Protocol {
		return fmt.Errorf("hilo speaks plugin protocol %d, this plugin speaks %d", hello.Protocol, Protocol)
	}
	var mu sync.Mutex
	write := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write(append(mustJSON(v), '\n'))
	}
	write(Hello{Type: "hello", Protocol: Protocol, Schemes: schemes, Ops: ops})
	known := map[string]bool{}
	for _, s := range schemes {
		known[s] = true
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			var req Request
			if jerr := json.Unmarshal(line, &req); jerr != nil {
				write(Response{ID: "", Error: &Error{Code: CodeInvalid, Message: "malformed request"}})
			} else {
				wg.Add(1)
				go func() {
					defer wg.Done()
					write(handle(ctx, req, known, h))
				}()
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func handle(ctx context.Context, req Request, known map[string]bool, h SecretsHandler) Response {
	res := Response{ID: req.ID}
	if !known[req.Scheme] {
		res.Error = &Error{Code: CodeInvalid, Message: "unknown scheme " + strconv.Quote(req.Scheme)}
		return res
	}
	switch req.Op {
	case OpDecrypt:
		ct, err := base64.StdEncoding.DecodeString(req.Ciphertext)
		if err != nil {
			res.Error = &Error{Code: CodeInvalid, Message: "ciphertext is not base64"}
			return res
		}
		pt, err := h.Decrypt(ctx, req.Scheme, ct)
		if err != nil {
			res.Error = asError(err)
			return res
		}
		s := string(pt)
		res.Plaintext = &s
	case OpEncrypt:
		ct, err := h.Encrypt(ctx, req.Scheme, []byte(req.Plaintext))
		if err != nil {
			res.Error = asError(err)
			return res
		}
		s := base64.StdEncoding.EncodeToString(ct)
		res.Ciphertext = &s
	default:
		res.Error = &Error{Code: CodeInvalid, Message: "unknown op " + strconv.Quote(req.Op)}
	}
	return res
}

func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// ReadEvent decodes the event a deploy hook receives on stdin.
func ReadEvent(r io.Reader) (Event, error) {
	var ev Event
	if err := json.NewDecoder(r).Decode(&ev); err != nil {
		return ev, err
	}
	if ev.Protocol != Protocol {
		return ev, fmt.Errorf("hilo speaks plugin protocol %d, this plugin speaks %d", ev.Protocol, Protocol)
	}
	return ev, nil
}

// Env is the environment hilo passes to a plugin.
type Env struct {
	Bin      string
	Config   string
	Root     string
	Protocol int
	LogLevel string
	Target   map[string]any
}

// ReadEnv reads the plugin environment from the process environment.
func ReadEnv() (Env, error) {
	e := Env{
		Bin:      os.Getenv(EnvBin),
		Config:   os.Getenv(EnvConfig),
		Root:     os.Getenv(EnvRoot),
		LogLevel: os.Getenv(EnvLogLevel),
	}
	if p := os.Getenv(EnvProtocol); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return e, fmt.Errorf("%s: %w", EnvProtocol, err)
		}
		e.Protocol = n
	}
	if t := os.Getenv(EnvTarget); t != "" {
		if err := json.Unmarshal([]byte(t), &e.Target); err != nil {
			return e, fmt.Errorf("%s: %w", EnvTarget, err)
		}
	}
	return e, nil
}
