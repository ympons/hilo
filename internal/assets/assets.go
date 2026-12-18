// Package assets replaces literal strings in built files with values
// chosen at deploy time.
package assets

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ympons/hilo/internal/config"
)

// Replacement swaps one literal for the value of a variable.
type Replacement struct {
	Literal  string
	Variable string
	Value    string
}

// ReadMap reads an ordered mapping from literal to variable name.
func ReadMap(path string) (config.OrderedMap, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m config.OrderedMap
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, kv := range m {
		if kv.Key == "" {
			return nil, fmt.Errorf("%s: empty literal", path)
		}
		if kv.Value == "" {
			return nil, fmt.Errorf("%s: literal %q has no variable", path, kv.Key)
		}
	}
	return m, nil
}

// Resolve pairs each literal with its variable's value, looked up in vars
// and then with getenv. Every variable must be set.
func Resolve(m config.OrderedMap, vars map[string]string, getenv func(string) (string, bool)) ([]Replacement, error) {
	var out []Replacement
	var missing []string
	for _, kv := range m {
		v, ok := vars[kv.Value]
		if !ok {
			v, ok = getenv(kv.Value)
		}
		if !ok {
			missing = append(missing, kv.Value)
			continue
		}
		out = append(out, Replacement{Literal: kv.Key, Variable: kv.Value, Value: v})
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("variables not set: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// Result counts what Inject changed.
type Result struct {
	Files        int            `json:"files"`
	Changed      int            `json:"changed"`
	Replacements map[string]int `json:"replacements"`
}

// Inject applies the replacements, in order, to every regular file under
// dir except those in skip. Files are rewritten in place only when they
// change.
func Inject(dir string, reps []Replacement, skip []string, dryRun bool) (Result, error) {
	res := Result{Replacements: map[string]int{}}
	base, err := filepath.Abs(dir)
	if err != nil {
		return res, err
	}
	skipped := map[string]bool{}
	for _, s := range skip {
		if abs, err := filepath.Abs(s); err == nil {
			skipped[abs] = true
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return res, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || skipped[filepath.Join(base, filepath.FromSlash(p))] {
			return nil
		}
		res.Files++
		b, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		out := b
		for _, r := range reps {
			if n := bytes.Count(out, []byte(r.Literal)); n > 0 {
				res.Replacements[r.Variable] += n
				out = bytes.ReplaceAll(out, []byte(r.Literal), []byte(r.Value))
			}
		}
		if bytes.Equal(out, b) {
			return nil
		}
		res.Changed++
		if dryRun {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return replace(root, p, out, info.Mode().Perm())
	})
	return res, err
}

// replace atomically swaps the file at p, inside root, for data.
func replace(root *os.Root, p string, data []byte, perm fs.FileMode) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := path.Join(path.Dir(p), ".hilo-inject-"+hex.EncodeToString(rnd[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = root.Chmod(tmp, perm)
	}
	if werr == nil {
		werr = root.Rename(tmp, p)
	}
	if werr != nil {
		_ = root.Remove(tmp)
	}
	return werr
}
