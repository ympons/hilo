package secrets

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Finding struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// DataFiles expands paths into the YAML files under them, sorted.
func DataFiles(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			out = append(out, p)
			continue
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != p && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if ext := filepath.Ext(path); ext == ".yaml" || ext == ".yml" {
				out = append(out, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}

// Verify decrypts every token in the files. Plaintext is never returned.
func (r *Registry) Verify(ctx context.Context, files []string, offline bool) ([]Finding, int, error) {
	var findings []Finding
	count := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, count, err
		}
		for _, t := range FindTokens(string(b)) {
			count++
			scheme := t.Scheme
			if scheme == "" {
				scheme = r.Default
			}
			if !r.Known(scheme) {
				findings = append(findings, Finding{File: f, Line: t.Line, Message: fmt.Sprintf("unknown scheme %q", scheme)})
				continue
			}
			if _, err := t.Ciphertext(); err != nil {
				findings = append(findings, Finding{File: f, Line: t.Line, Message: err.Error()})
				continue
			}
			if offline {
				continue
			}
			if _, err := r.DecryptToken(ctx, t); err != nil {
				findings = append(findings, Finding{File: f, Line: t.Line, Message: err.Error()})
			}
		}
	}
	return findings, count, nil
}

// Rotate re-encrypts every token in the files with scheme, changing only the
// tokens' bytes. It returns the number of tokens rewritten.
func (r *Registry) Rotate(ctx context.Context, files []string, scheme string, dryRun bool) (int, error) {
	total := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return total, err
		}
		src := string(b)
		tokens := FindTokens(src)
		if len(tokens) == 0 {
			continue
		}
		var out strings.Builder
		last := 0
		for _, t := range tokens {
			pt, err := r.DecryptToken(ctx, t)
			if err != nil {
				return total, fmt.Errorf("%s:%d: %w", f, t.Line, err)
			}
			tok, err := r.Encrypt(ctx, scheme, []byte(pt))
			if err != nil {
				return total, fmt.Errorf("%s:%d: %w", f, t.Line, err)
			}
			out.WriteString(src[last:t.Start])
			out.WriteString(rewrap(tok, src[t.Start:t.End]))
			last = t.End
		}
		out.WriteString(src[last:])
		total += len(tokens)
		if dryRun {
			continue
		}
		info, err := os.Stat(f)
		if err != nil {
			return total, err
		}
		tmp := f + ".hilo-tmp"
		if err := os.WriteFile(tmp, []byte(out.String()), info.Mode().Perm()); err != nil {
			return total, err
		}
		if err := os.Rename(tmp, f); err != nil {
			os.Remove(tmp)
			return total, err
		}
	}
	return total, nil
}

// rewrap lays out tok like old: on one line, or split at the length of
// old's first line with old's continuation indent.
func rewrap(tok, old string) string {
	first, rest, multi := strings.Cut(old, "\n")
	if !multi {
		return tok
	}
	indent := len(rest) - len(strings.TrimLeft(rest, " "))
	return Wrap(tok, len(first), indent)
}
