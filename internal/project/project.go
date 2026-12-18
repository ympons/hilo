package project

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/cloud/aws"
	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/facts"
	"github.com/ympons/hilo/internal/hiera"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/secrets"
	"github.com/ympons/hilo/internal/secrets/kms"
	"github.com/ympons/hilo/internal/subst"
)

// Project is a loaded configuration with the services built from it.
type Project struct {
	Config   *config.Config
	Logger   *slog.Logger
	Redactor *output.Redactor
	Secrets  *secrets.Registry
	Cache    *hiera.FileCache

	rules   []hiera.Rule
	def     hiera.Spec
	KMSKey  string
	KMSRole string
	Environ func(string) (string, bool)

	// RegisterSchemes adds plugin schemes to each new secrets registry.
	RegisterSchemes func(*secrets.Registry) error

	regMu      sync.Mutex
	registries map[string]*secrets.Registry
}

type Options struct {
	Logger   *slog.Logger
	Redactor *output.Redactor
	KMSKey   string
	KMSRole  string
}

func New(cfg *config.Config, o Options) (*Project, error) {
	p := &Project{
		Config:   cfg,
		Logger:   o.Logger,
		Redactor: o.Redactor,
		Cache:    hiera.NewFileCache(),
		KMSKey:   o.KMSKey,
		KMSRole:  o.KMSRole,
	}
	if p.Logger == nil {
		p.Logger = slog.New(slog.DiscardHandler)
	}
	if p.Redactor == nil {
		p.Redactor = output.NewRedactor()
	}
	def := cfg.Lookup.Default
	if def == "" {
		def = string(hiera.First)
	}
	p.def = hiera.Spec{Strategy: hiera.Strategy(def)}
	for _, r := range cfg.Lookup.Rules {
		p.rules = append(p.rules, hiera.Rule{
			Match: regexp.MustCompile(r.Match),
			Spec:  hiera.Spec{Strategy: hiera.Strategy(r.Strategy), MergeHashArrays: r.MergeHashArrays, ShallowOverlay: r.ShallowOverlay},
		})
	}
	p.registries = map[string]*secrets.Registry{}
	p.Secrets = secrets.NewRegistry(cfg.Secrets.Default, p.Redactor)
	if err := p.Secrets.Register(kms.Name, func(ctx context.Context) (secrets.Scheme, error) {
		region, role, err := p.kmsPlacement(nil)
		if err != nil {
			return nil, err
		}
		return p.kms(ctx, region, role)
	}); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Project) kmsPlacement(vars map[string]string) (region, role string, err error) {
	c := config.Context{Vars: vars, Lenient: true, Getenv: p.Environ}
	if region, err = config.Expand(p.Config.Secrets.KMS.Region, c); err != nil {
		return "", "", output.AsUsage(fmt.Errorf("secrets.kms.region: %w", err))
	}
	if role, err = config.Expand(p.Config.Secrets.KMS.Role, c); err != nil {
		return "", "", output.AsUsage(fmt.Errorf("secrets.kms.role: %w", err))
	}
	if p.KMSRole != "" {
		role = p.KMSRole
	}
	return region, role, nil
}

// SecretsFor returns the secrets registry for a target, given its
// fields: secrets.kms.region and secrets.kms.role are expanded with them.
// Targets that share a region and role share a registry. Without fields
// it returns the project's default registry.
func (p *Project) SecretsFor(vars map[string]string) (*secrets.Registry, error) {
	if vars == nil {
		return p.Secrets, nil
	}
	region, role, err := p.kmsPlacement(vars)
	if err != nil {
		return nil, err
	}
	key := region + "\x00" + role
	p.regMu.Lock()
	defer p.regMu.Unlock()
	if r := p.registries[key]; r != nil {
		return r, nil
	}
	r := secrets.NewRegistry(p.Config.Secrets.Default, p.Redactor)
	if err := r.Register(kms.Name, func(ctx context.Context) (secrets.Scheme, error) {
		return p.kms(ctx, region, role)
	}); err != nil {
		return nil, err
	}
	if p.RegisterSchemes != nil {
		if err := p.RegisterSchemes(r); err != nil {
			return nil, err
		}
	}
	p.registries[key] = r
	return r, nil
}

func (p *Project) kms(ctx context.Context, region, role string) (secrets.Scheme, error) {
	cfg, err := aws.Load(ctx, region)
	if err != nil {
		return nil, err
	}
	if role != "" {
		cfg = aws.AssumeRole(cfg, role, aws.SessionName("hilo-secrets"), 0)
	}
	key := p.KMSKey
	if key == "" {
		key = p.Config.Secrets.KMS.Key
	}
	return kms.NewFromConfig(cfg, key), nil
}

// Selection is what a command selects: built-in facts and overrides.
type Selection struct {
	Facts      facts.Input
	SecretVars map[string]string
	Overrides  map[string]string
	OverOrder  []string
	Trace      func(hiera.TraceEvent)
	MissingErr bool
}

// Unit is everything resolved for one app in one place.
type Unit struct {
	Facts    *facts.Facts
	Scope    map[string]string
	Engine   *hiera.Engine
	Resolver *subst.Resolver
	Scanner  *subst.Scanner
}

func (p *Project) Resolve(sel Selection) (*Unit, error) {
	f, err := facts.Resolve(p.Config.Facts, sel.Facts, p.Config.Hierarchy)
	if err != nil {
		return nil, output.AsUsage(err)
	}
	scope := f.Map()
	for _, k := range sel.OverOrder {
		scope[k] = sel.Overrides[k]
	}
	for _, n := range facts.PathFacts(p.Config.Hierarchy) {
		if err := facts.Check(n, scope[n]); err != nil {
			return nil, output.AsUsage(err)
		}
	}
	reg, err := p.SecretsFor(sel.SecretVars)
	if err != nil {
		return nil, err
	}
	e, err := hiera.New(hiera.Options{
		DataDir:   p.Config.Path(p.Config.Paths.Data),
		Hierarchy: p.Config.Hierarchy,
		Default:   p.def,
		Rules:     p.rules,
		Scope:     scope,
		Decrypt:   reg.DecryptString,
		Cache:     p.Cache,
		Trace:     sel.Trace,
	})
	if err != nil {
		return nil, err
	}
	lookup := func(ctx context.Context, key string) (any, bool, error) {
		return e.LookupOrdered(ctx, key, e.SpecFor(key))
	}
	r := subst.NewResolver(f.Names(), f.Map(), sel.OverOrder, sel.Overrides, lookup)
	return &Unit{Facts: f, Scope: scope, Engine: e, Resolver: r, Scanner: subst.NewScanner(p.Config.ValuesKey())}, nil
}

type BuildOptions struct {
	File       string
	UserValues map[string]any
	Now        time.Time
	PostRender []chart.PostRenderer
	MissingErr bool
	Render     bool
	Logger     *slog.Logger
}

// Build substitutes the unit's chart and, with Render, renders it.
func (p *Project) Build(ctx context.Context, u *Unit, o BuildOptions) (*chart.Built, chart.Input, error) {
	c := p.Config
	log := o.Logger
	if log == nil {
		log = p.Logger
	}
	src, err := chart.Collect(chart.SourceOptions{
		ChartsDir:    c.Path(c.Paths.Charts),
		Chart:        u.Facts.Value("chart"),
		TemplatesDir: c.Path(c.Paths.Templates),
		Ignore:       c.Chart.Ignore,
		File:         o.File,
	})
	if err != nil {
		return nil, chart.Input{}, err
	}
	in := chart.Input{
		Config:     c,
		Facts:      u.Facts.Map(),
		Resolver:   u.Resolver,
		Scanner:    u.Scanner,
		Sources:    src,
		Namespace:  u.Facts.Value("namespace"),
		UserValues: o.UserValues,
		Now:        o.Now,
		Logger:     log,
		PostRender: o.PostRender,
	}
	b, err := chart.Substitute(ctx, in)
	if err != nil {
		return nil, in, err
	}
	if len(b.Missing) > 0 {
		if o.MissingErr {
			return nil, in, fmt.Errorf("names that resolve to nothing: %v", b.Missing)
		}
		log.Warn("names that resolve to nothing were replaced with empty strings", "names", b.Missing)
	}
	if o.Render {
		if err := b.Render(ctx, in); err != nil {
			return nil, in, err
		}
	}
	return b, in, nil
}
