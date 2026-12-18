package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"helm.sh/helm/v4/pkg/action"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/deploy"
	"github.com/ympons/hilo/internal/kube"
	"github.com/ympons/hilo/internal/ops"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/target"
)

type opsFlags struct {
	cl          clusterFlags
	target      string
	namespace   string
	yes         bool
	dryRun      bool
	format      string
	concurrency int
}

func (o *opsFlags) register(a *App, cmd *cobra.Command, mutating bool) {
	f := cmd.Flags()
	f.StringVarP(&o.target, "target", "t", "", "target to operate on")
	f.StringVarP(&o.namespace, "namespace", "n", "", "namespace (default: the target's, then $HELM_NAMESPACE)")
	o.cl.register(a, cmd)
	addFormatFlag(cmd, &o.format)
	if mutating {
		f.BoolVar(&o.yes, "yes", false, "allow changing a protected target")
		f.BoolVar(&o.dryRun, "dry-run", false, "send changes as server-side dry runs")
	}
}

type opsEnv struct {
	p      *project.Project
	t      *target.Target
	set    *target.Set
	ns     string
	getter genericclioptions.RESTClientGetter
	ops    *ops.Ops
}

func (a *App) opsEnv(ctx context.Context, f *opsFlags, mutating bool) (*opsEnv, error) {
	if err := checkFormat(f.format); err != nil {
		return nil, err
	}
	p, err := a.Project()
	if err != nil {
		return nil, err
	}
	e := &opsEnv{p: p}
	if f.target != "" {
		if e.t, e.set, err = a.lookupTarget(p, f.target); err != nil {
			return nil, err
		}
	}
	e.ns = f.namespace
	if e.ns == "" && e.t != nil {
		e.ns = e.t.Field("namespace")
	}
	if e.ns == "" {
		e.ns = a.env("HELM_NAMESPACE")
	}
	if e.ns == "" {
		return nil, output.UsageError("pass --target or --namespace")
	}
	if mutating && e.t != nil && e.t.Protected && !f.yes && !f.dryRun {
		return nil, output.UsageError("target %s is protected; pass --yes to change it", e.t.Name)
	}
	if e.t != nil {
		e.getter, err = e.set.Getter(ctx, target.DefaultCloud, e.t, f.cl.kubeconfig, e.ns, a.Getenv)
		if err != nil {
			return nil, err
		}
	} else {
		e.getter = kube.FromKubeconfig(f.cl.kubeconfig, f.cl.kubeContext, e.ns)
	}
	cs, err := kube.Clientset(e.getter)
	if err != nil {
		return nil, err
	}
	log := a.Logger
	if f.dryRun {
		log = log.With("dryRun", true)
	}
	e.ops = &ops.Ops{Client: cs, Namespace: e.ns, Log: log, DryRun: f.dryRun, Concurrency: f.concurrency, Now: a.now}
	return e, nil
}

func (e *opsEnv) helm(a *App) (*action.Configuration, error) {
	return deploy.NewConfiguration(e.getter, e.ns, a.env("HELM_DRIVER"), a.Logger)
}

func (a *App) writeResults(f *opsFlags, rs []ops.Result) error {
	if rs == nil {
		rs = []ops.Result{}
	}
	for i := range rs {
		rs[i].DryRun = rs[i].DryRun || f.dryRun
	}
	if err := output.Write(a.Stdout, f.format, rs, func(w io.Writer) error {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, r := range rs {
			action, detail := r.Action, r.Detail
			if r.DryRun {
				action += " (dry run)"
			}
			if r.Error != "" {
				detail = "error: " + r.Error
			}
			if detail == "" {
				fmt.Fprintf(tw, "%s/%s\t%s\n", r.Kind, r.Name, action)
				continue
			}
			fmt.Fprintf(tw, "%s/%s\t%s\t%s\n", r.Kind, r.Name, action, detail)
		}
		return tw.Flush()
	}); err != nil {
		return err
	}
	if n := ops.Failed(rs); n > 0 {
		return output.Silent(output.ExitFailure)
	}
	return nil
}

func (a *App) group(p *project.Project, name string) (ops.Filter, error) {
	g, ok := p.Config.Ops.Groups[name]
	if !ok {
		return ops.Filter{}, output.UsageError("unknown ops group %q", name)
	}
	return ops.GroupFilter(g)
}

func (a *App) opsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "ops", Short: "Day-2 operations on a namespace"}
	cmd.AddCommand(a.opsRestart(), a.opsHealth(), a.opsRollbackStuck(), a.opsDrain(), a.opsScale(),
		a.opsDelete(), a.opsRestore(), a.opsMaintenance(), a.opsApplyConfigMap())
	return cmd
}

func (a *App) opsRestart() *cobra.Command {
	var f opsFlags
	var selector, group string
	var names []string
	cmd := &cobra.Command{
		Use:   "restart [DEPLOYMENT...]",
		Short: "Rollout-restart Deployments",
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			var filter ops.Filter
			if group != "" {
				if filter, err = a.group(e.p, group); err != nil {
					return err
				}
				if !filter.Wants("Deployment") {
					return output.UsageError("ops group %s has no Deployment kind", group)
				}
			}
			filter.Names = append(names, args...)
			list, err := e.ops.Deployments(cmd.Context(), filter, selector)
			if err != nil {
				return err
			}
			if len(list) == 0 {
				a.Logger.Warn("no Deployments selected", "namespace", e.ns)
			}
			return a.writeResults(&f, e.ops.Restart(cmd.Context(), list))
		},
	}
	f.register(a, cmd, true)
	cmd.Flags().StringVarP(&selector, "selector", "l", "", "label selector")
	cmd.Flags().StringVar(&group, "group", "", "ops group to restart")
	cmd.Flags().IntVar(&f.concurrency, "concurrency", 10, "Deployments to restart at once")
	return cmd
}

func (a *App) opsHealth() *cobra.Command {
	var f opsFlags
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "health [URL...]",
		Short: "Check that URLs answer with 2xx",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(f.format); err != nil {
				return err
			}
			var checks []ops.HealthCheck
			for _, u := range args {
				checks = append(checks, ops.HealthCheck{Name: u, URL: u})
			}
			if len(checks) == 0 {
				e, err := a.opsEnv(cmd.Context(), &f, false)
				if err != nil {
					return err
				}
				h := e.p.Config.Ops.Health
				if h.URL == "" {
					return output.UsageError("pass URLs or set ops.health.url")
				}
				cfg, err := e.helm(a)
				if err != nil {
					return err
				}
				rels, err := ops.Releases(cfg, e.ns)
				if err != nil {
					return err
				}
				var names []string
				for _, r := range rels {
					names = append(names, r.Name)
				}
				vars := map[string]string{"namespace": e.ns}
				if e.t != nil {
					vars = e.t.Vars()
					vars["namespace"] = e.ns
				}
				checks, err = ops.HealthChecks(names, h.Exclude, h.Hosts, func(release, host string) (string, error) {
					v := map[string]string{"release": release, "host": host}
					for k, x := range vars {
						if _, set := v[k]; !set {
							v[k] = x
						}
					}
					return config.Expand(h.URL, config.Context{Vars: v, Getenv: a.Getenv})
				})
				if err != nil {
					return output.AsUsage(err)
				}
			}
			client := &http.Client{Timeout: timeout}
			rs := ops.Health(cmd.Context(), client, checks, 10)
			down := 0
			for _, r := range rs {
				if !r.Up {
					down++
				}
			}
			if err := output.Write(a.Stdout, f.format, rs, func(w io.Writer) error {
				for _, r := range rs {
					state := "Up"
					if !r.Up {
						state = "Down"
						if r.Status != 0 {
							state += fmt.Sprintf(" (%d)", r.Status)
						} else if r.Error != "" {
							state += " (" + r.Error + ")"
						}
					}
					fmt.Fprintf(w, "%s: %s\n", r.Name, state)
				}
				return nil
			}); err != nil {
				return err
			}
			if down > 0 {
				return output.Silent(output.ExitFailure)
			}
			return nil
		},
	}
	f.register(a, cmd, false)
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Second, "per-request timeout")
	return cmd
}

func (a *App) opsRollbackStuck() *cobra.Command {
	var f opsFlags
	cmd := &cobra.Command{
		Use:   "rollback-stuck [RELEASE...]",
		Short: "Roll releases stuck in a pending state back to their last deployed revision",
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			cfg, err := e.helm(a)
			if err != nil {
				return err
			}
			ro := e.p.Config.ReleaseOptions()
			rs, err := ops.RollbackStuck(cmd.Context(), cfg, e.ns, ops.RollbackOptions{
				Releases: args, Wait: deploy.WaitStrategy(ro.Wait), Timeout: ro.Timeout, DryRun: f.dryRun,
			}, a.Logger)
			if err != nil {
				return err
			}
			if len(rs) == 0 {
				a.Logger.Info("no release is stuck", "namespace", e.ns)
			}
			return a.writeResults(&f, rs)
		},
	}
	f.register(a, cmd, true)
	return cmd
}

func (a *App) opsDrain() *cobra.Command {
	var f opsFlags
	var force bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "drain NODE...",
		Short: "Cordon nodes and evict their pods through the Eviction API",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.namespace == "" && f.target == "" {
				f.namespace = "default"
			}
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			return a.writeResults(&f, e.ops.Drain(cmd.Context(), args, ops.DrainOptions{Force: force, Timeout: timeout}))
		},
	}
	f.register(a, cmd, true)
	cmd.Flags().BoolVar(&force, "force", false, "also evict pods that no controller manages")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "how long to keep retrying evictions per node")
	return cmd
}

func (a *App) opsScale() *cobra.Command {
	var f opsFlags
	var maxReplicas int32
	var toMin, restore bool
	cmd := &cobra.Command{
		Use:   "scale GROUP (--max-replicas N | --to-min | --restore)",
		Short: "Set the maxReplicas of a group's HPAs, or restore the saved value",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			set := 0
			if cmd.Flags().Changed("max-replicas") {
				set++
				if maxReplicas < 1 {
					return output.UsageError("--max-replicas must be at least 1")
				}
			}
			if toMin {
				set++
			}
			if restore {
				set++
			}
			if set != 1 {
				return output.UsageError("pass exactly one of --max-replicas, --to-min and --restore")
			}
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			filter, err := a.group(e.p, args[0])
			if err != nil {
				return err
			}
			if !filter.Wants("HorizontalPodAutoscaler") {
				return output.UsageError("ops group %s has no HorizontalPodAutoscaler kind", args[0])
			}
			rs, err := e.ops.Scale(cmd.Context(), filter, ops.ScaleOptions{Max: maxReplicas, ToMin: toMin, Restore: restore})
			if err != nil {
				return err
			}
			return a.writeResults(&f, rs)
		},
	}
	f.register(a, cmd, true)
	cmd.Flags().Int32Var(&maxReplicas, "max-replicas", 0, "new maxReplicas")
	cmd.Flags().BoolVar(&toMin, "to-min", false, "set maxReplicas to each HPA's minReplicas")
	cmd.Flags().BoolVar(&restore, "restore", false, "restore the maxReplicas saved by an earlier scale")
	cmd.Flags().IntVar(&f.concurrency, "concurrency", 10, "HPAs to change at once")
	return cmd
}

func (a *App) opsDelete() *cobra.Command {
	var f opsFlags
	cmd := &cobra.Command{
		Use:   "delete GROUP",
		Short: "Delete a group's workloads; `ops restore` brings them back",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			filter, err := a.group(e.p, args[0])
			if err != nil {
				return err
			}
			ws, err := e.ops.Workloads(cmd.Context(), filter)
			if err != nil {
				return err
			}
			if len(ws) == 0 {
				a.Logger.Warn("no workloads selected", "group", args[0], "namespace", e.ns)
			}
			return a.writeResults(&f, e.ops.Delete(cmd.Context(), ws))
		},
	}
	f.register(a, cmd, true)
	cmd.Flags().IntVar(&f.concurrency, "concurrency", 10, "workloads to delete at once")
	return cmd
}

func (a *App) opsRestore() *cobra.Command {
	var f opsFlags
	cmd := &cobra.Command{
		Use:   "restore GROUP",
		Short: "Re-create a group's missing workloads from their deployed releases",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			filter, err := a.group(e.p, args[0])
			if err != nil {
				return err
			}
			cfg, err := e.helm(a)
			if err != nil {
				return err
			}
			mapper, err := e.getter.ToRESTMapper()
			if err != nil {
				return err
			}
			rc, err := e.getter.ToRESTConfig()
			if err != nil {
				return err
			}
			dyn, err := dynamic.NewForConfig(rc)
			if err != nil {
				return err
			}
			rs, err := ops.Restore(cmd.Context(), cfg, mapper, dyn, e.ns, filter, e.p.Config.ReleaseOptions().Apply, f.dryRun, e.ops.Log)
			if err != nil {
				return err
			}
			if len(rs) == 0 {
				a.Logger.Info("nothing to restore", "group", args[0], "namespace", e.ns)
			}
			return a.writeResults(&f, rs)
		},
	}
	f.register(a, cmd, true)
	return cmd
}

func (a *App) opsMaintenance() *cobra.Command {
	var f opsFlags
	cmd := &cobra.Command{
		Use:       "maintenance on|off SERVICE",
		Short:     "Point a Service at the maintenance selector, or back",
		Args:      cobra.ExactArgs(2),
		ValidArgs: []string{"on", "off"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "on" && args[0] != "off" {
				return output.UsageError("first argument must be on or off")
			}
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			r, err := e.ops.Maintenance(cmd.Context(), args[1], args[0] == "on", e.p.Config.Ops.Maintenance.Selector)
			if err != nil {
				return err
			}
			return a.writeResults(&f, []ops.Result{r})
		},
	}
	f.register(a, cmd, true)
	return cmd
}

func (a *App) opsApplyConfigMap() *cobra.Command {
	var f opsFlags
	var b buildFlags
	var restart bool
	cmd := &cobra.Command{
		Use:   "apply-configmap -a APP[,APP...] [flags]",
		Short: "Render apps and apply only their ConfigMaps",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			apps := splitList(b.sel.app)
			if len(apps) == 0 {
				return output.UsageError("--app is required")
			}
			f.target, f.namespace = b.sel.target, b.sel.namespace
			e, err := a.opsEnv(cmd.Context(), &f, true)
			if err != nil {
				return err
			}
			cfg, err := e.helm(a)
			if err != nil {
				return err
			}
			ro := e.p.Config.ReleaseOptions()
			var rs []ops.Result
			for _, app := range apps {
				one := b
				one.sel.app = app
				one.sel.namespace = e.ns
				_, u, built, _, err := a.build(cmd.Context(), &one, true)
				if err != nil {
					return fmt.Errorf("%s: %w", app, err)
				}
				name, err := config.Expand(ro.Name, config.Context{Vars: u.Facts.Map()})
				if err != nil {
					return fmt.Errorf("release.name: %w", err)
				}
				ssa, err := deploy.UpgradesServerSide(cfg, name, ro.Apply)
				if err != nil {
					return fmt.Errorf("release %s: %w", name, err)
				}
				objs, err := ops.ManifestObjects(built.Rendered)
				if err != nil {
					return fmt.Errorf("%s: %w", app, err)
				}
				var deployments []string
				applied := 0
				for _, obj := range objs {
					switch obj.GetKind() {
					case "ConfigMap":
						rs = append(rs, e.ops.ApplyConfigMap(cmd.Context(), obj, name, ssa))
						applied++
					case "Deployment":
						deployments = append(deployments, obj.GetName())
					}
				}
				if applied == 0 {
					a.Logger.Warn("app renders no ConfigMap", "app", app)
				}
				if restart && ops.Failed(rs) == 0 {
					rs = append(rs, e.ops.Restart(cmd.Context(), deployments)...)
				}
			}
			return a.writeResults(&f, rs)
		},
	}
	b.register(cmd)
	f.cl.register(a, cmd)
	addFormatFlag(cmd, &f.format)
	cmd.Flags().BoolVar(&f.yes, "yes", false, "allow changing a protected target")
	cmd.Flags().BoolVar(&f.dryRun, "dry-run", false, "send changes as server-side dry runs")
	cmd.Flags().BoolVar(&restart, "restart", false, "restart the app's Deployments afterwards")
	cmd.Flags().Lookup("app").Usage = "applications, comma-separated"
	return cmd
}
