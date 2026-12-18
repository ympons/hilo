package config

import "time"

// Effective release options after applying defaults.
type ReleaseOptions struct {
	Name              string
	Wait              string
	RollbackOnFailure bool
	CleanupOnFail     bool
	Timeout           time.Duration
	HistoryMax        int
	CreateNamespace   bool
	Apply             string
}

func (c *Config) ReleaseOptions() ReleaseOptions {
	r := c.Release
	o := ReleaseOptions{
		Name:              or(r.Name, "%{app}"),
		Wait:              or(r.Wait, "watcher"),
		RollbackOnFailure: boolOr(r.RollbackOnFailure, true),
		CleanupOnFail:     boolOr(r.CleanupOnFail, true),
		Timeout:           10 * time.Minute,
		HistoryMax:        10,
		CreateNamespace:   boolOr(r.CreateNamespace, false),
		Apply:             or(r.Apply, "auto"),
	}
	if r.Timeout.Duration > 0 {
		o.Timeout = r.Timeout.Duration
	}
	if r.HistoryMax != nil {
		o.HistoryMax = *r.HistoryMax
	}
	return o
}

func (c *Config) ChartFiles() (output, shared string) {
	return or(c.Chart.OutputFile, "hilo-output.yaml"), or(c.Chart.SharedFile, "hilo-shared.yaml")
}

func (c *Config) ValuesKey() string { return or(c.Render.ValuesKey, "values") }

func (c *Config) TargetsKey() string { return or(c.Targets.Key, "targets") }

func (c *Config) ClusterDomain() string { return or(c.Lint.FQDN.ClusterDomain, "cluster.local") }

func (c *Config) LintRules() []string {
	if len(c.Lint.Rules) > 0 {
		return c.Lint.Rules
	}
	return []string{"yaml"}
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}
