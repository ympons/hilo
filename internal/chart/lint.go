package chart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/Masterminds/semver/v3"
	"helm.sh/helm/v4/pkg/chart/common"
	"helm.sh/helm/v4/pkg/chart/common/util"
	hchart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/engine"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

type manifestHead struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
}

// Lint applies the error-level checks of helm lint to a chart in memory:
// valid metadata and version, a second render as at install, and for each
// YAML template, parseable documents, workload selectors and no
// resource-policy annotations inside List items.
func Lint(ctx context.Context, c *hchart.Chart, namespace string, vals map[string]any) error {
	var errs []error
	fail := func(file string, err error) { errs = append(errs, fmt.Errorf("%s: %w", file, err)) }
	if err := c.Validate(); err != nil {
		fail("Chart.yaml", err)
		return errors.Join(errs...)
	}
	v, err := semver.NewVersion(c.Metadata.Version)
	if err != nil {
		fail("Chart.yaml", fmt.Errorf("version %q is not a valid SemVer 2 version", c.Metadata.Version))
	} else if con, _ := semver.NewConstraint(">0.0.0-0"); !con.Check(v) {
		fail("Chart.yaml", fmt.Errorf("version %s must be greater than 0.0.0-0", c.Metadata.Version))
	}
	if vals == nil {
		vals = map[string]any{}
	}
	cvals, err := util.CoalesceValues(c, vals)
	if err != nil {
		fail("values.yaml", err)
		return errors.Join(errs...)
	}
	opts := common.ReleaseOptions{Name: "test-release", Namespace: namespace}
	rv, err := util.ToRenderValuesWithSchemaValidation(c, cvals, opts, common.DefaultCapabilities.Copy(), false)
	if err != nil {
		fail("templates/", err)
		return errors.Join(errs...)
	}
	rendered, err := engine.Engine{LintMode: true}.RenderWithContext(ctx, c, rv)
	if err != nil {
		fail("templates/", err)
		return errors.Join(errs...)
	}
	for _, t := range c.Templates {
		switch ext := strings.ToLower(path.Ext(t.Name)); ext {
		case ".yaml", ".yml":
		case ".tpl", ".txt":
			continue
		default:
			fail(t.Name, fmt.Errorf("file extension %q not valid; valid extensions are .yaml, .yml, .tpl, or .txt", ext))
			continue
		}
		content := rendered[path.Join(c.Name(), t.Name)]
		if strings.TrimSpace(content) == "" {
			continue
		}
		if err := lintManifests(content); err != nil {
			fail(t.Name, err)
		}
	}
	return errors.Join(errs...)
}

func lintManifests(content string) error {
	dec := k8syaml.NewYAMLOrJSONDecoder(strings.NewReader(content), 4096)
	for {
		var head *manifestHead
		err := dec.Decode(&head)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("unable to parse YAML: %w", err)
		}
		if head == nil {
			continue
		}
		switch head.Kind {
		case "Deployment", "ReplicaSet", "DaemonSet", "StatefulSet":
			if !strings.Contains(content, "matchLabels") && !strings.Contains(content, "matchExpressions") {
				return fmt.Errorf("a %s must contain matchLabels or matchExpressions, and %q does not", head.Kind, head.Metadata.Name)
			}
		case "List":
			var list struct {
				Items []struct {
					Metadata struct {
						Annotations map[string]string `json:"annotations"`
					} `json:"metadata"`
				} `json:"items"`
			}
			if err := sigsyaml.Unmarshal([]byte(content), &list); err != nil {
				return fmt.Errorf("unable to parse YAML: %w", err)
			}
			for _, it := range list.Items {
				if _, ok := it.Metadata.Annotations["helm.sh/resource-policy"]; ok {
					return errors.New("annotation 'helm.sh/resource-policy' within List objects are ignored")
				}
			}
		}
	}
}
