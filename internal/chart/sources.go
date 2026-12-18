package chart

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// File is one chart source or shared template.
type File struct {
	Rel  string
	Path string
	Data []byte
}

type Sources struct {
	Meta      []File
	Files     []File
	Templates []File
}

type SourceOptions struct {
	ChartsDir    string
	Chart        string
	TemplatesDir string
	Ignore       []string
	File         string
}

// Collect gathers chart sources and shared templates in path order.
func Collect(o SourceOptions) (*Sources, error) {
	s := &Sources{}
	if o.ChartsDir != "" {
		dir := filepath.Join(o.ChartsDir, o.Chart)
		fi, err := os.Stat(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("chart %q: no sources at %s", o.Chart, dir)
			}
			return nil, err
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("chart %q: %s is not a directory", o.Chart, dir)
		}
		var filter *regexp.Regexp
		if o.File != "" {
			prefix := "/"
			if strings.HasPrefix(o.File, "/") {
				prefix = ""
			}
			filter = regexp.MustCompile(regexp.QuoteMeta(prefix+o.File) + `[^/]*$`)
		}
		err = walk(dir, func(rel, p string) error {
			if ignored(o.Ignore, rel) {
				return nil
			}
			if strings.HasSuffix(rel, ".tgz") {
				return fmt.Errorf("%s: chart archives are not supported; add it to chart.ignore or remove it", p)
			}
			if filter != nil && !filter.MatchString("/"+o.Chart+"/"+rel) {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			f := File{Rel: rel, Path: p, Data: data}
			if rel == "Chart.yaml" || rel == "Chart.yml" {
				s.Meta = append(s.Meta, f)
			} else {
				s.Files = append(s.Files, f)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if o.TemplatesDir != "" {
		if _, err := os.Stat(o.TemplatesDir); err != nil {
			return nil, fmt.Errorf("shared templates: %w", err)
		}
		err := walk(o.TemplatesDir, func(rel, p string) error {
			switch path.Ext(rel) {
			case ".yaml", ".yml", ".tpl":
			default:
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s.Templates = append(s.Templates, File{Rel: rel, Path: p, Data: data})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

// walk visits regular files depth first, entries sorted by name, skipping
// hidden files and directories.
func walk(root string, fn func(rel, p string) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() && !regularFile(p) {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		return fn(filepath.ToSlash(rel), p)
	})
}

func ignored(globs []string, rel string) bool {
	for _, g := range globs {
		target := rel
		if !strings.Contains(g, "/") {
			target = path.Base(rel)
		}
		if ok, _ := path.Match(g, target); ok {
			return true
		}
	}
	return false
}

func regularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}
