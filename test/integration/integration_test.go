//go:build integration

// Package integration drives the hilo binary against a real Kubernetes
// cluster: a kind cluster it creates (HILO_IT_KIND=1) or an existing kind
// cluster (HILO_IT_KUBECONFIG). Scripts run one at a time because some of
// them drain nodes.
package integration

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rogpeppe/go-internal/testscript"

	"github.com/ympons/hilo/test/harness"
)

const kindConfig = `kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
  - role: worker
`

var (
	h          *harness.Harness
	kubeconfig string
	toolsDir   string
	image      string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	kubeconfig = os.Getenv("HILO_IT_KUBECONFIG")
	if kubeconfig == "" && os.Getenv("HILO_IT_KIND") == "" {
		fmt.Println("skipping: set HILO_IT_KIND=1 to create a kind cluster, or HILO_IT_KUBECONFIG to use one")
		return 0
	}
	image = env("HILO_IT_IMAGE", "busybox:1.37")
	tmp, err := os.MkdirTemp("", "hilo-it-")
	if err != nil {
		return fail(err)
	}
	defer os.RemoveAll(tmp)
	if h, err = harness.Build(tmp); err != nil {
		return fail(err)
	}
	if kubeconfig == "" {
		name := fmt.Sprintf("hilo-it-%d", os.Getpid())
		kubeconfig = filepath.Join(tmp, "kubeconfig")
		defer func() {
			if os.Getenv("HILO_IT_KEEP") != "" {
				fmt.Printf("kept kind cluster %s (kubeconfig %s)\n", name, kubeconfig)
				return
			}
			_ = command("kind", "delete", "cluster", "--name", name, "--kubeconfig", kubeconfig)
		}()
		if err := createKind(tmp, name); err != nil {
			return fail(err)
		}
	}
	if err := checkKind(); err != nil {
		return fail(err)
	}
	toolsDir = filepath.Join(tmp, "tools")
	if err := linkTools(); err != nil {
		return fail(err)
	}
	return m.Run()
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func command(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func createKind(tmp, name string) error {
	cfg := filepath.Join(tmp, "kind.yaml")
	if err := os.WriteFile(cfg, []byte(kindConfig), 0o644); err != nil {
		return err
	}
	if err := command("kind", "create", "cluster", "--name", name, "--kubeconfig", kubeconfig, "--config", cfg, "--wait", "180s"); err != nil {
		return err
	}
	platform := "linux/" + runtime.GOARCH
	if err := command("docker", "pull", "--platform", platform, image); err != nil {
		return err
	}
	archive := filepath.Join(tmp, "image.tar")
	if err := command("docker", "save", "--platform", platform, "-o", archive, image); err != nil {
		return err
	}
	return command("kind", "load", "image-archive", archive, "--name", name)
}

// checkKind refuses clusters that are not kind: the scripts drain nodes.
func checkKind() error {
	out, err := exec.Command("kubectl", "--kubeconfig", kubeconfig, "config", "current-context").Output()
	if err != nil {
		return fmt.Errorf("read the current context of %s: %w", kubeconfig, err)
	}
	if ctx := strings.TrimSpace(string(out)); !strings.HasPrefix(ctx, "kind-") {
		return fmt.Errorf("context %q of %s is not a kind cluster; the integration suite drains nodes and only runs on kind", ctx, kubeconfig)
	}
	return nil
}

// linkTools exposes HILO_IT_HELM3 and HILO_IT_HELM4 as helm3 and helm4 so
// scripts can check interoperability with [exec:helm3] and [exec:helm4].
func linkTools() error {
	if err := os.MkdirAll(toolsDir, 0o755); err != nil {
		return err
	}
	for name, key := range map[string]string{"helm3": "HILO_IT_HELM3", "helm4": "HILO_IT_HELM4"} {
		path := os.Getenv(key)
		if path == "" {
			continue
		}
		out, err := exec.Command(path, "version", "--template", "{{.Version}}").Output()
		if err != nil {
			return fmt.Errorf("%s=%s: %w", key, path, err)
		}
		want := "v" + strings.TrimPrefix(name, "helm") + "."
		if !strings.HasPrefix(string(out), want) {
			return fmt.Errorf("%s=%s is helm %s, want %sx", key, path, out, want)
		}
		if err := os.Symlink(path, filepath.Join(toolsDir, name)); err != nil {
			return err
		}
	}
	return nil
}

type serialT struct{ *testing.T }

func (serialT) Parallel()     {}
func (serialT) Verbose() bool { return testing.Verbose() }
func (t serialT) Run(name string, f func(testscript.T)) {
	t.T.Run(name, func(t *testing.T) { f(serialT{t}) })
}

func TestScripts(t *testing.T) {
	cmds := h.Commands()
	cmds["capture"] = cmdCapture
	cmds["eventually"] = cmdEventually
	testscript.RunT(serialT{t}, testscript.Params{
		Dir:                 "testdata",
		RequireExplicitExec: true,
		Setup: func(e *testscript.Env) error {
			if err := h.Setup(e); err != nil {
				return err
			}
			e.Setenv("PATH", toolsDir+string(os.PathListSeparator)+e.Getenv("PATH"))
			e.Setenv("KUBECONFIG", kubeconfig)
			e.Setenv("IMAGE", image)
			return nil
		},
		Cmds: cmds,
	})
}

// capture VAR PROG [ARGS...] runs PROG and sets VAR to its trimmed stdout.
func cmdCapture(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 2 {
		ts.Fatalf("usage: capture VAR PROG [ARGS...]")
	}
	cmd := exec.Command(args[1], args[2:]...)
	cmd.Dir = ts.MkAbs(".")
	cmd.Env = environ(ts)
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ts.Logf("stderr: %s", ee.Stderr)
	}
	ts.Check(err)
	ts.Setenv(args[0], strings.TrimSpace(string(out)))
}

// eventually TIMEOUT PROG [ARGS...] reruns PROG until it succeeds.
func cmdEventually(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 2 {
		ts.Fatalf("usage: eventually TIMEOUT PROG [ARGS...]")
	}
	timeout, err := time.ParseDuration(args[0])
	ts.Check(err)
	deadline := time.Now().Add(timeout)
	for {
		cmd := exec.Command(args[1], args[2:]...)
		cmd.Dir = ts.MkAbs(".")
		cmd.Env = environ(ts)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			ts.Fatalf("%s did not succeed within %s: %v\n%s", strings.Join(args[1:], " "), timeout, err, out)
		}
		time.Sleep(time.Second)
	}
}

func environ(ts *testscript.TestScript) []string {
	var env []string
	for _, k := range []string{"PATH", "HOME", "KUBECONFIG", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "NO_COLOR", "HILO_LOG_FORMAT", "SOURCE_DATE_EPOCH", "AWS_EC2_METADATA_DISABLED"} {
		env = append(env, k+"="+ts.Getenv(k))
	}
	return env
}
