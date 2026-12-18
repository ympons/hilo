package aws

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
)

type fakeAWS struct {
	mu       sync.Mutex
	requests []string
	assumes  int
	server   *httptest.Server
}

func newFakeAWS(t *testing.T) *fakeAWS {
	t.Helper()
	f := &fakeAWS{}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"AWS_ENDPOINT_URL":            f.server.URL,
		"AWS_ACCESS_KEY_ID":           "AKIABASE",
		"AWS_SECRET_ACCESS_KEY":       "base-secret",
		"AWS_SESSION_TOKEN":           "",
		"AWS_REGION":                  "us-east-1",
		"AWS_DEFAULT_REGION":          "",
		"AWS_PROFILE":                 "",
		"AWS_CONFIG_FILE":             empty,
		"AWS_SHARED_CREDENTIALS_FILE": empty,
		"AWS_EC2_METADATA_DISABLED":   "true",
	} {
		t.Setenv(k, v)
	}
	return f
}

func (f *fakeAWS) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := r.Header.Get("Authorization")
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+" "+auth)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/":
		form, _ := url.ParseQuery(string(body))
		if form.Get("Action") != "AssumeRole" {
			http.Error(w, "unexpected action", http.StatusBadRequest)
			return
		}
		f.assumes++
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
<AssumeRoleResult><Credentials><AccessKeyId>AKIAROLE</AccessKeyId><SecretAccessKey>role-secret</SecretAccessKey><SessionToken>role-token</SessionToken><Expiration>%s</Expiration></Credentials>
<AssumedRoleUser><Arn>arn:aws:sts::000000000000:assumed-role/deploy/%s</Arn><AssumedRoleId>AROA:%s</AssumedRoleId></AssumedRoleUser></AssumeRoleResult>
<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></AssumeRoleResponse>`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339), form.Get("RoleSessionName"), form.Get("RoleSessionName"))
	case r.Method == http.MethodGet && r.URL.Path == "/clusters/good":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"cluster":{"name":"good","endpoint":"https://k8s.example","certificateAuthority":{"data":"%s"}}}`, base64.StdEncoding.EncodeToString([]byte("CA PEM")))
	case r.Method == http.MethodGet && r.URL.Path == "/clusters/noendpoint":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"cluster":{"name":"noendpoint"}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/clusters/badca":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"cluster":{"name":"badca","endpoint":"https://x","certificateAuthority":{"data":"%%%"}}}`)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-ErrorType", "ResourceNotFoundException")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"No cluster found"}`)
	}
}

func TestSessionName(t *testing.T) {
	tests := map[string]string{
		"hilo-secrets":       "hilo-secrets",
		"user name/with:bad": "user-name-with-bad",
		"a":                  "hilo",
		"":                   "hilo",
		"ok+=,.@-_":          "ok+=,.@-_",
		"émoji":              "-moji",
	}
	for in, want := range tests {
		if got := SessionName(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	if got := SessionName(strings.Repeat("x", 100)); len(got) != 64 {
		t.Fatalf("length %d", len(got))
	}
}

func TestLoadRegion(t *testing.T) {
	newFakeAWS(t)
	cfg, err := Load(context.Background(), "")
	if err != nil || cfg.Region != "us-east-1" {
		t.Fatalf("ambient: %q %v", cfg.Region, err)
	}
	cfg, err = Load(context.Background(), "eu-west-1")
	if err != nil || cfg.Region != "eu-west-1" {
		t.Fatalf("override: %q %v", cfg.Region, err)
	}
}

func TestCredentialProcess(t *testing.T) {
	newFakeAWS(t)
	ctx := context.Background()
	cfg, err := Load(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	pc, err := CredentialProcess(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Version != 1 || pc.AccessKeyID != "AKIABASE" || pc.SecretAccessKey != "base-secret" || pc.Expiration != "" {
		t.Fatalf("%+v", pc)
	}
	if _, err := CredentialProcess(ctx, sdkaws.Config{}); err == nil {
		t.Fatal("no credentials accepted")
	}
}

func TestAssumeRole(t *testing.T) {
	f := newFakeAWS(t)
	ctx := context.Background()
	base, err := Load(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := AssumeRole(base, "arn:aws:iam::000000000000:role/deploy", "ci job #1", 30*time.Minute)
	pc, err := CredentialProcess(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pc.AccessKeyID != "AKIAROLE" || pc.SessionToken != "role-token" || pc.Expiration == "" {
		t.Fatalf("%+v", pc)
	}
	if _, err := time.Parse(time.RFC3339, pc.Expiration); err != nil {
		t.Fatal(err)
	}
	if _, err := CredentialProcess(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if f.assumes != 1 {
		t.Fatalf("credentials must be cached: %d AssumeRole calls", f.assumes)
	}
	if !strings.Contains(f.requests[0], "AKIABASE") {
		t.Fatalf("AssumeRole must be signed with the base credentials: %s", f.requests[0])
	}
	if base.Credentials == cfg.Credentials {
		t.Fatal("base config must not change")
	}
}

func TestEKSToken(t *testing.T) {
	newFakeAWS(t)
	cfg, err := Load(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	tok, exp, err := EKSToken(context.Background(), cfg, "acme-prod")
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := strings.CutPrefix(tok, "k8s-aws-v1.")
	if !ok {
		t.Fatalf("prefix: %s", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("Action") != "GetCallerIdentity" || q.Get("X-Amz-Expires") != "60" || !strings.Contains(q.Get("X-Amz-SignedHeaders"), "x-k8s-aws-id") || !strings.HasPrefix(q.Get("X-Amz-Credential"), "AKIABASE/") {
		t.Fatalf("presigned URL %s", u)
	}
	if d := exp.Sub(before); d < 13*time.Minute || d > 15*time.Minute {
		t.Fatalf("expiry in %v", d)
	}
}

func TestDescribeCluster(t *testing.T) {
	newFakeAWS(t)
	ctx := context.Background()
	cfg, err := Load(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := DescribeCluster(ctx, cfg, "good")
	if err != nil || c.Endpoint != "https://k8s.example" || string(c.CA) != "CA PEM" {
		t.Fatalf("%+v %v", c, err)
	}
	for name, want := range map[string]string{
		"noendpoint": "no endpoint",
		"badca":      "certificate authority",
		"missing":    "describe EKS cluster missing",
	} {
		if _, err := DescribeCluster(ctx, cfg, name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v want %q", name, err, want)
		}
	}
}
