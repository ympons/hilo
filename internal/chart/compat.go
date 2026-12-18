package chart

import (
	ci "helm.sh/helm/v4/pkg/chart"
)

// Helm 4 exposes .Chart to templates as a map whose nested maps keep their
// Go types (map[string]string). Sprig's dict functions reject those, which
// breaks templates written for Helm 3 that walk the template context. hilo
// converts them to map[string]interface{}.
func init() {
	base := ci.NewAccessor
	ci.NewAccessor = func(c ci.Charter) (ci.Accessor, error) {
		a, err := base(c)
		if err != nil {
			return a, err
		}
		return dictAccessor{a}, nil
	}
}

type dictAccessor struct{ ci.Accessor }

func (d dictAccessor) MetadataAsMap() map[string]any {
	m := d.Accessor.MetadataAsMap()
	for k, v := range m {
		if s, ok := v.(map[string]string); ok {
			out := make(map[string]any, len(s))
			for sk, sv := range s {
				out[sk] = sv
			}
			m[k] = out
		}
	}
	return m
}
