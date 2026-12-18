// Package harness builds the hilo binaries and provides the testscript
// setup and commands shared by the e2e and integration suites.
package harness

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rogpeppe/go-internal/testscript"
)

var plugins = map[string]string{
	"test-secrets": "testsecrets",
	"test-hook":    "testhook",
	"greet":        "testcmd",
}

// Harness holds the built binaries.
type Harness struct {
	Bin      string
	Plugins  string
	Fixtures string
}

// Build compiles hilo and the test plugins into dir.
func Build(dir string) (*Harness, error) {
	root, err := moduleRoot()
	if err != nil {
		return nil, err
	}
	h := &Harness{
		Bin:      filepath.Join(dir, "bin"),
		Plugins:  filepath.Join(dir, "plugins"),
		Fixtures: filepath.Join(root, "test", "fixtures"),
	}
	builds := map[string]string{filepath.Join(h.Bin, "hilo"): "./cmd/hilo"}
	for _, bin := range plugins {
		builds[filepath.Join(h.Plugins, bin)] = "./test/plugins/" + bin
	}
	for out, pkg := range builds {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Dir = root
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("build %s: %w", pkg, err)
		}
	}
	return h, nil
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", err
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == os.DevNull {
		return "", errors.New("not inside the hilo module")
	}
	return filepath.Dir(mod), nil
}

// Setup prepares a hermetic environment for one script.
func (h *Harness) Setup(env *testscript.Env) error {
	env.Setenv("PATH", h.Bin+string(os.PathListSeparator)+env.Getenv("PATH"))
	env.Setenv("HOME", filepath.Join(env.WorkDir, "home"))
	env.Setenv("XDG_CONFIG_HOME", filepath.Join(env.WorkDir, "home", ".config"))
	env.Setenv("XDG_DATA_HOME", filepath.Join(env.WorkDir, "home", ".local", "share"))
	env.Setenv("NO_COLOR", "1")
	env.Setenv("HILO_LOG_FORMAT", "text")
	env.Setenv("SOURCE_DATE_EPOCH", "1700000000")
	env.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	env.Setenv("FIXTURES", h.Fixtures)
	env.Setenv("PLUGINS", h.Plugins)
	return os.MkdirAll(filepath.Join(env.WorkDir, "home"), 0o755)
}

// Commands returns the custom script commands.
func (h *Harness) Commands() map[string]func(ts *testscript.TestScript, neg bool, args []string) {
	return map[string]func(ts *testscript.TestScript, neg bool, args []string){
		"fixture":  h.cmdFixture,
		"fakeaws":  cmdFakeAWS,
		"mktgz":    cmdMktgz,
		"sha256":   cmdSHA256,
		"tokenfor": cmdTokenFor,
		"exits":    cmdExits,
		"envsubst": cmdEnvsubst,
		"sleep":    cmdSleep,
		"httpstub": cmdHTTPStub,
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(out, b, info.Mode().Perm())
	})
}

// fixture NAME [DIR] copies test/fixtures/NAME to DIR (default NAME) and
// puts the test plugin binaries where its manifests expect them.
func (h *Harness) cmdFixture(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 1 || len(args) > 2 {
		ts.Fatalf("usage: fixture NAME [DIR]")
	}
	dst := args[0]
	if len(args) == 2 {
		dst = args[1]
	}
	dst = ts.MkAbs(dst)
	ts.Check(copyTree(filepath.Join(h.Fixtures, args[0]), dst))
	for name, bin := range plugins {
		dir := filepath.Join(dst, "plugins", name)
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(h.Plugins, bin))
		ts.Check(err)
		ts.Check(os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
		ts.Check(os.WriteFile(filepath.Join(dir, "bin", bin), b, 0o755))
	}
}

// mktgz OUT DIR writes a gzipped tarball of DIR's contents to OUT.
func cmdMktgz(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 2 {
		ts.Fatalf("usage: mktgz OUT DIR")
	}
	out, err := os.Create(ts.MkAbs(args[0]))
	ts.Check(err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	src := ts.MkAbs(args[1])
	ts.Check(filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == src {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if d.IsDir() {
			h.Name += "/"
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			_, err = tw.Write(b)
			return err
		}
		return nil
	}))
	ts.Check(tw.Close())
	ts.Check(gz.Close())
}

// sha256 VAR FILE sets VAR to the hex sha256 of FILE.
func cmdSHA256(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 2 {
		ts.Fatalf("usage: sha256 VAR FILE")
	}
	b, err := os.ReadFile(ts.MkAbs(args[1]))
	ts.Check(err)
	sum := sha256.Sum256(b)
	ts.Setenv(args[0], hex.EncodeToString(sum[:]))
}

// tokenfor VAR SCHEME CIPHERTEXT sets VAR to ENC[SCHEME,base64(CIPHERTEXT)].
func cmdTokenFor(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 3 {
		ts.Fatalf("usage: tokenfor VAR SCHEME CIPHERTEXT")
	}
	ts.Setenv(args[0], "ENC["+args[1]+","+base64.StdEncoding.EncodeToString([]byte(args[2]))+"]")
}

// fakeaws starts a fake STS, EKS and KMS endpoint for this script and
// points the AWS SDK at it. Requests are logged to $WORK/aws.log.
func cmdFakeAWS(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 0 {
		ts.Fatalf("usage: fakeaws")
	}
	logFile := filepath.Join(ts.Getenv("WORK"), "aws.log")
	var mu sync.Mutex
	record := func(format string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, format+"\n", a...)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		auth := r.Header.Get("Authorization")
		keyID := ""
		if i := strings.Index(auth, "Credential="); i >= 0 {
			keyID, _, _ = strings.Cut(auth[i+len("Credential="):], "/")
		}
		switch {
		case strings.HasPrefix(r.Header.Get("X-Amz-Target"), "TrentService."):
			op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
			var in map[string]string
			json.Unmarshal(body, &in)
			record("kms %s key=%s creds=%s", op, in["KeyId"], keyID)
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			switch op {
			case "Encrypt":
				pt, _ := base64.StdEncoding.DecodeString(in["Plaintext"])
				ct := "fakekms|" + in["KeyId"] + "|" + string(pt)
				json.NewEncoder(w).Encode(map[string]string{"CiphertextBlob": base64.StdEncoding.EncodeToString([]byte(ct)), "KeyId": in["KeyId"]})
			case "Decrypt":
				ct, _ := base64.StdEncoding.DecodeString(in["CiphertextBlob"])
				parts := strings.SplitN(string(ct), "|", 3)
				if len(parts) != 3 || parts[0] != "fakekms" {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"InvalidCiphertextException","message":"not a fake ciphertext"}`)
					return
				}
				json.NewEncoder(w).Encode(map[string]string{"Plaintext": base64.StdEncoding.EncodeToString([]byte(parts[2])), "KeyId": parts[1]})
			default:
				w.WriteHeader(400)
			}
		case r.Method == http.MethodPost && strings.Contains(string(body), "Action=AssumeRole"):
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			r.ParseForm()
			record("sts AssumeRole role=%s session=%s creds=%s", r.Form.Get("RoleArn"), r.Form.Get("RoleSessionName"), keyID)
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprint(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>ASIAASSUMED</AccessKeyId><SecretAccessKey>assumed-secret</SecretAccessKey><SessionToken>assumed-token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials><AssumedRoleUser><Arn>arn:aws:sts::000000000000:assumed-role/deploy/x</Arn><AssumedRoleId>AROA:x</AssumedRoleId></AssumedRoleUser></AssumeRoleResult><ResponseMetadata><RequestId>1</RequestId></ResponseMetadata></AssumeRoleResponse>`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/clusters/"):
			name := strings.TrimPrefix(r.URL.Path, "/clusters/")
			record("eks DescribeCluster name=%s creds=%s", name, keyID)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"cluster": map[string]any{
				"name":                 name,
				"endpoint":             "https://" + name + ".k8s.example.com",
				"certificateAuthority": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte("FAKE CA FOR " + name))},
			}})
		default:
			record("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	ts.Defer(srv.Close)
	ts.Setenv("AWS_ENDPOINT_URL", srv.URL)
	ts.Setenv("AWS_ACCESS_KEY_ID", "AKIABASE")
	ts.Setenv("AWS_SECRET_ACCESS_KEY", "base-secret")
	ts.Setenv("AWS_REGION", "us-east-1")
}

// exits CODE PROG [ARGS...] runs PROG and checks its exit code.
func cmdExits(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) < 2 {
		ts.Fatalf("usage: exits CODE PROG [ARGS...]")
	}
	want, err := strconv.Atoi(args[0])
	ts.Check(err)
	err = ts.Exec(args[1], args[2:]...)
	got := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			ts.Fatalf("%v", err)
		}
		got = ee.ExitCode()
	}
	if got != want {
		ts.Fatalf("exit code %d, want %d", got, want)
	}
}

// envsubst IN OUT copies IN to OUT, expanding $VAR and ${VAR}.
func cmdEnvsubst(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 2 {
		ts.Fatalf("usage: envsubst IN OUT")
	}
	b, err := os.ReadFile(ts.MkAbs(args[0]))
	ts.Check(err)
	ts.Check(os.WriteFile(ts.MkAbs(args[1]), []byte(os.Expand(string(b), ts.Getenv)), 0o644))
}

// sleep DURATION pauses the script.
func cmdSleep(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 1 {
		ts.Fatalf("usage: sleep DURATION")
	}
	d, err := time.ParseDuration(args[0])
	ts.Check(err)
	time.Sleep(d)
}

// httpstub VAR STATUS starts a server that answers every request with
// STATUS and sets VAR to its URL.
func cmdHTTPStub(ts *testscript.TestScript, neg bool, args []string) {
	if neg || len(args) != 2 {
		ts.Fatalf("usage: httpstub VAR STATUS")
	}
	status, err := strconv.Atoi(args[1])
	ts.Check(err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	ts.Defer(srv.Close)
	ts.Setenv(args[0], srv.URL)
}
