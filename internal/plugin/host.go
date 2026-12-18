package plugin

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/ympons/hilo/internal/chart"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/secrets"
	"github.com/ympons/hilo/pkg/pluginsdk"
)

// Host runs a project's plugins for one hilo invocation.
type Host struct {
	Plugins  []*Plugin
	Env      Env
	Logger   *slog.Logger
	Redactor *output.Redactor

	mu       sync.Mutex
	sessions map[string]*sessionEntry
	started  []*Session
}

type sessionEntry struct {
	once sync.Once
	s    *Session
	err  error
}

// Command returns the command plugin called name.
func (h *Host) Command(name string) *Plugin {
	for _, p := range h.Plugins {
		if p.Manifest.Kind == pluginsdk.KindCommand && p.Decl.Name == name {
			return p
		}
	}
	return nil
}

// RegisterSchemes adds the schemes of every secrets plugin to reg. Each
// plugin is started on first use.
func (h *Host) RegisterSchemes(reg *secrets.Registry) error {
	for _, p := range h.Plugins {
		if p.Manifest.Kind != pluginsdk.KindSecrets {
			continue
		}
		for _, scheme := range p.Manifest.Schemes {
			err := reg.Register(scheme, func(ctx context.Context) (secrets.Scheme, error) {
				s, err := h.session(ctx, p)
				if err != nil {
					return nil, err
				}
				return SchemeFor{Session: s, Scheme: scheme}, nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *Host) session(ctx context.Context, p *Plugin) (*Session, error) {
	h.mu.Lock()
	if h.sessions == nil {
		h.sessions = map[string]*sessionEntry{}
	}
	e := h.sessions[p.Decl.Name]
	if e == nil {
		e = &sessionEntry{}
		h.sessions[p.Decl.Name] = e
	}
	h.mu.Unlock()
	e.once.Do(func() {
		e.s, e.err = p.Start(ctx, h.Env, h.Logger, h.Redactor)
		if e.err == nil {
			h.mu.Lock()
			h.started = append(h.started, e.s)
			h.mu.Unlock()
		}
	})
	return e.s, e.err
}

// Close ends every secrets session.
func (h *Host) Close() error {
	h.mu.Lock()
	started := h.started
	h.started = nil
	h.mu.Unlock()
	var errs []error
	for _, s := range started {
		errs = append(errs, s.Close())
	}
	return errors.Join(errs...)
}

// Hooks returns the hook plugins for event, in declaration order.
func (h *Host) Hooks(event string) []*Plugin {
	var out []*Plugin
	for _, p := range h.Plugins {
		if p.Has(event) {
			out = append(out, p)
		}
	}
	return out
}

// PostRenderers returns post-render hooks with target as HILO_TARGET.
func (h *Host) PostRenderers(target []byte, log *slog.Logger) []chart.PostRenderer {
	var out []chart.PostRenderer
	for _, p := range h.Hooks(pluginsdk.EventPostRender) {
		env := h.Env
		env.Target = target
		out = append(out, func(ctx context.Context, manifests []byte) ([]byte, error) {
			l := log
			if l == nil {
				l = h.Logger
			}
			return p.Hook(ctx, env, pluginsdk.EventPostRender, manifests, l, h.Redactor)
		})
	}
	return out
}
