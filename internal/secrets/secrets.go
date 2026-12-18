package secrets

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ympons/hilo/internal/output"
)

type Scheme interface {
	Name() string
	Decrypt(ctx context.Context, ciphertext []byte) ([]byte, error)
	Encrypt(ctx context.Context, plaintext []byte) ([]byte, error)
}

type Factory func(ctx context.Context) (Scheme, error)

var (
	rxEncrypted  = regexp.MustCompile(`ENC\[.*\]`)
	rxToken      = regexp.MustCompile(`ENC\[(\w+,)?([a-zA-Z0-9+/ =\n]+?)\]`)
	rxSchemeName = regexp.MustCompile(`^\w+$`)
)

type Token struct {
	Start, End int
	Scheme     string
	Payload    string
	Line       int
}

func (t Token) Ciphertext() ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' {
			return -1
		}
		return r
	}, t.Payload)
	if b, err := base64.StdEncoding.DecodeString(clean); err == nil {
		return b, nil
	}
	b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(clean, "="))
	if err != nil {
		return nil, fmt.Errorf("invalid base64 payload: %w", err)
	}
	return b, nil
}

// HasToken reports whether s would be treated as encrypted.
func HasToken(s string) bool { return rxEncrypted.MatchString(s) }

// FindTokens returns the tokens in s with byte offsets and 1-based lines.
func FindTokens(s string) []Token {
	locs := rxToken.FindAllStringSubmatchIndex(s, -1)
	out := make([]Token, 0, len(locs))
	line, pos := 1, 0
	for _, l := range locs {
		line += strings.Count(s[pos:l[0]], "\n")
		pos = l[0]
		t := Token{Start: l[0], End: l[1], Payload: s[l[4]:l[5]], Line: line}
		if l[2] >= 0 {
			t.Scheme = strings.TrimSuffix(s[l[2]:l[3]], ",")
		}
		out = append(out, t)
	}
	return out
}

func Format(scheme string, ciphertext []byte) string {
	return "ENC[" + scheme + "," + base64.StdEncoding.EncodeToString(ciphertext) + "]"
}

// Registry resolves schemes lazily and caches decrypted tokens for the run.
type Registry struct {
	Default  string
	redactor *output.Redactor

	mu        sync.Mutex
	factories map[string]Factory
	schemes   map[string]*schemeEntry
	plain     map[string]*plainEntry
}

type schemeEntry struct {
	once   sync.Once
	scheme Scheme
	err    error
}

type plainEntry struct {
	once  sync.Once
	value string
	err   error
}

func NewRegistry(defaultScheme string, redactor *output.Redactor) *Registry {
	return &Registry{
		Default:   defaultScheme,
		redactor:  redactor,
		factories: map[string]Factory{},
		schemes:   map[string]*schemeEntry{},
		plain:     map[string]*plainEntry{},
	}
}

func (r *Registry) Register(name string, f Factory) error {
	if !rxSchemeName.MatchString(name) {
		return fmt.Errorf("invalid scheme name %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.factories[name]; dup {
		return fmt.Errorf("scheme %q is registered twice", name)
	}
	r.factories[name] = f
	return nil
}

func (r *Registry) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.factories))
	for n := range r.factories {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (r *Registry) Known(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.factories[name]
	return ok
}

func (r *Registry) Scheme(ctx context.Context, name string) (Scheme, error) {
	if name == "" {
		name = r.Default
	}
	if name == "" {
		return nil, fmt.Errorf("token has no scheme and no default scheme is configured")
	}
	r.mu.Lock()
	f, ok := r.factories[name]
	e := r.schemes[name]
	if e == nil {
		e = &schemeEntry{}
		r.schemes[name] = e
	}
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown encryption scheme %q", name)
	}
	e.once.Do(func() { e.scheme, e.err = f(ctx) })
	if e.err != nil {
		return nil, fmt.Errorf("scheme %s: %w", name, e.err)
	}
	return e.scheme, nil
}

// DecryptToken decrypts one token, caching the result for the run.
func (r *Registry) DecryptToken(ctx context.Context, t Token) (string, error) {
	scheme := t.Scheme
	if scheme == "" {
		scheme = r.Default
	}
	cacheKey := scheme + "\x00" + strings.Map(func(c rune) rune {
		if c == ' ' || c == '\n' {
			return -1
		}
		return c
	}, t.Payload)
	r.mu.Lock()
	e := r.plain[cacheKey]
	if e == nil {
		e = &plainEntry{}
		r.plain[cacheKey] = e
	}
	r.mu.Unlock()
	e.once.Do(func() {
		s, err := r.Scheme(ctx, scheme)
		if err != nil {
			e.err = err
			return
		}
		ct, err := t.Ciphertext()
		if err != nil {
			e.err = err
			return
		}
		pt, err := s.Decrypt(ctx, ct)
		if err != nil {
			e.err = fmt.Errorf("decrypt with %s: %w", scheme, err)
			return
		}
		if !utf8.Valid(pt) {
			e.err = fmt.Errorf("decrypt with %s: plaintext is not valid UTF-8", scheme)
			return
		}
		e.value = string(pt)
		r.redactor.Add(e.value)
	})
	return e.value, e.err
}

// DecryptString replaces every token in s with its plaintext. When s is
// treated as encrypted, one trailing line break is removed from the result.
func (r *Registry) DecryptString(ctx context.Context, s string) (string, error) {
	if !HasToken(s) {
		return s, nil
	}
	var b strings.Builder
	last := 0
	for _, t := range FindTokens(s) {
		pt, err := r.DecryptToken(ctx, t)
		if err != nil {
			return "", err
		}
		b.WriteString(s[last:t.Start])
		b.WriteString(pt)
		last = t.End
	}
	b.WriteString(s[last:])
	return Chomp(b.String()), nil
}

func Chomp(s string) string {
	switch {
	case strings.HasSuffix(s, "\r\n"):
		return s[:len(s)-2]
	case strings.HasSuffix(s, "\n"), strings.HasSuffix(s, "\r"):
		return s[:len(s)-1]
	}
	return s
}

// Encrypt returns an ENC token for plaintext.
func (r *Registry) Encrypt(ctx context.Context, scheme string, plaintext []byte) (string, error) {
	if scheme == "" {
		scheme = r.Default
	}
	s, err := r.Scheme(ctx, scheme)
	if err != nil {
		return "", err
	}
	ct, err := s.Encrypt(ctx, plaintext)
	if err != nil {
		return "", fmt.Errorf("encrypt with %s: %w", scheme, err)
	}
	if len(ct) == 0 {
		return "", fmt.Errorf("encrypt with %s: the scheme returned no ciphertext", scheme)
	}
	return Format(s.Name(), ct), nil
}

// Wrap splits a token into lines of at most width characters, indenting
// continuation lines. The first line keeps at least "ENC[" and the scheme,
// which cannot be split.
func Wrap(token string, width, indent int) string {
	if width <= 0 || len(token) <= width {
		return token
	}
	first := max(width, len("ENC["))
	if i := strings.IndexByte(token, ','); i >= 0 {
		first = max(first, i+1)
	}
	first = min(first, len(token))
	var b strings.Builder
	b.WriteString(token[:first])
	for i := first; i < len(token); i += width {
		b.WriteString("\n")
		b.WriteString(strings.Repeat(" ", indent))
		b.WriteString(token[i:min(i+width, len(token))])
	}
	return b.String()
}
