package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ympons/hilo/internal/hiera"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/version"
	"github.com/ympons/hilo/internal/yamlx"
)

func versionInfo() version.Info { return version.Get() }

func (a *App) lookupCommand() *cobra.Command {
	var sel selectFlags
	var format, strategy string
	var trace bool
	cmd := &cobra.Command{
		Use:   "lookup KEY... [flags]",
		Short: "Look keys up in the data hierarchy",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, keys []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			var spec *hiera.Spec
			if strategy != "" {
				s, err := hiera.ParseStrategy(strategy)
				if err != nil {
					return output.AsUsage(err)
				}
				spec = &hiera.Spec{Strategy: s}
			}
			p, err := a.Project()
			if err != nil {
				return err
			}
			t, _, err := a.lookupTarget(p, sel.target)
			if err != nil {
				return err
			}
			s, err := a.selection(&sel, sel.app, t, false)
			if err != nil {
				return err
			}
			if trace {
				s.Trace = func(ev hiera.TraceEvent) {
					if ev.Found {
						a.Logger.Info("trace", "key", ev.Key, "level", ev.Level.Source, "found", true, "value", traceValue(ev.Value))
					} else {
						a.Logger.Info("trace", "key", ev.Key, "level", ev.Level.Source, "found", false)
					}
				}
			}
			u, err := p.Resolve(s)
			if err != nil {
				return err
			}
			result := yamlx.NewMap(len(keys))
			missing := 0
			for _, k := range keys {
				sp := u.Engine.SpecFor(k)
				if spec != nil {
					sp = *spec
				}
				v, found, err := u.Engine.LookupOrdered(cmd.Context(), k, sp)
				if err != nil {
					return err
				}
				if !found {
					missing++
					a.Logger.Warn("not found", "key", k)
					continue
				}
				result.Set(k, v)
			}
			err = output.Write(a.Stdout, format, result, func(w io.Writer) error {
				for _, k := range result.Keys {
					v := result.Vals[k]
					if s, err := hiera.ToString(v); err == nil {
						if len(keys) == 1 {
							fmt.Fprintln(w, s)
						} else {
							fmt.Fprintf(w, "%s: %s\n", k, s)
						}
						continue
					}
					if len(keys) == 1 {
						if err := output.Write(w, output.FormatYAML, v, nil); err != nil {
							return err
						}
						continue
					}
					var b bytes.Buffer
					if err := output.Write(&b, output.FormatYAML, v, nil); err != nil {
						return err
					}
					fmt.Fprintf(w, "%s:\n", k)
					for _, line := range strings.SplitAfter(strings.TrimSuffix(b.String(), "\n"), "\n") {
						fmt.Fprint(w, "  "+line)
					}
					fmt.Fprintln(w)
				}
				return nil
			})
			if err != nil {
				return err
			}
			if missing > 0 {
				return output.Silent(output.ExitFailure)
			}
			return nil
		},
	}
	sel.register(cmd, false)
	sel.registerTarget(cmd)
	addFormatFlag(cmd, &format)
	cmd.Flags().StringVar(&strategy, "strategy", "", "override the lookup strategy: first or deep")
	cmd.Flags().BoolVar(&trace, "trace", false, "log every level checked and what it contributed")
	return cmd
}

func traceValue(v any) string {
	if s, err := hiera.ToString(v); err == nil {
		return s
	}
	return fmt.Sprintf("<%s>", yamlx.TypeName(v))
}

func (a *App) substCommand() *cobra.Command {
	var sel selectFlags
	var missing string
	cmd := &cobra.Command{
		Use:   "subst [FILE] [flags]",
		Short: "Substitute %{name} placeholders in a file or stdin",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if missing != "warn" && missing != "error" {
				return output.UsageError("--missing must be warn or error")
			}
			var data []byte
			var err error
			if len(args) == 1 && args[0] != "-" {
				data, err = os.ReadFile(args[0])
			} else {
				data, err = io.ReadAll(a.Stdin)
			}
			if err != nil {
				return err
			}
			p, err := a.Project()
			if err != nil {
				return err
			}
			t, _, err := a.lookupTarget(p, sel.target)
			if err != nil {
				return err
			}
			s, err := a.selection(&sel, sel.app, t, false)
			if err != nil {
				return err
			}
			u, err := p.Resolve(s)
			if err != nil {
				return err
			}
			text := string(data)
			if err := u.Resolver.ResolveAll(cmd.Context(), u.Scanner, text); err != nil {
				return err
			}
			out, miss, err := u.Resolver.Substitute(text)
			if err != nil {
				return err
			}
			if len(miss) > 0 {
				if missing == "error" {
					return fmt.Errorf("names that resolve to nothing: %s", strings.Join(dedupe(miss), " "))
				}
				a.Logger.Warn("names that resolve to nothing were replaced with empty strings", "names", dedupe(miss))
			}
			_, err = io.WriteString(a.Stdout, out)
			return err
		},
	}
	sel.register(cmd, false)
	sel.registerTarget(cmd)
	cmd.Flags().StringVar(&missing, "missing", "warn", "what to do when a name resolves to nothing: warn or error")
	return cmd
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
