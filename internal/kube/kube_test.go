package kube

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type apiServer struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
}

func (s *apiServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auths...)
}

var apiPaths = map[string]string{
	"/api":  `{"kind":"APIVersions","versions":["v1"]}`,
	"/apis": `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}]}`,
	"/api/v1": `{"kind":"APIResourceList","groupVersion":"v1","resources":[
		{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","list"],"shortNames":["cm"]}]}`,
	"/apis/apps/v1": `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"apps/v1","resources":[
		{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get","list"],"shortNames":["deploy"]}]}`,
	"/api/v1/namespaces/team/configmaps": `{"kind":"ConfigMapList","apiVersion":"v1","metadata":{},"items":[{"metadata":{"name":"settings","namespace":"team"}}]}`,
}

func newAPIServer(t *testing.T, tls bool) *apiServer {
	t.Helper()
	s := &apiServer{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		s.mu.Unlock()
		body, ok := apiPaths[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	})
	if tls {
		s.Server = httptest.NewUnstartedServer(h)
		s.Config.ErrorLog = log.New(io.Discard, "", 0)
		s.StartTLS()
	} else {
		s.Server = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

type tokens struct {
	calls atomic.Int32
	ttl   time.Duration
	err   error
}

func (k *tokens) source(context.Context) (string, time.Time, error) {
	n := k.calls.Add(1)
	if k.err != nil {
		return "", time.Time{}, k.err
	}
	return fmt.Sprintf("tok-%d", n), time.Now().Add(k.ttl), nil
}

func list(ctx context.Context, t *testing.T, getter *Getter) error {
	t.Helper()
	cs, err := Clientset(getter)
	if err != nil {
		t.Fatal(err)
	}
	l, err := cs.CoreV1().ConfigMaps("team").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	if len(l.Items) != 1 || l.Items[0].Name != "settings" {
		t.Fatalf("configmaps = %+v", l.Items)
	}
	return nil
}

func TestFromTokenCachesUntilNearExpiry(t *testing.T) {
	srv := newAPIServer(t, false)
	k := &tokens{ttl: 10 * time.Minute}
	g := FromToken(srv.URL, nil, "team", k.source).(*Getter)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := list(context.Background(), t, g); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := k.calls.Load(); n != 1 {
		t.Fatalf("token source called %d times, want 1", n)
	}
	for _, a := range srv.seen() {
		if a != "Bearer tok-1" {
			t.Fatalf("Authorization = %q", a)
		}
	}
}

func TestFromTokenRefreshesNearExpiry(t *testing.T) {
	srv := newAPIServer(t, false)
	k := &tokens{ttl: 30 * time.Second}
	g := FromToken(srv.URL, nil, "team", k.source).(*Getter)
	for range 3 {
		if err := list(context.Background(), t, g); err != nil {
			t.Fatal(err)
		}
	}
	got := srv.seen()
	want := []string{"Bearer tok-1", "Bearer tok-2", "Bearer tok-3"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Authorization headers = %v, want %v", got, want)
	}
}

func TestFromTokenSourceError(t *testing.T) {
	srv := newAPIServer(t, false)
	k := &tokens{err: errors.New("sts said no")}
	g := FromToken(srv.URL, nil, "team", k.source).(*Getter)
	err := list(context.Background(), t, g)
	if err == nil || !strings.Contains(err.Error(), "cluster token: sts said no") {
		t.Fatalf("err = %v", err)
	}
	if len(srv.seen()) != 0 {
		t.Fatal("request sent without a token")
	}
	if err := list(context.Background(), t, g); err == nil || k.calls.Load() != 2 {
		t.Fatalf("a failed token must not be cached: calls %d err %v", k.calls.Load(), err)
	}
}

func TestFromTokenTrustsOnlyTheGivenCA(t *testing.T) {
	srv := newAPIServer(t, true)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	k := &tokens{ttl: time.Hour}
	if err := list(context.Background(), t, FromToken(srv.URL, ca, "team", k.source).(*Getter)); err != nil {
		t.Fatal(err)
	}
	if err := list(context.Background(), t, FromToken(srv.URL, nil, "team", k.source).(*Getter)); err == nil {
		t.Fatal("an unknown CA must be rejected")
	}
}

func TestGetterDiscoveryAndMapper(t *testing.T) {
	srv := newAPIServer(t, false)
	k := &tokens{ttl: time.Hour}
	g := FromToken(srv.URL, nil, "team", k.source).(*Getter)
	mapper, err := g.ToRESTMapper()
	if err != nil {
		t.Fatal(err)
	}
	m, err := mapper.RESTMapping(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Resource.Resource != "deployments" {
		t.Fatalf("mapping = %+v", m.Resource)
	}
	gvr, err := mapper.ResourceFor(schema.GroupVersionResource{Resource: "cm"})
	if err != nil || gvr.Resource != "configmaps" {
		t.Fatalf("short name: %v %v", gvr, err)
	}
	d1, err := g.ToDiscoveryClient()
	if err != nil {
		t.Fatal(err)
	}
	d2, _ := g.ToDiscoveryClient()
	if d1 != d2 {
		t.Fatal("discovery client is not shared")
	}
	for _, a := range srv.seen() {
		if a != "Bearer tok-1" {
			t.Fatalf("discovery Authorization = %q", a)
		}
	}
}

func TestGetterReturnsCopies(t *testing.T) {
	k := &tokens{ttl: time.Hour}
	g := FromToken("https://cluster.example.test", []byte("ca"), "team", k.source)
	c1, err := g.ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	c1.Host = "https://changed.example.test"
	c1.QPS = 1
	c2, _ := g.ToRESTConfig()
	if c2.Host != "https://cluster.example.test" || string(c2.CAData) != "ca" {
		t.Fatalf("config was shared: %s %q", c2.Host, c2.CAData)
	}
	if c2.WrapTransport == nil || c2.QPS != 50 || c2.Burst != 100 {
		t.Fatalf("config lost settings: %+v", c2)
	}
	loader := g.ToRawKubeConfigLoader()
	c3, err := loader.ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	c3.Host = "x"
	if c4, _ := loader.ClientConfig(); c4.Host != "https://cluster.example.test" || c4.WrapTransport == nil {
		t.Fatalf("loader config = %+v", c4)
	}
	if ns, explicit, err := loader.Namespace(); ns != "team" || !explicit || err != nil {
		t.Fatalf("Namespace = %q %v %v", ns, explicit, err)
	}
	raw, err := loader.RawConfig()
	if err != nil {
		t.Fatal(err)
	}
	if raw.CurrentContext != "hilo" || raw.Clusters["hilo"].Server != "https://cluster.example.test" || raw.Contexts["hilo"].Namespace != "team" {
		t.Fatalf("raw config = %+v", raw)
	}
	for _, a := range raw.AuthInfos {
		if a.Token != "" || a.TokenFile != "" || a.Exec != nil {
			t.Fatalf("raw config carries credentials: %+v", a)
		}
	}
	if ns, explicit, _ := FromToken("https://x", nil, "", k.source).ToRawKubeConfigLoader().Namespace(); ns != "default" || explicit {
		t.Fatalf("default namespace = %q %v", ns, explicit)
	}
	if k.calls.Load() != 0 {
		t.Fatal("building configs must not fetch tokens")
	}
}

const kubeconfig = `apiVersion: v1
kind: Config
current-context: a
clusters:
- name: a
  cluster: {server: "https://a.example.test"}
- name: b
  cluster: {server: "https://b.example.test"}
users:
- name: u
  user: {token: secret}
contexts:
- name: a
  context: {cluster: a, user: u, namespace: team-a}
- name: b
  context: {cluster: b, user: u}
`

func TestFromKubeconfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(kubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing"))
	for _, c := range []struct {
		context, namespace, host, wantNS string
	}{
		{"", "", "https://a.example.test", "team-a"},
		{"b", "", "https://b.example.test", "default"},
		{"b", "apps", "https://b.example.test", "apps"},
		{"a", "apps", "https://a.example.test", "apps"},
	} {
		g := FromKubeconfig(path, c.context, c.namespace)
		cfg, err := g.ToRESTConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Host != c.host || cfg.BearerToken != "secret" {
			t.Errorf("%+v: host %s token %q", c, cfg.Host, cfg.BearerToken)
		}
		if ns, _, err := g.ToRawKubeConfigLoader().Namespace(); err != nil || ns != c.wantNS {
			t.Errorf("%+v: namespace %q %v", c, ns, err)
		}
	}
	if _, err := FromKubeconfig(path, "nope", "").ToRESTConfig(); err == nil {
		t.Fatal("unknown context: want error")
	}
}
