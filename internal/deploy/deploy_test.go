package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	chartcommon "helm.sh/helm/v4/pkg/chart/common"
	hchart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	ri "helm.sh/helm/v4/pkg/release"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/client-go/rest"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/facts"
	kubepkg "github.com/ympons/hilo/internal/kube"
	"github.com/ympons/hilo/internal/ops"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/target"
	"github.com/ympons/hilo/internal/yamlx"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

func TestUnitString(t *testing.T) {
	if got := (Unit{App: "web", Namespace: "team"}).String(); got != "web → team" {
		t.Fatal(got)
	}
	if got := (Unit{App: "web", Namespace: "team", Target: newTarget("stg", "staging", "team", false)}).String(); got != "web → stg/team" {
		t.Fatal(got)
	}
}

func TestSummary(t *testing.T) {
	var b bytes.Buffer
	Summary(&b, []Result{
		{Unit: "web → team", Status: Deployed, Release: "web", Revision: 3},
		{Unit: "api → stg/team", Status: Failed, Release: "api", Error: "upgrade failed\nlong details"},
		{Unit: "cron → team", Status: Unchanged, Release: "cron"},
		{Unit: "jobs → team", Status: NotStarted},
	})
	want := "" +
		"UNIT            STATUS       DETAIL\n" +
		"web → team      deployed     release web revision 3\n" +
		"api → stg/team  failed       upgrade failed\n" +
		"cron → team     unchanged    release cron\n" +
		"jobs → team     not started  \n"
	if b.String() != want {
		t.Fatalf("Summary:\n%s\nwant:\n%s", b.String(), want)
	}
	b.Reset()
	Summary(&b, nil)
	if b.String() != "UNIT  STATUS       DETAIL\n" {
		t.Fatalf("empty summary = %q", b.String())
	}
}

func TestErr(t *testing.T) {
	ok := Result{Status: Deployed}
	for _, c := range []struct {
		name    string
		results []Result
		msg     string
		code    int
	}{
		{"none", nil, "", output.ExitOK},
		{"all good", []Result{ok, {Status: DryRun}, {Status: Unchanged}}, "", output.ExitOK},
		{"single failure", []Result{{Status: Failed, Error: "boom"}}, "boom", output.ExitFailure},
		{"single not started", []Result{{Status: NotStarted}}, "not started", output.ExitFailure},
		{"partial", []Result{ok, {Status: Failed, Error: "x"}, {Status: NotStarted}}, "2 of 3 units failed or did not start", output.ExitPartial},
		{"all failed", []Result{{Status: Failed, Error: "x"}, {Status: Failed, Error: "y"}}, "2 of 2 units failed or did not start", output.ExitPartial},
	} {
		err := Err(c.results)
		if c.msg == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err == nil || err.Error() != c.msg || output.ExitCode(err) != c.code {
			t.Errorf("%s: err %v code %d, want %q code %d", c.name, err, output.ExitCode(err), c.msg, c.code)
		}
	}
}

func TestStrategies(t *testing.T) {
	for in, want := range map[string]kube.WaitStrategy{
		"legacy":   kube.LegacyStrategy,
		"hookOnly": kube.HookOnlyStrategy,
		"watcher":  kube.StatusWatcherStrategy,
		"":         kube.StatusWatcherStrategy,
	} {
		if got := WaitStrategy(in); got != want {
			t.Errorf("WaitStrategy(%q) = %v, want %v", in, got, want)
		}
	}
	for in, want := range map[string]action.DryRunStrategy{
		"client": action.DryRunClient,
		"server": action.DryRunServer,
		"":       action.DryRunNone,
		"none":   action.DryRunNone,
	} {
		if got := dryRunStrategy(in); got != want {
			t.Errorf("dryRunStrategy(%q) = %v, want %v", in, got, want)
		}
	}
}

func helmRelease(name string, version int, status rcommon.Status, appVersion string) *release.Release {
	return &release.Release{
		Name: name, Namespace: "team", Version: version,
		Info:  &release.Info{Status: status},
		Chart: &hchart.Chart{Metadata: &hchart.Metadata{APIVersion: "v2", Name: name, Version: "1.0.0", AppVersion: appVersion}},
	}
}

func TestUnchanged(t *testing.T) {
	r := helmRelease("web", 1, rcommon.StatusDeployed, "1.2.3")
	for _, c := range []struct {
		cur  *release.Release
		app  string
		want bool
	}{
		{nil, "1.2.3", false},
		{&release.Release{}, "1.2.3", false},
		{&release.Release{Chart: &hchart.Chart{}}, "", false},
		{r, "1.2.3", true},
		{r, "1.2.4", false},
	} {
		if got := unchanged(c.cur, c.app); got != c.want {
			t.Errorf("unchanged(%v, %q) = %v", c.cur, c.app, got)
		}
	}
}

func TestLastUninstalled(t *testing.T) {
	for _, c := range []struct {
		versions []ri.Releaser
		want     bool
	}{
		{nil, false},
		{[]ri.Releaser{helmRelease("a", 1, rcommon.StatusUninstalled, "")}, true},
		{[]ri.Releaser{helmRelease("a", 2, rcommon.StatusUninstalled, ""), helmRelease("a", 1, rcommon.StatusDeployed, "")}, true},
		{[]ri.Releaser{helmRelease("a", 1, rcommon.StatusUninstalled, ""), helmRelease("a", 2, rcommon.StatusDeployed, "")}, false},
		{[]ri.Releaser{&release.Release{Version: 1}}, false},
	} {
		if got := lastUninstalled(c.versions); got != c.want {
			t.Errorf("lastUninstalled(%d versions) = %v", len(c.versions), got)
		}
	}
}

type failingQuery struct{ *driver.Memory }

func (failingQuery) Query(map[string]string) ([]ri.Releaser, error) {
	return nil, errors.New("storage down")
}

func fakeConfig(t *testing.T, d driver.Driver) *action.Configuration {
	t.Helper()
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(slog.DiscardHandler))
	if d == nil {
		mem := driver.NewMemory()
		mem.SetNamespace("team")
		d = mem
	}
	cfg.Releases = storage.Init(d)
	cfg.KubeClient = &kubefake.PrintingKubeClient{Out: io.Discard}
	cfg.Capabilities = chartcommon.DefaultCapabilities
	return cfg
}

func testChart(appVersion string) *hchart.Chart {
	return &hchart.Chart{
		Metadata: &hchart.Metadata{APIVersion: "v2", Name: "web", Version: "1.0.0", AppVersion: appVersion},
		Templates: []*chartcommon.File{{
			Name:    "templates/cm.yaml",
			ModTime: time.Unix(0, 0),
			Data:    []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: web\ndata:\n  greeting: {{ .Values.greeting | quote }}\n"),
		}},
	}
}

func TestCurrentDeployed(t *testing.T) {
	cfg := fakeConfig(t, nil)
	if r, err := CurrentDeployed(cfg, "web"); r != nil || err != nil {
		t.Fatalf("missing release: %v %v", r, err)
	}
	for _, r := range []*release.Release{helmRelease("web", 1, rcommon.StatusDeployed, "1"), helmRelease("api", 1, rcommon.StatusFailed, "1")} {
		if err := cfg.Releases.Create(r); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := CurrentDeployed(cfg, "web"); err != nil || r == nil || r.Version != 1 {
		t.Fatalf("deployed: %v %v", r, err)
	}
	if r, err := CurrentDeployed(cfg, "api"); r != nil || err != nil {
		t.Fatalf("failed release: %v %v", r, err)
	}
}

func TestUpgradeOrInstall(t *testing.T) {
	ctx := context.Background()
	cfg := fakeConfig(t, nil)
	opts := config.ReleaseOptions{Wait: "legacy", Timeout: time.Minute, HistoryMax: 10, Apply: "client"}
	labels := map[string]string{LabelApp: "web", LabelChart: "web", LabelEnvironment: "dev"}
	vals := map[string]any{"greeting": "hi"}

	out, err := UpgradeOrInstall(ctx, cfg, "web", "team", testChart("1"), vals, opts, labels, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Action != "install" || out.Release == nil || out.Release.Version != 1 || out.Release.Info.Status != rcommon.StatusDeployed {
		t.Fatalf("install = %+v", out)
	}
	if !strings.Contains(out.Release.Manifest, `greeting: "hi"`) {
		t.Fatalf("manifest = %s", out.Release.Manifest)
	}
	if out.Release.Labels[LabelApp] != "web" || out.Release.Labels[LabelEnvironment] != "dev" {
		t.Fatalf("labels = %v", out.Release.Labels)
	}

	out, err = UpgradeOrInstall(ctx, cfg, "web", "team", testChart("2"), nil, opts, labels, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Action != "upgrade" || out.Release.Version != 2 || out.Release.Chart.Metadata.AppVersion != "2" || out.Release.Labels[LabelChart] != "web" {
		t.Fatalf("upgrade = %+v", out)
	}

	out, err = UpgradeOrInstall(ctx, cfg, "web", "team", testChart("3"), vals, opts, labels, "client")
	if err != nil {
		t.Fatal(err)
	}
	if out.Action != "upgrade" {
		t.Fatalf("dry run = %+v", out)
	}
	if cur, _ := CurrentDeployed(cfg, "web"); cur == nil || cur.Version != 2 {
		t.Fatalf("a dry run changed the release: %+v", cur)
	}

	last, err := cfg.Releases.Last("web")
	if err != nil {
		t.Fatal(err)
	}
	gone := last.(*release.Release)
	gone.Info.Status = rcommon.StatusUninstalled
	if err := cfg.Releases.Update(gone); err != nil {
		t.Fatal(err)
	}
	out, err = UpgradeOrInstall(ctx, cfg, "web", "team", testChart("4"), vals, opts, labels, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Action != "install" || out.Release.Info.Status != rcommon.StatusDeployed || out.Release.Chart.Metadata.AppVersion != "4" {
		t.Fatalf("reinstall = %+v", out)
	}

	if _, err := UpgradeOrInstall(ctx, fakeConfig(t, failingQuery{driver.NewMemory()}), "web", "team", testChart("1"), nil, opts, labels, ""); err == nil || !strings.Contains(err.Error(), "release history: storage down") {
		t.Fatalf("history error = %v", err)
	}
}

func TestUpgradeOrInstallWaitStrategy(t *testing.T) {
	for _, wait := range []string{"legacy", "watcher", "hookOnly"} {
		cfg := fakeConfig(t, nil)
		kc := &kubefake.FailingKubeClient{PrintingKubeClient: kubefake.PrintingKubeClient{Out: io.Discard}}
		cfg.KubeClient = kc
		opts := config.ReleaseOptions{Wait: wait, Timeout: time.Minute}
		for range 2 {
			if _, err := UpgradeOrInstall(context.Background(), cfg, "web", "team", testChart("1"), nil, opts, nil, ""); err != nil {
				t.Fatal(err)
			}
		}
		if len(kc.RecordedWaitStrategies) == 0 {
			t.Fatalf("%s: no waiter requested", wait)
		}
		for _, s := range kc.RecordedWaitStrategies {
			if s != WaitStrategy(wait) {
				t.Errorf("%s: wait strategies = %v", wait, kc.RecordedWaitStrategies)
				break
			}
		}
	}
}

func TestUpgradeOrInstallFailure(t *testing.T) {
	cfg := fakeConfig(t, nil)
	cfg.KubeClient = &kubefake.FailingKubeClient{PrintingKubeClient: kubefake.PrintingKubeClient{Out: io.Discard}, WaitError: errors.New("apiserver said no")}
	opts := config.ReleaseOptions{Wait: "legacy", Timeout: time.Minute}
	out, err := UpgradeOrInstall(context.Background(), cfg, "web", "team", testChart("1"), nil, opts, nil, "")
	if err == nil || !strings.Contains(err.Error(), "apiserver said no") {
		t.Fatalf("err = %v", err)
	}
	if out.Action != "install" {
		t.Fatalf("outcome = %+v", out)
	}
}

func TestReleaseUnits(t *testing.T) {
	labelled := helmRelease("web-dev", 1, rcommon.StatusDeployed, "1")
	labelled.Labels = map[string]string{LabelApp: "web", LabelChart: "frontend"}
	appOnly := helmRelease("api", 1, rcommon.StatusDeployed, "1")
	appOnly.Labels = map[string]string{LabelApp: "api-server"}
	other := helmRelease("x", 1, rcommon.StatusDeployed, "1")
	other.Namespace = "elsewhere"
	tg := newTarget("stg", "staging", "team", false)
	units := releaseUnits([]ri.Releaser{labelled, appOnly, helmRelease("plain", 1, rcommon.StatusDeployed, "1"), other}, tg, "team")
	want := []Unit{
		{App: "web", Chart: "frontend", Target: tg, Namespace: "team"},
		{App: "api-server", Chart: "api-server", Target: tg, Namespace: "team"},
		{App: "plain", Chart: "plain", Target: tg, Namespace: "team"},
	}
	if !slices.Equal(units, want) {
		t.Fatalf("units = %+v", units)
	}
}

func newTarget(name, env, namespace string, protected bool) *target.Target {
	f := yamlx.NewMap(3)
	f.Set("name", name)
	f.Set("environment", env)
	f.Set("namespace", namespace)
	return &target.Target{Name: name, Fields: f, Protected: protected}
}

const projectConfig = `apiVersion: hilo/v1
paths: {data: data, charts: charts}
hierarchy: ["_default"]
chart: {version: "1.2.3"}
release: {wait: legacy, timeout: 1m}
%s`

func writeProject(t *testing.T, extra string) *project.Project {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"hilo.yaml":          fmt.Sprintf(projectConfig, extra),
		"data/_default.yaml": "greeting: hello\n",
		"charts/web/configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: "%{app}"
data:
  greeting: "%{greeting}"
  image: "%{image}"
  environment: "%{environment}"
`,
	}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(filepath.Join(dir, "hilo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := project.New(cfg, project.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type recorder struct {
	mu       sync.Mutex
	events   []string
	payloads []pluginsdk.Event
	manifest map[string]string
	active   atomic.Int32
	peak     atomic.Int32
	failPre  string
	failPost string
	delay    time.Duration
}

func (r *recorder) hook(ctx context.Context, ev pluginsdk.Event, t *target.Target, log *slog.Logger) error {
	if ev.Event == pluginsdk.EventPreDeploy {
		n := r.active.Add(1)
		for p := r.peak.Load(); n > p && !r.peak.CompareAndSwap(p, n); p = r.peak.Load() {
		}
		time.Sleep(r.delay)
		r.active.Add(-1)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev.Event+":"+ev.Release.Name+":"+ev.Status)
	r.payloads = append(r.payloads, ev)
	if ev.Event == pluginsdk.EventPreDeploy && ev.Release.Name == r.failPre {
		return errors.New("not today")
	}
	if ev.Event == pluginsdk.EventPostDeploy && ev.Release.Name == r.failPost {
		return errors.New("notify failed")
	}
	return nil
}

func (r *recorder) postRender(u *project.Unit, _ *target.Target, _ *slog.Logger) ([]chart.PostRenderer, error) {
	app := u.Facts.Value("app")
	return []chart.PostRenderer{func(_ context.Context, m []byte) ([]byte, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.manifest[app] = string(m)
		return m, nil
	}}, nil
}

func fakeCluster(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"major":"1","minor":"33","gitVersion":"v1.33.0"}`)
	}))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	kc := fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: fake\nclusters:\n- name: fake\n  cluster: {server: %q}\nusers:\n- name: fake\n  user: {token: x}\ncontexts:\n- name: fake\n  context: {cluster: fake, user: fake}\n", srv.URL)
	if err := os.WriteFile(path, []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newRunner(t *testing.T, p *project.Project, rec *recorder, out io.Writer) *Runner {
	t.Helper()
	return &Runner{
		Project:     p,
		Targets:     &target.Set{},
		Getenv:      func(string) (string, bool) { return "", false },
		Kubeconfig:  fakeCluster(t),
		HelmDriver:  "memory",
		Base:        project.Selection{Facts: facts.Input{Environment: "dev"}},
		DryRun:      "client",
		Concurrency: 1,
		Now:         func() time.Time { return time.Unix(1700000000, 0) },
		PostRender:  rec.postRender,
		PreDeploy:   []Hook{rec.hook},
		PostDeploy:  []Hook{rec.hook},
		Out:         out,
		NewLogger:   func(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) },
	}
}

func units(apps ...string) []Unit {
	var us []Unit
	for _, a := range apps {
		us = append(us, Unit{App: a, Chart: "web", Namespace: "team"})
	}
	return us
}

func statuses(rs []Result) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.App+":"+string(r.Status))
	}
	return out
}

func TestRunDryRunHooksInOrder(t *testing.T) {
	rec := &recorder{manifest: map[string]string{}}
	var out bytes.Buffer
	r := newRunner(t, writeProject(t, ""), rec, &out)
	r.Base.Facts.Environment = ""
	tg := newTarget("stg", "staging", "team", false)
	rs := r.Run(context.Background(), append(units("web"), Unit{App: "api", Chart: "web", Namespace: "team", Target: tg}))
	if got, want := statuses(rs), []string{"web:dry-run", "api:dry-run"}; !slices.Equal(got, want) {
		t.Fatalf("statuses = %v; results %+v\n%s", got, rs, out.String())
	}
	if err := Err(rs); err != nil {
		t.Fatal(err)
	}
	if kube.ManagedFieldsManager != ops.ReleaseFieldManager {
		t.Fatalf("field manager = %q", kube.ManagedFieldsManager)
	}
	want := []string{"pre-deploy:web:", "post-deploy:web:dry-run", "pre-deploy:api:", "post-deploy:api:dry-run"}
	if !slices.Equal(rec.events, want) {
		t.Fatalf("hook events = %v", rec.events)
	}
	pre := rec.payloads[0]
	if !pre.DryRun || pre.Protocol != pluginsdk.Protocol || pre.Release != (pluginsdk.Release{Name: "web", Namespace: "team", Chart: "web", Version: "1.2.3", AppVersion: "1.2.3"}) || pre.Target != nil {
		t.Fatalf("pre-deploy event = %+v", pre)
	}
	if got := rec.payloads[2].Target; got["name"] != "stg" || got["environment"] != "staging" || got["namespace"] != "team" {
		t.Fatalf("target event = %+v", got)
	}
	if rs[1].Target != "stg" || rs[1].Release != "api" || rs[1].Action != "install" || rs[1].AppVersion != "1.2.3" || rs[1].Duration == "" {
		t.Fatalf("result = %+v", rs[1])
	}
	if !strings.Contains(rec.manifest["web"], "environment: \"\"") || !strings.Contains(rec.manifest["api"], "environment: \"staging\"") {
		t.Fatalf("manifests = %v", rec.manifest)
	}
	if !strings.Contains(out.String(), "--- web → team ---\n") || !strings.Contains(out.String(), "--- api → stg/team ---\n") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestRunStopsAfterFailure(t *testing.T) {
	rec := &recorder{manifest: map[string]string{}, failPre: "api"}
	var out bytes.Buffer
	r := newRunner(t, writeProject(t, ""), rec, &out)
	rs := r.Run(context.Background(), units("web", "api", "worker"))
	if got, want := statuses(rs), []string{"web:dry-run", "api:failed", "worker:not started"}; !slices.Equal(got, want) {
		t.Fatalf("statuses = %v", got)
	}
	if rs[1].Error != "not today" {
		t.Fatalf("error = %q", rs[1].Error)
	}
	if want := []string{"pre-deploy:web:", "post-deploy:web:dry-run", "pre-deploy:api:"}; !slices.Equal(rec.events, want) {
		t.Fatalf("hook events = %v", rec.events)
	}
	if strings.Contains(out.String(), "worker") || !strings.Contains(out.String(), "not today") {
		t.Fatalf("output = %s", out.String())
	}
	if err := Err(rs); output.ExitCode(err) != output.ExitPartial {
		t.Fatalf("Err = %v", err)
	}
}

func TestRunPostDeployFailureIsAWarning(t *testing.T) {
	rec := &recorder{manifest: map[string]string{}, failPost: "web"}
	var out bytes.Buffer
	rs := newRunner(t, writeProject(t, ""), rec, &out).Run(context.Background(), units("web"))
	if rs[0].Status != DryRun {
		t.Fatalf("result = %+v", rs[0])
	}
	if !strings.Contains(out.String(), "post-deploy hook failed") || !strings.Contains(out.String(), "notify failed") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestRunProtectedTarget(t *testing.T) {
	rec := &recorder{manifest: map[string]string{}}
	r := newRunner(t, writeProject(t, ""), rec, io.Discard)
	r.DryRun = ""
	prod := newTarget("prod", "production", "team", true)
	rs := r.Run(context.Background(), []Unit{{App: "web", Chart: "web", Namespace: "team", Target: prod}, {App: "api", Chart: "web", Namespace: "team"}})
	if got, want := statuses(rs), []string{"web:failed", "api:not started"}; !slices.Equal(got, want) {
		t.Fatalf("statuses = %v", got)
	}
	if rs[0].Error != "target prod is protected; pass --yes to deploy to it" || len(rec.events) != 0 {
		t.Fatalf("result = %+v events %v", rs[0], rec.events)
	}

	r.DryRun = "client"
	if rs := r.Run(context.Background(), []Unit{{App: "web", Chart: "web", Namespace: "team", Target: prod}}); rs[0].Status != DryRun {
		t.Fatalf("dry run on a protected target = %+v", rs[0])
	}
	if !strings.Contains(rec.manifest["web"], `environment: "dev"`) {
		t.Fatalf("an explicit environment must win over the target's: %s", rec.manifest["web"])
	}
	r.Yes = true
	if rs := r.Run(context.Background(), []Unit{{App: "web", Chart: "web", Namespace: "team", Target: prod}}); rs[0].Status != DryRun {
		t.Fatalf("--yes = %+v", rs[0])
	}
}

func TestRunConcurrency(t *testing.T) {
	rec := &recorder{manifest: map[string]string{}, delay: 30 * time.Millisecond}
	r := newRunner(t, writeProject(t, ""), rec, io.Discard)
	r.Concurrency = 2
	apps := []string{"a", "b", "c", "d", "e"}
	rs := r.Run(context.Background(), units(apps...))
	for i, res := range rs {
		if res.App != apps[i] || res.Status != DryRun {
			t.Fatalf("result %d = %+v", i, res)
		}
	}
	if p := rec.peak.Load(); p > 2 {
		t.Fatalf("peak concurrency %d", p)
	}
}

func TestRunCancelled(t *testing.T) {
	rec := &recorder{manifest: map[string]string{}}
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rs := newRunner(t, writeProject(t, ""), rec, &out).Run(ctx, units("web", "api"))
	if got, want := statuses(rs), []string{"web:not started", "api:not started"}; !slices.Equal(got, want) {
		t.Fatalf("statuses = %v", got)
	}
	if out.Len() != 0 || len(rec.events) != 0 {
		t.Fatal("a cancelled run must not start units")
	}
}

func TestRunImage(t *testing.T) {
	extra := "deploy:\n  image: {key: image, fallback: \"registry.example.test/%{app}:%{environment}\"}\n"
	rec := &recorder{manifest: map[string]string{}}
	var out bytes.Buffer
	r := newRunner(t, writeProject(t, extra), rec, &out)
	rs := r.Run(context.Background(), units("web"))
	if rs[0].Status != DryRun || !strings.Contains(rec.manifest["web"], `image: "registry.example.test/web:dev"`) {
		t.Fatalf("fallback: %+v\n%s", rs[0], rec.manifest["web"])
	}
	if !strings.Contains(out.String(), "from=fallback") {
		t.Fatalf("output = %s", out.String())
	}

	r.Image = "registry.example.test/web:pinned"
	r.Run(context.Background(), units("web"))
	if !strings.Contains(rec.manifest["web"], `image: "registry.example.test/web:pinned"`) {
		t.Fatalf("--image: %s", rec.manifest["web"])
	}

	r.Image = ""
	r.Base.Overrides = map[string]string{"image": "registry.example.test/web:override"}
	r.Base.OverOrder = []string{"image"}
	r.Run(context.Background(), units("web"))
	if !strings.Contains(rec.manifest["web"], `image: "registry.example.test/web:override"`) {
		t.Fatalf("override: %s", rec.manifest["web"])
	}
	if len(r.Base.Overrides) != 1 || len(r.Base.OverOrder) != 1 {
		t.Fatalf("Run changed the base selection: %+v", r.Base)
	}
}

func TestImageFromDeployment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/team/deployments/web-dev":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web-dev"},"spec":{"template":{"spec":{"containers":[{"name":"web","image":"registry.example.test/web:running"}]}}}}`)
		case "/apis/apps/v1/namespaces/team/deployments/empty-dev":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"empty-dev"},"spec":{"template":{"spec":{"containers":[]}}}}`)
		case "/apis/apps/v1/namespaces/team/deployments/broken-dev":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"etcd on fire","code":500}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		}
	}))
	defer srv.Close()
	getter := kubepkg.NewGetter(&rest.Config{Host: srv.URL}, "team")
	r := &Runner{Getenv: func(string) (string, bool) { return "", false }}
	img := &config.Image{Key: "image", Deployment: "%{app}-%{environment}", Fallback: "registry.example.test/%{chart}:latest"}
	sel := project.Selection{Facts: facts.Input{Environment: "dev", Chart: "frontend"}}
	for _, c := range []struct {
		app, image, source, err string
	}{
		{"web", "registry.example.test/web:running", "deployment web-dev", ""},
		{"empty", "registry.example.test/frontend:latest", "fallback", ""},
		{"missing", "registry.example.test/frontend:latest", "fallback", ""},
		{"broken", "", "", "read deployment broken-dev"},
	} {
		image, source, err := r.image(context.Background(), getter, img, Unit{App: c.app, Namespace: "team"}, sel)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err = %v", c.app, err)
			}
			continue
		}
		if err != nil || image != c.image || source != c.source {
			t.Errorf("%s: %q %q %v", c.app, image, source, err)
		}
	}
	if _, _, err := r.image(context.Background(), getter, &config.Image{Key: "image", Deployment: "%{app}"}, Unit{App: "missing", Namespace: "team"}, sel); err == nil || !strings.Contains(err.Error(), "no image") {
		t.Fatalf("no fallback: %v", err)
	}
	if image, _, _ := r.image(context.Background(), getter, &config.Image{Key: "image", Fallback: "x/%{chart}"}, Unit{App: "web", Namespace: "team"}, project.Selection{}); image != "x/web" {
		t.Fatalf("chart defaults to the app: %q", image)
	}
}

func TestUpgradesServerSide(t *testing.T) {
	ssa := helmRelease("web", 1, rcommon.StatusDeployed, "1")
	ssa.ApplyMethod = string(release.ApplyMethodServerSideApply)
	csa := helmRelease("api", 1, rcommon.StatusDeployed, "1")
	csa.ApplyMethod = string(release.ApplyMethodClientSideApply)
	gone := helmRelease("old", 1, rcommon.StatusUninstalled, "1")
	gone.ApplyMethod = string(release.ApplyMethodServerSideApply)
	cfg := fakeConfig(t, nil)
	for _, r := range []*release.Release{ssa, csa, gone} {
		if err := cfg.Releases.Create(r); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, apply string
		want        bool
	}{
		{"web", "auto", true}, {"web", "client", false}, {"api", "auto", false}, {"api", "server", true},
		{"old", "server", false}, {"new", "server", false},
	} {
		got, err := UpgradesServerSide(cfg, c.name, c.apply)
		if err != nil || got != c.want {
			t.Errorf("UpgradesServerSide(%s, %s) = %v, %v", c.name, c.apply, got, err)
		}
	}
	if _, err := UpgradesServerSide(fakeConfig(t, failingQuery{driver.NewMemory()}), "web", "auto"); err == nil {
		t.Error("storage error was ignored")
	}
}
