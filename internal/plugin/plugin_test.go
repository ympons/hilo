package plugin

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

func put(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestDataDir(t *testing.T) {
	d, err := DataDir(mapEnv(map[string]string{"XDG_DATA_HOME": "/xdg", "HOME": "/home/u"}))
	if err != nil || d != filepath.Join("/xdg", "hilo", "plugins") {
		t.Fatalf("xdg: %s %v", d, err)
	}
	d, err = DataDir(mapEnv(map[string]string{"XDG_DATA_HOME": "", "HOME": "/home/u"}))
	if err != nil || d != filepath.Join("/home/u", ".local", "share", "hilo", "plugins") {
		t.Fatalf("home: %s %v", d, err)
	}
	home, herr := os.UserHomeDir()
	d, err = DataDir(mapEnv(nil))
	if herr == nil && (err != nil || d != filepath.Join(home, ".local", "share", "hilo", "plugins")) {
		t.Fatalf("fallback: %s %v", d, err)
	}
}

func TestChecksumAndLocation(t *testing.T) {
	cfg := &config.Config{Dir: "/repo"}
	env := mapEnv(map[string]string{"XDG_DATA_HOME": "/xdg"})
	d := config.PluginDecl{Name: "p", Source: "https://x/p.tgz", SHA256: config.Checksum{"*": strings.Repeat("AB", 32)}}
	s, err := Checksum(d)
	if err != nil || s != strings.Repeat("ab", 32) {
		t.Fatalf("Checksum = %s %v", s, err)
	}
	loc, err := Location(cfg, d, env)
	if err != nil || loc != filepath.Join("/xdg", "hilo", "plugins", "p", strings.Repeat("ab", 32)) {
		t.Fatalf("Location = %s %v", loc, err)
	}
	loc, err = Location(cfg, config.PluginDecl{Name: "p", Path: "plugins/p"}, env)
	if err != nil || loc != filepath.Join("/repo", "plugins", "p") {
		t.Fatalf("path Location = %s %v", loc, err)
	}
	if _, err := Location(cfg, config.PluginDecl{Name: "p", Source: "x"}, env); err == nil {
		t.Fatal("no checksum accepted")
	}
}

const goodManifest = "apiVersion: hilo/v1\nname: %s\nversion: 1.0.0\nkind: %s\nprotocol: 1\nexec: bin/run\n"

func TestValidateManifest(t *testing.T) {
	base := pluginsdk.Manifest{APIVersion: "hilo/v1", Name: "p", Version: "1", Protocol: 1, Exec: "run"}
	with := func(f func(*pluginsdk.Manifest)) pluginsdk.Manifest {
		m := base
		f(&m)
		return m
	}
	ok := []pluginsdk.Manifest{
		with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Env = []string{"A", "B_*", "_x1"} }),
		with(func(m *pluginsdk.Manifest) { m.Kind = "secrets"; m.Schemes = []string{"VAULT", "gcp_kms"} }),
		with(func(m *pluginsdk.Manifest) {
			m.Kind = "hook"
			m.Events = []string{"post-render", "pre-deploy", "post-deploy"}
		}),
		with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Name = "a-1-b" }),
	}
	for _, m := range ok {
		if err := ValidateManifest(m); err != nil {
			t.Errorf("%+v: %v", m, err)
		}
	}
	bad := map[string]pluginsdk.Manifest{
		"apiVersion must be hilo/v1":                with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.APIVersion = "v2" }),
		`invalid name "P"`:                          with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Name = "P" }),
		`invalid name "-p"`:                         with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Name = "-p" }),
		"plugin speaks protocol 2, hilo speaks 1":   with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Protocol = 2 }),
		"exec is required":                          with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Exec = "" }),
		`env: invalid variable "A*B"`:               with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Env = []string{"A*B"} }),
		`env: invalid variable "*"`:                 with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Env = []string{"*"} }),
		`env: invalid variable "1A"`:                with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Env = []string{"1A"} }),
		"a command plugin has no schemes or events": with(func(m *pluginsdk.Manifest) { m.Kind = "command"; m.Schemes = []string{"X"} }),
		"a secrets plugin needs schemes":            with(func(m *pluginsdk.Manifest) { m.Kind = "secrets" }),
		`invalid scheme "A-B"`:                      with(func(m *pluginsdk.Manifest) { m.Kind = "secrets"; m.Schemes = []string{"A-B"} }),
		"a secrets plugin has no events": with(func(m *pluginsdk.Manifest) {
			m.Kind = "secrets"
			m.Schemes = []string{"X"}
			m.Events = []string{"pre-deploy"}
		}),
		"a hook plugin needs events": with(func(m *pluginsdk.Manifest) { m.Kind = "hook" }),
		`unknown event "pre-render"`: with(func(m *pluginsdk.Manifest) { m.Kind = "hook"; m.Events = []string{"pre-render"} }),
		"a hook plugin has no schemes": with(func(m *pluginsdk.Manifest) {
			m.Kind = "hook"
			m.Events = []string{"pre-deploy"}
			m.Schemes = []string{"X"}
		}),
		`kind must be command, secrets or hook, not`: with(func(m *pluginsdk.Manifest) { m.Kind = "widget" }),
	}
	for want, m := range bad {
		err := ValidateManifest(m)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), "hilo-plugin.yaml: ") {
			t.Errorf("%+v: err = %v, want %q", m, err, want)
		}
	}
	err := ValidateManifest(pluginsdk.Manifest{})
	if err == nil || strings.Count(err.Error(), ";") < 3 {
		t.Fatalf("all problems should be listed: %v", err)
	}
}

func TestReadManifest(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "hilo-plugin.yaml"), "apiVersion: hilo/v1\nname: p\nversion: 1.0.0\nkind: secrets\nprotocol: 1\nexec: run\nschemes: [A]\ndescription: d\nenv: [X]\n", 0o644)
	m, err := ReadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "p" || m.Kind != "secrets" || !slices.Equal(m.Schemes, []string{"A"}) || m.Description != "d" || !slices.Equal(m.Env, []string{"X"}) {
		t.Fatalf("m = %+v", m)
	}
	for name, content := range map[string]string{
		"unknown field": "apiVersion: hilo/v1\nname: p\nversion: 1\nkind: command\nprotocol: 1\nexec: run\nexecs: x\n",
		"bad yaml":      "name: [\n",
		"wrong type":    "apiVersion: hilo/v1\nname: p\nkind: command\nprotocol: one\nexec: run\n",
		"invalid":       "apiVersion: hilo/v1\nname: p\nkind: command\nprotocol: 1\n",
	} {
		put(t, filepath.Join(dir, "hilo-plugin.yaml"), content, 0o644)
		if _, err := ReadManifest(dir); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := ReadManifest(t.TempDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing manifest: %v", err)
	}
}

func pathPlugin(t *testing.T, root, name, kind, extra string) {
	t.Helper()
	dir := filepath.Join(root, "plugins", name)
	put(t, filepath.Join(dir, "hilo-plugin.yaml"), strings.ReplaceAll(strings.Replace(goodManifest, "%s", name, 1), "%s", kind)+extra, 0o644)
	put(t, filepath.Join(dir, "bin", "run"), "#!/bin/sh\n", 0o755)
}

func TestLoad(t *testing.T) {
	root := t.TempDir()
	pathPlugin(t, root, "a", "secrets", "schemes: [X, Y]\n")
	pathPlugin(t, root, "b", "hook", "events: [pre-deploy]\n")
	pathPlugin(t, root, "c", "secrets", "schemes: [Y]\n")
	cfg := &config.Config{Dir: root, Plugins: []config.PluginDecl{{Name: "a", Path: "plugins/a"}, {Name: "b", Path: "plugins/b"}}}
	ps, err := Load(cfg, mapEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[0].Decl.Name != "a" || ps[1].Decl.Name != "b" || ps[0].Exec != filepath.Join(root, "plugins", "a", "bin", "run") {
		t.Fatalf("ps = %+v", ps)
	}
	if !ps[1].Has("pre-deploy") || ps[1].Has("post-deploy") || ps[0].Has("pre-deploy") {
		t.Fatal("Has")
	}

	cfg.Plugins = append(cfg.Plugins, config.PluginDecl{Name: "c", Path: "plugins/c"})
	if _, err := Load(cfg, mapEnv(nil)); err == nil || err.Error() != "plugins a and c both provide scheme Y" {
		t.Fatalf("duplicate scheme: %v", err)
	}

	cfg.Plugins = []config.PluginDecl{{Name: "z", Source: "https://x/z.tgz", SHA256: config.Checksum{"*": strings.Repeat("0", 64)}}}
	_, err = Load(cfg, mapEnv(map[string]string{"XDG_DATA_HOME": t.TempDir()}))
	if !errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "hilo plugin install") {
		t.Fatalf("not installed: %v", err)
	}

	cfg.Plugins = []config.PluginDecl{{Name: "z", Path: "plugins/z"}}
	if _, err := Load(cfg, mapEnv(nil)); err == nil || errors.Is(err, ErrNotInstalled) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing path: %v", err)
	}

	cfg.Plugins = []config.PluginDecl{{Name: "b", Path: "plugins/a"}}
	if _, err := Load(cfg, mapEnv(nil)); err == nil || !strings.Contains(err.Error(), `manifest names it "a"`) {
		t.Fatalf("name mismatch: %v", err)
	}
}

func TestLoadExec(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	put(t, outside, "#!/bin/sh\n", 0o755)
	cases := map[string]struct {
		exec  string
		setup func(dir string)
		want  string
	}{
		"dotdot":         {"../outside", nil, "leaves the plugin directory"},
		"absolute":       {outside, nil, "is absolute"},
		"missing":        {"bin/nope", nil, "no such file"},
		"not executable": {"bin/data", func(d string) { put(t, filepath.Join(d, "bin", "data"), "x", 0o644) }, "not an executable file"},
		"directory":      {"bin", nil, "not an executable file"},
		"link outside":   {"bin/link", func(d string) { os.Symlink(outside, filepath.Join(d, "bin", "link")) }, "resolves outside the plugin directory"},
		"dir link":       {"lib/outside", func(d string) { os.Symlink(root, filepath.Join(d, "lib")) }, "resolves outside the plugin directory"},
		"link inside":    {"bin/alias", func(d string) { os.Symlink("run", filepath.Join(d, "bin", "alias")) }, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pname := strings.ReplaceAll(name, " ", "-")
			dir := filepath.Join(root, "plugins", pname)
			put(t, filepath.Join(dir, "hilo-plugin.yaml"), strings.Replace(strings.Replace(goodManifest, "%s", pname, 1), "%s", "command", 1)+"", 0o644)
			put(t, filepath.Join(dir, "bin", "run"), "#!/bin/sh\n", 0o755)
			m, _ := os.ReadFile(filepath.Join(dir, "hilo-plugin.yaml"))
			put(t, filepath.Join(dir, "hilo-plugin.yaml"), strings.Replace(string(m), "exec: bin/run", "exec: "+tc.exec, 1), 0o644)
			if tc.setup != nil {
				tc.setup(dir)
			}
			cfg := &config.Config{Dir: root}
			p, err := LoadOne(cfg, config.PluginDecl{Name: pname, Path: "plugins/" + pname}, mapEnv(nil))
			if tc.want == "" {
				if err != nil || p.Exec != filepath.Join(dir, tc.exec) {
					t.Fatalf("p = %+v, err = %v", p, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func envMap(kvs []string) map[string]string {
	m := map[string]string{}
	for _, kv := range kvs {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := m[k]; dup {
			panic("duplicate " + k)
		}
		m[k] = v
	}
	return m
}

func TestEnviron(t *testing.T) {
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k != "" {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	for k, v := range map[string]string{
		"PATH": "/bin", "HOME": "/home/u", "LANG": "C", "TZ": "UTC", "TMPDIR": "/tmp", "TERM": "xterm", "NO_COLOR": "1",
		"LC_ALL": "C", "LC_CTYPE": "UTF-8",
		"AWS_SECRET_ACCESS_KEY": "nope", "GITHUB_TOKEN": "nope", "SECRET": "nope",
		"VAULT_ADDR": "https://v", "VAULT_TOKEN": "tok", "VAULTX": "nope-without-underscore",
		"EXACT": "yes", "EXACTLY": "nope",
		"HILO_TARGET": "spoofed", "HILO_BIN": "spoofed", "HILO_OTHER": "nope",
	} {
		t.Setenv(k, v)
	}
	p := &Plugin{Manifest: pluginsdk.Manifest{Env: []string{"VAULT_*", "EXACT", "MISSING", "HILO_BIN"}}}
	e := Env{Getenv: os.LookupEnv, Bin: "/usr/bin/hilo", Config: "/r/hilo.yaml", Root: "/r", LogLevel: "debug"}
	got := envMap(p.Environ(e))
	want := map[string]string{
		"PATH": "/bin", "HOME": "/home/u", "LANG": "C", "TZ": "UTC", "TMPDIR": "/tmp", "TERM": "xterm", "NO_COLOR": "1",
		"LC_ALL": "C", "LC_CTYPE": "UTF-8",
		"VAULT_ADDR": "https://v", "VAULT_TOKEN": "tok", "EXACT": "yes",
		"HILO_BIN": "/usr/bin/hilo", "HILO_CONFIG": "/r/hilo.yaml", "HILO_ROOT": "/r", "HILO_PROTOCOL": "1", "HILO_LOG_LEVEL": "debug",
	}
	if len(got) != len(want) {
		t.Errorf("got %d vars, want %d", len(got), len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("leaked %s", k)
		}
	}

	e.Target = []byte(`{"name":"stg"}`)
	got = envMap(p.Environ(e))
	if got["HILO_TARGET"] != `{"name":"stg"}` {
		t.Fatalf("HILO_TARGET = %q", got["HILO_TARGET"])
	}
}

func TestEnvironUsesGetenv(t *testing.T) {
	t.Setenv("ONLY_IN_PROCESS", "real")
	p := &Plugin{Manifest: pluginsdk.Manifest{Env: []string{"ONLY_IN_PROCESS", "INJECTED"}}}
	got := envMap(p.Environ(Env{Getenv: mapEnv(map[string]string{"INJECTED": "v", "PATH": "/p"})}))
	if got["INJECTED"] != "v" || got["PATH"] != "/p" {
		t.Fatalf("got %v", got)
	}
	if _, ok := got["ONLY_IN_PROCESS"]; ok {
		t.Fatalf("read the process environment instead of Getenv: %v", got)
	}
}
