package output

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const Mask = "[REDACTED]"

const minSecretLen = 4

type Redactor struct {
	mu       sync.RWMutex
	secrets  map[string]struct{}
	replacer *strings.Replacer
}

func NewRedactor() *Redactor {
	return &Redactor{secrets: map[string]struct{}{}}
}

func (r *Redactor) Add(secret string) {
	if r == nil {
		return
	}
	candidates := []string{secret, strings.TrimSpace(secret)}
	for _, line := range strings.Split(secret, "\n") {
		candidates = append(candidates, strings.TrimSpace(line))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, c := range candidates {
		if len(c) < minSecretLen {
			continue
		}
		for _, v := range escapedForms(c) {
			if _, ok := r.secrets[v]; !ok {
				r.secrets[v] = struct{}{}
				changed = true
			}
		}
	}
	if changed {
		r.replacer = nil
	}
}

// escapedForms returns s as it appears inside quoted text and JSON log
// values.
func escapedForms(s string) []string {
	q := strconv.Quote(s)
	out := []string{s, q[1 : len(q)-1]}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(s) == nil {
		j := strings.TrimSuffix(b.String(), "\n")
		out = append(out, j[1:len(j)-1])
	}
	if h, err := json.Marshal(s); err == nil {
		out = append(out, string(h[1:len(h)-1]))
	}
	return out
}

func (r *Redactor) Redact(s string) string {
	if r == nil {
		return s
	}
	r.mu.RLock()
	rep := r.replacer
	n := len(r.secrets)
	r.mu.RUnlock()
	if n == 0 {
		return s
	}
	if rep == nil {
		r.mu.Lock()
		if r.replacer == nil {
			list := make([]string, 0, len(r.secrets))
			for k := range r.secrets {
				list = append(list, k)
			}
			sort.Slice(list, func(i, j int) bool {
				if len(list[i]) != len(list[j]) {
					return len(list[i]) > len(list[j])
				}
				return list[i] < list[j]
			})
			pairs := make([]string, 0, 2*len(list))
			for _, k := range list {
				pairs = append(pairs, k, Mask)
			}
			r.replacer = strings.NewReplacer(pairs...)
		}
		rep = r.replacer
		r.mu.Unlock()
	}
	return rep.Replace(s)
}

func (r *Redactor) Writer(w io.Writer) io.Writer {
	return &redactingWriter{r: r, w: w}
}

type redactingWriter struct {
	r  *Redactor
	w  io.Writer
	mu sync.Mutex
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := io.WriteString(w.w, w.r.Redact(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}
