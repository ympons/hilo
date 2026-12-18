package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"helm.sh/helm/v4/pkg/action"
	hchart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	ri "helm.sh/helm/v4/pkg/release"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/ops"
)

var setFieldManager sync.Once

// NewConfiguration returns a Helm action configuration for a namespace.
func NewConfiguration(getter genericclioptions.RESTClientGetter, namespace, helmDriver string, logger *slog.Logger) (*action.Configuration, error) {
	setFieldManager.Do(func() { kube.ManagedFieldsManager = ops.ReleaseFieldManager })
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(logger.Handler()))
	if err := cfg.Init(getter, namespace, helmDriver); err != nil {
		return nil, err
	}
	return cfg, nil
}

// WaitStrategy maps a release.wait value to Helm's strategy.
func WaitStrategy(s string) kube.WaitStrategy {
	switch s {
	case "legacy":
		return kube.LegacyStrategy
	case "hookOnly":
		return kube.HookOnlyStrategy
	}
	return kube.StatusWatcherStrategy
}

func dryRunStrategy(s string) action.DryRunStrategy {
	switch s {
	case "client":
		return action.DryRunClient
	case "server":
		return action.DryRunServer
	}
	return action.DryRunNone
}

type Outcome struct {
	Release *release.Release
	Action  string
}

// UpgradeOrInstall installs the release when it doesn't exist or was
// uninstalled, and upgrades it otherwise, with every option set explicitly.
func UpgradeOrInstall(ctx context.Context, cfg *action.Configuration, name, namespace string, c *hchart.Chart, vals map[string]any, o config.ReleaseOptions, labels map[string]string, dryRun string) (Outcome, error) {
	if vals == nil {
		vals = map[string]any{}
	}
	hist := action.NewHistory(cfg)
	hist.Max = 1
	versions, err := hist.Run(name)
	install := errors.Is(err, driver.ErrReleaseNotFound)
	if err != nil && !install {
		return Outcome{}, fmt.Errorf("release history: %w", err)
	}
	replace := false
	if !install && lastUninstalled(versions) {
		install, replace = true, true
	}
	if install {
		in := action.NewInstall(cfg)
		in.ReleaseName = name
		in.Namespace = namespace
		in.CreateNamespace = o.CreateNamespace
		in.Replace = replace
		in.WaitStrategy = WaitStrategy(o.Wait)
		in.Timeout = o.Timeout
		in.RollbackOnFailure = o.RollbackOnFailure
		in.ServerSideApply = o.Apply != "client"
		in.Labels = labels
		in.DryRunStrategy = dryRunStrategy(dryRun)
		r, err := in.RunWithContext(ctx, c, vals)
		return outcome(r, "install", err)
	}
	up := action.NewUpgrade(cfg)
	up.Namespace = namespace
	up.WaitStrategy = WaitStrategy(o.Wait)
	up.Timeout = o.Timeout
	up.RollbackOnFailure = o.RollbackOnFailure
	up.CleanupOnFail = o.CleanupOnFail
	up.MaxHistory = o.HistoryMax
	up.Labels = labels
	up.DryRunStrategy = dryRunStrategy(dryRun)
	switch o.Apply {
	case "server":
		up.ServerSideApply = "true"
	case "client":
		up.ServerSideApply = "false"
	default:
		up.ServerSideApply = "auto"
	}
	r, err := up.RunWithContext(ctx, name, c, vals)
	return outcome(r, "upgrade", err)
}

func outcome(r any, act string, err error) (Outcome, error) {
	o := Outcome{Action: act}
	if rel, ok := r.(*release.Release); ok {
		o.Release = rel
	}
	return o, err
}

func lastUninstalled(versions []ri.Releaser) bool {
	var last *release.Release
	for _, v := range versions {
		if r, ok := v.(*release.Release); ok && (last == nil || r.Version > last.Version) {
			last = r
		}
	}
	return last != nil && last.Info != nil && last.Info.Status == rcommon.StatusUninstalled
}

// CurrentDeployed returns the release's current revision when it is deployed.
func CurrentDeployed(cfg *action.Configuration, name string) (*release.Release, error) {
	r, err := cfg.Releases.Last(name)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rel, ok := r.(*release.Release)
	if !ok || rel.Info == nil || rel.Info.Status != rcommon.StatusDeployed {
		return nil, nil
	}
	return rel, nil
}

// UpgradesServerSide reports whether upgrading the release uses server-side
// apply: always with apply server, never with client, and with auto when
// the release was last applied server-side. It is false for installs.
func UpgradesServerSide(cfg *action.Configuration, name, apply string) (bool, error) {
	r, err := cfg.Releases.Last(name)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rel, ok := r.(*release.Release)
	if !ok || rel.Info == nil || rel.Info.Status == rcommon.StatusUninstalled {
		return false, nil
	}
	return ops.ServerSide(rel, apply), nil
}
