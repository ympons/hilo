package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// Releases lists the releases in the configuration's namespace in any
// state but uninstalled.
func Releases(cfg *action.Configuration, namespace string) ([]*release.Release, error) {
	l := action.NewList(cfg)
	l.All = true
	l.SetStateMask()
	rels, err := l.Run()
	if err != nil {
		return nil, err
	}
	var out []*release.Release
	for _, x := range rels {
		r, ok := x.(*release.Release)
		if !ok || r.Namespace != namespace || r.Info != nil && r.Info.Status == rcommon.StatusUninstalled {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// RollbackOptions controls RollbackStuck.
type RollbackOptions struct {
	Releases []string
	Wait     kube.WaitStrategy
	Timeout  time.Duration
	DryRun   bool
}

// RollbackStuck rolls each release whose latest revision is pending back
// to its newest deployed or superseded revision.
func RollbackStuck(ctx context.Context, cfg *action.Configuration, namespace string, opts RollbackOptions, log *slog.Logger) ([]Result, error) {
	rels, err := Releases(cfg, namespace)
	if err != nil {
		return nil, err
	}
	var out []Result
	for _, r := range rels {
		if len(opts.Releases) > 0 && !contains(opts.Releases, r.Name) {
			continue
		}
		if r.Info == nil || !r.Info.Status.IsPending() {
			continue
		}
		hist, err := cfg.Releases.History(r.Name)
		if err != nil {
			out = append(out, errResult("Release", r.Name, "rollback", err))
			continue
		}
		target := 0
		for _, h := range hist {
			v, ok := h.(*release.Release)
			if !ok || v.Version >= r.Version || v.Info == nil {
				continue
			}
			if (v.Info.Status == rcommon.StatusDeployed || v.Info.Status == rcommon.StatusSuperseded) && v.Version > target {
				target = v.Version
			}
		}
		if target == 0 {
			out = append(out, Result{Kind: "Release", Name: r.Name, Action: "skip",
				Detail: fmt.Sprintf("revision %d is %s and no earlier revision was deployed", r.Version, r.Info.Status)})
			continue
		}
		detail := fmt.Sprintf("revision %d (%s) → %d", r.Version, r.Info.Status, target)
		if opts.DryRun {
			out = append(out, Result{Kind: "Release", Name: r.Name, Action: "rollback", Detail: detail, DryRun: true})
			continue
		}
		rb := action.NewRollback(cfg)
		rb.Version = target
		rb.WaitStrategy = opts.Wait
		rb.Timeout = opts.Timeout
		rb.ServerSideApply = "auto"
		rb.CleanupOnFail = true
		rb.MaxHistory = 10
		rb.Description = "hilo ops rollback-stuck"
		if err := rb.Run(r.Name); err != nil {
			out = append(out, errResult("Release", r.Name, "rollback", err))
			continue
		}
		log.Info("rolled back", "release", r.Name, "detail", detail)
		out = append(out, Result{Kind: "Release", Name: r.Name, Action: "rollback", Detail: detail})
	}
	return out, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ServerSide reports whether the next upgrade of rel applies server-side
// under a release.apply setting: always with server, never with client,
// and with auto when rel itself was applied server-side.
func ServerSide(rel *release.Release, apply string) bool {
	switch apply {
	case "server":
		return true
	case "client":
		return false
	}
	return rel.ApplyMethod == string(release.ApplyMethodServerSideApply)
}

// own adds the metadata Helm uses to recognize a release's objects.
func own(obj *unstructured.Unstructured, release, namespace string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels["app.kubernetes.io/managed-by"] = "Helm"
	obj.SetLabels(labels)
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann["meta.helm.sh/release-name"] = release
	ann["meta.helm.sh/release-namespace"] = namespace
	obj.SetAnnotations(ann)
}

// Restore re-creates the workloads the filter selects that are missing
// from the cluster, from the manifests of the deployed releases, owned the
// way the release's next upgrade expects: by server-side apply as Helm's
// field manager, or by a create. apply is the release.apply setting.
func Restore(ctx context.Context, cfg *action.Configuration, mapper meta.RESTMapper, dyn dynamic.Interface, namespace string, f Filter, apply string, dryRun bool, log *slog.Logger) ([]Result, error) {
	rels, err := Releases(cfg, namespace)
	if err != nil {
		return nil, err
	}
	var out []Result
	for _, r := range rels {
		if r.Info == nil || r.Info.Status != rcommon.StatusDeployed {
			continue
		}
		objs, err := ManifestObjects(r.Manifest)
		if err != nil {
			out = append(out, errResult("Release", r.Name, "restore", err))
			continue
		}
		for _, obj := range objs {
			kind, name := obj.GetKind(), obj.GetName()
			if !f.Wants(kind) || !f.Accepts(name) {
				continue
			}
			gvk := obj.GroupVersionKind()
			m, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
			if err != nil {
				out = append(out, errResult(kind, name, "restore", err))
				continue
			}
			ns := obj.GetNamespace()
			if ns == "" {
				ns = namespace
			}
			api := dyn.Resource(m.Resource).Namespace(ns)
			if _, err := api.Get(ctx, name, metav1.GetOptions{}); err == nil {
				continue
			} else if !apierrors.IsNotFound(err) {
				out = append(out, errResult(kind, name, "restore", err))
				continue
			}
			obj.SetNamespace(ns)
			own(obj, r.Name, r.Namespace)
			var dr []string
			if dryRun {
				dr = []string{metav1.DryRunAll}
			}
			if ServerSide(r, apply) {
				_, err = api.Apply(ctx, name, obj, metav1.ApplyOptions{FieldManager: ReleaseFieldManager, DryRun: dr})
			} else {
				_, err = api.Create(ctx, obj, metav1.CreateOptions{FieldManager: ReleaseFieldManager, DryRun: dr})
			}
			if err != nil {
				out = append(out, errResult(kind, name, "restore", err))
				continue
			}
			log.Info("restored", "kind", kind, "name", name, "release", r.Name, "revision", r.Version)
			out = append(out, Result{Kind: kind, Name: name, Action: "restore", Detail: fmt.Sprintf("from release %s revision %d", r.Name, r.Version)})
		}
	}
	return out, nil
}

// ManifestObjects parses rendered manifests, skipping empty documents and
// documents without a kind or name.
func ManifestObjects(manifest string) ([]*unstructured.Unstructured, error) {
	dec := yaml.NewDecoder(strings.NewReader(manifest))
	var out []*unstructured.Unstructured
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(m) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: normalize(m).(map[string]any)}
		if u.GetKind() == "" || u.GetName() == "" {
			continue
		}
		out = append(out, u)
	}
}

func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = normalize(x)
		}
		return t
	case []any:
		for i, x := range t {
			t[i] = normalize(x)
		}
		return t
	case int:
		return int64(t)
	}
	return v
}

// HealthCheck is one URL to probe.
type HealthCheck struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// HealthResult is the outcome of one check.
type HealthResult struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Up     bool   `json:"up"`
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

// Health sends a GET to each URL and reports 2xx answers as up.
func Health(ctx context.Context, client *http.Client, checks []HealthCheck, concurrency int) []HealthResult {
	out := make([]HealthResult, len(checks))
	if concurrency < 1 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, c HealthCheck) {
			defer wg.Done()
			defer func() { <-sem }()
			res := HealthResult{Name: c.Name, URL: c.URL}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
			if err == nil {
				var resp *http.Response
				resp, err = client.Do(req)
				if err == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
					resp.Body.Close()
					res.Status = resp.StatusCode
					res.Up = resp.StatusCode >= 200 && resp.StatusCode < 300
				}
			}
			if err != nil {
				res.Error = err.Error()
			}
			out[i] = res
		}(i, c)
	}
	wg.Wait()
	return out
}

// HealthChecks builds checks from release names with a URL template.
func HealthChecks(names []string, exclude []string, hosts map[string]string, render func(release, host string) (string, error)) ([]HealthCheck, error) {
	var rxs []*regexp.Regexp
	for _, e := range exclude {
		rx, err := regexp.Compile(e)
		if err != nil {
			return nil, err
		}
		rxs = append(rxs, rx)
	}
	var out []HealthCheck
	for _, n := range names {
		skip := false
		for _, rx := range rxs {
			if rx.MatchString(n) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		host := n
		if h, ok := hosts[n]; ok {
			host = h
		}
		u, err := render(n, host)
		if err != nil {
			return nil, err
		}
		out = append(out, HealthCheck{Name: n, URL: u})
	}
	return out, nil
}
