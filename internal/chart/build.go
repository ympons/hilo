package chart

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	hchart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	release "helm.sh/helm/v4/pkg/release/v1"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/subst"
	"github.com/ympons/hilo/internal/yamlx"
)

// PostRenderer transforms rendered manifests.
type PostRenderer func(ctx context.Context, manifests []byte) ([]byte, error)

type Input struct {
	Config     *config.Config
	Facts      map[string]string
	Resolver   *subst.Resolver
	Scanner    *subst.Scanner
	Sources    *Sources
	Namespace  string
	UserValues map[string]any
	Now        time.Time
	Logger     *slog.Logger
	PostRender []PostRenderer
}

// Built is a chart at the stages hilo can stop at.
type Built struct {
	Substituted string
	Shared      string
	Missing     []string
	Values      map[string]any
	ValuesYAML  []byte
	Metadata    *hchart.Metadata
	Rendered    string
	Chart       *hchart.Chart
}

// Substitute resolves every referenced name and substitutes chart sources
// and shared templates.
func Substitute(ctx context.Context, in Input) (*Built, error) {
	s := in.Sources
	var texts []string
	for _, group := range [][]File{s.Meta, s.Files, s.Templates} {
		for _, f := range group {
			texts = append(texts, string(f.Data))
		}
	}
	if err := in.Resolver.ResolveAll(ctx, in.Scanner, texts...); err != nil {
		return nil, err
	}
	b := &Built{}
	seen := map[string]bool{}
	sub := func(files []File) (string, error) {
		pieces := make([]string, 0, len(files))
		for _, f := range files {
			out, missing, err := in.Resolver.Substitute(string(f.Data))
			if err != nil {
				return "", fmt.Errorf("%s: %w", f.Path, err)
			}
			for _, m := range missing {
				if !seen[m] {
					seen[m] = true
					b.Missing = append(b.Missing, m)
				}
			}
			pieces = append(pieces, out)
		}
		return concat(pieces), nil
	}
	meta, err := sub(s.Meta)
	if err != nil {
		return nil, err
	}
	if b.Substituted, err = sub(s.Files); err != nil {
		return nil, err
	}
	if b.Shared, err = sub(s.Templates); err != nil {
		return nil, err
	}
	if b.Values, b.ValuesYAML, err = values(in.Config.ValuesKey(), in.Resolver.Values()); err != nil {
		return nil, err
	}
	if b.Metadata, err = metadata(in, meta); err != nil {
		return nil, err
	}
	return b, nil
}

func values(key string, resolved *yamlx.Map) (map[string]any, []byte, error) {
	top := yamlx.NewMap(1)
	top.Set(key, resolved)
	j, err := json.Marshal(top)
	if err != nil {
		return nil, nil, fmt.Errorf("render values: %w", err)
	}
	y, err := sigsyaml.JSONToYAML(j)
	if err != nil {
		return nil, nil, fmt.Errorf("render values: %w", err)
	}
	v, err := loader.LoadValues(bytes.NewReader(y))
	if err != nil {
		return nil, nil, fmt.Errorf("render values: %w", err)
	}
	return v, y, nil
}

func metadata(in Input, source string) (*hchart.Metadata, error) {
	c := in.Config
	ctx := config.Context{Vars: in.Facts, Now: in.Now}
	expand := func(field, tpl string) (string, error) {
		v, err := config.Expand(tpl, ctx)
		if err != nil {
			return "", fmt.Errorf("chart.%s: %w", field, err)
		}
		return v, nil
	}
	m := yamlx.NewMap(8)
	m.Set("apiVersion", or(c.Chart.APIVersion, hchart.APIVersionV2))
	name, err := expand("name", or(c.Chart.Name, "%{chart}"))
	if err != nil {
		return nil, err
	}
	m.Set("name", name)
	if c.Chart.Description != "" {
		d, err := expand("description", c.Chart.Description)
		if err != nil {
			return nil, err
		}
		m.Set("description", d)
	}
	var src any
	if !blank(source) {
		if err := yaml.Unmarshal([]byte(source), &src); err != nil {
			return nil, fmt.Errorf("invalid Chart.yaml: %w", err)
		}
	}
	if src != nil {
		sm, ok := src.(map[string]any)
		if !ok {
			return nil, errors.New("invalid Chart.yaml: the top level must be a mapping")
		}
		for _, k := range sortedKeys(sm) {
			m.Set(k, sm[k])
		}
	}
	version := ""
	if c.Chart.Version != "" {
		if version, err = expand("version", c.Chart.Version); err != nil {
			return nil, err
		}
	} else if v, ok := m.Get("version"); ok && v != nil {
		version = fmt.Sprint(v)
	}
	if version == "" {
		return nil, errors.New("chart version: set chart.version or version in the chart's Chart.yaml")
	}
	m.Set("version", version)
	appVersion := in.Facts["version"]
	if appVersion == "" {
		appVersion = version
	}
	m.Set("appVersion", appVersion)
	delete(m.Vals, "dependencies")
	keys := m.Keys[:0]
	for _, k := range m.Keys {
		if _, ok := m.Vals[k]; ok {
			keys = append(keys, k)
		}
	}
	m.Keys = keys
	j, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("invalid Chart.yaml: %w", err)
	}
	md := &hchart.Metadata{}
	if err := sigsyaml.Unmarshal(j, md); err != nil {
		return nil, fmt.Errorf("invalid Chart.yaml: %w", err)
	}
	if err := md.Validate(); err != nil {
		return nil, fmt.Errorf("invalid Chart.yaml: %w", err)
	}
	return md, nil
}

// Render renders the substituted chart with the Helm SDK, drops empty
// documents, runs post-renderers and assembles the package chart.
func (b *Built) Render(ctx context.Context, in Input) error {
	outName, sharedName := in.Config.ChartFiles()
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	src := &hchart.Chart{
		Metadata: b.Metadata,
		Templates: []*common.File{
			{Name: "templates/" + sharedName, Data: []byte(b.Shared), ModTime: now},
			{Name: "templates/" + outName, Data: []byte(b.Substituted), ModTime: now},
		},
		ModTime: now,
	}
	releaseName := ""
	if tpl := in.Config.Render.ReleaseName; tpl != "" {
		v, err := config.Expand(tpl, config.Context{Vars: in.Facts})
		if err != nil {
			return fmt.Errorf("render.releaseName: %w", err)
		}
		releaseName = v
	} else {
		v, err := config.Expand(in.Config.ReleaseOptions().Name, config.Context{Vars: in.Facts})
		if err != nil {
			return fmt.Errorf("release.name: %w", err)
		}
		releaseName = v
	}
	vals, err := copyValues(b.Values)
	if err != nil {
		return err
	}
	out, err := renderManifests(ctx, src, releaseName, in.Namespace, coalesce(in.UserValues, vals), in.Logger)
	if err != nil {
		return err
	}
	out = removeEmptyBlocks(out)
	for _, pr := range in.PostRender {
		res, err := pr(ctx, []byte(out))
		if err != nil {
			return fmt.Errorf("post-render: %w", err)
		}
		out = string(res)
	}
	b.Rendered = out
	b.Chart = &hchart.Chart{
		Metadata:  b.Metadata,
		Templates: []*common.File{{Name: "templates/" + outName, Data: []byte(out), ModTime: now}},
		Values:    b.Values,
		Raw:       []*common.File{{Name: "values.yaml", Data: b.ValuesYAML, ModTime: now}},
		ModTime:   now,
	}
	return nil
}

func renderManifests(ctx context.Context, c *hchart.Chart, name, namespace string, vals map[string]any, logger *slog.Logger) (string, error) {
	h := slog.DiscardHandler
	if logger != nil {
		h = logger.Handler()
	}
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(h))
	inst := action.NewInstall(cfg)
	inst.DryRunStrategy = action.DryRunClient
	inst.Replace = true
	inst.ReleaseName = name
	inst.Namespace = namespace
	if vals == nil {
		vals = map[string]any{}
	}
	r, err := inst.RunWithContext(ctx, c, vals)
	if err != nil {
		return "", fmt.Errorf("render: %w", err)
	}
	rel, ok := r.(*release.Release)
	if !ok {
		return "", fmt.Errorf("render: unexpected release type %T", r)
	}
	var out strings.Builder
	fmt.Fprintln(&out, strings.TrimSpace(trimManifests(rel.Manifest)))
	for _, h := range rel.Hooks {
		fmt.Fprintf(&out, "---\n# Source: %s\n%s\n", h.Path, strings.TrimSpace(h.Manifest))
	}
	return out.String(), nil
}

const sourceHeader = "---\n# Source: "

// trimManifests trims the trailing whitespace of each manifest, as Helm
// did before version 4.
func trimManifests(s string) string {
	blocks := strings.Split(s, "\n"+sourceHeader)
	for i, block := range blocks {
		if header, body, ok := strings.Cut(block, "\n"); ok {
			blocks[i] = header + "\n" + strings.TrimRightFunc(body, unicode.IsSpace)
		}
	}
	return strings.Join(blocks, "\n"+sourceHeader) + "\n"
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}
