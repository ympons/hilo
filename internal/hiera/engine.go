package hiera

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/ympons/hilo/internal/yamlx"
)

type Strategy string

const maxDepth = 100

const (
	First Strategy = "first"
	Deep  Strategy = "deep"
)

func ParseStrategy(s string) (Strategy, error) {
	switch Strategy(s) {
	case First, Deep:
		return Strategy(s), nil
	}
	return "", fmt.Errorf("unknown lookup strategy %q (want first or deep)", s)
}

type Spec struct {
	Strategy        Strategy
	MergeHashArrays bool
	// ShallowOverlay overlays, after the deep merge, the result of merging
	// levels shallowly (the most specific level wins each top-level key).
	// This is what Hiera 3 returns when the eyaml and yaml backends read the
	// same files.
	ShallowOverlay bool
}

type Rule struct {
	Match *regexp.Regexp
	Spec  Spec
}

type DecryptFunc func(ctx context.Context, s string) (string, error)

type Options struct {
	DataDir   string
	Hierarchy []string
	Default   Spec
	Rules     []Rule
	Scope     map[string]string
	Decrypt   DecryptFunc
	Cache     *FileCache
	Trace     func(TraceEvent)
}

type Level struct {
	Entry  string
	Source string
	File   string
}

type TraceEvent struct {
	Key   string
	Level Level
	Found bool
	Value any
}

type Engine struct {
	opts   Options
	scope  map[string]string
	levels []Level
	cache  *FileCache
}

func New(opts Options) (*Engine, error) {
	if opts.Default.Strategy == "" {
		opts.Default.Strategy = First
	}
	cache := opts.Cache
	if cache == nil {
		cache = NewFileCache()
	}
	e := &Engine{opts: opts, scope: opts.Scope, cache: cache}
	if e.scope == nil {
		e.scope = map[string]string{}
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, err
	}
	for _, entry := range opts.Hierarchy {
		source, err := e.expandEntry(entry)
		if err != nil {
			return nil, fmt.Errorf("hierarchy entry %q: %w", entry, err)
		}
		if source == "" || strings.HasPrefix(source, "/") || strings.HasSuffix(source, "/") || strings.Contains(source, "//") {
			continue
		}
		file := filepath.Join(dataDir, filepath.FromSlash(source)+".yaml")
		if rel, err := filepath.Rel(dataDir, file); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("hierarchy entry %q resolves outside the data directory: %s", entry, source)
		}
		e.levels = append(e.levels, Level{Entry: entry, Source: source, File: file})
	}
	return e, nil
}

func (e *Engine) expandEntry(entry string) (string, error) {
	var outErr error
	out := rxInterpolation.ReplaceAllStringFunc(entry, func(m string) string {
		variable := rxInterpolation.FindStringSubmatch(m)[1]
		if emptyInterpolations[strings.TrimSpace(variable)] {
			return ""
		}
		method, key, err := methodAndKey(variable)
		if err != nil {
			outErr = err
			return ""
		}
		switch method {
		case methodLiteral:
			return key
		case methodScope:
			return e.scope[key]
		}
		outErr = fmt.Errorf("%s() is not allowed in the hierarchy", method)
		return ""
	})
	return out, outErr
}

func (e *Engine) Levels() []Level { return e.levels }

func (e *Engine) Scope() map[string]string { return e.scope }

// SpecFor returns the strategy the rules assign to key.
func (e *Engine) SpecFor(key string) Spec {
	for _, r := range e.opts.Rules {
		if r.Match.MatchString(key) {
			return r.Spec
		}
	}
	return e.opts.Default
}

// Lookup resolves key with the strategy from the rules. The value is
// returned with plain maps.
func (e *Engine) Lookup(ctx context.Context, key string) (any, bool, error) {
	return e.LookupSpec(ctx, key, e.SpecFor(key))
}

func (e *Engine) LookupSpec(ctx context.Context, key string, spec Spec) (any, bool, error) {
	v, found, err := e.LookupOrdered(ctx, key, spec)
	if err != nil || !found {
		return nil, found, err
	}
	return yamlx.Plain(v), true, nil
}

func (e *Engine) LookupOrdered(ctx context.Context, key string, spec Spec) (any, bool, error) {
	r := &resolution{e: e}
	v, found, err := r.lookup(ctx, key, spec)
	if err != nil {
		return nil, false, &LookupError{Key: key, Err: err}
	}
	return v, found, nil
}

type LookupError struct {
	Key string
	Err error
}

func (e *LookupError) Error() string { return fmt.Sprintf("lookup %q: %v", e.Key, e.Err) }
func (e *LookupError) Unwrap() error { return e.Err }

// resolution tracks one top-level lookup. Each string is interpolated with
// its own expression guard, and values found by nested hiera() or alias()
// lookups start with a fresh guard, as with the eyaml backend; the lookup
// stack catches cycles across nested lookups.
type resolution struct {
	e     *Engine
	stack []frame
}

type frame struct {
	key      string
	strategy Strategy
}

func (r *resolution) lookup(ctx context.Context, key string, spec Spec) (any, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	for _, f := range r.stack {
		if f.key == key && f.strategy == spec.Strategy {
			chain := make([]string, 0, len(r.stack)+1)
			for _, f := range r.stack {
				chain = append(chain, f.key)
			}
			return nil, false, fmt.Errorf("lookup cycle: %s -> %s", strings.Join(chain, " -> "), key)
		}
	}
	if len(r.stack) >= maxDepth {
		return nil, false, fmt.Errorf("lookups nested deeper than %d", maxDepth)
	}
	r.stack = append(r.stack, frame{key: key, strategy: spec.Strategy})
	defer func() { r.stack = r.stack[:len(r.stack)-1] }()
	segs, err := SplitKey(key)
	if err != nil {
		return nil, false, fmt.Errorf("%w in key: %s", err, key)
	}
	if len(segs) > 1 && spec.Strategy == Deep {
		return nil, false, fmt.Errorf("strategy deep cannot be used with dotted key %q", key)
	}
	v, found, err := r.levelLookup(ctx, segs[0], spec)
	if err != nil || !found {
		return nil, found, err
	}
	if len(segs) > 1 {
		v, err = qualifiedLookup(segs[1:], v, key)
		var nf notFound
		if errors.As(err, &nf) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	return v, true, nil
}

func (r *resolution) levelLookup(ctx context.Context, key string, spec Spec) (any, bool, error) {
	var answer any
	var shallow *yamlx.Map
	found := false
	for _, lvl := range r.e.levels {
		data, err := r.e.cache.Load(lvl.File)
		if err != nil {
			return nil, false, err
		}
		if data == nil || data.Len() == 0 {
			r.trace(key, lvl, false, nil)
			continue
		}
		raw, ok := data.Get(key)
		if !ok {
			r.trace(key, lvl, false, nil)
			continue
		}
		found = true
		val, err := r.parseAnswer(ctx, raw, nil)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", lvl.File, err)
		}
		r.trace(key, lvl, true, val)
		if spec.Strategy != Deep {
			return val, true, nil
		}
		if _, isMap := val.(*yamlx.Map); !isMap {
			return nil, false, fmt.Errorf("%s: strategy deep needs a map, found %s", lvl.File, yamlx.TypeName(val))
		}
		if answer == nil {
			answer = yamlx.NewMap(0)
		}
		if spec.ShallowOverlay {
			shallow = shallowMerge(val.(*yamlx.Map), shallow)
			val = Clone(val)
		}
		answer = DeepMerge(answer, val, spec.MergeHashArrays)
	}
	if found && spec.ShallowOverlay {
		answer = DeepMerge(shallow, answer, spec.MergeHashArrays)
	}
	return answer, found, nil
}

// shallowMerge returns level's keys with acc's (more specific) values
// winning; keys only in acc follow in their order.
func shallowMerge(level, acc *yamlx.Map) *yamlx.Map {
	out := yamlx.NewMap(level.Len())
	for _, k := range level.Keys {
		out.Set(k, level.Vals[k])
	}
	if acc != nil {
		for _, k := range acc.Keys {
			out.Set(k, acc.Vals[k])
		}
	}
	return out
}

func (r *resolution) trace(key string, lvl Level, found bool, v any) {
	if r.e.opts.Trace != nil {
		r.e.opts.Trace(TraceEvent{Key: key, Level: lvl, Found: found, Value: yamlx.Plain(Clone(v))})
	}
}

func (e *Engine) decrypt(ctx context.Context, s string) (string, error) {
	if e.opts.Decrypt == nil {
		return s, nil
	}
	return e.opts.Decrypt(ctx, s)
}

// FileCache parses each data file once and is safe for concurrent use.
type FileCache struct {
	mu    sync.Mutex
	files map[string]*cachedFile
}

type cachedFile struct {
	once sync.Once
	data *yamlx.Map
	err  error
}

func NewFileCache() *FileCache {
	return &FileCache{files: map[string]*cachedFile{}}
}

// Load returns the file's top-level mapping, or nil when it doesn't exist.
func (c *FileCache) Load(path string) (*yamlx.Map, error) {
	c.mu.Lock()
	f, ok := c.files[path]
	if !ok {
		f = &cachedFile{}
		c.files[path] = f
	}
	c.mu.Unlock()
	f.once.Do(func() {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil {
			f.err = err
			return
		}
		v, err := yamlx.DecodeOrdered(b, path)
		if err != nil {
			f.err = err
			return
		}
		switch t := v.(type) {
		case nil:
			f.data = yamlx.NewMap(0)
		case *yamlx.Map:
			f.data = t
		default:
			f.err = &yamlx.Error{File: path, Msg: fmt.Sprintf("top level must be a mapping, found %s", yamlx.TypeName(v))}
		}
	})
	return f.data, f.err
}
