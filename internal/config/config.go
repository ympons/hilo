package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const APIVersion = "hilo/v1"

const FileName = "hilo.yaml"

type Config struct {
	APIVersion string       `yaml:"apiVersion" json:"apiVersion" doc:"Must be hilo/v1."`
	Paths      Paths        `yaml:"paths" json:"paths"`
	Facts      []Fact       `yaml:"facts,omitempty" json:"facts,omitempty" doc:"Derived facts, evaluated in order."`
	Hierarchy  []string     `yaml:"hierarchy" json:"hierarchy" doc:"Data file paths without .yaml, most specific first."`
	Lookup     Lookup       `yaml:"lookup,omitempty" json:"lookup,omitempty"`
	Secrets    Secrets      `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Chart      Chart        `yaml:"chart,omitempty" json:"chart,omitempty"`
	Render     Render       `yaml:"render,omitempty" json:"render,omitempty"`
	Release    Release      `yaml:"release,omitempty" json:"release,omitempty"`
	Deploy     Deploy       `yaml:"deploy,omitempty" json:"deploy,omitempty"`
	Targets    Targets      `yaml:"targets,omitempty" json:"targets,omitempty"`
	Env        Env          `yaml:"env,omitempty" json:"env,omitempty"`
	Lint       Lint         `yaml:"lint,omitempty" json:"lint,omitempty"`
	Ops        Ops          `yaml:"ops,omitempty" json:"ops,omitempty"`
	Plugins    []PluginDecl `yaml:"plugins,omitempty" json:"plugins,omitempty"`

	File string `yaml:"-" json:"-"`
	Dir  string `yaml:"-" json:"-"`
}

type Paths struct {
	Data      string `yaml:"data" json:"data" doc:"Directory holding the data hierarchy."`
	Charts    string `yaml:"charts,omitempty" json:"charts,omitempty" doc:"Directory holding one directory of chart sources per chart."`
	Templates string `yaml:"templates,omitempty" json:"templates,omitempty" doc:"Directory of shared templates added to every chart."`
}

type Fact struct {
	Name  string `yaml:"name" json:"name"`
	Value string `yaml:"value" json:"value" doc:"Template over built-in and earlier facts."`
	Match string `yaml:"match,omitempty" json:"match,omitempty" doc:"Regex; the fact becomes its first capture group when it matches."`
}

type Lookup struct {
	Default string       `yaml:"default,omitempty" json:"default,omitempty" enum:"first,deep"`
	Rules   []LookupRule `yaml:"rules,omitempty" json:"rules,omitempty"`
}

type LookupRule struct {
	Match           string `yaml:"match" json:"match" doc:"Regex matched against the key."`
	Strategy        string `yaml:"strategy" json:"strategy" enum:"first,deep"`
	MergeHashArrays bool   `yaml:"mergeHashArrays,omitempty" json:"mergeHashArrays,omitempty"`
	ShallowOverlay  bool   `yaml:"shallowOverlay,omitempty" json:"shallowOverlay,omitempty" doc:"Overlay a shallow merge after the deep merge, as Hiera 3 does with both the eyaml and yaml backends."`
}

type Secrets struct {
	Default string    `yaml:"default,omitempty" json:"default,omitempty" doc:"Scheme for tokens without one, and for encrypt."`
	KMS     KMSConfig `yaml:"kms,omitempty" json:"kms,omitempty"`
}

type KMSConfig struct {
	Key    string `yaml:"key,omitempty" json:"key,omitempty" doc:"Key ID, ARN or alias used to encrypt."`
	Region string `yaml:"region,omitempty" json:"region,omitempty" doc:"Template; defaults to the SDK region."`
	Role   string `yaml:"role,omitempty" json:"role,omitempty" doc:"IAM role to assume for KMS. Template over target fields and %{env:NAME}."`
}

type Chart struct {
	APIVersion  string   `yaml:"apiVersion,omitempty" json:"apiVersion,omitempty" enum:"v1,v2"`
	Name        string   `yaml:"name,omitempty" json:"name,omitempty"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Version     string   `yaml:"version,omitempty" json:"version,omitempty"`
	Ignore      []string `yaml:"ignore,omitempty" json:"ignore,omitempty" doc:"Glob patterns of chart source paths to skip."`
	OutputFile  string   `yaml:"outputFile,omitempty" json:"outputFile,omitempty" doc:"Template file holding the chart sources, then the rendered manifests."`
	SharedFile  string   `yaml:"sharedFile,omitempty" json:"sharedFile,omitempty" doc:"Template file holding the shared templates."`
}

type Render struct {
	ValuesKey   string `yaml:"valuesKey,omitempty" json:"valuesKey,omitempty"`
	ReleaseName string `yaml:"releaseName,omitempty" json:"releaseName,omitempty"`
}

type Release struct {
	Name              string   `yaml:"name,omitempty" json:"name,omitempty"`
	Wait              string   `yaml:"wait,omitempty" json:"wait,omitempty" enum:"watcher,legacy,hookOnly"`
	RollbackOnFailure *bool    `yaml:"rollbackOnFailure,omitempty" json:"rollbackOnFailure,omitempty"`
	CleanupOnFail     *bool    `yaml:"cleanupOnFail,omitempty" json:"cleanupOnFail,omitempty"`
	Timeout           Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	HistoryMax        *int     `yaml:"historyMax,omitempty" json:"historyMax,omitempty"`
	CreateNamespace   *bool    `yaml:"createNamespace,omitempty" json:"createNamespace,omitempty"`
	Apply             string   `yaml:"apply,omitempty" json:"apply,omitempty" enum:"auto,server,client"`
}

type Deploy struct {
	Image *Image `yaml:"image,omitempty" json:"image,omitempty"`
}

type Image struct {
	Key        string `yaml:"key" json:"key" doc:"Override that receives the chosen image."`
	Deployment string `yaml:"deployment,omitempty" json:"deployment,omitempty" doc:"Template naming the Deployment whose running image is reused."`
	Fallback   string `yaml:"fallback,omitempty" json:"fallback,omitempty"`
}

type Targets struct {
	File            string              `yaml:"file,omitempty" json:"file,omitempty"`
	Key             string              `yaml:"key,omitempty" json:"key,omitempty" doc:"Key of the target list in the file."`
	Fields          map[string]string   `yaml:"fields,omitempty" json:"fields,omitempty" doc:"hilo field name to file field name."`
	Protect         map[string][]string `yaml:"protect,omitempty" json:"protect,omitempty" doc:"Field to glob values that make a target protected."`
	Groups          map[string][]string `yaml:"groups,omitempty" json:"groups,omitempty" doc:"Group name to target name globs."`
	Branches        []BranchRule        `yaml:"branches,omitempty" json:"branches,omitempty"`
	LowercaseBranch bool                `yaml:"lowercaseBranch,omitempty" json:"lowercaseBranch,omitempty"`
	Export          OrderedMap          `yaml:"export,omitempty" json:"export,omitempty" doc:"Variable name to template over target fields."`
	SessionName     string              `yaml:"sessionName,omitempty" json:"sessionName,omitempty" doc:"Template for the assumed-role session name."`
}

type BranchRule struct {
	Match   string   `yaml:"match" json:"match"`
	Targets []string `yaml:"targets,omitempty" json:"targets,omitempty"`
	Group   string   `yaml:"group,omitempty" json:"group,omitempty"`
}

type Env struct {
	ConfigMap string `yaml:"configmap,omitempty" json:"configmap,omitempty"`
}

type Lint struct {
	Rules []string `yaml:"rules,omitempty" json:"rules,omitempty"`
	FQDN  LintFQDN `yaml:"fqdn,omitempty" json:"fqdn,omitempty"`
	Paths []string `yaml:"paths,omitempty" json:"paths,omitempty" doc:"Default paths to lint; defaults to paths.data."`
}

type LintFQDN struct {
	ClusterDomain string `yaml:"clusterDomain,omitempty" json:"clusterDomain,omitempty"`
}

type Ops struct {
	Groups      map[string]OpsGroup `yaml:"groups,omitempty" json:"groups,omitempty"`
	Maintenance Maintenance         `yaml:"maintenance,omitempty" json:"maintenance,omitempty"`
	Health      Health              `yaml:"health,omitempty" json:"health,omitempty"`
}

type OpsGroup struct {
	Kinds   []string `yaml:"kinds" json:"kinds"`
	Match   string   `yaml:"match,omitempty" json:"match,omitempty"`
	Exclude []string `yaml:"exclude,omitempty" json:"exclude,omitempty"`
}

type Maintenance struct {
	Selector map[string]string `yaml:"selector,omitempty" json:"selector,omitempty"`
}

type Health struct {
	URL     string            `yaml:"url,omitempty" json:"url,omitempty" doc:"Template with %{release}, %{host} and target fields."`
	Exclude []string          `yaml:"exclude,omitempty" json:"exclude,omitempty" doc:"Regexes of release names to skip."`
	Hosts   map[string]string `yaml:"hosts,omitempty" json:"hosts,omitempty" doc:"Release name to host name."`
}

type PluginDecl struct {
	Name   string   `yaml:"name" json:"name"`
	Source string   `yaml:"source,omitempty" json:"source,omitempty"`
	Path   string   `yaml:"path,omitempty" json:"path,omitempty"`
	SHA256 Checksum `yaml:"sha256,omitempty" json:"sha256,omitempty"`
}

// Checksum is either one sha256 or a map from os/arch to sha256.
type Checksum map[string]string

func (c *Checksum) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*c = Checksum{"*": n.Value}
		return nil
	}
	m := map[string]string{}
	if err := n.Decode(&m); err != nil {
		return err
	}
	*c = m
	return nil
}

func (c Checksum) For(goos, goarch string) string {
	if v, ok := c[goos+"/"+goarch]; ok {
		return v
	}
	return c["*"]
}

type KV struct {
	Key   string
	Value string
}

// OrderedMap is a string map that keeps the order written in the file.
type OrderedMap []KV

func (m *OrderedMap) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: expected a mapping", n.Line)
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if seen[k.Value] {
			return fmt.Errorf("line %d: duplicate key %q", k.Line, k.Value)
		}
		seen[k.Value] = true
		if v.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: value of %q must be text", v.Line, k.Value)
		}
		*m = append(*m, KV{Key: k.Value, Value: v.Value})
	}
	return nil
}

func (m OrderedMap) MarshalYAML() (any, error) {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for _, kv := range m {
		n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: kv.Key}, &yaml.Node{Kind: yaml.ScalarNode, Value: kv.Value})
	}
	return n, nil
}

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }
func (d Duration) IsZero() bool              { return d.Duration == 0 }

// Parse decodes and validates a project configuration.
func Parse(data []byte, file string) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: empty configuration", file)
		}
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	c.File = abs
	c.Dir = filepath.Dir(abs)
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &c, nil
}

func Load(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return Parse(data, file)
}

// Path resolves p relative to the configuration file.
func (c *Config) Path(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.Dir, filepath.FromSlash(p))
}

var (
	rxName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	rxPlugin     = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	rxSHA256     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	BuiltinFacts = []string{"app", "chart", "environment", "namespace", "version"}
	TargetFields = []string{"name", "environment", "namespace", "region", "context", "cluster", "role"}
)

func (c *Config) validate() error {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }
	if c.APIVersion != APIVersion {
		add("apiVersion must be %q, found %q", APIVersion, c.APIVersion)
	}
	if c.Paths.Data == "" {
		add("paths.data is required")
	}
	if len(c.Hierarchy) == 0 {
		add("hierarchy needs at least one entry")
	}
	seen := map[string]bool{}
	for _, b := range BuiltinFacts {
		seen[b] = true
	}
	for i, f := range c.Facts {
		switch {
		case !rxName.MatchString(f.Name):
			add("facts[%d]: invalid name %q", i, f.Name)
		case seen[f.Name]:
			add("facts[%d]: %q is already defined", i, f.Name)
		}
		seen[f.Name] = true
		if f.Match != "" {
			if re, err := regexp.Compile(f.Match); err != nil {
				add("facts[%d].match: %v", i, err)
			} else if re.NumSubexp() < 1 {
				add("facts[%d].match needs a capture group", i)
			}
		}
	}
	if d := c.Lookup.Default; d != "" && d != "first" && d != "deep" {
		add("lookup.default: unknown strategy %q", d)
	}
	for i, r := range c.Lookup.Rules {
		if _, err := regexp.Compile(r.Match); err != nil {
			add("lookup.rules[%d].match: %v", i, err)
		}
		if r.Strategy != "first" && r.Strategy != "deep" {
			add("lookup.rules[%d].strategy: unknown strategy %q", i, r.Strategy)
		}
		if r.Strategy != "deep" && (r.MergeHashArrays || r.ShallowOverlay) {
			add("lookup.rules[%d]: mergeHashArrays and shallowOverlay need strategy deep", i)
		}
	}
	if v := c.Chart.APIVersion; v != "" && v != "v1" && v != "v2" {
		add("chart.apiVersion must be v1 or v2")
	}
	for i, g := range c.Chart.Ignore {
		if _, err := filepath.Match(g, ""); err != nil {
			add("chart.ignore[%d]: %v", i, err)
		}
	}
	out, shared := c.ChartFiles()
	for _, f := range []string{out, shared} {
		if !strings.HasSuffix(f, ".yaml") || strings.HasPrefix(f, "_") || strings.ContainsAny(f, `/\`) {
			add("chart file %q must be a .yaml base name that does not start with _", f)
		}
	}
	if out >= shared {
		add("chart.outputFile must sort before chart.sharedFile")
	}
	switch c.Release.Wait {
	case "", "watcher", "legacy", "hookOnly":
	default:
		add("release.wait must be watcher, legacy or hookOnly")
	}
	switch c.Release.Apply {
	case "", "auto", "server", "client":
	default:
		add("release.apply must be auto, server or client")
	}
	if c.Release.HistoryMax != nil && *c.Release.HistoryMax < 0 {
		add("release.historyMax must not be negative")
	}
	if c.Release.Timeout.Duration < 0 {
		add("release.timeout must not be negative")
	}
	if img := c.Deploy.Image; img != nil && img.Key == "" {
		add("deploy.image.key is required")
	}
	for k := range c.Targets.Fields {
		if !contains(TargetFields, k) {
			add("targets.fields: unknown field %q (want one of %s)", k, strings.Join(TargetFields, ", "))
		}
	}
	for i, b := range c.Targets.Branches {
		if _, err := regexp.Compile(b.Match); err != nil {
			add("targets.branches[%d].match: %v", i, err)
		}
		if (len(b.Targets) == 0) == (b.Group == "") {
			add("targets.branches[%d]: set exactly one of targets or group", i)
		}
		if b.Group != "" {
			if _, ok := c.Targets.Groups[b.Group]; !ok {
				add("targets.branches[%d]: unknown group %q", i, b.Group)
			}
		}
	}
	for name, globs := range c.Targets.Groups {
		for _, g := range globs {
			if _, err := filepath.Match(g, ""); err != nil {
				add("targets.groups.%s: %v", name, err)
			}
		}
	}
	for name, g := range c.Ops.Groups {
		if len(g.Kinds) == 0 {
			add("ops.groups.%s.kinds is required", name)
		}
		for _, k := range g.Kinds {
			switch k {
			case "Deployment", "StatefulSet", "CronJob", "HorizontalPodAutoscaler":
			default:
				add("ops.groups.%s: unsupported kind %q", name, k)
			}
		}
		for _, re := range append([]string{g.Match}, g.Exclude...) {
			if _, err := regexp.Compile(re); err != nil {
				add("ops.groups.%s: %v", name, err)
			}
		}
	}
	for _, re := range c.Ops.Health.Exclude {
		if _, err := regexp.Compile(re); err != nil {
			add("ops.health.exclude: %v", err)
		}
	}
	for _, r := range c.Lint.Rules {
		if !contains(LintRules, r) {
			add("lint.rules: unknown rule %q", r)
		}
	}
	names := map[string]bool{}
	for i, p := range c.Plugins {
		if !rxPlugin.MatchString(p.Name) {
			add("plugins[%d]: invalid name %q", i, p.Name)
		}
		if names[p.Name] {
			add("plugins[%d]: duplicate name %q", i, p.Name)
		}
		names[p.Name] = true
		if (p.Source == "") == (p.Path == "") {
			add("plugins[%d]: set exactly one of source or path", i)
		}
		if p.Source != "" {
			if len(p.SHA256) == 0 {
				add("plugins[%d]: sha256 is required with source", i)
			}
			for k, v := range p.SHA256 {
				if !rxSHA256.MatchString(v) {
					add("plugins[%d].sha256[%s]: not a sha256 hex digest", i, k)
				}
			}
			if !strings.HasPrefix(p.Source, "https://") && !strings.HasPrefix(p.Source, "file://") {
				add("plugins[%d].source must be an https:// or file:// URL", i)
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n  "))
	}
	return nil
}

var LintRules = []string{"yaml", "yaml11", "fqdn", "secrets", "placeholders"}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
