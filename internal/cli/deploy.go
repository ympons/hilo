package cli

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/deploy"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/target"
)

type clusterFlags struct {
	kubeconfig  string
	kubeContext string
}

func (c *clusterFlags) register(a *App, cmd *cobra.Command) {
	cmd.Flags().StringVar(&c.kubeconfig, "kubeconfig", a.env("KUBECONFIG"), "kubeconfig file when no target is used")
	cmd.Flags().StringVar(&c.kubeContext, "kube-context", a.env("HELM_KUBECONTEXT"), "kubeconfig context when no target is used")
}

func (a *App) unitLogger(w io.Writer) *slog.Logger {
	l, err := output.NewLogger(w, output.LogOptions{Level: a.effectiveLevel(), Format: a.effectiveFormat()})
	if err != nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}

func (a *App) effectiveLevel() string {
	if a.logLevel != "" {
		return a.logLevel
	}
	return a.userConfig().Log.Level
}

func (a *App) effectiveFormat() string {
	if a.logFormat != "" {
		return a.logFormat
	}
	return a.userConfig().Log.Format
}

type destination struct {
	target    *target.Target
	namespace string
}

func (a *App) destinations(p *project.Project, sel *selectFlags, targetsCSV, group string) ([]destination, *target.Set, error) {
	namespaces := splitList(sel.namespace)
	var names []string
	if sel.target != "" {
		names = append(names, sel.target)
	}
	names = append(names, splitList(targetsCSV)...)
	if len(names) == 0 && group == "" {
		if len(namespaces) == 0 {
			if ns := a.env("HELM_NAMESPACE"); ns != "" {
				namespaces = []string{ns}
			}
		}
		if len(namespaces) == 0 {
			return nil, nil, output.UsageError("pass --target, --targets, --group or --namespace")
		}
		var out []destination
		for _, ns := range namespaces {
			out = append(out, destination{namespace: ns})
		}
		return out, nil, nil
	}
	set, err := target.Load(p.Config)
	if err != nil {
		return nil, nil, err
	}
	var ts []*target.Target
	for _, n := range names {
		t, err := set.Get(n)
		if err != nil {
			return nil, nil, output.AsUsage(err)
		}
		ts = append(ts, t)
	}
	if group != "" {
		g, err := set.Group(group)
		if err != nil {
			return nil, nil, output.AsUsage(err)
		}
		ts = append(ts, g...)
	}
	var out []destination
	for _, t := range ts {
		nss := namespaces
		if len(nss) == 0 {
			nss = []string{t.Field("namespace")}
		}
		for _, ns := range nss {
			if ns == "" {
				return nil, nil, output.UsageError("target %s has no namespace; pass --namespace", t.Name)
			}
			out = append(out, destination{target: t, namespace: ns})
		}
	}
	return out, set, nil
}

func (a *App) deployCommand() *cobra.Command {
	var sel selectFlags
	var cl clusterFlags
	var targetsCSV, group, image, dryRun, format string
	var concurrency int
	var skipUnchanged, allReleases, yes bool
	cmd := &cobra.Command{
		Use:   "deploy (-a APP[,APP...] | --all-releases) (--target T | --targets T1,T2 | --group G | -n NS[,NS...]) [flags]",
		Short: "Build and install or upgrade releases",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			switch dryRun {
			case "", "client", "server":
			default:
				return output.UsageError("--dry-run must be client or server")
			}
			apps := splitList(sel.app)
			if len(apps) == 0 && !allReleases {
				return output.UsageError("pass --app or --all-releases")
			}
			if len(apps) > 0 && allReleases {
				return output.UsageError("--app and --all-releases are mutually exclusive")
			}
			p, err := a.Project()
			if err != nil {
				return err
			}
			dests, set, err := a.destinations(p, &sel, targetsCSV, group)
			if err != nil {
				return err
			}
			base, err := a.selection(&sel, "", nil, false)
			if err != nil {
				return err
			}
			base.Facts.Namespace = ""
			vals, err := readValueFiles(sel.values)
			if err != nil {
				return err
			}
			pre, post := a.deployHooks()
			r := &deploy.Runner{
				Project: p, Targets: set, Cloud: target.DefaultCloud, Getenv: a.Getenv,
				Kubeconfig: cl.kubeconfig, KubeContext: cl.kubeContext, HelmDriver: a.env("HELM_DRIVER"),
				Base: base, Values: vals, Image: image, SkipUnchanged: skipUnchanged,
				DryRun: dryRun, Yes: yes, Concurrency: concurrency, Now: a.now,
				PostRender: func(_ *project.Unit, t *target.Target, log *slog.Logger) ([]chart.PostRenderer, error) {
					return a.postRenderers(t, log), nil
				},
				PreDeploy: pre, PostDeploy: post,
				Out: a.Stderr, NewLogger: a.unitLogger,
			}
			var units []deploy.Unit
			for _, d := range dests {
				if allReleases {
					us, err := r.Releases(cmd.Context(), d.target, d.namespace, a.Logger)
					if err != nil {
						return fmt.Errorf("list releases in %s: %w", d.namespace, err)
					}
					units = append(units, us...)
					continue
				}
				for _, app := range apps {
					units = append(units, deploy.Unit{App: app, Chart: sel.chart, Target: d.target, Namespace: d.namespace})
				}
			}
			if len(units) == 0 {
				a.Logger.Warn("nothing to deploy")
				return nil
			}
			results := r.Run(cmd.Context(), units)
			if format == output.FormatText {
				deploy.Summary(a.Stderr, results)
			} else if err := output.Write(a.Stdout, format, results, nil); err != nil {
				return err
			}
			if err := deploy.Err(results); err != nil {
				if len(results) == 1 {
					return output.Silent(output.ExitFailure)
				}
				return err
			}
			return nil
		},
	}
	sel.register(cmd, true)
	sel.registerTarget(cmd)
	cl.register(a, cmd)
	addFormatFlag(cmd, &format)
	f := cmd.Flags()
	f.StringVar(&targetsCSV, "targets", "", "targets, comma-separated")
	f.StringVar(&group, "group", "", "target group from targets.groups")
	f.StringVar(&image, "image", "", "image for deploy.image.key")
	f.IntVar(&concurrency, "concurrency", 1, "units to deploy at once")
	f.BoolVar(&skipUnchanged, "skip-unchanged", false, "skip units whose deployed release has the same appVersion")
	f.BoolVar(&allReleases, "all-releases", false, "redeploy every release found in each namespace")
	f.StringVar(&dryRun, "dry-run", "", "render and ask Helm for a dry run: client or server")
	f.Lookup("dry-run").NoOptDefVal = "client"
	f.BoolVar(&yes, "yes", false, "allow deploying to protected targets")
	return cmd
}
