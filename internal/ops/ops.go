// Package ops implements day-2 operations against a namespace.
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/ympons/hilo/internal/config"
)

// Annotations hilo uses to remember what it changed.
const (
	AnnotationMaxReplicas = "hilo/previous-max-replicas"
	AnnotationSelector    = "hilo/previous-selector"
	AnnotationRestartedAt = "kubectl.kubernetes.io/restartedAt"
)

// Field managers: FieldManager owns day-2 changes; ReleaseFieldManager, the
// Helm CLI's name, owns release content so hilo and the Helm CLI can take
// turns on a release.
const (
	FieldManager        = "hilo"
	ReleaseFieldManager = "helm"
)

var (
	evictRetryInterval = 5 * time.Second
	podPollInterval    = 2 * time.Second
)

// Result is the outcome for one object.
type Result struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"`
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
	DryRun bool   `json:"dryRun,omitempty"`
}

// Failed counts results with errors.
func Failed(rs []Result) int {
	n := 0
	for _, r := range rs {
		if r.Error != "" {
			n++
		}
	}
	return n
}

// Filter selects workloads by kind and name.
type Filter struct {
	Kinds   []string
	Match   *regexp.Regexp
	Exclude []*regexp.Regexp
	Names   []string
}

// GroupFilter builds a filter from an ops group.
func GroupFilter(g config.OpsGroup) (Filter, error) {
	f := Filter{Kinds: g.Kinds}
	if g.Match != "" {
		rx, err := regexp.Compile(g.Match)
		if err != nil {
			return f, err
		}
		f.Match = rx
	}
	for _, e := range g.Exclude {
		rx, err := regexp.Compile(e)
		if err != nil {
			return f, err
		}
		f.Exclude = append(f.Exclude, rx)
	}
	return f, nil
}

// Wants reports whether kind is selected.
func (f Filter) Wants(kind string) bool {
	return len(f.Kinds) == 0 || slices.Contains(f.Kinds, kind)
}

// Accepts reports whether name passes the name rules.
func (f Filter) Accepts(name string) bool {
	if len(f.Names) > 0 && !slices.Contains(f.Names, name) {
		return false
	}
	if f.Match != nil && !f.Match.MatchString(name) {
		return false
	}
	for _, rx := range f.Exclude {
		if rx.MatchString(name) {
			return false
		}
	}
	return true
}

// Ops runs operations in one namespace.
type Ops struct {
	Client      kubernetes.Interface
	Namespace   string
	Log         *slog.Logger
	DryRun      bool
	Concurrency int
	Now         func() time.Time
}

func (o *Ops) dryRun() []string {
	if o.DryRun {
		return []string{metav1.DryRunAll}
	}
	return nil
}

func (o *Ops) each(names []string, fn func(name string) Result) []Result {
	n := o.Concurrency
	if n < 1 {
		n = 1
	}
	out := make([]Result, len(names))
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, name string) {
			defer wg.Done()
			defer func() { <-sem }()
			out[i] = fn(name)
		}(i, name)
	}
	wg.Wait()
	return out
}

func errResult(kind, name, action string, err error) Result {
	return Result{Kind: kind, Name: name, Action: action, Error: err.Error()}
}

// Deployments lists the names of Deployments the filter selects.
func (o *Ops) Deployments(ctx context.Context, f Filter, selector string) ([]string, error) {
	list, err := o.Client.AppsV1().Deployments(o.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	var names []string
	for _, d := range list.Items {
		if f.Accepts(d.Name) {
			names = append(names, d.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// Restart rollout-restarts Deployments the way kubectl does: by stamping
// the pod template with the restart time.
func (o *Ops) Restart(ctx context.Context, names []string) []Result {
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	stamp := now().UTC().Format(time.RFC3339)
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{"annotations": map[string]string{AnnotationRestartedAt: stamp}}}}})
	return o.each(names, func(name string) Result {
		_, err := o.Client.AppsV1().Deployments(o.Namespace).Patch(ctx, name, types.StrategicMergePatchType, patch, metav1.PatchOptions{FieldManager: FieldManager, DryRun: o.dryRun()})
		if err != nil {
			return errResult("Deployment", name, "restart", err)
		}
		o.Log.Info("restarted", "deployment", name)
		return Result{Kind: "Deployment", Name: name, Action: "restart"}
	})
}

// ScaleOptions sets maxReplicas: to Max, to each HPA's minReplicas with
// ToMin, or back to the saved value with Restore.
type ScaleOptions struct {
	Max     int32
	ToMin   bool
	Restore bool
}

// Scale changes the maxReplicas of the HPAs the filter selects, saving the
// previous value in an annotation.
func (o *Ops) Scale(ctx context.Context, f Filter, opts ScaleOptions) ([]Result, error) {
	api := o.Client.AutoscalingV2().HorizontalPodAutoscalers(o.Namespace)
	list, err := api.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var targets []string
	saved := map[string]string{}
	mins := map[string]int32{}
	for _, h := range list.Items {
		if !f.Accepts(h.Name) {
			continue
		}
		prev, has := h.Annotations[AnnotationMaxReplicas]
		if opts.Restore && !has {
			continue
		}
		if !opts.Restore && has {
			return nil, fmt.Errorf("HorizontalPodAutoscaler %s is already scaled (maxReplicas was %s); restore it first", h.Name, prev)
		}
		targets = append(targets, h.Name)
		saved[h.Name] = strconv.Itoa(int(h.Spec.MaxReplicas))
		if opts.Restore {
			saved[h.Name] = prev
		}
		mins[h.Name] = 1
		if h.Spec.MinReplicas != nil {
			mins[h.Name] = *h.Spec.MinReplicas
		}
	}
	sort.Strings(targets)
	return o.each(targets, func(name string) Result {
		var patch map[string]any
		var to int32
		switch {
		case opts.Restore:
			n, err := strconv.ParseInt(saved[name], 10, 32)
			if err != nil {
				return errResult("HorizontalPodAutoscaler", name, "restore", fmt.Errorf("annotation %s: %w", AnnotationMaxReplicas, err))
			}
			to = int32(n)
			patch = map[string]any{"metadata": map[string]any{"annotations": map[string]any{AnnotationMaxReplicas: nil}}, "spec": map[string]any{"maxReplicas": to}}
		default:
			to = opts.Max
			if opts.ToMin {
				to = mins[name]
			}
			patch = map[string]any{"metadata": map[string]any{"annotations": map[string]any{AnnotationMaxReplicas: saved[name]}}, "spec": map[string]any{"maxReplicas": to}}
		}
		b, _ := json.Marshal(patch)
		action := "scale"
		if opts.Restore {
			action = "restore"
		}
		if _, err := api.Patch(ctx, name, types.MergePatchType, b, metav1.PatchOptions{FieldManager: FieldManager, DryRun: o.dryRun()}); err != nil {
			return errResult("HorizontalPodAutoscaler", name, action, err)
		}
		detail := fmt.Sprintf("maxReplicas %s → %d", saved[name], to)
		if opts.Restore {
			detail = fmt.Sprintf("maxReplicas → %d", to)
		}
		o.Log.Info(action, "hpa", name, "detail", detail)
		return Result{Kind: "HorizontalPodAutoscaler", Name: name, Action: action, Detail: detail}
	}), nil
}

// Workload is a deletable object.
type Workload struct {
	Kind string
	Name string
}

// Workloads lists the Deployments, StatefulSets and CronJobs the filter
// selects.
func (o *Ops) Workloads(ctx context.Context, f Filter) ([]Workload, error) {
	var out []Workload
	if f.Wants("Deployment") {
		l, err := o.Client.AppsV1().Deployments(o.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for _, x := range l.Items {
			out = append(out, Workload{"Deployment", x.Name})
		}
	}
	if f.Wants("StatefulSet") {
		l, err := o.Client.AppsV1().StatefulSets(o.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for _, x := range l.Items {
			out = append(out, Workload{"StatefulSet", x.Name})
		}
	}
	if f.Wants("CronJob") {
		l, err := o.Client.BatchV1().CronJobs(o.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		for _, x := range l.Items {
			out = append(out, Workload{"CronJob", x.Name})
		}
	}
	out = slices.DeleteFunc(out, func(w Workload) bool { return !f.Accepts(w.Name) })
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Delete deletes workloads, letting their pods terminate gracefully.
func (o *Ops) Delete(ctx context.Context, ws []Workload) []Result {
	keys := make([]string, len(ws))
	byKey := map[string]Workload{}
	for i, w := range ws {
		keys[i] = w.Kind + "/" + w.Name
		byKey[keys[i]] = w
	}
	prop := metav1.DeletePropagationBackground
	return o.each(keys, func(k string) Result {
		w := byKey[k]
		opts := metav1.DeleteOptions{PropagationPolicy: &prop, DryRun: o.dryRun()}
		var err error
		switch w.Kind {
		case "Deployment":
			err = o.Client.AppsV1().Deployments(o.Namespace).Delete(ctx, w.Name, opts)
		case "StatefulSet":
			err = o.Client.AppsV1().StatefulSets(o.Namespace).Delete(ctx, w.Name, opts)
		case "CronJob":
			err = o.Client.BatchV1().CronJobs(o.Namespace).Delete(ctx, w.Name, opts)
		default:
			err = fmt.Errorf("cannot delete kind %s", w.Kind)
		}
		if err != nil {
			return errResult(w.Kind, w.Name, "delete", err)
		}
		o.Log.Info("deleted", "kind", w.Kind, "name", w.Name)
		return Result{Kind: w.Kind, Name: w.Name, Action: "delete"}
	})
}

// Maintenance points a Service at selector (on), saving its selector in
// an annotation, or restores the saved selector (off).
func (o *Ops) Maintenance(ctx context.Context, service string, on bool, selector map[string]string) (Result, error) {
	api := o.Client.CoreV1().Services(o.Namespace)
	svc, err := api.Get(ctx, service, metav1.GetOptions{})
	if err != nil {
		return Result{}, err
	}
	saved, has := svc.Annotations[AnnotationSelector]
	var ops []map[string]any
	var detail string
	if on {
		if has {
			return Result{}, fmt.Errorf("service %s is already in maintenance", service)
		}
		if len(selector) == 0 {
			return Result{}, errors.New("ops.maintenance.selector is not set")
		}
		prev, err := json.Marshal(svc.Spec.Selector)
		if err != nil {
			return Result{}, err
		}
		if svc.Annotations == nil {
			ops = append(ops, map[string]any{"op": "add", "path": "/metadata/annotations", "value": map[string]string{}})
		}
		ops = append(ops,
			map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": svc.ResourceVersion},
			map[string]any{"op": "add", "path": "/metadata/annotations/" + jsonPointer(AnnotationSelector), "value": string(prev)},
			map[string]any{"op": "replace", "path": "/spec/selector", "value": selector},
		)
		detail = fmt.Sprintf("selector → %v", selector)
	} else {
		if !has {
			return Result{}, fmt.Errorf("service %s is not in maintenance (no %s annotation)", service, AnnotationSelector)
		}
		var prev map[string]string
		if err := json.Unmarshal([]byte(saved), &prev); err != nil {
			return Result{}, fmt.Errorf("annotation %s: %w", AnnotationSelector, err)
		}
		ops = append(ops,
			map[string]any{"op": "test", "path": "/metadata/resourceVersion", "value": svc.ResourceVersion},
			map[string]any{"op": "remove", "path": "/metadata/annotations/" + jsonPointer(AnnotationSelector)},
			map[string]any{"op": "replace", "path": "/spec/selector", "value": prev},
		)
		detail = fmt.Sprintf("selector → %v", prev)
	}
	b, _ := json.Marshal(ops)
	if _, err := api.Patch(ctx, service, types.JSONPatchType, b, metav1.PatchOptions{FieldManager: FieldManager, DryRun: o.dryRun()}); err != nil {
		return Result{}, err
	}
	action := "maintenance-off"
	if on {
		action = "maintenance-on"
	}
	o.Log.Info(action, "service", service, "detail", detail)
	return Result{Kind: "Service", Name: service, Action: action, Detail: detail}, nil
}

func jsonPointer(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '~':
			out = append(out, '~', '0')
		case '/':
			out = append(out, '~', '1')
		default:
			out = append(out, s[i])
		}
	}
	return string(out)
}

// DrainOptions controls Drain.
type DrainOptions struct {
	Force   bool
	Timeout time.Duration
}

// Drain cordons each node and evicts its pods through the Eviction API,
// leaving DaemonSet and mirror pods alone. Evictions refused by a
// PodDisruptionBudget are retried until the timeout.
func (o *Ops) Drain(ctx context.Context, nodes []string, opts DrainOptions) []Result {
	var out []Result
	for _, node := range nodes {
		out = append(out, o.drain(ctx, node, opts))
	}
	return out
}

func (o *Ops) drain(ctx context.Context, node string, opts DrainOptions) Result {
	nodes := o.Client.CoreV1().Nodes()
	patch := []byte(`{"spec":{"unschedulable":true}}`)
	if _, err := nodes.Patch(ctx, node, types.StrategicMergePatchType, patch, metav1.PatchOptions{FieldManager: FieldManager, DryRun: o.dryRun()}); err != nil {
		return errResult("Node", node, "drain", err)
	}
	o.Log.Info("cordoned", "node", node)
	pods, err := o.Client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String()})
	if err != nil {
		return errResult("Node", node, "drain", err)
	}
	var evict []corev1.Pod
	var unmanaged []string
	for _, p := range pods.Items {
		if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
			continue
		}
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			evict = append(evict, p)
			continue
		}
		ctrl := metav1.GetControllerOf(&p)
		if ctrl != nil && ctrl.Kind == "DaemonSet" {
			continue
		}
		if ctrl == nil && !opts.Force {
			unmanaged = append(unmanaged, p.Namespace+"/"+p.Name)
			continue
		}
		evict = append(evict, p)
	}
	if len(unmanaged) > 0 {
		return errResult("Node", node, "drain", fmt.Errorf("pods without a controller would not come back: %v; pass --force to evict them", unmanaged))
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var errs []string
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, p := range evict {
		wg.Add(1)
		go func(p corev1.Pod) {
			defer wg.Done()
			if err := o.evict(ctx, p, deadline); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("%s/%s: %v", p.Namespace, p.Name, err))
				mu.Unlock()
			}
		}(p)
	}
	wg.Wait()
	if len(errs) > 0 {
		sort.Strings(errs)
		return errResult("Node", node, "drain", errors.New(strings.Join(errs, "; ")))
	}
	o.Log.Info("drained", "node", node, "pods", len(evict))
	return Result{Kind: "Node", Name: node, Action: "drain", Detail: fmt.Sprintf("%d pods evicted", len(evict))}
}

func (o *Ops) evict(ctx context.Context, p corev1.Pod, deadline time.Time) error {
	ev := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace}, DeleteOptions: &metav1.DeleteOptions{DryRun: o.dryRun()}}
	for {
		err := o.Client.PolicyV1().Evictions(p.Namespace).Evict(ctx, ev)
		switch {
		case err == nil, apierrors.IsNotFound(err):
			if o.DryRun {
				return nil
			}
			return o.waitGone(ctx, p, deadline)
		case apierrors.IsTooManyRequests(err):
			if time.Now().After(deadline) {
				return fmt.Errorf("eviction still refused at the deadline: %w", err)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(evictRetryInterval):
			}
		default:
			return err
		}
	}
}

func (o *Ops) waitGone(ctx context.Context, p corev1.Pod, deadline time.Time) error {
	for {
		cur, err := o.Client.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || err == nil && cur.UID != p.UID {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("pod still terminating at the deadline")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(podPollInterval):
		}
	}
}

// ApplyConfigMap writes a ConfigMap rendered for a release. When the
// release applies server-side it is applied as Helm's field manager, taking
// over conflicting fields; otherwise its data replaces the live data, or it
// is created.
func (o *Ops) ApplyConfigMap(ctx context.Context, cm *unstructured.Unstructured, release string, serverSide bool) Result {
	name := cm.GetName()
	obj := cm.DeepCopy()
	obj.SetNamespace(o.Namespace)
	own(obj, release, o.Namespace)
	data, _, err := unstructured.NestedStringMap(obj.Object, "data")
	if err != nil {
		return errResult("ConfigMap", name, "apply", err)
	}
	detail := fmt.Sprintf("%d keys", len(data))
	api := o.Client.CoreV1().ConfigMaps(o.Namespace)
	if serverSide {
		b, err := obj.MarshalJSON()
		if err != nil {
			return errResult("ConfigMap", name, "apply", err)
		}
		force := true
		if _, err := api.Patch(ctx, name, types.ApplyPatchType, b, metav1.PatchOptions{FieldManager: ReleaseFieldManager, Force: &force, DryRun: o.dryRun()}); err != nil {
			return errResult("ConfigMap", name, "apply", err)
		}
		o.Log.Info("applied", "configmap", name, "keys", len(data))
		return Result{Kind: "ConfigMap", Name: name, Action: "apply", Detail: detail}
	}
	cur, err := api.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		var created corev1.ConfigMap
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &created); err != nil {
			return errResult("ConfigMap", name, "create", err)
		}
		if _, err := api.Create(ctx, &created, metav1.CreateOptions{FieldManager: ReleaseFieldManager, DryRun: o.dryRun()}); err != nil {
			return errResult("ConfigMap", name, "create", err)
		}
		o.Log.Info("created", "configmap", name, "keys", len(data))
		return Result{Kind: "ConfigMap", Name: name, Action: "create", Detail: detail}
	case err != nil:
		return errResult("ConfigMap", name, "update", err)
	}
	cur.Data = data
	if _, err := api.Update(ctx, cur, metav1.UpdateOptions{FieldManager: ReleaseFieldManager, DryRun: o.dryRun()}); err != nil {
		return errResult("ConfigMap", name, "update", err)
	}
	o.Log.Info("updated", "configmap", name, "keys", len(data))
	return Result{Kind: "ConfigMap", Name: name, Action: "update", Detail: detail}
}

// Overrides describes the day-2 changes in effect on a release's
// HorizontalPodAutoscalers and Services: values a server-side apply
// upgrade of the release would conflict with.
func Overrides(ctx context.Context, cs kubernetes.Interface, namespace, release string) ([]string, error) {
	owned := func(m metav1.ObjectMeta) bool {
		return m.Annotations["meta.helm.sh/release-name"] == release && m.Annotations["meta.helm.sh/release-namespace"] == namespace
	}
	var out []string
	hpas, err := cs.AutoscalingV2().HorizontalPodAutoscalers(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, h := range hpas.Items {
		if prev, ok := h.Annotations[AnnotationMaxReplicas]; ok && owned(h.ObjectMeta) {
			out = append(out, fmt.Sprintf("HorizontalPodAutoscaler/%s is scaled (maxReplicas was %s; undo with hilo ops scale GROUP --restore)", h.Name, prev))
		}
	}
	svcs, err := cs.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for _, svc := range svcs.Items {
		if _, ok := svc.Annotations[AnnotationSelector]; ok && owned(svc.ObjectMeta) {
			out = append(out, fmt.Sprintf("Service/%s is in maintenance (undo with hilo ops maintenance off %s)", svc.Name, svc.Name))
		}
	}
	return out, nil
}
