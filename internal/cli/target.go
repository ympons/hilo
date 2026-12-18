package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/ympons/hilo/internal/cloud/aws"
	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/target"
)

func (a *App) targets() (*config.Config, *target.Set, error) {
	cfg, err := a.configOnly()
	if err != nil {
		return nil, nil, err
	}
	set, err := target.Load(cfg)
	if err != nil {
		if errors.Is(err, target.ErrNoTargets) {
			return nil, nil, output.AsUsage(err)
		}
		return nil, nil, err
	}
	return cfg, set, nil
}

func (a *App) oneTarget(name, namespace string) (*config.Config, *target.Set, *target.Target, error) {
	cfg, set, err := a.targets()
	if err != nil {
		return nil, nil, nil, err
	}
	t, err := set.Get(name)
	if err != nil {
		return nil, nil, nil, output.AsUsage(err)
	}
	if namespace != "" {
		t = t.WithNamespace(namespace)
	}
	return cfg, set, t, nil
}

func (a *App) targetCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "target", Short: "Inspect targets and get credentials for them"}
	cmd.AddCommand(a.targetList(), a.targetShow(), a.targetEnv(), a.targetFromBranch(),
		a.targetCredentials(), a.targetToken(), a.targetKubeconfig())
	return cmd
}

func (a *App) targetList() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List targets",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			_, set, err := a.targets()
			if err != nil {
				return err
			}
			return output.Write(a.Stdout, format, set.Targets, func(w io.Writer) error {
				tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "NAME\tENVIRONMENT\tNAMESPACE\tREGION\tPROTECTED")
				for _, t := range set.Targets {
					p := ""
					if t.Protected {
						p = "yes"
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", t.Name, t.Field("environment"), t.Field("namespace"), t.Field("region"), p)
				}
				return tw.Flush()
			})
		},
	}
	addFormatFlag(cmd, &format)
	return cmd
}

func (a *App) targetShow() *cobra.Command {
	var format, namespace string
	cmd := &cobra.Command{
		Use:   "show TARGET",
		Short: "Print a target's fields",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			_, _, t, err := a.oneTarget(args[0], namespace)
			if err != nil {
				return err
			}
			return output.Write(a.Stdout, format, t, nil)
		},
	}
	addFormatFlag(cmd, &format)
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "replace the target's namespace")
	return cmd
}

func (a *App) targetEnv() *cobra.Command {
	var format, namespace string
	cmd := &cobra.Command{
		Use:   "env TARGET",
		Short: "Print export statements for a target",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			_, set, t, err := a.oneTarget(args[0], namespace)
			if err != nil {
				return err
			}
			vars, err := set.Export(t, a.Getenv)
			if err != nil {
				return output.AsUsage(err)
			}
			obj := map[string]string{}
			for _, kv := range vars {
				obj[kv.Key] = kv.Value
			}
			return output.Write(a.Stdout, format, obj, func(w io.Writer) error {
				for _, kv := range vars {
					fmt.Fprintf(w, "export %s=%s\n", kv.Key, target.Quote(kv.Value))
				}
				return nil
			})
		},
	}
	addFormatFlag(cmd, &format)
	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "replace the target's namespace")
	return cmd
}

func (a *App) targetFromBranch() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "from-branch [BRANCH]",
		Short: "Print the targets a branch deploys to",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			_, set, err := a.targets()
			if err != nil {
				return err
			}
			branch := ""
			if len(args) == 1 {
				branch = args[0]
			} else {
				b, err := gitBranch(a.Dir)
				if err != nil {
					return output.UsageError("%v; pass BRANCH", err)
				}
				branch = b
			}
			names, err := set.FromBranch(branch, a.Getenv)
			if err != nil {
				return err
			}
			if len(names) == 0 {
				a.Logger.Info("no branch rule matches", "branch", branch)
			}
			if names == nil {
				names = []string{}
			}
			return output.Write(a.Stdout, format, names, func(w io.Writer) error {
				for _, n := range names {
					fmt.Fprintln(w, n)
				}
				return nil
			})
		},
	}
	addFormatFlag(cmd, &format)
	return cmd
}

// gitBranch reads the checked-out branch of the repository holding dir.
func gitBranch(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		dotgit := filepath.Join(d, ".git")
		st, err := os.Stat(dotgit)
		if err == nil {
			gitDir := dotgit
			if !st.IsDir() {
				raw, err := os.ReadFile(dotgit)
				if err != nil {
					return "", err
				}
				ref, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: ")
				if !ok {
					return "", fmt.Errorf("%s: unexpected content", dotgit)
				}
				if !filepath.IsAbs(ref) {
					ref = filepath.Join(d, ref)
				}
				gitDir = ref
			}
			head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
			if err != nil {
				return "", err
			}
			ref, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: refs/heads/")
			if !ok {
				return "", errors.New("HEAD is detached")
			}
			return ref, nil
		}
		if filepath.Dir(d) == d {
			return "", errors.New("not in a git repository")
		}
	}
}

func (a *App) targetCredentials() *cobra.Command {
	return &cobra.Command{
		Use:   "credentials TARGET",
		Short: "Print AWS credential_process JSON for the target's role",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, set, t, err := a.oneTarget(args[0], "")
			if err != nil {
				return err
			}
			if t.Field("role") == "" {
				return output.UsageError("target %s has no role", t.Name)
			}
			cfg, err := set.AWSConfig(cmd.Context(), target.DefaultCloud, t, a.Getenv)
			if err != nil {
				return err
			}
			creds, err := aws.CredentialProcess(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			return output.Write(a.Stdout, output.FormatJSON, creds, nil)
		},
	}
}

type execCredential struct {
	Kind       string               `json:"kind"`
	APIVersion string               `json:"apiVersion"`
	Spec       struct{}             `json:"spec"`
	Status     execCredentialStatus `json:"status"`
}

type execCredentialStatus struct {
	ExpirationTimestamp string `json:"expirationTimestamp"`
	Token               string `json:"token"`
}

const execAPIVersion = "client.authentication.k8s.io/v1"

func (a *App) targetToken() *cobra.Command {
	return &cobra.Command{
		Use:   "token TARGET",
		Short: "Print a Kubernetes ExecCredential with an EKS token for the target",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, set, t, err := a.oneTarget(args[0], "")
			if err != nil {
				return err
			}
			tok, exp, err := set.Token(cmd.Context(), target.DefaultCloud, t, a.Getenv)
			if err != nil {
				return err
			}
			c := execCredential{Kind: "ExecCredential", APIVersion: execAPIVersion}
			c.Status = execCredentialStatus{ExpirationTimestamp: exp.UTC().Format(time.RFC3339), Token: tok}
			b, err := json.Marshal(c)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(a.Stdout, string(b))
			return err
		},
	}
}

func (a *App) targetKubeconfig() *cobra.Command {
	var merge bool
	cmd := &cobra.Command{
		Use:   "kubeconfig TARGET...",
		Short: "Print kubeconfig entries that get tokens from `hilo target token`",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, set, err := a.targets()
			if err != nil {
				return err
			}
			kc := clientcmdapi.NewConfig()
			for _, name := range args {
				t, err := set.Get(name)
				if err != nil {
					return output.AsUsage(err)
				}
				if c := t.Field("context"); c != "" {
					return output.UsageError("target %s uses kubeconfig context %s", t.Name, c)
				}
				cluster := t.Field("cluster")
				if cluster == "" {
					return output.UsageError("target %s has no cluster", t.Name)
				}
				awsCfg, err := set.AWSConfig(cmd.Context(), target.DefaultCloud, t, a.Getenv)
				if err != nil {
					return err
				}
				c, err := target.DefaultCloud.DescribeCluster(cmd.Context(), awsCfg, cluster)
				if err != nil {
					return err
				}
				id := "hilo-" + t.Name
				kc.Clusters[id] = &clientcmdapi.Cluster{Server: c.Endpoint, CertificateAuthorityData: c.CA}
				kc.AuthInfos[id] = &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
					APIVersion:      execAPIVersion,
					Command:         "hilo",
					Args:            []string{"target", "token", t.Name, "--config", cfg.File},
					InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
				}}
				kc.Contexts[t.Name] = &clientcmdapi.Context{Cluster: id, AuthInfo: id, Namespace: t.Field("namespace")}
			}
			if !merge {
				if len(args) == 1 {
					kc.CurrentContext = args[0]
				}
				b, err := clientcmd.Write(*kc)
				if err != nil {
					return err
				}
				_, err = a.Stdout.Write(b)
				return err
			}
			file := a.kubeconfigFile()
			existing, err := clientcmd.LoadFromFile(file)
			if errors.Is(err, os.ErrNotExist) {
				existing, err = clientcmdapi.NewConfig(), nil
			}
			if err != nil {
				return err
			}
			for k, v := range kc.Clusters {
				existing.Clusters[k] = v
			}
			for k, v := range kc.AuthInfos {
				existing.AuthInfos[k] = v
			}
			for k, v := range kc.Contexts {
				existing.Contexts[k] = v
			}
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				return err
			}
			if err := clientcmd.WriteToFile(*existing, file); err != nil {
				return err
			}
			a.Logger.Info("merged kubeconfig entries", "file", file, "contexts", strings.Join(args, ","))
			return nil
		},
	}
	cmd.Flags().BoolVar(&merge, "merge", false, "write the entries into the active kubeconfig file instead of printing them")
	return cmd
}

func (a *App) kubeconfigFile() string {
	if v := a.env("KUBECONFIG"); v != "" {
		if parts := filepath.SplitList(v); len(parts) > 0 && parts[0] != "" {
			return parts[0]
		}
	}
	home := a.env("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".kube", "config")
}
