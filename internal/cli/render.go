package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/rogpeppe/go-internal/diff"
	"github.com/spf13/cobra"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
)

type buildFlags struct {
	sel     selectFlags
	file    string
	missing string
}

func (b *buildFlags) register(cmd *cobra.Command) {
	b.sel.register(cmd, false)
	b.sel.registerTarget(cmd)
	f := cmd.Flags()
	f.StringVar(&b.missing, "missing", "warn", "what to do when a name resolves to nothing: warn or error")
}

func (a *App) now() time.Time {
	if s := a.env("SOURCE_DATE_EPOCH"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return time.Unix(n, 0).UTC()
		}
	}
	return time.Now()
}

// build runs the chart pipeline for one app on an optional target.
func (a *App) build(ctx context.Context, b *buildFlags, render bool) (*project.Project, *project.Unit, *chart.Built, chart.Input, error) {
	if b.missing != "warn" && b.missing != "error" {
		return nil, nil, nil, chart.Input{}, output.UsageError("--missing must be warn or error")
	}
	p, err := a.Project()
	if err != nil {
		return nil, nil, nil, chart.Input{}, err
	}
	t, _, err := a.lookupTarget(p, b.sel.target)
	if err != nil {
		return nil, nil, nil, chart.Input{}, err
	}
	sel, err := a.selection(&b.sel, b.sel.app, t, true)
	if err != nil {
		return nil, nil, nil, chart.Input{}, err
	}
	u, err := p.Resolve(sel)
	if err != nil {
		return nil, nil, nil, chart.Input{}, err
	}
	vals, err := readValueFiles(b.sel.values)
	if err != nil {
		return nil, nil, nil, chart.Input{}, err
	}
	post := a.postRenderers(t, nil)
	built, in, err := p.Build(ctx, u, project.BuildOptions{
		File:       b.file,
		UserValues: vals,
		Now:        a.now(),
		MissingErr: b.missing == "error",
		Render:     render,
		PostRender: post,
	})
	return p, u, built, in, err
}

func (a *App) renderCommand() *cobra.Command {
	var b buildFlags
	var stage, compare string
	cmd := &cobra.Command{
		Use:   "render -a APP [flags]",
		Short: "Print the manifests hilo would deploy",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if stage != "rendered" && stage != "substituted" {
				return output.UsageError("--stage must be rendered or substituted")
			}
			_, _, built, _, err := a.build(cmd.Context(), &b, stage == "rendered")
			if err != nil {
				return err
			}
			out := built.Rendered
			if stage == "substituted" {
				out = built.Substituted
			}
			if compare != "" {
				return a.compare(compare, out)
			}
			_, err = fmt.Fprint(a.Stdout, out)
			return err
		},
	}
	b.register(cmd)
	f := cmd.Flags()
	f.StringVar(&b.file, "file", "", "keep only chart sources whose path ends in /PATTERN followed by any characters but /")
	f.StringVar(&stage, "stage", "rendered", "where to stop: substituted (chart sources after substitution) or rendered")
	f.StringVar(&compare, "compare-with", "", "compare the output with FILE instead of printing it; differences exit with 1")
	return cmd
}

func (a *App) compare(file, got string) error {
	want, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	d := diff.Diff(file, want, "hilo", []byte(got))
	if d == nil {
		a.Logger.Info("no differences", "file", file)
		return nil
	}
	fmt.Fprint(a.Stderr, a.Redactor.Redact(string(d)))
	return output.Silent(output.ExitFailure)
}

func (a *App) packageCommand() *cobra.Command {
	var b buildFlags
	var dir string
	cmd := &cobra.Command{
		Use:   "package -a APP [flags]",
		Short: "Build the chart and write it as a .tgz archive",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, u, built, _, err := a.build(cmd.Context(), &b, true)
			if err != nil {
				return err
			}
			vals, err := readValueFiles(b.sel.values)
			if err != nil {
				return err
			}
			if err := chart.Lint(cmd.Context(), built.Chart, u.Facts.Value("namespace"), vals); err != nil {
				return fmt.Errorf("lint: %w", err)
			}
			path, err := chartutil.Save(built.Chart, dir)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(a.Stdout, path)
			return err
		},
	}
	b.register(cmd)
	cmd.Flags().StringVarP(&dir, "output-dir", "d", ".", "directory to write the archive to")
	return cmd
}

func (a *App) versionCommand() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			info := versionInfo()
			return output.Write(a.Stdout, format, info, func(w io.Writer) error {
				fmt.Fprintf(w, "hilo %s\n", info.Version)
				if info.Commit != "" {
					fmt.Fprintf(w, "commit:          %s\n", info.Commit)
				}
				if info.Date != "" {
					fmt.Fprintf(w, "built:           %s\n", info.Date)
				}
				fmt.Fprintf(w, "go:              %s\n", info.Go)
				fmt.Fprintf(w, "helm sdk:        %s\n", info.Helm)
				fmt.Fprintf(w, "plugin protocol: %d\n", info.PluginProtocol)
				fmt.Fprintf(w, "platform:        %s\n", info.Platform)
				return nil
			})
		},
	}
	addFormatFlag(cmd, &format)
	return cmd
}
