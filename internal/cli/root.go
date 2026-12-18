package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/klog/v2"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/plugin"
	"github.com/ympons/hilo/internal/project"
)

// App holds the state shared by commands during one invocation.
type App struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) (string, bool)
	Dir    string

	configFlag string
	logLevel   string
	logFormat  string
	noColor    bool
	kmsKey     string
	kmsRole    string

	secretsTarget string

	Redactor *output.Redactor
	Logger   *slog.Logger
	proj     *project.Project
	user     *config.User
	root     *cobra.Command
	host     *plugin.Host

	rawStderr io.Writer
}

// Main runs hilo with args and returns the process exit code.
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	dir, _ := os.Getwd()
	a := &App{Stdin: stdin, Stdout: stdout, Getenv: os.LookupEnv, Dir: dir, Redactor: output.NewRedactor(), rawStderr: stderr}
	a.Stderr = a.Redactor.Writer(stderr)
	return a.Run(ctx, args)
}

func (a *App) Run(ctx context.Context, args []string) int {
	if a.rawStderr == nil {
		a.rawStderr = a.Stderr
	}
	if a.Redactor == nil {
		a.Redactor = output.NewRedactor()
	}
	root := a.rootCommand()
	a.root = root
	if code, handled := a.runPlugin(ctx, root, args); handled {
		return code
	}
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	a.closeHost()
	if err == nil {
		return output.ExitOK
	}
	if strings.HasPrefix(err.Error(), "unknown command ") {
		err = output.AsUsage(err)
	}
	return a.report(err)
}

func (a *App) report(err error) int {
	if !output.IsSilent(err) {
		fmt.Fprintf(a.Stderr, "error: %s\n", a.Redactor.Redact(err.Error()))
	}
	return output.ExitCode(err)
}

func (a *App) env(name string) string {
	v, _ := a.Getenv(name)
	return v
}

func (a *App) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "hilo",
		Short:         "Build Helm releases from hierarchical configuration data",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return a.setup(cmd)
		},
	}
	root.SetIn(a.Stdin)
	root.SetOut(a.Stdout)
	root.SetErr(a.Stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return output.AsUsage(err) })
	pf := root.PersistentFlags()
	pf.StringVar(&a.configFlag, "config", "", "project configuration file (default: $HILO_CONFIG, then the nearest hilo.yaml)")
	pf.StringVar(&a.logLevel, "log-level", a.env("HILO_LOG_LEVEL"), "log level: debug, info, warn or error")
	pf.StringVar(&a.logFormat, "log-format", a.env("HILO_LOG_FORMAT"), "log format: text or json")
	pf.BoolVar(&a.noColor, "no-color", false, "disable color output")

	root.AddCommand(
		a.versionCommand(),
		a.renderCommand(),
		a.packageCommand(),
		a.deployCommand(),
		a.lookupCommand(),
		a.substCommand(),
		a.envCommand(),
		a.targetCommand(),
		a.secretsCommand(),
		a.lintCommand(),
		a.assetsCommand(),
		a.opsCommand(),
		a.pluginCommand(),
		a.schemaCommand(),
	)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, c := range root.Commands() {
		wrapArgs(c)
	}
	return root
}

func wrapArgs(c *cobra.Command) {
	if c.Args != nil {
		orig := c.Args
		c.Args = func(cmd *cobra.Command, args []string) error {
			return output.AsUsage(orig(cmd, args))
		}
	}
	for _, sub := range c.Commands() {
		wrapArgs(sub)
	}
}

func (a *App) setup(cmd *cobra.Command) error {
	if a.Logger != nil {
		return nil
	}
	user, err := config.LoadUser()
	if err != nil {
		return output.AsUsage(err)
	}
	a.user = &user
	level, format := a.logLevel, a.logFormat
	if level == "" {
		level = user.Log.Level
	}
	if format == "" {
		format = user.Log.Format
	}
	l, err := output.NewLogger(a.Stderr, output.LogOptions{Level: level, Format: format})
	if err != nil {
		return output.AsUsage(err)
	}
	a.Logger = l
	klog.SetSlogLogger(slog.New(output.Demote(l.Handler())))
	return nil
}

func (a *App) userConfig() config.User {
	if a.user != nil {
		return *a.user
	}
	u, _ := config.LoadUser()
	return u
}

// Project loads the project configuration on first use.
func (a *App) Project() (*project.Project, error) {
	if a.proj != nil {
		return a.proj, nil
	}
	path, err := config.Find(a.configFlag, a.Dir, a.userConfig())
	if err != nil {
		return nil, output.AsUsage(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, output.AsUsage(err)
	}
	if a.Logger == nil {
		a.Logger = slog.New(slog.DiscardHandler)
	}
	p, err := project.New(cfg, project.Options{Logger: a.Logger, Redactor: a.Redactor, KMSKey: a.kmsKey, KMSRole: a.kmsRole})
	if err != nil {
		return nil, err
	}
	p.Environ = a.Getenv
	if err := a.loadPlugins(p); err != nil {
		return nil, err
	}
	a.proj = p
	return p, nil
}

// display shortens p to a path relative to the working directory when it
// lies inside it.
func (a *App) display(p string) string {
	if rel, err := filepath.Rel(a.Dir, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel
	}
	return p
}

func addFormatFlag(cmd *cobra.Command, dst *string) {
	cmd.Flags().StringVarP(dst, "output", "o", output.FormatText, "output format: text, json or yaml")
}

func checkFormat(f string) error { return output.ValidateFormat(strings.ToLower(f)) }
