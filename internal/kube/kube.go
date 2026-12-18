package kube

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// FromKubeconfig returns a getter for a kubeconfig context. Empty values
// use the standard loading rules and the current context.
func FromKubeconfig(kubeconfig, kubeContext, namespace string) genericclioptions.RESTClientGetter {
	f := genericclioptions.NewConfigFlags(true)
	if kubeconfig != "" {
		f.KubeConfig = &kubeconfig
	}
	if kubeContext != "" {
		f.Context = &kubeContext
	}
	if namespace != "" {
		f.Namespace = &namespace
	}
	return f
}

// TokenSource returns a bearer token and when it expires.
type TokenSource func(ctx context.Context) (string, time.Time, error)

// FromToken returns a getter for a cluster reached with bearer tokens that
// are refreshed before they expire. Nothing is written to disk.
func FromToken(server string, ca []byte, namespace string, ts TokenSource) genericclioptions.RESTClientGetter {
	rt := &tokenTransport{source: ts}
	cfg := &rest.Config{
		Host:            server,
		TLSClientConfig: rest.TLSClientConfig{CAData: ca},
		WrapTransport: func(base http.RoundTripper) http.RoundTripper {
			return &tokenRoundTripper{t: rt, base: base}
		},
		QPS:   50,
		Burst: 100,
	}
	return NewGetter(cfg, namespace)
}

type tokenTransport struct {
	source  TokenSource
	mu      sync.Mutex
	token   string
	expires time.Time
}

func (t *tokenTransport) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Until(t.expires) > time.Minute {
		return t.token, nil
	}
	tok, exp, err := t.source(ctx)
	if err != nil {
		return "", err
	}
	t.token, t.expires = tok, exp
	return tok, nil
}

type tokenRoundTripper struct {
	t    *tokenTransport
	base http.RoundTripper
}

func (r *tokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := r.t.get(req.Context())
	if err != nil {
		return nil, fmt.Errorf("cluster token: %w", err)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+tok)
	return r.base.RoundTrip(req)
}

func (r *tokenRoundTripper) WrappedRoundTripper() http.RoundTripper { return r.base }

// Getter adapts a REST config to Helm's client getter interface.
type Getter struct {
	cfg       *rest.Config
	namespace string
	once      sync.Once
	disc      discovery.CachedDiscoveryInterface
	mapper    meta.RESTMapper
	err       error
}

func NewGetter(cfg *rest.Config, namespace string) *Getter {
	return &Getter{cfg: cfg, namespace: namespace}
}

func (g *Getter) ToRESTConfig() (*rest.Config, error) { return rest.CopyConfig(g.cfg), nil }

func (g *Getter) init() {
	g.once.Do(func() {
		dc, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(g.cfg))
		if err != nil {
			g.err = err
			return
		}
		g.disc = memory.NewMemCacheClient(dc)
		dm := restmapper.NewDeferredDiscoveryRESTMapper(g.disc)
		g.mapper = restmapper.NewShortcutExpander(dm, g.disc, nil)
	})
}

func (g *Getter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	g.init()
	return g.disc, g.err
}

func (g *Getter) ToRESTMapper() (meta.RESTMapper, error) {
	g.init()
	return g.mapper, g.err
}

func (g *Getter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	c := clientcmdapi.NewConfig()
	c.Clusters["hilo"] = &clientcmdapi.Cluster{Server: g.cfg.Host, CertificateAuthorityData: g.cfg.CAData}
	c.AuthInfos["hilo"] = &clientcmdapi.AuthInfo{}
	c.Contexts["hilo"] = &clientcmdapi.Context{Cluster: "hilo", AuthInfo: "hilo", Namespace: g.namespace}
	c.CurrentContext = "hilo"
	return &staticClientConfig{base: clientcmd.NewDefaultClientConfig(*c, &clientcmd.ConfigOverrides{}), cfg: g.cfg, ns: g.namespace}
}

type staticClientConfig struct {
	base clientcmd.ClientConfig
	cfg  *rest.Config
	ns   string
}

func (s *staticClientConfig) RawConfig() (clientcmdapi.Config, error) { return s.base.RawConfig() }

func (s *staticClientConfig) ConfigAccess() clientcmd.ConfigAccess { return s.base.ConfigAccess() }

func (s *staticClientConfig) ClientConfig() (*rest.Config, error) { return rest.CopyConfig(s.cfg), nil }

func (s *staticClientConfig) Namespace() (string, bool, error) {
	if s.ns == "" {
		return "default", false, nil
	}
	return s.ns, true, nil
}

// Clientset returns a typed client for the getter's cluster.
func Clientset(g genericclioptions.RESTClientGetter) (kubernetes.Interface, error) {
	cfg, err := g.ToRESTConfig()
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(cfg)
}
