package cli

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"

	"github.com/spf13/cobra"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/lint"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/secrets"
)

func (a *App) lintCommand() *cobra.Command {
	var sel selectFlags
	var rulesCSV, targetsCSV, group, format string
	var offline bool
	cmd := &cobra.Command{
		Use:   "lint [PATH...]",
		Short: "Check data files and placeholders",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			p, err := a.Project()
			if err != nil {
				return err
			}
			rules := p.Config.LintRules()
			explicit := rulesCSV != ""
			if explicit {
				rules = splitList(rulesCSV)
			}
			enabled := map[string]bool{}
			for _, r := range rules {
				if !slices.Contains(config.LintRules, r) {
					return output.UsageError("unknown lint rule %q (known: %v)", r, config.LintRules)
				}
				enabled[r] = true
			}
			paths := args
			if len(paths) == 0 {
				for _, lp := range p.Config.Lint.Paths {
					paths = append(paths, p.Config.Path(lp))
				}
			}
			if len(paths) == 0 {
				paths = []string{p.Config.Path(p.Config.Paths.Data)}
			}
			files, err := secrets.DataFiles(paths)
			if err != nil {
				return output.AsUsage(err)
			}
			findings, err := lint.Files(files, enabled, p.Config.ClusterDomain())
			if err != nil {
				return err
			}
			if enabled[lint.RuleSecrets] {
				reg := p.Secrets
				if sel.target != "" {
					t, _, err := a.lookupTarget(p, sel.target)
					if err != nil {
						return err
					}
					if reg, err = p.SecretsFor(t.Vars()); err != nil {
						return err
					}
				}
				fs, err := lint.Secrets(cmd.Context(), reg, files, offline)
				if err != nil {
					return err
				}
				findings = append(findings, fs...)
			}
			if enabled[lint.RulePlaceholders] {
				apps := splitList(sel.app)
				switch {
				case len(apps) > 0:
					fs, err := a.lintPlaceholders(cmd, p, &sel, apps, targetsCSV, group)
					if err != nil {
						return err
					}
					findings = append(findings, fs...)
				case explicit:
					return output.UsageError("the placeholders rule needs --app")
				default:
					a.Logger.Debug("placeholders rule skipped: no --app")
				}
			}
			for i := range findings {
				findings[i].File = a.display(findings[i].File)
			}
			lint.Sort(findings)
			if findings == nil {
				findings = []lint.Finding{}
			}
			if err := output.Write(a.Stdout, format, findings, func(w io.Writer) error {
				for _, f := range findings {
					fmt.Fprintln(w, a.Redactor.Redact(f.String()))
				}
				return nil
			}); err != nil {
				return err
			}
			a.Logger.Info("lint finished", "files", len(files), "findings", len(findings))
			if len(findings) > 0 {
				return output.Silent(output.ExitFailure)
			}
			return nil
		},
	}
	sel.register(cmd, true)
	sel.registerTarget(cmd)
	addFormatFlag(cmd, &format)
	f := cmd.Flags()
	f.StringVar(&rulesCSV, "rules", "", "rules to run, comma-separated (default: lint.rules)")
	f.StringVar(&targetsCSV, "targets", "", "targets for the placeholders rule, comma-separated")
	f.StringVar(&group, "group", "", "target group for the placeholders rule")
	f.BoolVar(&offline, "offline", false, "secrets rule: check syntax and schemes without decrypting")
	return cmd
}

func (a *App) lintPlaceholders(cmd *cobra.Command, p *project.Project, sel *selectFlags, apps []string, targetsCSV, group string) ([]lint.Finding, error) {
	var dests []destination
	if sel.target != "" || targetsCSV != "" || group != "" || sel.namespace != "" || a.env("HELM_NAMESPACE") != "" {
		d, _, err := a.destinations(p, sel, targetsCSV, group)
		if err != nil {
			return nil, err
		}
		dests = d
	} else {
		dests = []destination{{}}
	}
	var out []lint.Finding
	for _, app := range apps {
		for _, d := range dests {
			s, err := a.selection(sel, app, d.target, true)
			if err != nil {
				return nil, err
			}
			s.Facts.Namespace = d.namespace
			where := d.namespace
			if d.target != nil {
				where = d.target.Name
				if s.Facts.Environment == "" {
					s.Facts.Environment = d.target.Field("environment")
				}
			}
			chartDir := filepath.Join(p.Config.Path(p.Config.Paths.Charts), app)
			if sel.chart != "" {
				chartDir = filepath.Join(p.Config.Path(p.Config.Paths.Charts), sel.chart)
			}
			u, err := p.Resolve(s)
			if err == nil {
				b, _, berr := p.Build(cmd.Context(), u, project.BuildOptions{Now: a.now(), Logger: slog.New(slog.DiscardHandler)})
				if berr != nil {
					err = berr
				} else {
					for _, name := range b.Missing {
						out = append(out, lint.Finding{File: chartDir, Rule: lint.RulePlaceholders,
							Message: fmt.Sprintf("%s on %s: %s resolves to nothing", app, orDash(where), name)})
					}
				}
			}
			if err != nil {
				out = append(out, lint.Finding{File: chartDir, Rule: lint.RulePlaceholders,
					Message: fmt.Sprintf("%s on %s: %v", app, orDash(where), err)})
			}
		}
	}
	return out, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
