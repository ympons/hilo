// Package arch checks the package layering described in
// docs/ARCHITECTURE.md.
package arch

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const module = "github.com/ympons/hilo/"

var layers = map[string]int{
	"internal/config":      0,
	"internal/yamlx":       0,
	"internal/output":      0,
	"internal/version":     0,
	"internal/kube":        0,
	"internal/cloud/aws":   0,
	"internal/secrets/kms": 0,
	"pkg/pluginsdk":        0,
	"internal/hiera":       1,
	"internal/facts":       1,
	"internal/subst":       1,
	"internal/secrets":     1,
	"internal/chart":       2,
	"internal/project":     2,
	"internal/deploy":      3,
	"internal/ops":         3,
	"internal/target":      3,
	"internal/lint":        3,
	"internal/assets":      3,
	"internal/envfile":     3,
	"internal/plugin":      3,
	"internal/cli":         4,
	"cmd/hilo":             5,
}

var layerNames = []string{"foundation and adapters", "data", "build", "features", "commands", "main"}

var sdkFree = []string{"internal/config", "internal/yamlx", "internal/output", "internal/hiera", "internal/facts", "internal/subst", "internal/secrets"}

var sdkPrefixes = []string{"helm.sh/", "k8s.io/", "sigs.k8s.io/", "github.com/aws/"}

func goList(t *testing.T, args ...string) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list"}, args...)...)
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %s: %v", strings.Join(args, " "), err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

func TestLayers(t *testing.T) {
	for _, line := range goList(t, "-f", "{{.ImportPath}} {{join .Imports \" \"}}", "./cmd/...", "./internal/...", "./pkg/...") {
		fields := strings.Fields(line)
		pkg := strings.TrimPrefix(fields[0], module)
		from, ok := layers[pkg]
		if !ok {
			t.Errorf("%s has no layer: add it to docs/ARCHITECTURE.md and to this test", pkg)
			continue
		}
		for _, imp := range fields[1:] {
			dep, internal := strings.CutPrefix(imp, module)
			if !internal {
				continue
			}
			if to, ok := layers[dep]; ok && to > from {
				t.Errorf("%s (%s) imports %s (%s): imports must point to the same or a lower layer", pkg, layerNames[from], dep, layerNames[to])
			}
		}
	}
}

func TestDataPackagesNeedNoSDKs(t *testing.T) {
	for _, pkg := range sdkFree {
		for _, dep := range goList(t, "-deps", "./"+pkg) {
			for _, p := range sdkPrefixes {
				if strings.HasPrefix(dep, p) {
					t.Errorf("%s depends on %s; data packages must not need the Helm, Kubernetes or AWS SDKs", pkg, dep)
				}
			}
		}
	}
}
