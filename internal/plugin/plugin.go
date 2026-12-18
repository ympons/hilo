// Package plugin installs, verifies and runs hilo plugins.
package plugin

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

var (
	rxName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	rxScheme = regexp.MustCompile(`^\w+$`)
	rxEnv    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\*?$`)
)

// Plugin is a declared plugin with its verified manifest.
type Plugin struct {
	Decl     config.PluginDecl
	Manifest pluginsdk.Manifest
	Dir      string
	Exec     string
}

// ErrNotInstalled reports a declared plugin missing from the plugin directory.
var ErrNotInstalled = errors.New("plugin is not installed")

// DataDir is where downloaded plugins are extracted.
func DataDir(getenv func(string) (string, bool)) (string, error) {
	if d, ok := getenv("XDG_DATA_HOME"); ok && d != "" {
		return filepath.Join(d, "hilo", "plugins"), nil
	}
	home, ok := getenv("HOME")
	if !ok || home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = h
	}
	return filepath.Join(home, ".local", "share", "hilo", "plugins"), nil
}

// Checksum returns the sha256 a declared source plugin must have here.
func Checksum(d config.PluginDecl) (string, error) {
	sum := strings.ToLower(d.SHA256.For(runtime.GOOS, runtime.GOARCH))
	if sum == "" {
		return "", fmt.Errorf("plugin %s has no sha256 for %s/%s", d.Name, runtime.GOOS, runtime.GOARCH)
	}
	return sum, nil
}

// Location is the directory a declared plugin is loaded from.
func Location(cfg *config.Config, d config.PluginDecl, getenv func(string) (string, bool)) (string, error) {
	if d.Path != "" {
		return cfg.Path(d.Path), nil
	}
	sum, err := Checksum(d)
	if err != nil {
		return "", err
	}
	base, err := DataDir(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, d.Name, sum), nil
}

// Load reads and verifies every declared plugin.
func Load(cfg *config.Config, getenv func(string) (string, bool)) ([]*Plugin, error) {
	var out []*Plugin
	schemes := map[string]string{}
	for _, d := range cfg.Plugins {
		p, err := LoadOne(cfg, d, getenv)
		if err != nil {
			return nil, err
		}
		for _, s := range p.Manifest.Schemes {
			if other, dup := schemes[s]; dup {
				return nil, fmt.Errorf("plugins %s and %s both provide scheme %s", other, p.Decl.Name, s)
			}
			schemes[s] = p.Decl.Name
		}
		out = append(out, p)
	}
	return out, nil
}

// LoadOne reads and verifies one declared plugin.
func LoadOne(cfg *config.Config, d config.PluginDecl, getenv func(string) (string, bool)) (*Plugin, error) {
	dir, err := Location(cfg, d, getenv)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if d.Path != "" {
			return nil, fmt.Errorf("plugin %s: %s does not exist", d.Name, dir)
		}
		return nil, fmt.Errorf("plugin %s: %w; run `hilo plugin install`", d.Name, ErrNotInstalled)
	}
	m, err := ReadManifest(dir)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: %w", d.Name, err)
	}
	if m.Name != d.Name {
		return nil, fmt.Errorf("plugin %s: manifest names it %q", d.Name, m.Name)
	}
	exe, err := within(dir, m.Exec)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: exec: %w", d.Name, err)
	}
	st, err := os.Stat(exe)
	if err != nil {
		return nil, fmt.Errorf("plugin %s: exec: %w", d.Name, err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("plugin %s: exec %s is not an executable file", d.Name, m.Exec)
	}
	return &Plugin{Decl: d, Manifest: m, Dir: dir, Exec: exe}, nil
}

// ReadManifest decodes and validates dir/hilo-plugin.yaml.
func ReadManifest(dir string) (pluginsdk.Manifest, error) {
	var m pluginsdk.Manifest
	raw, err := os.ReadFile(filepath.Join(dir, pluginsdk.ManifestFile))
	if err != nil {
		return m, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("%s: %w", pluginsdk.ManifestFile, err)
	}
	return m, ValidateManifest(m)
}

// ValidateManifest checks a manifest against protocol version 1.
func ValidateManifest(m pluginsdk.Manifest) error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }
	if m.APIVersion != config.APIVersion {
		add("apiVersion must be %s", config.APIVersion)
	}
	if !rxName.MatchString(m.Name) {
		add("invalid name %q", m.Name)
	}
	if m.Protocol != pluginsdk.Protocol {
		add("plugin speaks protocol %d, hilo speaks %d", m.Protocol, pluginsdk.Protocol)
	}
	if m.Exec == "" {
		add("exec is required")
	}
	for _, e := range m.Env {
		if !rxEnv.MatchString(e) {
			add("env: invalid variable %q", e)
		}
	}
	switch m.Kind {
	case pluginsdk.KindCommand:
		if len(m.Schemes) > 0 || len(m.Events) > 0 {
			add("a command plugin has no schemes or events")
		}
	case pluginsdk.KindSecrets:
		if len(m.Schemes) == 0 {
			add("a secrets plugin needs schemes")
		}
		for _, s := range m.Schemes {
			if !rxScheme.MatchString(s) {
				add("invalid scheme %q", s)
			}
		}
		if len(m.Events) > 0 {
			add("a secrets plugin has no events")
		}
	case pluginsdk.KindHook:
		if len(m.Events) == 0 {
			add("a hook plugin needs events")
		}
		for _, e := range m.Events {
			if !slices.Contains([]string{pluginsdk.EventPostRender, pluginsdk.EventPreDeploy, pluginsdk.EventPostDeploy}, e) {
				add("unknown event %q", e)
			}
		}
		if len(m.Schemes) > 0 {
			add("a hook plugin has no schemes")
		}
	default:
		add("kind must be command, secrets or hook, not %q", m.Kind)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s: %s", pluginsdk.ManifestFile, strings.Join(errs, "; "))
	}
	return nil
}

func within(dir, rel string) (string, error) {
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("%s is absolute", rel)
	}
	p := filepath.Join(dir, filepath.FromSlash(rel))
	r, err := filepath.Rel(dir, p)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s leaves the plugin directory", rel)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	r, err = filepath.Rel(realDir, real)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s resolves outside the plugin directory", rel)
	}
	return p, nil
}

// Env is the context hilo passes to plugins.
type Env struct {
	Getenv   func(string) (string, bool)
	Bin      string
	Config   string
	Root     string
	LogLevel string
	Target   []byte
}

var baseEnv = []string{"PATH", "HOME", "LANG", "TZ", "TMPDIR", "TERM", "NO_COLOR"}

// Environ builds the allowlisted environment for p.
func (p *Plugin) Environ(e Env) []string {
	var out []string
	seen := map[string]bool{}
	add := func(k, v string) {
		if !seen[k] {
			seen[k] = true
			out = append(out, k+"="+v)
		}
	}
	all := os.Environ()
	lookup := func(name string) {
		if v, ok := e.Getenv(name); ok {
			add(name, v)
		}
	}
	prefixed := func(prefix string) {
		for _, kv := range all {
			k, _, _ := strings.Cut(kv, "=")
			if strings.HasPrefix(k, prefix) {
				lookup(k)
			}
		}
	}
	for _, k := range baseEnv {
		lookup(k)
	}
	prefixed("LC_")
	for _, k := range p.Manifest.Env {
		if strings.HasSuffix(k, "*") {
			prefixed(strings.TrimSuffix(k, "*"))
		} else {
			lookup(k)
		}
	}
	set := func(k, v string) {
		seen[k] = false
		out = slices.DeleteFunc(out, func(kv string) bool { return strings.HasPrefix(kv, k+"=") })
		add(k, v)
	}
	set(pluginsdk.EnvBin, e.Bin)
	set(pluginsdk.EnvConfig, e.Config)
	set(pluginsdk.EnvRoot, e.Root)
	set(pluginsdk.EnvProtocol, strconv.Itoa(pluginsdk.Protocol))
	set(pluginsdk.EnvLogLevel, e.LogLevel)
	if len(e.Target) > 0 {
		set(pluginsdk.EnvTarget, string(e.Target))
	}
	return out
}

// Has reports whether a hook plugin handles event.
func (p *Plugin) Has(event string) bool {
	return p.Manifest.Kind == pluginsdk.KindHook && slices.Contains(p.Manifest.Events, event)
}
