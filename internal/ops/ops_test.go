package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ympons/hilo/internal/config"
)

const ns = "app"

var (
	podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	podsGVK = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
)

func ref[T any](v T) *T { return &v }

func newOps(objs ...runtime.Object) (*Ops, *fake.Clientset) {
	cs := fake.NewClientset(objs...)
	return &Ops{
		Client:      cs,
		Namespace:   ns,
		Log:         slog.New(slog.DiscardHandler),
		Concurrency: 4,
		Now:         func() time.Time { return time.Date(2026, 1, 2, 4, 4, 5, 0, time.FixedZone("CET", 3600)) },
	}, cs
}

func writes(cs *fake.Clientset) []k8stesting.Action {
	var out []k8stesting.Action
	for _, a := range cs.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
		default:
			out = append(out, a)
		}
	}
	return out
}

func dryRunOf(t *testing.T, a k8stesting.Action) []string {
	t.Helper()
	switch x := a.(type) {
	case k8stesting.PatchActionImpl:
		return x.PatchOptions.DryRun
	case k8stesting.CreateActionImpl:
		return x.CreateOptions.DryRun
	case k8stesting.UpdateActionImpl:
		return x.UpdateOptions.DryRun
	case k8stesting.DeleteActionImpl:
		return x.DeleteOptions.DryRun
	}
	t.Fatalf("unexpected action %T", a)
	return nil
}

func assertDryRun(t *testing.T, cs *fake.Clientset, want bool) {
	t.Helper()
	ws := writes(cs)
	if len(ws) == 0 {
		t.Fatal("no write actions")
	}
	for _, a := range ws {
		got := dryRunOf(t, a)
		if want && !slices.Equal(got, []string{metav1.DryRunAll}) || !want && len(got) > 0 {
			t.Errorf("%s %s: dryRun = %v, want dry run %v", a.GetVerb(), a.GetResource().Resource, got, want)
		}
	}
}

func deployment(name string, labels map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels}}
}

func hpa(name string, min *int32, max int32, ann map[string]string) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: ann},
		Spec:       autoscalingv2.HorizontalPodAutoscalerSpec{MinReplicas: min, MaxReplicas: max},
	}
}

func TestFailed(t *testing.T) {
	rs := []Result{{Name: "a"}, {Name: "b", Error: "x"}, {Name: "c", Error: "y"}}
	if got := Failed(rs); got != 2 {
		t.Fatalf("Failed = %d, want 2", got)
	}
	if got := Failed(nil); got != 0 {
		t.Fatalf("Failed(nil) = %d", got)
	}
}

func TestGroupFilter(t *testing.T) {
	f, err := GroupFilter(config.OpsGroup{Kinds: []string{"Deployment"}, Match: "^worker", Exclude: []string{"-canary$", "legacy"}})
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]bool{"Deployment": true, "StatefulSet": false} {
		if got := f.Wants(kind); got != want {
			t.Errorf("Wants(%s) = %v", kind, got)
		}
	}
	for name, want := range map[string]bool{
		"worker":        true,
		"worker-mail":   true,
		"web":           false,
		"worker-canary": false,
		"worker-legacy": false,
	} {
		if got := f.Accepts(name); got != want {
			t.Errorf("Accepts(%s) = %v", name, got)
		}
	}
	if (Filter{}).Wants("Anything") != true || (Filter{}).Accepts("anything") != true {
		t.Error("an empty filter selects everything")
	}
	names := Filter{Names: []string{"a", "b"}, Exclude: []*regexp.Regexp{regexp.MustCompile("b")}}
	for name, want := range map[string]bool{"a": true, "b": false, "c": false} {
		if got := names.Accepts(name); got != want {
			t.Errorf("Names Accepts(%s) = %v", name, got)
		}
	}
	for _, g := range []config.OpsGroup{{Match: "("}, {Exclude: []string{"ok", "["}}} {
		if _, err := GroupFilter(g); err == nil {
			t.Errorf("GroupFilter(%+v): want error", g)
		}
	}
}

func TestEachConcurrencyAndOrder(t *testing.T) {
	for _, limit := range []int{0, 1, 3} {
		o := &Ops{Concurrency: limit}
		var active, peak atomic.Int32
		names := make([]string, 24)
		for i := range names {
			names[i] = fmt.Sprintf("n%02d", i)
		}
		rs := o.each(names, func(name string) Result {
			n := active.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(2 * time.Millisecond)
			active.Add(-1)
			return Result{Name: name}
		})
		want := max(limit, 1)
		if got := int(peak.Load()); got > want {
			t.Errorf("concurrency %d: peak %d", limit, got)
		}
		for i, r := range rs {
			if r.Name != names[i] {
				t.Fatalf("concurrency %d: result %d is %s, want %s", limit, i, r.Name, names[i])
			}
		}
	}
}

func TestDeployments(t *testing.T) {
	o, _ := newOps(
		deployment("b", map[string]string{"tier": "web"}),
		deployment("a", map[string]string{"tier": "web"}),
		deployment("c", map[string]string{"tier": "web"}),
		deployment("w", map[string]string{"tier": "worker"}),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "other-ns", Namespace: "elsewhere", Labels: map[string]string{"tier": "web"}}},
	)
	got, err := o.Deployments(context.Background(), Filter{Exclude: []*regexp.Regexp{regexp.MustCompile("^c$")}}, "tier=web")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("Deployments = %v, want %v", got, want)
	}
	got, err = o.Deployments(context.Background(), Filter{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a", "b", "c", "w"}; !slices.Equal(got, want) {
		t.Fatalf("Deployments = %v, want %v", got, want)
	}
}

func TestRestart(t *testing.T) {
	o, cs := newOps(deployment("web", nil), deployment("api", nil))
	rs := o.Restart(context.Background(), []string{"web", "missing", "api"})
	if Failed(rs) != 1 || rs[1].Name != "missing" || !strings.Contains(rs[1].Error, "not found") {
		t.Fatalf("results = %+v", rs)
	}
	for _, name := range []string{"web", "api"} {
		d, err := cs.AppsV1().Deployments(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Spec.Template.Annotations[AnnotationRestartedAt]; got != "2026-01-02T03:04:05Z" {
			t.Errorf("%s restartedAt = %q", name, got)
		}
	}
	for _, a := range writes(cs) {
		p := a.(k8stesting.PatchActionImpl)
		if p.GetPatchType() != types.StrategicMergePatchType || p.PatchOptions.FieldManager != FieldManager {
			t.Errorf("patch %s: type %s manager %q", p.Name, p.GetPatchType(), p.PatchOptions.FieldManager)
		}
	}
	assertDryRun(t, cs, false)

	o, cs = newOps(deployment("web", nil))
	o.DryRun = true
	if rs := o.Restart(context.Background(), []string{"web"}); Failed(rs) != 0 {
		t.Fatalf("dry run: %+v", rs)
	}
	assertDryRun(t, cs, true)
}

func TestScale(t *testing.T) {
	ctx := context.Background()
	o, cs := newOps(
		hpa("worker", ref[int32](2), 10, nil),
		hpa("web", nil, 4, map[string]string{"keep": "me"}),
		hpa("api", ref[int32](3), 6, nil),
	)
	f := Filter{Match: regexp.MustCompile("^(worker|web)$")}
	get := func(name string) *autoscalingv2.HorizontalPodAutoscaler {
		t.Helper()
		h, err := cs.AutoscalingV2().HorizontalPodAutoscalers(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	rs, err := o.Scale(ctx, f, ScaleOptions{Max: 20})
	if err != nil {
		t.Fatal(err)
	}
	want := []Result{
		{Kind: "HorizontalPodAutoscaler", Name: "web", Action: "scale", Detail: "maxReplicas 4 → 20"},
		{Kind: "HorizontalPodAutoscaler", Name: "worker", Action: "scale", Detail: "maxReplicas 10 → 20"},
	}
	if !slices.Equal(rs, want) {
		t.Fatalf("scale = %+v", rs)
	}
	if h := get("worker"); h.Spec.MaxReplicas != 20 || h.Annotations[AnnotationMaxReplicas] != "10" {
		t.Fatalf("worker after scale: max %d annotations %v", h.Spec.MaxReplicas, h.Annotations)
	}
	if h := get("web"); h.Annotations["keep"] != "me" || h.Annotations[AnnotationMaxReplicas] != "4" {
		t.Fatalf("web annotations = %v", h.Annotations)
	}
	if h := get("api"); h.Spec.MaxReplicas != 6 || len(h.Annotations) != 0 {
		t.Fatalf("api was changed: %+v", h)
	}

	if _, err := o.Scale(ctx, f, ScaleOptions{Max: 30}); err == nil || !strings.Contains(err.Error(), "already scaled") {
		t.Fatalf("scaling twice: err = %v", err)
	}
	if _, err := o.Scale(ctx, f, ScaleOptions{ToMin: true}); err == nil {
		t.Fatal("to-min on scaled HPAs: want error")
	}

	rs, err = o.Scale(ctx, f, ScaleOptions{Restore: true})
	if err != nil {
		t.Fatal(err)
	}
	want = []Result{
		{Kind: "HorizontalPodAutoscaler", Name: "web", Action: "restore", Detail: "maxReplicas → 4"},
		{Kind: "HorizontalPodAutoscaler", Name: "worker", Action: "restore", Detail: "maxReplicas → 10"},
	}
	if !slices.Equal(rs, want) {
		t.Fatalf("restore = %+v", rs)
	}
	if h := get("worker"); h.Spec.MaxReplicas != 10 || h.Annotations[AnnotationMaxReplicas] != "" {
		t.Fatalf("worker after restore: max %d annotations %v", h.Spec.MaxReplicas, h.Annotations)
	}
	if h := get("web"); h.Annotations["keep"] != "me" {
		t.Fatalf("restore dropped other annotations: %v", h.Annotations)
	}

	rs, err = o.Scale(ctx, f, ScaleOptions{Restore: true})
	if err != nil || len(rs) != 0 {
		t.Fatalf("restore without saved values: %+v, %v", rs, err)
	}

	rs, err = o.Scale(ctx, f, ScaleOptions{ToMin: true})
	if err != nil {
		t.Fatal(err)
	}
	if rs[0].Detail != "maxReplicas 4 → 1" || rs[1].Detail != "maxReplicas 10 → 2" {
		t.Fatalf("to-min = %+v", rs)
	}
	if get("worker").Spec.MaxReplicas != 2 || get("web").Spec.MaxReplicas != 1 {
		t.Fatal("to-min did not use minReplicas")
	}
	assertDryRun(t, cs, false)
}

func TestScaleRestoreBadAnnotation(t *testing.T) {
	o, _ := newOps(hpa("worker", nil, 5, map[string]string{AnnotationMaxReplicas: "lots"}))
	rs, err := o.Scale(context.Background(), Filter{}, ScaleOptions{Restore: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || !strings.Contains(rs[0].Error, AnnotationMaxReplicas) {
		t.Fatalf("results = %+v", rs)
	}
}

func TestScaleDryRun(t *testing.T) {
	o, cs := newOps(hpa("worker", nil, 5, nil))
	o.DryRun = true
	if _, err := o.Scale(context.Background(), Filter{}, ScaleOptions{Max: 9}); err != nil {
		t.Fatal(err)
	}
	assertDryRun(t, cs, true)
}

func TestWorkloadsAndDelete(t *testing.T) {
	ctx := context.Background()
	objs := []runtime.Object{
		deployment("web", nil),
		deployment("web-canary", nil),
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: ns}},
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "report", Namespace: ns}},
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "cleanup", Namespace: ns}},
	}
	o, cs := newOps(objs...)
	ws, err := o.Workloads(ctx, Filter{Kinds: []string{"Deployment", "CronJob"}, Exclude: []*regexp.Regexp{regexp.MustCompile("canary")}})
	if err != nil {
		t.Fatal(err)
	}
	want := []Workload{{"CronJob", "cleanup"}, {"CronJob", "report"}, {"Deployment", "web"}}
	if !slices.Equal(ws, want) {
		t.Fatalf("Workloads = %v", ws)
	}
	all, err := o.Workloads(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Fatalf("all workloads = %v", all)
	}

	o.DryRun = true
	if rs := o.Delete(ctx, ws); Failed(rs) != 0 {
		t.Fatalf("dry run delete: %+v", rs)
	}
	assertDryRun(t, cs, true)

	o, cs = newOps(objs...)
	rs := o.Delete(ctx, append(ws, Workload{"StatefulSet", "db"}, Workload{"Pod", "x"}))
	if Failed(rs) != 1 || rs[4].Error != "cannot delete kind Pod" {
		t.Fatalf("delete = %+v", rs)
	}
	for _, a := range writes(cs) {
		d := a.(k8stesting.DeleteActionImpl)
		if d.DeleteOptions.PropagationPolicy == nil || *d.DeleteOptions.PropagationPolicy != metav1.DeletePropagationBackground {
			t.Errorf("delete %s: propagation %v", d.Name, d.DeleteOptions.PropagationPolicy)
		}
	}
	left, err := o.Workloads(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Workload{{"Deployment", "web-canary"}}; !slices.Equal(left, want) {
		t.Fatalf("left = %v", left)
	}
}

func service(name string, ann map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: ann, ResourceVersion: "7"},
		Spec:       corev1.ServiceSpec{Selector: map[string]string{"app": "web", "tier": "front"}},
	}
}

func TestMaintenance(t *testing.T) {
	ctx := context.Background()
	for _, ann := range []map[string]string{nil, {"owner": "team"}} {
		o, cs := newOps(service("web", ann))
		get := func() *corev1.Service {
			s, err := cs.CoreV1().Services(ns).Get(ctx, "web", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
		sel := map[string]string{"app": "maintenance"}
		if _, err := o.Maintenance(ctx, "web", true, nil); err == nil || !strings.Contains(err.Error(), "selector is not set") {
			t.Fatalf("no selector: %v", err)
		}
		res, err := o.Maintenance(ctx, "web", true, sel)
		if err != nil {
			t.Fatal(err)
		}
		if res.Action != "maintenance-on" || res.Kind != "Service" {
			t.Fatalf("result = %+v", res)
		}
		s := get()
		if !mapsEqual(s.Spec.Selector, sel) || s.Annotations[AnnotationSelector] != `{"app":"web","tier":"front"}` {
			t.Fatalf("after on: selector %v annotations %v", s.Spec.Selector, s.Annotations)
		}
		if ann != nil && s.Annotations["owner"] != "team" {
			t.Fatalf("lost annotations: %v", s.Annotations)
		}
		if _, err := o.Maintenance(ctx, "web", true, sel); err == nil || !strings.Contains(err.Error(), "already in maintenance") {
			t.Fatalf("on twice: %v", err)
		}
		if res, err = o.Maintenance(ctx, "web", false, nil); err != nil || res.Action != "maintenance-off" {
			t.Fatalf("off: %+v %v", res, err)
		}
		s = get()
		if !mapsEqual(s.Spec.Selector, map[string]string{"app": "web", "tier": "front"}) {
			t.Fatalf("selector not restored: %v", s.Spec.Selector)
		}
		if _, has := s.Annotations[AnnotationSelector]; has {
			t.Fatalf("annotation left behind: %v", s.Annotations)
		}
		if _, err := o.Maintenance(ctx, "web", false, nil); err == nil || !strings.Contains(err.Error(), "not in maintenance") {
			t.Fatalf("off twice: %v", err)
		}

		var patches int
		for _, a := range writes(cs) {
			p := a.(k8stesting.PatchActionImpl)
			patches++
			if p.GetPatchType() != types.JSONPatchType {
				t.Fatalf("patch type %s", p.GetPatchType())
			}
			var ops []map[string]any
			if err := json.Unmarshal(p.GetPatch(), &ops); err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(ops, func(op map[string]any) bool {
				return op["op"] == "test" && op["path"] == "/metadata/resourceVersion" && op["value"] != ""
			}) {
				t.Fatalf("patch has no resourceVersion test: %s", p.GetPatch())
			}
		}
		if patches != 2 {
			t.Fatalf("patches = %d", patches)
		}
	}
}

func TestMaintenanceConflict(t *testing.T) {
	ctx := context.Background()
	o, cs := newOps(service("web", nil))
	cs.PrependReactor("get", "services", func(a k8stesting.Action) (bool, runtime.Object, error) {
		obj, err := cs.Tracker().Get(a.GetResource(), ns, "web")
		if err != nil {
			return true, nil, err
		}
		stale := obj.(*corev1.Service).DeepCopy()
		stale.ResourceVersion = "stale"
		return true, stale, nil
	})
	if _, err := o.Maintenance(ctx, "web", true, map[string]string{"app": "maintenance"}); err == nil {
		t.Fatal("a stale read must not be applied")
	}
	obj, err := cs.Tracker().Get(schema.GroupVersionResource{Version: "v1", Resource: "services"}, ns, "web")
	if err != nil {
		t.Fatal(err)
	}
	if s := obj.(*corev1.Service); s.Spec.Selector["app"] != "web" || s.Annotations[AnnotationSelector] != "" {
		t.Fatalf("service changed: %+v", s)
	}
}

func TestMaintenanceErrors(t *testing.T) {
	ctx := context.Background()
	o, _ := newOps(service("broken", map[string]string{AnnotationSelector: "{not json"}))
	if _, err := o.Maintenance(ctx, "broken", false, nil); err == nil || !strings.Contains(err.Error(), AnnotationSelector) {
		t.Fatalf("bad annotation: %v", err)
	}
	if _, err := o.Maintenance(ctx, "missing", true, map[string]string{"a": "b"}); !apierrors.IsNotFound(err) {
		t.Fatalf("missing service: %v", err)
	}
	o, cs := newOps(service("web", nil))
	o.DryRun = true
	if _, err := o.Maintenance(ctx, "web", true, map[string]string{"app": "m"}); err != nil {
		t.Fatal(err)
	}
	assertDryRun(t, cs, true)
}

func TestJSONPointer(t *testing.T) {
	for in, want := range map[string]string{
		"hilo/previous-selector": "hilo~1previous-selector",
		"a~b/c":                  "a~0b~1c",
		"plain":                  "plain",
	} {
		if got := jsonPointer(in); got != want {
			t.Errorf("jsonPointer(%q) = %q, want %q", in, got, want)
		}
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

type evictions struct {
	mu      sync.Mutex
	calls   map[string]int
	refuse  map[string]int
	keep    bool
	replace bool
}

func pod(name, node string, phase corev1.PodPhase, owner string, ann map[string]string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID(name + "-uid"), Annotations: ann},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: phase},
	}
	if owner != "" {
		p.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: owner, Name: "owner", UID: "owner-uid", Controller: ref(true)}}
	}
	return p
}

func drainFixture(t *testing.T, ev *evictions, extra ...runtime.Object) (*Ops, *fake.Clientset) {
	t.Helper()
	oldRetry, oldPoll := evictRetryInterval, podPollInterval
	evictRetryInterval, podPollInterval = time.Millisecond, time.Millisecond
	t.Cleanup(func() { evictRetryInterval, podPollInterval = oldRetry, oldPoll })
	objs := []runtime.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}},
		pod("web-1", "n1", corev1.PodRunning, "ReplicaSet", nil),
		pod("agent-1", "n1", corev1.PodRunning, "DaemonSet", nil),
		pod("static-1", "n1", corev1.PodRunning, "", map[string]string{corev1.MirrorPodAnnotationKey: "x"}),
		pod("job-done", "n1", corev1.PodSucceeded, "", nil),
		pod("web-2", "n2", corev1.PodRunning, "ReplicaSet", nil),
	}
	o, cs := newOps(append(objs, extra...)...)
	cs.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		obj, err := cs.Tracker().List(podsGVR, podsGVK, a.GetNamespace())
		if err != nil {
			return true, nil, err
		}
		sel := a.(k8stesting.ListAction).GetListRestrictions().Fields
		list := obj.(*corev1.PodList)
		list.Items = slices.DeleteFunc(list.Items, func(p corev1.Pod) bool {
			return !sel.Matches(fields.Set{"spec.nodeName": p.Spec.NodeName})
		})
		return true, list, nil
	})
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		c := a.(k8stesting.CreateAction)
		if c.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		e := c.GetObject().(*policyv1.Eviction)
		ev.mu.Lock()
		defer ev.mu.Unlock()
		ev.calls[e.Name]++
		if ev.refuse[e.Name] < 0 || ev.calls[e.Name] <= ev.refuse[e.Name] {
			return true, nil, apierrors.NewTooManyRequests("disruption budget", 1)
		}
		if ev.keep || slices.Equal(e.DeleteOptions.DryRun, []string{metav1.DryRunAll}) {
			return true, nil, nil
		}
		obj, err := cs.Tracker().Get(podsGVR, e.Namespace, e.Name)
		if err != nil {
			return true, nil, err
		}
		if err := cs.Tracker().Delete(podsGVR, e.Namespace, e.Name); err != nil {
			return true, nil, err
		}
		if ev.replace {
			p := obj.(*corev1.Pod).DeepCopy()
			p.UID = "new-uid"
			p.ResourceVersion = ""
			if err := cs.Tracker().Create(podsGVR, p, e.Namespace); err != nil {
				return true, nil, err
			}
		}
		return true, nil, nil
	})
	return o, cs
}

func podNames(t *testing.T, cs *fake.Clientset) []string {
	t.Helper()
	obj, err := cs.Tracker().List(podsGVR, podsGVK, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range obj.(*corev1.PodList).Items {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	return names
}

func cordoned(t *testing.T, cs *fake.Clientset, node string) bool {
	t.Helper()
	n, err := cs.CoreV1().Nodes().Get(context.Background(), node, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return n.Spec.Unschedulable
}

func TestDrain(t *testing.T) {
	ev := &evictions{calls: map[string]int{}, refuse: map[string]int{"web-1": 2}}
	o, cs := drainFixture(t, ev)
	rs := o.Drain(context.Background(), []string{"n1"}, DrainOptions{Timeout: 5 * time.Second})
	if len(rs) != 1 || rs[0].Error != "" || rs[0].Detail != "2 pods evicted" {
		t.Fatalf("drain = %+v", rs)
	}
	if !cordoned(t, cs, "n1") || cordoned(t, cs, "n2") {
		t.Fatal("cordon")
	}
	if want := []string{"agent-1", "static-1", "web-2"}; !slices.Equal(podNames(t, cs), want) {
		t.Fatalf("pods left = %v, want %v", podNames(t, cs), want)
	}
	if ev.calls["web-1"] != 3 || ev.calls["job-done"] != 1 || ev.calls["agent-1"] != 0 || ev.calls["static-1"] != 0 || ev.calls["web-2"] != 0 {
		t.Fatalf("eviction calls = %v", ev.calls)
	}
}

func TestDrainUnmanagedNeedsForce(t *testing.T) {
	ev := &evictions{calls: map[string]int{}}
	bare := pod("bare", "n1", corev1.PodRunning, "", nil)
	o, cs := drainFixture(t, ev, bare)
	rs := o.Drain(context.Background(), []string{"n1"}, DrainOptions{Timeout: time.Second})
	if !strings.Contains(rs[0].Error, "app/bare") || !strings.Contains(rs[0].Error, "--force") {
		t.Fatalf("drain = %+v", rs)
	}
	if len(ev.calls) != 0 {
		t.Fatalf("evicted without --force: %v", ev.calls)
	}
	if !cordoned(t, cs, "n1") {
		t.Fatal("node should stay cordoned")
	}

	rs = o.Drain(context.Background(), []string{"n1"}, DrainOptions{Force: true, Timeout: time.Second})
	if rs[0].Error != "" || rs[0].Detail != "3 pods evicted" {
		t.Fatalf("forced drain = %+v", rs)
	}
}

func TestDrainDeadlines(t *testing.T) {
	ev := &evictions{calls: map[string]int{}, refuse: map[string]int{"web-1": -1}}
	o, _ := drainFixture(t, ev)
	rs := o.Drain(context.Background(), []string{"n1"}, DrainOptions{Timeout: 30 * time.Millisecond})
	if !strings.Contains(rs[0].Error, "app/web-1: eviction still refused at the deadline") {
		t.Fatalf("drain = %+v", rs)
	}
	if ev.calls["web-1"] < 2 {
		t.Fatalf("eviction was not retried: %v", ev.calls)
	}

	ev = &evictions{calls: map[string]int{}, keep: true}
	o, _ = drainFixture(t, ev)
	rs = o.Drain(context.Background(), []string{"n1"}, DrainOptions{Timeout: 30 * time.Millisecond})
	if !strings.Contains(rs[0].Error, "pod still terminating at the deadline") {
		t.Fatalf("drain = %+v", rs)
	}

	ev = &evictions{calls: map[string]int{}, refuse: map[string]int{"web-1": -1}}
	o, _ = drainFixture(t, ev)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rs = o.Drain(ctx, []string{"n1"}, DrainOptions{Timeout: time.Minute})
	if !strings.Contains(rs[0].Error, context.Canceled.Error()) {
		t.Fatalf("cancelled drain = %+v", rs)
	}
}

func TestDrainReplacedPodCountsAsGone(t *testing.T) {
	ev := &evictions{calls: map[string]int{}, replace: true}
	o, _ := drainFixture(t, ev)
	rs := o.Drain(context.Background(), []string{"n1"}, DrainOptions{Timeout: time.Second})
	if rs[0].Error != "" {
		t.Fatalf("drain = %+v", rs)
	}
}

func TestDrainDryRunAndMissingNode(t *testing.T) {
	ev := &evictions{calls: map[string]int{}}
	o, cs := drainFixture(t, ev)
	o.DryRun = true
	rs := o.Drain(context.Background(), []string{"n1", "gone"}, DrainOptions{Timeout: time.Second})
	if rs[0].Error != "" || rs[0].Detail != "2 pods evicted" {
		t.Fatalf("dry run = %+v", rs)
	}
	if !strings.Contains(rs[1].Error, "not found") || rs[1].Name != "gone" {
		t.Fatalf("missing node = %+v", rs[1])
	}
	if want := []string{"agent-1", "job-done", "static-1", "web-1", "web-2"}; !slices.Equal(podNames(t, cs), want) {
		t.Fatalf("dry run removed pods: %v", podNames(t, cs))
	}
	for _, a := range writes(cs) {
		if got := dryRunOf(t, a); !slices.Equal(got, []string{metav1.DryRunAll}) {
			if c, ok := a.(k8stesting.CreateActionImpl); ok && c.GetSubresource() == "eviction" {
				if dr := c.GetObject().(*policyv1.Eviction).DeleteOptions.DryRun; slices.Equal(dr, []string{metav1.DryRunAll}) {
					continue
				}
			}
			t.Errorf("%s %s/%s not a dry run", a.GetVerb(), a.GetResource().Resource, a.GetSubresource())
		}
	}
}

func configMap(name string, data map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": name, "labels": map[string]any{"app": "web"}},
		"data":     data,
	}}
}

func TestApplyConfigMap(t *testing.T) {
	ctx := context.Background()
	o, cs := newOps()
	res := o.ApplyConfigMap(ctx, configMap("env", map[string]any{"A": "1", "B": "2"}), "web", false)
	if res.Error != "" || res.Action != "create" || res.Detail != "2 keys" {
		t.Fatalf("create = %+v", res)
	}
	cm, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, "env", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cm.Labels["app"] != "web" || cm.Labels["app.kubernetes.io/managed-by"] != "Helm" || cm.Annotations["meta.helm.sh/release-name"] != "web" || cm.Annotations["meta.helm.sh/release-namespace"] != ns {
		t.Fatalf("created metadata = %v %v", cm.Labels, cm.Annotations)
	}
	res = o.ApplyConfigMap(ctx, configMap("env", map[string]any{"C": "3"}), "web", false)
	if res.Error != "" || res.Action != "update" || res.Detail != "1 keys" {
		t.Fatalf("update = %+v", res)
	}
	cm, err = cs.CoreV1().ConfigMaps(ns).Get(ctx, "env", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !mapsEqual(cm.Data, map[string]string{"C": "3"}) {
		t.Fatalf("data = %v", cm.Data)
	}
	for _, a := range cs.Actions() {
		var manager string
		switch a := a.(type) {
		case k8stesting.CreateActionImpl:
			manager = a.CreateOptions.FieldManager
		case k8stesting.UpdateActionImpl:
			manager = a.UpdateOptions.FieldManager
		default:
			continue
		}
		if manager != ReleaseFieldManager {
			t.Errorf("%s by %q", a.GetVerb(), manager)
		}
	}
	assertDryRun(t, cs, false)

	o, cs = newOps()
	o.DryRun = true
	if res := o.ApplyConfigMap(ctx, configMap("env", map[string]any{"A": "1"}), "web", false); res.Error != "" {
		t.Fatal(res.Error)
	}
	assertDryRun(t, cs, true)

	o, cs = newOps()
	cs.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "env", fmt.Errorf("no"))
	})
	if res := o.ApplyConfigMap(ctx, configMap("env", nil), "web", false); !strings.Contains(res.Error, "forbidden") || res.Action != "update" {
		t.Fatalf("forbidden = %+v", res)
	}

	o, _ = newOps()
	if res := o.ApplyConfigMap(ctx, configMap("env", map[string]any{"N": int64(1)}), "web", false); res.Error == "" {
		t.Fatalf("non-string data = %+v", res)
	}
}

func TestApplyConfigMapServerSide(t *testing.T) {
	ctx := context.Background()
	for _, dryRun := range []bool{false, true} {
		o, cs := newOps()
		o.DryRun = dryRun
		var patches []k8stesting.PatchActionImpl
		cs.PrependReactor("patch", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
			patches = append(patches, a.(k8stesting.PatchActionImpl))
			return true, &corev1.ConfigMap{}, nil
		})
		res := o.ApplyConfigMap(ctx, configMap("env", map[string]any{"A": "1"}), "web", true)
		if res.Error != "" || res.Action != "apply" || res.Detail != "1 keys" {
			t.Fatalf("apply = %+v", res)
		}
		if len(patches) != 1 {
			t.Fatalf("patches = %d", len(patches))
		}
		p := patches[0]
		if p.GetPatchType() != types.ApplyPatchType || p.PatchOptions.FieldManager != ReleaseFieldManager || p.PatchOptions.Force == nil || !*p.PatchOptions.Force {
			t.Fatalf("patch = %s %+v", p.GetPatchType(), p.PatchOptions)
		}
		if got := len(p.PatchOptions.DryRun) == 1; got != dryRun {
			t.Fatalf("dry run = %v", p.PatchOptions.DryRun)
		}
		var body map[string]any
		if err := json.Unmarshal(p.GetPatch(), &body); err != nil {
			t.Fatal(err)
		}
		u := unstructured.Unstructured{Object: body}
		if u.GetNamespace() != ns || u.GetLabels()["app"] != "web" || u.GetLabels()["app.kubernetes.io/managed-by"] != "Helm" || u.GetAnnotations()["meta.helm.sh/release-name"] != "web" {
			t.Fatalf("body = %v", body)
		}
		if d, _, _ := unstructured.NestedStringMap(body, "data"); !mapsEqual(d, map[string]string{"A": "1"}) {
			t.Fatalf("data = %v", d)
		}
	}
}

func TestOverrides(t *testing.T) {
	owned := func(release string, extra map[string]string) metav1.ObjectMeta {
		ann := map[string]string{"meta.helm.sh/release-name": release, "meta.helm.sh/release-namespace": ns}
		for k, v := range extra {
			ann[k] = v
		}
		return metav1.ObjectMeta{Namespace: ns, Annotations: ann}
	}
	meta := func(name string, m metav1.ObjectMeta) metav1.ObjectMeta { m.Name = name; return m }
	_, cs := newOps(
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("worker", owned("web", map[string]string{AnnotationMaxReplicas: "5"}))},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("idle", owned("web", nil))},
		&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("other", owned("api", map[string]string{AnnotationMaxReplicas: "3"}))},
		&corev1.Service{ObjectMeta: meta("web", owned("web", map[string]string{AnnotationSelector: `{"app":"web"}`}))},
		&corev1.Service{ObjectMeta: meta("plain", owned("web", nil))},
	)
	got, err := Overrides(context.Background(), cs, ns, "web")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"HorizontalPodAutoscaler/worker is scaled (maxReplicas was 5; undo with hilo ops scale GROUP --restore)",
		"Service/web is in maintenance (undo with hilo ops maintenance off web)",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Overrides = %q", got)
	}
	if got, err := Overrides(context.Background(), cs, ns, "none"); err != nil || len(got) != 0 {
		t.Fatalf("other release = %q, %v", got, err)
	}
	_, cs = newOps()
	cs.PrependReactor("list", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "", fmt.Errorf("no"))
	})
	if _, err := Overrides(context.Background(), cs, ns, "web"); !apierrors.IsForbidden(err) {
		t.Fatalf("forbidden = %v", err)
	}
}
