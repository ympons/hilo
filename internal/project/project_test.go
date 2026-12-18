package project

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/facts"
	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/secrets"
)

func newProject(t *testing.T, extra string, files map[string]string) *Project {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Parse([]byte(`apiVersion: hilo/v1
paths: {data: data, charts: charts}
hierarchy: ["env/%{environment}", common]
`+extra), filepath.Join(root, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewDefaults(t *testing.T) {
	p := newProject(t, "secrets: {default: KMS}\nlookup:\n  default: deep\n  rules: [{match: '^plain', strategy: first}]\n", nil)
	if p.Logger == nil || p.Redactor == nil || p.Cache == nil || p.Secrets == nil {
		t.Fatal("defaults")
	}
	if p.Secrets.Default != "KMS" || !p.Secrets.Known("KMS") {
		t.Fatal("KMS is built in")
	}
	if p.def.Strategy != "deep" || len(p.rules) != 1 {
		t.Fatal("lookup rules")
	}
}

func TestSecretsFor(t *testing.T) {
	p := newProject(t, "secrets:\n  kms:\n    region: \"%{region}\"\n    role: \"%{role}\"\n", nil)
	var registered []*secrets.Registry
	p.RegisterSchemes = func(r *secrets.Registry) error {
		registered = append(registered, r)
		return r.Register("PLUGIN", func(context.Context) (secrets.Scheme, error) { return nil, errors.New("unused") })
	}
	def, err := p.SecretsFor(nil)
	if err != nil || def != p.Secrets {
		t.Fatal("nil vars use the default registry")
	}
	east := map[string]string{"region": "us-east-1", "role": "arn:role/a", "name": "one"}
	r1, err := p.SecretsFor(east)
	if err != nil {
		t.Fatal(err)
	}
	r2, _ := p.SecretsFor(map[string]string{"region": "us-east-1", "role": "arn:role/a", "name": "two"})
	r3, _ := p.SecretsFor(map[string]string{"region": "us-west-2", "role": "arn:role/a"})
	r4, _ := p.SecretsFor(map[string]string{"region": "us-east-1", "role": "arn:role/b"})
	if r1 != r2 {
		t.Fatal("targets with the same region and role share a registry")
	}
	if r1 == r3 || r1 == r4 || r3 == r4 || r1 == p.Secrets {
		t.Fatal("distinct placements get distinct registries")
	}
	if len(registered) != 3 {
		t.Fatalf("RegisterSchemes runs once per registry: %d", len(registered))
	}
	for _, r := range []*secrets.Registry{r1, r3, r4} {
		if !r.Known("KMS") || !r.Known("PLUGIN") {
			t.Fatal(r.Names())
		}
	}
	empty, err := p.SecretsFor(map[string]string{})
	if err != nil || empty == p.Secrets {
		t.Fatal("unknown fields expand leniently to the ambient placement")
	}
}

func TestSecretsForErrors(t *testing.T) {
	p := newProject(t, "secrets:\n  kms:\n    role: \"%{env:HILO_TEST_ROLE}\"\n", nil)
	p.Environ = func(k string) (string, bool) { return "", false }
	_, err := p.SecretsFor(map[string]string{})
	if err == nil || output.ExitCode(err) != output.ExitUsage || !strings.Contains(err.Error(), "secrets.kms.role") {
		t.Fatal(err)
	}
	p = newProject(t, "secrets:\n  kms:\n    region: \"%{env:HILO_TEST_REGION}\"\n", nil)
	p.Environ = func(string) (string, bool) { return "", false }
	if _, err := p.SecretsFor(map[string]string{}); err == nil || !strings.Contains(err.Error(), "secrets.kms.region") {
		t.Fatal(err)
	}
	p = newProject(t, "", nil)
	calls := 0
	p.RegisterSchemes = func(*secrets.Registry) error { calls++; return errors.New("plugin down") }
	if _, err := p.SecretsFor(map[string]string{"region": "x"}); err == nil || err.Error() != "plugin down" {
		t.Fatal(err)
	}
	if _, err := p.SecretsFor(map[string]string{"region": "x"}); err == nil || calls != 2 {
		t.Fatal("failed registries are not cached")
	}
}

func TestKMSPlacement(t *testing.T) {
	p := newProject(t, "secrets:\n  kms:\n    region: \"%{region}\"\n    role: \"arn:aws:iam::%{env:ACCOUNT}:role/%{environment}-secrets\"\n", nil)
	p.Environ = func(k string) (string, bool) {
		if k == "ACCOUNT" {
			return "000000000000", true
		}
		return "", false
	}
	region, role, err := p.kmsPlacement(map[string]string{"region": "eu-west-1", "environment": "prod"})
	if err != nil || region != "eu-west-1" || role != "arn:aws:iam::000000000000:role/prod-secrets" {
		t.Fatal(region, role, err)
	}
	region, role, err = p.kmsPlacement(nil)
	if err != nil || region != "" || role != "arn:aws:iam::000000000000:role/-secrets" {
		t.Fatal(region, role, err)
	}
	p.KMSRole = "arn:override"
	if _, role, _ := p.kmsPlacement(map[string]string{"environment": "prod"}); role != "arn:override" {
		t.Fatal("--role wins")
	}
}

type fakeAWS struct {
	mu      sync.Mutex
	assumed []string
	kms     []string
}

func (f *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		cred := regexp.MustCompile(`Credential=([^/]+)/[0-9]+/([^/]+)/kms/`).FindStringSubmatch(r.Header.Get("Authorization"))
		if cred == nil {
			http.Error(w, "unsigned", http.StatusForbidden)
			return
		}
		f.kms = append(f.kms, target+" "+cred[1]+" "+cred[2])
		var in struct{ CiphertextBlob []byte }
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pt, ok := strings.CutPrefix(string(in.CiphertextBlob), "kms:")
		if !ok {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"__type":"InvalidCiphertextException","message":"bad"}`)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		json.NewEncoder(w).Encode(map[string]any{"Plaintext": []byte(pt), "KeyId": "k"})
		return
	}
	form, _ := url.ParseQuery(string(body))
	f.assumed = append(f.assumed, form.Get("RoleArn")+" "+form.Get("RoleSessionName"))
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>AKIAROLE</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken><Expiration>%s</Expiration></Credentials><AssumedRoleUser><Arn>arn:aws:sts::0:assumed-role/r/s</Arn><AssumedRoleId>A:s</AssumedRoleId></AssumedRoleUser></AssumeRoleResult></AssumeRoleResponse>`,
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
}

func fakeEnv(t *testing.T) *fakeAWS {
	t.Helper()
	f := &fakeAWS{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	empty := filepath.Join(t.TempDir(), "empty")
	os.WriteFile(empty, nil, 0o600)
	for k, v := range map[string]string{
		"AWS_ENDPOINT_URL": srv.URL, "AWS_ACCESS_KEY_ID": "AKIABASE", "AWS_SECRET_ACCESS_KEY": "x",
		"AWS_REGION": "us-east-1", "AWS_PROFILE": "", "AWS_CONFIG_FILE": empty, "AWS_SHARED_CREDENTIALS_FILE": empty,
		"AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
	return f
}

func TestPerTargetKMS(t *testing.T) {
	f := fakeEnv(t)
	p := newProject(t, "secrets:\n  default: KMS\n  kms:\n    region: \"%{region}\"\n    role: \"%{role}\"\n", nil)
	ctx := context.Background()
	tok := secrets.Format("KMS", []byte("kms:hunter2"))

	west, err := p.SecretsFor(map[string]string{"region": "us-west-2", "role": ""})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := west.DecryptString(ctx, tok); err != nil || v != "hunter2" {
		t.Fatal(v, err)
	}
	prod, _ := p.SecretsFor(map[string]string{"region": "eu-west-1", "role": "arn:aws:iam::000000000000:role/deploy"})
	if v, err := prod.DecryptString(ctx, "ENC["+base64.StdEncoding.EncodeToString([]byte("kms:other"))+"]"); err != nil || v != "other" {
		t.Fatal(v, err)
	}
	if v, err := p.Secrets.DecryptString(ctx, tok); err != nil || v != "hunter2" {
		t.Fatal(v, err)
	}
	want := []string{
		"TrentService.Decrypt AKIABASE us-west-2",
		"TrentService.Decrypt AKIAROLE eu-west-1",
		"TrentService.Decrypt AKIABASE us-east-1",
	}
	if strings.Join(f.kms, "\n") != strings.Join(want, "\n") {
		t.Fatalf("kms calls:\n%s", strings.Join(f.kms, "\n"))
	}
	if len(f.assumed) != 1 || f.assumed[0] != "arn:aws:iam::000000000000:role/deploy hilo-secrets" {
		t.Fatal(f.assumed)
	}
	if got := p.Redactor.Redact("x hunter2 other"); got != "x [REDACTED] [REDACTED]" {
		t.Fatal(got)
	}
	if _, err := west.DecryptString(ctx, secrets.Format("KMS", []byte("bogus"))); err == nil || !strings.Contains(err.Error(), "InvalidCiphertextException") {
		t.Fatal(err)
	}
}

func TestResolve(t *testing.T) {
	p := newProject(t, "facts: [{name: region, value: \"%{namespace}\", match: '^[a-z]+-(.*)$'}]\n", map[string]string{
		"data/env/stg.yaml": "image: stg\n",
		"data/common.yaml":  "image: common\nport: 80\n",
	})
	u, err := p.Resolve(Selection{
		Facts:     facts.Input{App: "web", Environment: "stg", Namespace: "stg-east"},
		Overrides: map[string]string{"port": "9090", "environment": "prod"},
		OverOrder: []string{"port", "environment"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if u.Facts.Value("region") != "east" || u.Scope["environment"] != "prod" || u.Scope["port"] != "9090" {
		t.Fatalf("scope %v", u.Scope)
	}
	ctx := context.Background()
	e, err := u.Resolver.Resolve(ctx, "image")
	if err != nil || e.Value != "common" {
		t.Fatalf("overrides change the scope used by the hierarchy: %+v %v", e, err)
	}
	e, _ = u.Resolver.Resolve(ctx, "port")
	if e.Value != "9090" {
		t.Fatal(e)
	}
	_, err = p.Resolve(Selection{Facts: facts.Input{App: "web", Environment: "../x"}})
	if err == nil || output.ExitCode(err) != output.ExitUsage {
		t.Fatal(err)
	}
	_, err = p.Resolve(Selection{Facts: facts.Input{App: "web", Environment: "stg"}, Overrides: map[string]string{"environment": "a/b"}, OverOrder: []string{"environment"}})
	if err == nil || output.ExitCode(err) != output.ExitUsage {
		t.Fatal("overrides of hierarchy facts are checked too:", err)
	}
}

func TestResolveUsesTargetSecrets(t *testing.T) {
	p := newProject(t, "secrets: {default: T}\n", map[string]string{"data/common.yaml": "pw: ENC[T,dGFyZ2V0]\n"})
	p.RegisterSchemes = func(r *secrets.Registry) error {
		return r.Register("T", func(context.Context) (secrets.Scheme, error) { return identity{}, nil })
	}
	if err := p.RegisterSchemes(p.Secrets); err != nil {
		t.Fatal(err)
	}
	for _, vars := range []map[string]string{nil, {"region": "r"}} {
		u, err := p.Resolve(Selection{Facts: facts.Input{App: "web", Environment: "stg"}, SecretVars: vars})
		if err != nil {
			t.Fatal(err)
		}
		v, found, err := u.Engine.Lookup(context.Background(), "pw")
		if err != nil || !found || v != "target" {
			t.Fatal(v, found, err)
		}
	}
}

type identity struct{}

func (identity) Name() string                                         { return "T" }
func (identity) Decrypt(_ context.Context, ct []byte) ([]byte, error) { return ct, nil }
func (identity) Encrypt(_ context.Context, pt []byte) ([]byte, error) { return pt, nil }

func TestBuild(t *testing.T) {
	files := map[string]string{
		"data/common.yaml":       "image: nginx\n",
		"charts/web/Chart.yaml":  "version: 1.0.0\n",
		"charts/web/deploy.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: web}\ndata:\n  image: \"%{image}\"\n  other: \"%{missing}\"\n",
	}
	p := newProject(t, "", files)
	u, err := p.Resolve(Selection{Facts: facts.Input{App: "web", Environment: "stg", Namespace: "ns"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b, in, err := p.Build(ctx, u, BuildOptions{Render: true, Now: time.Unix(0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if in.Namespace != "ns" || !strings.Contains(b.Rendered, `image: "nginx"`) || !strings.Contains(b.Rendered, `other: ""`) {
		t.Fatal(b.Rendered)
	}
	if _, _, err := p.Build(ctx, u, BuildOptions{MissingErr: true}); err == nil || !strings.Contains(err.Error(), "[missing]") {
		t.Fatal(err)
	}
	b, _, err = p.Build(ctx, u, BuildOptions{})
	if err != nil || b.Rendered != "" || b.Substituted == "" {
		t.Fatal("without Render only substitution runs", err)
	}
	u2, _ := p.Resolve(Selection{Facts: facts.Input{App: "api", Environment: "stg"}})
	if _, _, err := p.Build(ctx, u2, BuildOptions{}); err == nil || !strings.Contains(err.Error(), `chart "api"`) {
		t.Fatal(err)
	}
}
