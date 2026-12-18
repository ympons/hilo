package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/ympons/hilo/internal/assets"
	"github.com/ympons/hilo/internal/envfile"
	"github.com/ympons/hilo/internal/output"
)

func (a *App) envCommand() *cobra.Command {
	var b buildFlags
	var format, configmap string
	cmd := &cobra.Command{
		Use:   "env -a APP [flags]",
		Short: "Print the app's ConfigMap data as an env file",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch format {
			case envfile.Dotenv, envfile.Export, envfile.JSON:
			default:
				return output.UsageError("--output must be dotenv, export or json")
			}
			p, _, built, _, err := a.build(cmd.Context(), &b, true)
			if err != nil {
				return err
			}
			cms, err := envfile.ConfigMaps(built.Rendered)
			if err != nil {
				return fmt.Errorf("read rendered manifests: %w", err)
			}
			name := configmap
			if name == "" {
				name = p.Config.Env.ConfigMap
			}
			cm, err := envfile.Pick(cms, name)
			if err != nil {
				return err
			}
			return envfile.Write(a.Stdout, format, cm.Data)
		},
	}
	b.register(cmd)
	f := cmd.Flags()
	f.StringVarP(&format, "output", "o", envfile.Dotenv, "format: dotenv, export or json")
	f.StringVar(&configmap, "configmap", "", "ConfigMap to read when the app renders several (default: env.configmap)")
	return cmd
}

func (a *App) assetsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "assets", Short: "Prepare built assets for a target"}
	var dir, mapFile, envFile, format string
	var dryRun bool
	inject := &cobra.Command{
		Use:   "inject --dir DIR --map FILE [--env-file FILE]",
		Short: "Replace literal strings in every file under DIR with variable values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			if dir == "" || mapFile == "" {
				return output.UsageError("--dir and --map are required")
			}
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				return output.UsageError("--dir %s is not a directory", dir)
			}
			m, err := assets.ReadMap(mapFile)
			if err != nil {
				return output.AsUsage(err)
			}
			vars := map[string]string{}
			var skip []string
			if envFile != "" {
				f, err := os.Open(envFile)
				if err != nil {
					return err
				}
				vars, err = envfile.Parse(f)
				f.Close()
				if err != nil {
					return output.UsageError("%s: %v", envFile, err)
				}
				skip = append(skip, envFile)
			}
			for _, v := range vars {
				a.Redactor.Add(v)
			}
			reps, err := assets.Resolve(m, vars, a.Getenv)
			if err != nil {
				return output.AsUsage(err)
			}
			res, err := assets.Inject(dir, reps, append(skip, mapFile), dryRun)
			if err != nil {
				return err
			}
			for _, r := range reps {
				if res.Replacements[r.Variable] == 0 {
					a.Logger.Warn("literal not found in any file", "variable", r.Variable)
				}
			}
			return output.Write(a.Stdout, format, res, func(w io.Writer) error {
				verb := "changed"
				if dryRun {
					verb = "would change"
				}
				fmt.Fprintf(w, "%s %d of %d files\n", verb, res.Changed, res.Files)
				return nil
			})
		},
	}
	f := inject.Flags()
	f.StringVar(&dir, "dir", "", "directory of built files")
	f.StringVar(&mapFile, "map", "", "YAML mapping from literal text to variable name, applied in order")
	f.StringVar(&envFile, "env-file", "", "env file with the values (dotenv or export lines); the environment fills the rest")
	f.BoolVar(&dryRun, "dry-run", false, "report what would change without writing")
	addFormatFlag(inject, &format)
	cmd.AddCommand(inject)
	return cmd
}
