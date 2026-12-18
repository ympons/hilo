package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"helm.sh/helm/v4/pkg/action"
	ri "helm.sh/helm/v4/pkg/release"
	release "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/kube"
	"github.com/ympons/hilo/internal/ops"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/target"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

const (
	LabelApp         = "hilo.app"
	LabelChart       = "hilo.chart"
	LabelEnvironment = "hilo.environment"
)

type Status string

const (
	Deployed   Status = "deployed"
	Unchanged  Status = "unchanged"
	DryRun     Status = "dry-run"
	Failed     Status = "failed"
	NotStarted Status = "not started"
)

// Unit is one app deployed to one namespace, optionally of a target.
type Unit struct {
	App       string
	Chart     string
	Target    *target.Target
	Namespace string
}

func (u Unit) String() string {
	where := u.Namespace
	if u.Target != nil {
		where = u.Target.Name + "/" + u.Namespace
	}
	return u.App + " → " + where
}

type Result struct {
	Unit       string `json:"unit"`
	App        string `json:"app"`
	Target     string `json:"target,omitempty"`
	Namespace  string `json:"namespace"`
	Release    string `json:"release,omitempty"`
	Status     Status `json:"status"`
	Action     string `json:"action,omitempty"`
	Revision   int    `json:"revision,omitempty"`
	AppVersion string `json:"appVersion,omitempty"`
	Error      string `json:"error,omitempty"`
	Duration   string `json:"duration,omitempty"`
}

// Hook runs a deploy hook. A pre-deploy error fails the unit.
type Hook func(ctx context.Context, ev pluginsdk.Event, t *target.Target, log *slog.Logger) error

type Runner struct {
	Project     *project.Project
	Targets     *target.Set
	Cloud       target.Cloud
	Getenv      func(string) (string, bool)
	Kubeconfig  string
	KubeContext string
	HelmDriver  string

	Base          project.Selection
	Values        map[string]any
	Image         string
	SkipUnchanged bool
	DryRun        string
	Yes           bool
	Concurrency   int
	Now           func() time.Time
	PostRender    func(*project.Unit, *target.Target, *slog.Logger) ([]chart.PostRenderer, error)
	PreDeploy     []Hook
	PostDeploy    []Hook

	Out       io.Writer
	NewLogger func(w io.Writer) *slog.Logger
}

// Getter returns cluster access for a unit.
func (r *Runner) Getter(ctx context.Context, t *target.Target, namespace string) (genericclioptions.RESTClientGetter, error) {
	if t != nil {
		return r.Targets.Getter(ctx, r.Cloud, t, r.Kubeconfig, namespace, r.Getenv)
	}
	return kube.FromKubeconfig(r.Kubeconfig, r.KubeContext, namespace), nil
}

// Run deploys units, at most Concurrency at a time. After the first
// failure no new unit starts; running units finish.
func (r *Runner) Run(ctx context.Context, units []Unit) []Result {
	n := r.Concurrency
	if n < 1 {
		n = 1
	}
	results := make([]Result, len(units))
	sem := make(chan struct{}, n)
	var failed atomic.Bool
	var wg sync.WaitGroup
	var printMu sync.Mutex
	for i, u := range units {
		results[i] = Result{Unit: u.String(), App: u.App, Namespace: u.Namespace, Status: NotStarted}
		if u.Target != nil {
			results[i].Target = u.Target.Name
		}
		if failed.Load() || ctx.Err() != nil {
			continue
		}
		sem <- struct{}{}
		if failed.Load() || ctx.Err() != nil {
			<-sem
			continue
		}
		wg.Add(1)
		go func(i int, u Unit) {
			defer wg.Done()
			defer func() { <-sem }()
			var buf bytes.Buffer
			log := r.NewLogger(&buf)
			start := time.Now()
			res := r.unit(ctx, u, log)
			res.Unit, res.App, res.Namespace = u.String(), u.App, u.Namespace
			if u.Target != nil {
				res.Target = u.Target.Name
			}
			res.Duration = time.Since(start).Round(time.Millisecond).String()
			if res.Status == Failed {
				failed.Store(true)
				log.Error(res.Error)
			}
			printMu.Lock()
			fmt.Fprintf(r.Out, "--- %s ---\n%s", u, buf.String())
			printMu.Unlock()
			results[i] = res
		}(i, u)
	}
	wg.Wait()
	return results
}

func fail(res Result, err error) Result {
	res.Status = Failed
	res.Error = err.Error()
	return res
}

func (r *Runner) unit(ctx context.Context, u Unit, log *slog.Logger) Result {
	var res Result
	if u.Target != nil && u.Target.Protected && !r.Yes && r.DryRun == "" {
		return fail(res, fmt.Errorf("target %s is protected; pass --yes to deploy to it", u.Target.Name))
	}
	getter, err := r.Getter(ctx, u.Target, u.Namespace)
	if err != nil {
		return fail(res, err)
	}
	cfg, err := NewConfiguration(getter, u.Namespace, r.HelmDriver, log)
	if err != nil {
		return fail(res, err)
	}
	sel := r.Base
	sel.Facts.App = u.App
	sel.Facts.Chart = u.Chart
	sel.Facts.Namespace = u.Namespace
	if u.Target != nil {
		if sel.Facts.Environment == "" {
			sel.Facts.Environment = u.Target.Field("environment")
		}
		sel.SecretVars = u.Target.Vars()
	}
	sel.Overrides = copyMap(r.Base.Overrides)
	sel.OverOrder = append([]string(nil), r.Base.OverOrder...)
	if img := r.Project.Config.Deploy.Image; img != nil {
		if _, set := sel.Overrides[img.Key]; !set {
			image, source, err := r.image(ctx, getter, img, u, sel)
			if err != nil {
				return fail(res, err)
			}
			log.Info("image", "ref", image, "from", source)
			sel.Overrides[img.Key] = image
			sel.OverOrder = append(sel.OverOrder, img.Key)
		}
	}
	pu, err := r.Project.Resolve(sel)
	if err != nil {
		return fail(res, err)
	}
	var post []chart.PostRenderer
	if r.PostRender != nil {
		if post, err = r.PostRender(pu, u.Target, log); err != nil {
			return fail(res, err)
		}
	}
	built, _, err := r.Project.Build(ctx, pu, project.BuildOptions{UserValues: r.Values, Now: r.Now(), Render: true, PostRender: post, Logger: log})
	if err != nil {
		return fail(res, err)
	}
	if err := chart.Lint(ctx, built.Chart, u.Namespace, r.Values); err != nil {
		return fail(res, fmt.Errorf("lint: %w", err))
	}
	opts := r.Project.Config.ReleaseOptions()
	name, err := config.Expand(opts.Name, config.Context{Vars: pu.Facts.Map()})
	if err != nil {
		return fail(res, fmt.Errorf("release.name: %w", err))
	}
	res.Release = name
	res.AppVersion = built.Metadata.AppVersion
	if r.SkipUnchanged {
		cur, err := CurrentDeployed(cfg, name)
		if err != nil {
			return fail(res, err)
		}
		if unchanged(cur, built.Metadata.AppVersion) {
			log.Info("unchanged", "release", name, "appVersion", built.Metadata.AppVersion, "revision", cur.Version)
			res.Status, res.Revision = Unchanged, cur.Version
			return res
		}
	}
	if err := r.checkOverrides(ctx, cfg, getter, name, u.Namespace, opts.Apply, log); err != nil {
		return fail(res, err)
	}
	ev := pluginsdk.Event{
		Protocol: pluginsdk.Protocol,
		DryRun:   r.DryRun != "",
		Release: pluginsdk.Release{
			Name: name, Namespace: u.Namespace, Chart: built.Metadata.Name,
			Version: built.Metadata.Version, AppVersion: built.Metadata.AppVersion,
		},
	}
	if u.Target != nil {
		ev.Target = map[string]string{"name": u.Target.Name, "environment": u.Target.Field("environment"), "namespace": u.Namespace}
	}
	ev.Event = pluginsdk.EventPreDeploy
	for _, h := range r.PreDeploy {
		if err := h(ctx, ev, u.Target, log); err != nil {
			return fail(res, err)
		}
	}
	labels := map[string]string{LabelApp: u.App, LabelChart: pu.Facts.Value("chart"), LabelEnvironment: pu.Facts.Value("environment")}
	log.Info("deploying", "release", name, "namespace", u.Namespace, "chart", built.Metadata.Name+"-"+built.Metadata.Version, "appVersion", built.Metadata.AppVersion)
	out, derr := UpgradeOrInstall(ctx, cfg, name, u.Namespace, built.Chart, r.Values, opts, labels, r.DryRun)
	res.Action = out.Action
	if out.Release != nil {
		res.Revision = out.Release.Version
	}
	switch {
	case derr != nil:
		res = fail(res, derr)
	case r.DryRun != "":
		res.Status = DryRun
	default:
		res.Status = Deployed
		log.Info("deployed", "release", name, "revision", res.Revision, "action", out.Action)
	}
	ev.Event = pluginsdk.EventPostDeploy
	ev.Status = string(res.Status)
	ev.Error = res.Error
	for _, h := range r.PostDeploy {
		if err := h(ctx, ev, u.Target, log); err != nil {
			log.Warn("post-deploy hook failed", "error", err)
		}
	}
	return res
}

func unchanged(cur *release.Release, appVersion string) bool {
	return cur != nil && cur.Chart != nil && cur.Chart.Metadata != nil && cur.Chart.Metadata.AppVersion == appVersion
}

func (r *Runner) image(ctx context.Context, getter genericclioptions.RESTClientGetter, img *config.Image, u Unit, sel project.Selection) (string, string, error) {
	if r.Image != "" {
		return r.Image, "--image", nil
	}
	vars := map[string]string{"app": u.App, "chart": sel.Facts.Chart, "namespace": u.Namespace, "environment": sel.Facts.Environment}
	if vars["chart"] == "" {
		vars["chart"] = u.App
	}
	if img.Deployment != "" {
		name, err := config.Expand(img.Deployment, config.Context{Vars: vars, Getenv: r.Getenv})
		if err != nil {
			return "", "", fmt.Errorf("deploy.image.deployment: %w", err)
		}
		cs, err := kube.Clientset(getter)
		if err != nil {
			return "", "", err
		}
		d, err := cs.AppsV1().Deployments(u.Namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil && len(d.Spec.Template.Spec.Containers) > 0:
			return d.Spec.Template.Spec.Containers[0].Image, "deployment " + name, nil
		case err != nil && !apierrors.IsNotFound(err):
			return "", "", fmt.Errorf("read deployment %s: %w", name, err)
		}
	}
	if img.Fallback == "" {
		return "", "", errors.New("no image: pass --image or set deploy.image.fallback")
	}
	v, err := config.Expand(img.Fallback, config.Context{Vars: vars, Getenv: r.Getenv})
	if err != nil {
		return "", "", fmt.Errorf("deploy.image.fallback: %w", err)
	}
	return v, "fallback", nil
}

// checkOverrides refuses a server-side apply upgrade over day-2 changes it
// would conflict with, before Helm fails half-way and cannot roll back.
func (r *Runner) checkOverrides(ctx context.Context, cfg *action.Configuration, getter genericclioptions.RESTClientGetter, name, namespace, apply string, log *slog.Logger) error {
	ssa, err := UpgradesServerSide(cfg, name, apply)
	if err != nil || !ssa {
		return err
	}
	cs, err := kube.Clientset(getter)
	if err != nil {
		return err
	}
	found, err := ops.Overrides(ctx, cs, namespace, name)
	if apierrors.IsForbidden(err) {
		log.Warn("cannot check for day-2 changes", "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("check for day-2 changes: %w", err)
	}
	if len(found) > 0 {
		return fmt.Errorf("release %s has day-2 changes a server-side apply upgrade would conflict with: %s; undo them before deploying (with release.apply: client, deploys overwrite them instead)", name, strings.Join(found, "; "))
	}
	return nil
}

// Releases lists the releases in a namespace as units, taking app and
// chart from hilo's release labels or the release name.
func (r *Runner) Releases(ctx context.Context, t *target.Target, namespace string, log *slog.Logger) ([]Unit, error) {
	getter, err := r.Getter(ctx, t, namespace)
	if err != nil {
		return nil, err
	}
	cfg, err := NewConfiguration(getter, namespace, r.HelmDriver, log)
	if err != nil {
		return nil, err
	}
	l := action.NewList(cfg)
	l.Deployed, l.Failed, l.Pending = true, true, true
	l.SetStateMask()
	rels, err := l.Run()
	if err != nil {
		return nil, err
	}
	return releaseUnits(rels, t, namespace), nil
}

func releaseUnits(rels []ri.Releaser, t *target.Target, namespace string) []Unit {
	var units []Unit
	for _, x := range rels {
		rel, ok := x.(*release.Release)
		if !ok || rel.Namespace != namespace {
			continue
		}
		app := rel.Labels[LabelApp]
		if app == "" {
			app = rel.Name
		}
		ch := rel.Labels[LabelChart]
		if ch == "" {
			ch = app
		}
		units = append(units, Unit{App: app, Chart: ch, Target: t, Namespace: namespace})
	}
	return units
}

// Summary writes one line per unit.
func Summary(w io.Writer, results []Result) {
	width := 4
	for _, r := range results {
		width = max(width, utf8.RuneCountInString(r.Unit))
	}
	fmt.Fprintf(w, "%-*s  %-11s  %s\n", width, "UNIT", "STATUS", "DETAIL")
	for _, r := range results {
		detail := r.Error
		if detail == "" && r.Release != "" {
			detail = fmt.Sprintf("release %s", r.Release)
			if r.Revision > 0 {
				detail += fmt.Sprintf(" revision %d", r.Revision)
			}
		}
		fmt.Fprintf(w, "%-*s  %-11s  %s\n", width, r.Unit, r.Status, strings.SplitN(detail, "\n", 2)[0])
	}
}

// Err converts results into the command's error: nil when every unit
// succeeded, the unit's error for a single unit, and a partial failure
// otherwise.
func Err(results []Result) error {
	var bad []Result
	for _, r := range results {
		if r.Status == Failed || r.Status == NotStarted {
			bad = append(bad, r)
		}
	}
	switch {
	case len(bad) == 0:
		return nil
	case len(results) == 1:
		if bad[0].Error != "" {
			return errors.New(bad[0].Error)
		}
		return errors.New("not started")
	}
	return output.PartialError("%d of %d units failed or did not start", len(bad), len(results))
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
