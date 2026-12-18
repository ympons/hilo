package plugin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/secrets"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

func TestHostSchemes(t *testing.T) {
	h := newHarness(t)
	starts := filepath.Join(t.TempDir(), "starts")
	t.Setenv("HILO_FAKE_STARTS", starts)
	t.Setenv("HILO_FAKE_SCHEMES", "T U")
	sec := fakePlugin(t, "sdk", pluginsdk.KindSecrets, "T", "U")
	host := &Host{Plugins: []*Plugin{sec}, Env: h.env, Logger: h.log, Redactor: h.redact}
	reg := secrets.NewRegistry("T", h.redact)
	if err := host.RegisterSchemes(reg); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(reg.Names(), ","); got != "T,U" {
		t.Fatalf("names = %s", got)
	}
	if _, err := os.Stat(starts); !os.IsNotExist(err) {
		t.Fatal("plugin started before first use")
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := []string{"T", "U"}[i%2]
			s, err := reg.Scheme(context.Background(), name)
			if err != nil {
				t.Error(err)
				return
			}
			if s.Name() != name {
				t.Errorf("Name = %s", s.Name())
			}
			pt, err := s.Decrypt(context.Background(), []byte("v"))
			if err != nil || string(pt) != name+":v" {
				t.Errorf("Decrypt = %q %v", pt, err)
			}
		}()
	}
	wg.Wait()
	tok, err := reg.Encrypt(context.Background(), "U", []byte("p"))
	if err != nil || tok != secrets.Format("U", []byte("enc-U:p")) {
		t.Fatalf("Encrypt = %s %v", tok, err)
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(starts)
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("plugin started %d times", n)
	}
	if err := host.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if err := host.RegisterSchemes(reg); err == nil {
		t.Fatal("registered T twice")
	}
}

func TestHostStartError(t *testing.T) {
	h := newHarness(t)
	t.Setenv("HILO_FAKE_SCHEMES", "OTHER")
	host := &Host{Plugins: []*Plugin{fakePlugin(t, "sdk", pluginsdk.KindSecrets, "T")}, Env: h.env, Logger: h.log, Redactor: h.redact}
	reg := secrets.NewRegistry("", h.redact)
	if err := host.RegisterSchemes(reg); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := reg.Scheme(context.Background(), "T"); err == nil || !strings.Contains(err.Error(), "does not provide it") {
			t.Fatalf("err = %v", err)
		}
	}
	if err := host.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHostLookups(t *testing.T) {
	mk := func(name, kind string, events ...string) *Plugin {
		return &Plugin{Decl: config.PluginDecl{Name: name}, Manifest: pluginsdk.Manifest{Name: name, Kind: kind, Events: events}}
	}
	host := &Host{Plugins: []*Plugin{
		mk("a", pluginsdk.KindHook, pluginsdk.EventPreDeploy),
		mk("greet", pluginsdk.KindCommand),
		mk("b", pluginsdk.KindHook, pluginsdk.EventPostDeploy, pluginsdk.EventPreDeploy),
		mk("s", pluginsdk.KindSecrets),
	}}
	if c := host.Command("greet"); c == nil || c.Decl.Name != "greet" {
		t.Fatalf("Command = %v", c)
	}
	if host.Command("a") != nil || host.Command("nope") != nil {
		t.Fatal("Command matched a non-command plugin")
	}
	names := func(ps []*Plugin) string {
		var out []string
		for _, p := range ps {
			out = append(out, p.Decl.Name)
		}
		return strings.Join(out, ",")
	}
	if got := names(host.Hooks(pluginsdk.EventPreDeploy)); got != "a,b" {
		t.Fatalf("pre-deploy = %s", got)
	}
	if got := names(host.Hooks(pluginsdk.EventPostRender)); got != "" {
		t.Fatalf("post-render = %s", got)
	}
	if err := (&Host{}).Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHostPostRenderers(t *testing.T) {
	h := newHarness(t)
	hook := fakePlugin(t, "hook", pluginsdk.KindHook)
	host := &Host{Plugins: []*Plugin{hook, hook}, Env: h.env, Logger: h.log, Redactor: h.redact}
	prs := host.PostRenderers([]byte(`{"name":"prod"}`), nil)
	if len(prs) != 2 {
		t.Fatalf("got %d post-renderers", len(prs))
	}
	out := []byte("x: 1\n")
	for _, pr := range prs {
		var err error
		if out, err = pr(context.Background(), out); err != nil {
			t.Fatal(err)
		}
	}
	if string(out) != "x: 1\n---\nadded-for: prod\n---\nadded-for: prod\n" {
		t.Fatalf("out = %q", out)
	}
	if host.Env.Target != nil {
		t.Fatal("PostRenderers changed the host env")
	}
	if !strings.Contains(h.logs.String(), "rendered with [REDACTED]") {
		t.Fatalf("hook stderr not logged with the host logger: %s", h.logs)
	}
}
