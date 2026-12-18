package cli

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"helm.sh/helm/v4/pkg/chart/v2/loader"

	"github.com/ympons/hilo/internal/facts"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/target"
)

type selectFlags struct {
	app       string
	chart     string
	env       string
	namespace string
	version   string
	overrides []string
	facts     []string
	target    string
	values    []string
}

func (s *selectFlags) register(cmd *cobra.Command, multiApp bool) {
	f := cmd.Flags()
	if multiApp {
		f.StringVarP(&s.app, "app", "a", "", "applications, comma-separated")
	} else {
		f.StringVarP(&s.app, "app", "a", "", "application")
	}
	f.StringVarP(&s.chart, "chart", "c", "", "chart sources to use (default: the application)")
	f.StringVarP(&s.env, "environment", "e", "", "environment (default: the target's)")
	f.StringVarP(&s.namespace, "namespace", "n", "", "namespace (default: the target's, then $HELM_NAMESPACE)")
	f.StringVar(&s.version, "app-version", "", "application version")
	f.StringArrayVarP(&s.overrides, "override", "x", nil, "override a name for this run: NAME=VALUE (repeatable)")
	f.StringArrayVar(&s.facts, "fact", nil, "set a derived fact: NAME=VALUE (repeatable)")
	f.StringArrayVar(&s.values, "values", nil, "extra values file for rendering (repeatable)")
}

func (s *selectFlags) registerTarget(cmd *cobra.Command) {
	cmd.Flags().StringVarP(&s.target, "target", "t", "", "target that supplies environment and namespace")
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// selection builds the selection for one app, optionally on a target.
func (a *App) selection(s *selectFlags, app string, t *target.Target, requireApp bool) (project.Selection, error) {
	var sel project.Selection
	if requireApp && app == "" {
		return sel, output.UsageError("--app is required")
	}
	set, _, err := facts.ParsePairs("--fact", s.facts)
	if err != nil {
		return sel, output.AsUsage(err)
	}
	ov, order, err := facts.ParsePairs("--override", s.overrides)
	if err != nil {
		return sel, output.AsUsage(err)
	}
	env, ns := s.env, s.namespace
	if t != nil {
		if env == "" {
			env = t.Field("environment")
		}
		if ns == "" {
			ns = t.Field("namespace")
		}
	}
	if ns == "" {
		ns = a.env("HELM_NAMESPACE")
	}
	sel.Facts = facts.Input{App: app, Chart: s.chart, Environment: env, Namespace: ns, Version: s.version, Set: set}
	sel.Overrides = ov
	sel.OverOrder = order
	if t != nil {
		sel.SecretVars = t.Vars()
	}
	return sel, nil
}

func (a *App) lookupTarget(p *project.Project, name string) (*target.Target, *target.Set, error) {
	if name == "" {
		return nil, nil, nil
	}
	set, err := target.Load(p.Config)
	if err != nil {
		return nil, nil, err
	}
	t, err := set.Get(name)
	if err != nil {
		return nil, nil, output.AsUsage(err)
	}
	return t, set, nil
}

func readValueFiles(files []string) (map[string]any, error) {
	base := map[string]any{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		m, err := loader.LoadValues(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		base = loader.MergeMaps(base, m)
	}
	return base, nil
}
