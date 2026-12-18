package hiera

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ympons/hilo/internal/yamlx"
)

func FuzzInterpolate(f *testing.F) {
	seeds := [][2]string{
		{"%{hiera('b')}", "%{hiera('a')}"},
		{"%{alias('l')}", "x%{alias('m')}y"},
		{"%{literal('%')}%{literal('%')}", "%{literal('%')}{a}"},
		{"%{scope('x')}%{::x}%{x.y}", "%{scope(\"x\")}"},
		{"%{", "%{}}%{''}%{\"::\"}"},
		{"%{hiera('m.k')}", "%{hiera(\"m\".k)}"},
		{"%{bogus('a')}", "%{hiera(a)}"},
		{"%{hiera('a..b')}", "%{alias('nope')}"},
		{"%{hiera('l.0')}%{hiera('l.1')}", "%{hiera('m.'k'')}"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, a, b string) {
		m := yamlx.NewMap(4)
		m.Set("a", a)
		m.Set("b", b)
		inner := yamlx.NewMap(2)
		inner.Set("k", a)
		inner.Set(b, "v")
		m.Set("m", inner)
		m.Set("l", []any{b, a, 1})
		before := yamlx.Plain(Clone(m))
		cache := NewFileCache()
		entry := &cachedFile{data: m}
		entry.once.Do(func() {})
		cache.files[filepath.Join(dir, "common.yaml")] = entry
		e, err := New(Options{DataDir: dir, Hierarchy: []string{"common"}, Scope: map[string]string{"x": "1"}, Cache: cache})
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"a", "b", "m", "l", "m.k", "l.0"} {
			for _, spec := range []Spec{{Strategy: First}, {Strategy: Deep, ShallowOverlay: true, MergeHashArrays: true}} {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _, err := e.LookupOrdered(ctx, key, spec)
				cancel()
				if errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("lookup %q with a=%q b=%q did not finish", key, a, b)
				}
			}
		}
		if !Equal(yamlx.Ordered(before), yamlx.Ordered(yamlx.Plain(m))) {
			t.Fatal("lookups must not change the data")
		}
	})
}
