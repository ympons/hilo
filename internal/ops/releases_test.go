package ops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	chartcommon "helm.sh/helm/v4/pkg/chart/common"
	hchart "helm.sh/helm/v4/pkg/chart/v2"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func helmConfig(t *testing.T, rels ...*release.Release) *action.Configuration {
	t.Helper()
	return helmConfigIn(t, ns, rels...)
}

func helmConfigIn(t *testing.T, namespace string, rels ...*release.Release) *action.Configuration {
	t.Helper()
	cfg := action.NewConfiguration()
	mem := driver.NewMemory()
	mem.SetNamespace(namespace)
	cfg.Releases = storage.Init(mem)
	cfg.KubeClient = &kubefake.PrintingKubeClient{Out: io.Discard}
	cfg.Capabilities = chartcommon.DefaultCapabilities
	for _, r := range rels {
		if err := cfg.Releases.Create(r); err != nil {
			t.Fatal(err)
		}
	}
	mem.SetNamespace(namespace)
	return cfg
}

func rel(name, namespace string, version int, status rcommon.Status, manifest string) *release.Release {
	return &release.Release{
		Name:      name,
		Namespace: namespace,
		Version:   version,
		Info:      &release.Info{Status: status},
		Chart:     &hchart.Chart{Metadata: &hchart.Metadata{APIVersion: "v2", Name: name, Version: "1.0.0", AppVersion: "1"}},
		Manifest:  manifest,
	}
}

func TestReleases(t *testing.T) {
	cfg := helmConfigIn(t, "",
		rel("b", ns, 1, rcommon.StatusSuperseded, ""),
		rel("b", ns, 2, rcommon.StatusDeployed, ""),
		rel("a", ns, 1, rcommon.StatusFailed, ""),
		rel("gone", ns, 1, rcommon.StatusSuperseded, ""),
		rel("gone", ns, 2, rcommon.StatusUninstalled, ""),
		rel("c", ns, 1, rcommon.StatusPendingInstall, ""),
		rel("elsewhere", "other", 1, rcommon.StatusDeployed, ""),
	)
	rs, err := Releases(cfg, ns)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rs {
		got = append(got, r.Name+":"+string(r.Info.Status))
	}
	if want := []string{"a:failed", "b:deployed", "c:pending-install"}; !slices.Equal(got, want) {
		t.Fatalf("Releases = %v, want %v", got, want)
	}

	cfg.KubeClient = &kubefake.FailingKubeClient{PrintingKubeClient: kubefake.PrintingKubeClient{Out: io.Discard}, ConnectionError: errors.New("unreachable")}
	if _, err := Releases(cfg, ns); err == nil {
		t.Fatal("unreachable cluster: want error")
	}
}

func stuckFixture(t *testing.T) *action.Configuration {
	return helmConfig(t,
		rel("api", ns, 1, rcommon.StatusSuperseded, "kind: ConfigMap\nmetadata: {name: v1}\n"),
		rel("api", ns, 2, rcommon.StatusFailed, ""),
		rel("api", ns, 3, rcommon.StatusPendingUpgrade, ""),
		rel("web", ns, 1, rcommon.StatusDeployed, ""),
		rel("web", ns, 2, rcommon.StatusPendingUpgrade, ""),
		rel("new", ns, 1, rcommon.StatusPendingInstall, ""),
		rel("fine", ns, 1, rcommon.StatusDeployed, ""),
		rel("other", ns, 1, rcommon.StatusDeployed, ""),
		rel("other", ns, 2, rcommon.StatusPendingRollback, ""),
	)
}

func TestRollbackStuck(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	cfg := stuckFixture(t)
	opts := RollbackOptions{Releases: []string{"api", "web", "new", "fine"}, Timeout: time.Second, DryRun: true}
	rs, err := RollbackStuck(context.Background(), cfg, ns, opts, log)
	if err != nil {
		t.Fatal(err)
	}
	want := []Result{
		{Kind: "Release", Name: "api", Action: "rollback", Detail: "revision 3 (pending-upgrade) → 1", DryRun: true},
		{Kind: "Release", Name: "new", Action: "skip", Detail: "revision 1 is pending-install and no earlier revision was deployed"},
		{Kind: "Release", Name: "web", Action: "rollback", Detail: "revision 2 (pending-upgrade) → 1", DryRun: true},
	}
	if !slices.Equal(rs, want) {
		t.Fatalf("dry run = %+v", rs)
	}
	if last, _ := cfg.Releases.Last("api"); last.(*release.Release).Version != 3 {
		t.Fatal("dry run changed the history")
	}

	opts.DryRun = false
	rs, err = RollbackStuck(context.Background(), cfg, ns, opts, log)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 3 || rs[0].Detail != "revision 3 (pending-upgrade) → 1" || rs[0].Error != "" || rs[2].Error != "" {
		t.Fatalf("rollback = %+v", rs)
	}
	for name, wantVersion := range map[string]int{"api": 4, "web": 3} {
		x, err := cfg.Releases.Last(name)
		if err != nil {
			t.Fatal(err)
		}
		r := x.(*release.Release)
		if r.Version != wantVersion || r.Info.Status != rcommon.StatusDeployed || r.Info.Description != "hilo ops rollback-stuck" {
			t.Errorf("%s: revision %d status %s description %q", name, r.Version, r.Info.Status, r.Info.Description)
		}
	}
	if x, _ := cfg.Releases.Last("api"); x.(*release.Release).Info.RollbackRevision != 1 || x.(*release.Release).Manifest != "kind: ConfigMap\nmetadata: {name: v1}\n" {
		t.Fatalf("api was not rolled back to revision 1: %+v", x)
	}
	if x, _ := cfg.Releases.Last("other"); x.(*release.Release).Version != 2 {
		t.Fatal("a release that was not selected was rolled back")
	}

	rs, err = RollbackStuck(context.Background(), cfg, ns, RollbackOptions{DryRun: true}, log)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[0].Name != "new" || rs[1].Name != "other" || rs[1].Detail != "revision 2 (pending-rollback) → 1" || !rs[1].DryRun {
		t.Fatalf("all releases = %+v", rs)
	}
}

const webManifest = `---
# Source: web/templates/deployment.yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  labels: {app: web}
spec:
  replicas: 2
  template:
    spec:
      containers:
        - name: web
          ports: [{containerPort: 8080}]
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: worker
  namespace: jobs
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: worker
  annotations: {team: core}
spec: {maxReplicas: 5}
---
apiVersion: v1
kind: Service
metadata: {name: web}
---
apiVersion: example.com/v1
kind: Widget
metadata: {name: web-widget}
---
# only a comment
---
kind: ConfigMap
metadata: {}
`

var (
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	hpaGVR         = schema.GroupVersionResource{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"}
)

func restoreFixture(t *testing.T) (*action.Configuration, meta.RESTMapper, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	cfg := helmConfig(t,
		rel("web", ns, 1, rcommon.StatusSuperseded, "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: legacy}\n"),
		rel("web", ns, 2, rcommon.StatusDeployed, webManifest),
		rel("broken", ns, 1, rcommon.StatusFailed, "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: broken}\n"),
		rel("bad", ns, 1, rcommon.StatusDeployed, "kind: [\n"),
	)
	m := meta.NewDefaultRESTMapper(nil)
	m.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}, meta.RESTScopeNamespace)
	existing := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "worker", "namespace": "jobs"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		deploymentsGVR: "DeploymentList",
		hpaGVR:         "HorizontalPodAutoscalerList",
	}, existing)
	return cfg, m, dyn
}

func TestRestore(t *testing.T) {
	ctx := context.Background()
	cfg, mapper, dyn := restoreFixture(t)
	f := Filter{Kinds: []string{"Deployment", "HorizontalPodAutoscaler", "Widget"}}
	rs, err := Restore(ctx, cfg, mapper, dyn, ns, f, "auto", false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 4 {
		t.Fatalf("results = %+v", rs)
	}
	if rs[0].Name != "bad" || rs[0].Action != "restore" || rs[0].Error == "" {
		t.Fatalf("bad manifest = %+v", rs[0])
	}
	want := []Result{
		{Kind: "Deployment", Name: "web", Action: "restore", Detail: "from release web revision 2"},
		{Kind: "HorizontalPodAutoscaler", Name: "worker", Action: "restore", Detail: "from release web revision 2"},
	}
	if !slices.Equal(rs[1:3], want) {
		t.Fatalf("restored = %+v", rs[1:3])
	}
	if rs[3].Kind != "Widget" || !strings.Contains(rs[3].Error, "no matches for kind") {
		t.Fatalf("unmapped kind = %+v", rs[3])
	}

	d, err := dyn.Resource(deploymentsGVR).Namespace(ns).Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.GetLabels(); got["app"] != "web" || got["app.kubernetes.io/managed-by"] != "Helm" {
		t.Errorf("labels = %v", got)
	}
	if got := d.GetAnnotations(); got["meta.helm.sh/release-name"] != "web" || got["meta.helm.sh/release-namespace"] != ns {
		t.Errorf("annotations = %v", got)
	}
	if n, ok, _ := unstructured.NestedInt64(d.Object, "spec", "replicas"); !ok || n != 2 {
		t.Errorf("replicas = %v %v", n, ok)
	}
	h, err := dyn.Resource(hpaGVR).Namespace(ns).Get(ctx, "worker", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if h.GetAnnotations()["team"] != "core" || h.GetLabels()["app.kubernetes.io/managed-by"] != "Helm" {
		t.Errorf("hpa metadata = %v %v", h.GetLabels(), h.GetAnnotations())
	}
	for _, name := range []string{"legacy", "broken"} {
		if _, err := dyn.Resource(deploymentsGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s was restored from a release that is not deployed: %v", name, err)
		}
	}
	for _, a := range dyn.Actions() {
		if c, ok := a.(k8stesting.CreateActionImpl); ok && (c.CreateOptions.FieldManager != ReleaseFieldManager || len(c.CreateOptions.DryRun) != 0) {
			t.Errorf("create options = %+v", c.CreateOptions)
		}
	}

	rs, err = Restore(ctx, cfg, mapper, dyn, ns, Filter{Kinds: []string{"Deployment", "HorizontalPodAutoscaler"}}, "auto", false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].Name != "bad" {
		t.Fatalf("second restore = %+v", rs)
	}
}

func TestRestoreDryRunAndFilter(t *testing.T) {
	ctx := context.Background()
	cfg, mapper, dyn := restoreFixture(t)
	f := Filter{Kinds: []string{"Deployment"}, Match: regexp.MustCompile("^web$")}
	rs, err := Restore(ctx, cfg, mapper, dyn, ns, f, "auto", true, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[1].Name != "web" || rs[1].Error != "" {
		t.Fatalf("results = %+v", rs)
	}
	var creates int
	for _, a := range dyn.Actions() {
		if c, ok := a.(k8stesting.CreateActionImpl); ok {
			creates++
			if !slices.Equal(c.CreateOptions.DryRun, []string{metav1.DryRunAll}) {
				t.Errorf("create without dry run: %+v", c.CreateOptions)
			}
		}
	}
	if creates != 1 {
		t.Fatalf("creates = %d", creates)
	}
}

func TestRestoreGetError(t *testing.T) {
	cfg, mapper, dyn := restoreFixture(t)
	dyn.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "web", errors.New("denied"))
	})
	rs, err := Restore(context.Background(), cfg, mapper, dyn, ns, Filter{Kinds: []string{"Deployment"}}, "auto", false, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 3 || !strings.Contains(rs[1].Error, "forbidden") || !strings.Contains(rs[2].Error, "forbidden") {
		t.Fatalf("results = %+v", rs)
	}
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("created after a failed read")
		}
	}
}

func TestManifestObjects(t *testing.T) {
	objs, err := ManifestObjects(webManifest)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objs {
		names = append(names, o.GetKind()+"/"+o.GetName())
		o.DeepCopy()
	}
	if want := []string{"Deployment/web", "Deployment/worker", "HorizontalPodAutoscaler/worker", "Service/web", "Widget/web-widget"}; !slices.Equal(names, want) {
		t.Fatalf("objects = %v", names)
	}
	ports, _, _ := unstructured.NestedSlice(objs[0].Object, "spec", "template", "spec", "containers")
	if p := ports[0].(map[string]any)["ports"].([]any)[0].(map[string]any)["containerPort"]; p != int64(8080) {
		t.Fatalf("containerPort = %T %v", p, p)
	}
	if objs, err := ManifestObjects(""); err != nil || len(objs) != 0 {
		t.Fatalf("empty manifest: %v %v", objs, err)
	}
	if _, err := ManifestObjects("a: [\n"); err == nil {
		t.Fatal("invalid YAML: want error")
	}
}

func TestNormalize(t *testing.T) {
	in := map[string]any{"a": 1, "b": []any{2, map[string]any{"c": 3}}, "d": "x", "e": 1.5, "f": true}
	out := normalize(in).(map[string]any)
	if out["a"] != int64(1) || out["b"].([]any)[0] != int64(2) || out["b"].([]any)[1].(map[string]any)["c"] != int64(3) {
		t.Fatalf("normalize = %#v", out)
	}
	if out["d"] != "x" || out["e"] != 1.5 || out["f"] != true {
		t.Fatalf("normalize changed other values: %#v", out)
	}
}

func TestHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusNoContent)
		case "/down":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/slow":
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}
	}))
	defer srv.Close()
	checks := []HealthCheck{
		{Name: "ok", URL: srv.URL + "/ok"},
		{Name: "down", URL: srv.URL + "/down"},
		{Name: "slow", URL: srv.URL + "/slow"},
		{Name: "redirect", URL: srv.URL + "/redirect"},
		{Name: "bad", URL: "://nope"},
	}
	rs := Health(context.Background(), &http.Client{Timeout: 100 * time.Millisecond}, checks, 0)
	if len(rs) != len(checks) {
		t.Fatalf("results = %+v", rs)
	}
	for i, c := range checks {
		if rs[i].Name != c.Name || rs[i].URL != c.URL {
			t.Fatalf("result %d = %+v, want check %+v", i, rs[i], c)
		}
	}
	if !rs[0].Up || rs[0].Status != 204 || rs[0].Error != "" {
		t.Errorf("ok = %+v", rs[0])
	}
	if rs[1].Up || rs[1].Status != 503 {
		t.Errorf("down = %+v", rs[1])
	}
	if rs[2].Up || rs[2].Error == "" || rs[2].Status != 0 {
		t.Errorf("slow = %+v", rs[2])
	}
	if !rs[3].Up || rs[3].Status != 204 {
		t.Errorf("redirect = %+v", rs[3])
	}
	if rs[4].Up || rs[4].Error == "" {
		t.Errorf("bad = %+v", rs[4])
	}
}

func TestHealthChecks(t *testing.T) {
	render := func(release, host string) (string, error) {
		return "https://" + host + ".example.test/health?r=" + release, nil
	}
	got, err := HealthChecks([]string{"api", "web", "worker-mail", "worker"}, []string{"^worker"}, map[string]string{"web": "www"}, render)
	if err != nil {
		t.Fatal(err)
	}
	want := []HealthCheck{
		{Name: "api", URL: "https://api.example.test/health?r=api"},
		{Name: "web", URL: "https://www.example.test/health?r=web"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("checks = %+v", got)
	}
	if _, err := HealthChecks([]string{"a"}, []string{"("}, nil, render); err == nil {
		t.Fatal("bad exclude: want error")
	}
	boom := errors.New("boom")
	if _, err := HealthChecks([]string{"a"}, nil, nil, func(string, string) (string, error) { return "", boom }); !errors.Is(err, boom) {
		t.Fatalf("render error = %v", err)
	}
	if got, err := HealthChecks(nil, nil, nil, render); err != nil || len(got) != 0 {
		t.Fatalf("no names: %v %v", got, err)
	}
}

func TestRestoreServerSide(t *testing.T) {
	ctx := context.Background()
	for _, dryRun := range []bool{false, true} {
		cfg, mapper, dyn := restoreFixture(t)
		var applied []k8stesting.PatchActionImpl
		dyn.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
			p := a.(k8stesting.PatchActionImpl)
			applied = append(applied, p)
			obj := &unstructured.Unstructured{}
			return true, obj, obj.UnmarshalJSON(p.GetPatch())
		})
		f := Filter{Kinds: []string{"Deployment"}}
		rs, err := Restore(ctx, cfg, mapper, dyn, ns, f, "server", dryRun, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		if len(rs) != 2 || rs[1].Name != "web" || rs[1].Error != "" {
			t.Fatalf("results = %+v", rs)
		}
		if len(applied) != 1 {
			t.Fatalf("applies = %d", len(applied))
		}
		p := applied[0]
		if p.GetPatchType() != types.ApplyPatchType || p.GetName() != "web" || p.PatchOptions.FieldManager != ReleaseFieldManager {
			t.Fatalf("apply = %s %s %+v", p.GetPatchType(), p.GetName(), p.PatchOptions)
		}
		if got := len(p.PatchOptions.DryRun) == 1; got != dryRun {
			t.Fatalf("dry run = %v", p.PatchOptions.DryRun)
		}
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(p.GetPatch()); err != nil {
			t.Fatal(err)
		}
		if obj.GetAnnotations()["meta.helm.sh/release-name"] != "web" || obj.GetLabels()["app.kubernetes.io/managed-by"] != "Helm" || obj.GetNamespace() != ns {
			t.Fatalf("applied object = %v", obj.Object)
		}
		for _, a := range dyn.Actions() {
			if a.GetVerb() == "create" {
				t.Fatalf("created instead of applying: %+v", a)
			}
		}
	}
}

func TestServerSide(t *testing.T) {
	ssa := &release.Release{ApplyMethod: string(release.ApplyMethodServerSideApply)}
	csa := &release.Release{ApplyMethod: string(release.ApplyMethodClientSideApply)}
	old := &release.Release{}
	for _, c := range []struct {
		rel   *release.Release
		apply string
		want  bool
	}{
		{ssa, "auto", true}, {csa, "auto", false}, {old, "auto", false}, {old, "", false},
		{csa, "server", true}, {ssa, "client", false},
	} {
		if got := ServerSide(c.rel, c.apply); got != c.want {
			t.Errorf("ServerSide(%q, %q) = %v", c.rel.ApplyMethod, c.apply, got)
		}
	}
}
