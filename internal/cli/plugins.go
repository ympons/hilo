package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/deploy"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/plugin"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/target"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

func (a *App) pluginEnv(p *project.Project) plugin.Env {
	bin, err := os.Executable()
	if err != nil {
		bin = "hilo"
	}
	return plugin.Env{
		Getenv:   a.Getenv,
		Bin:      bin,
		Config:   p.Config.File,
		Root:     p.Config.Dir,
		LogLevel: a.effectiveLevel(),
	}
}

func (a *App) loadPlugins(p *project.Project) error {
	plugins, err := plugin.Load(p.Config, a.Getenv)
	if err != nil {
		return output.AsUsage(err)
	}
	builtins := map[string]bool{}
	if a.root != nil {
		for _, c := range a.root.Commands() {
			builtins[c.Name()] = true
			for _, al := range c.Aliases {
				builtins[al] = true
			}
		}
	}
	for _, pl := range plugins {
		if pl.Manifest.Kind == pluginsdk.KindCommand && builtins[pl.Decl.Name] {
			return output.UsageError("command plugin %s would shadow the built-in command", pl.Decl.Name)
		}
	}
	a.host = &plugin.Host{Plugins: plugins, Env: a.pluginEnv(p), Logger: a.Logger, Redactor: a.Redactor}
	p.RegisterSchemes = a.host.RegisterSchemes
	return a.host.RegisterSchemes(p.Secrets)
}

func targetJSON(t *target.Target) []byte {
	if t == nil {
		return nil
	}
	b, err := t.MarshalJSON()
	if err != nil {
		return nil
	}
	return b
}

func (a *App) postRenderers(t *target.Target, log *slog.Logger) []chart.PostRenderer {
	if a.host == nil {
		return nil
	}
	return a.host.PostRenderers(targetJSON(t), log)
}

func (a *App) deployHooks() (pre, post []deploy.Hook) {
	if a.host == nil {
		return nil, nil
	}
	mk := func(p *plugin.Plugin) deploy.Hook {
		return func(ctx context.Context, ev pluginsdk.Event, t *target.Target, log *slog.Logger) error {
			in, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			env := a.host.Env
			env.Target = targetJSON(t)
			_, err = p.Hook(ctx, env, ev.Event, in, log, a.Redactor)
			return err
		}
	}
	for _, p := range a.host.Hooks(pluginsdk.EventPreDeploy) {
		pre = append(pre, mk(p))
	}
	for _, p := range a.host.Hooks(pluginsdk.EventPostDeploy) {
		post = append(post, mk(p))
	}
	return pre, post
}

// runPlugin runs a command plugin when the first argument isn't a
// built-in command and the project declares a command plugin by that name.
func (a *App) runPlugin(ctx context.Context, root *cobra.Command, args []string) (int, bool) {
	if c, _, err := root.Find(args); err == nil && c != root {
		return 0, false
	}
	fs := pflag.NewFlagSet("hilo", pflag.ContinueOnError)
	fs.SetInterspersed(false)
	fs.ParseErrorsAllowlist.UnknownFlags = true
	fs.SetOutput(io.Discard)
	fs.AddFlagSet(root.PersistentFlags())
	if err := fs.Parse(args); err != nil || fs.NArg() == 0 {
		return 0, false
	}
	name := fs.Arg(0)
	if strings.HasPrefix(name, "-") || name == "help" || strings.HasPrefix(name, "__") {
		return 0, false
	}
	if err := a.setup(root); err != nil {
		return a.report(err), true
	}
	p, err := a.Project()
	if errors.Is(err, config.ErrNotFound) {
		return 0, false
	}
	if err != nil {
		return a.report(err), true
	}
	pl := a.host.Command(name)
	if pl == nil {
		return 0, false
	}
	defer a.closeHost()
	code, err := pl.RunCommand(ctx, a.pluginEnv(p), fs.Args()[1:], a.Stdin, a.Stdout, a.rawStderr)
	if err != nil {
		return a.report(err), true
	}
	return code, true
}

func (a *App) closeHost() {
	if a.host == nil {
		return
	}
	if err := a.host.Close(); err != nil && a.Logger != nil {
		a.Logger.Warn("plugin shutdown", "error", err)
	}
}

func (a *App) pluginCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "plugin", Short: "Install and list the project's plugins"}
	var format string
	list := &cobra.Command{
		Use:   "list",
		Short: "List declared plugins and whether they are installed",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			cfg, err := a.configOnly()
			if err != nil {
				return err
			}
			type row struct {
				Name      string   `json:"name"`
				Kind      string   `json:"kind,omitempty"`
				Version   string   `json:"version,omitempty"`
				Installed bool     `json:"installed"`
				Dir       string   `json:"dir"`
				Schemes   []string `json:"schemes,omitempty"`
				Events    []string `json:"events,omitempty"`
				Error     string   `json:"error,omitempty"`
			}
			var rows []row
			for _, d := range cfg.Plugins {
				r := row{Name: d.Name}
				r.Dir, _ = plugin.Location(cfg, d, a.Getenv)
				p, err := plugin.LoadOne(cfg, d, a.Getenv)
				if err != nil {
					r.Error = err.Error()
				} else {
					r.Installed, r.Kind, r.Version = true, p.Manifest.Kind, p.Manifest.Version
					r.Schemes, r.Events = p.Manifest.Schemes, p.Manifest.Events
				}
				rows = append(rows, r)
			}
			return output.Write(a.Stdout, format, rows, func(w io.Writer) error {
				tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "NAME\tKIND\tVERSION\tSTATUS")
				for _, r := range rows {
					status := "installed"
					if r.Error != "" {
						status = r.Error
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Name, r.Kind, r.Version, status)
				}
				return tw.Flush()
			})
		},
	}
	addFormatFlag(list, &format)
	install := &cobra.Command{
		Use:   "install [NAME...]",
		Short: "Download, verify and extract declared plugins",
		RunE: func(cmd *cobra.Command, names []string) error {
			cfg, err := a.configOnly()
			if err != nil {
				return err
			}
			want := map[string]bool{}
			for _, n := range names {
				want[n] = true
			}
			in := &plugin.Installer{Getenv: a.Getenv}
			var errs []error
			for _, d := range cfg.Plugins {
				if len(want) > 0 && !want[d.Name] {
					continue
				}
				delete(want, d.Name)
				if d.Path != "" {
					if _, err := plugin.LoadOne(cfg, d, a.Getenv); err != nil {
						errs = append(errs, err)
						continue
					}
					a.Logger.Info("plugin is part of the config repo", "plugin", d.Name, "path", d.Path)
					continue
				}
				dir, fresh, err := in.Install(cmd.Context(), d)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				if _, err := plugin.LoadOne(cfg, d, a.Getenv); err != nil {
					errs = append(errs, err)
					continue
				}
				if fresh {
					a.Logger.Info("installed", "plugin", d.Name, "dir", dir)
				} else {
					a.Logger.Info("already installed", "plugin", d.Name, "dir", dir)
				}
			}
			for n := range want {
				errs = append(errs, output.UsageError("plugin %s is not declared in %s", n, filepath.Base(cfg.File)))
			}
			return errors.Join(errs...)
		},
	}
	cmd.AddCommand(list, install)
	return cmd
}

// configOnly loads the project configuration without starting plugins.
func (a *App) configOnly() (*config.Config, error) {
	path, err := config.Find(a.configFlag, a.Dir, a.userConfig())
	if err != nil {
		return nil, output.AsUsage(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, output.AsUsage(err)
	}
	return cfg, nil
}
