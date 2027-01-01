package kms

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/smithy-go"
)

type fakeAPI struct {
	key     string
	failErr error
}

func (f *fakeAPI) Decrypt(_ context.Context, in *awskms.DecryptInput, _ ...func(*awskms.Options)) (*awskms.DecryptOutput, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	pt, ok := bytes.CutPrefix(in.CiphertextBlob, []byte("kms:"))
	if !ok {
		return nil, errors.New("InvalidCiphertextException")
	}
	return &awskms.DecryptOutput{Plaintext: pt}, nil
}

func (f *fakeAPI) Encrypt(_ context.Context, in *awskms.EncryptInput, _ ...func(*awskms.Options)) (*awskms.EncryptOutput, error) {
	if f.failErr != nil {
		return nil, f.failErr
	}
	f.key = sdkaws.ToString(in.KeyId)
	return &awskms.EncryptOutput{CiphertextBlob: append([]byte("kms:"), in.Plaintext...)}, nil
}

func TestScheme(t *testing.T) {
	api := &fakeAPI{}
	s := New(api, "alias/app")
	if s.Name() != "KMS" {
		t.Fatal(s.Name())
	}
	ctx := context.Background()
	ct, err := s.Encrypt(ctx, []byte("pw"))
	if err != nil || string(ct) != "kms:pw" || api.key != "alias/app" {
		t.Fatalf("%q %v %q", ct, err, api.key)
	}
	pt, err := s.Decrypt(ctx, ct)
	if err != nil || string(pt) != "pw" {
		t.Fatalf("%q %v", pt, err)
	}
	if _, err := s.Decrypt(ctx, []byte("other")); err == nil {
		t.Fatal("bad ciphertext accepted")
	}
	if _, err := s.Encrypt(ctx, bytes.Repeat([]byte("x"), 4097)); err == nil || !strings.Contains(err.Error(), "4096") {
		t.Fatal(err)
	}
	if _, err := s.Encrypt(ctx, bytes.Repeat([]byte("x"), 4096)); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptNeedsKey(t *testing.T) {
	_, err := New(&fakeAPI{}, "").Encrypt(context.Background(), []byte("x"))
	if err == nil || !strings.Contains(err.Error(), "no KMS key configured") {
		t.Fatal(err)
	}
	if _, err := New(&fakeAPI{}, "").Decrypt(context.Background(), []byte("kms:x")); err != nil {
		t.Fatal("decrypt needs no key:", err)
	}
}

func TestErrorsPropagate(t *testing.T) {
	boom := errors.New("AccessDeniedException")
	s := New(&fakeAPI{failErr: boom}, "k")
	if _, err := s.Decrypt(context.Background(), []byte("kms:x")); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := s.Encrypt(context.Background(), []byte("x")); !errors.Is(err, boom) {
		t.Fatal(err)
	}
}

func TestNewFromConfig(t *testing.T) {
	s := NewFromConfig(sdkaws.Config{Region: "us-east-1"}, "k")
	if s.key != "k" || s.client == nil {
		t.Fatal("client")
	}
}

func TestSDKWire(t *testing.T) {
	type call struct {
		target, contentType, auth string
		body                      map[string]any
	}
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("request body: %v", err)
		}
		c := call{r.Header.Get("X-Amz-Target"), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), body}
		calls = append(calls, c)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		blob := func(k string) []byte {
			s, _ := body[k].(string)
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				t.Errorf("%s is not base64: %v", k, err)
			}
			return b
		}
		switch c.target {
		case "TrentService.Encrypt":
			out := append([]byte("ct:"), blob("Plaintext")...)
			_ = json.NewEncoder(w).Encode(map[string]string{"CiphertextBlob": base64.StdEncoding.EncodeToString(out), "KeyId": body["KeyId"].(string)})
		case "TrentService.Decrypt":
			ct := blob("CiphertextBlob")
			pt, ok := bytes.CutPrefix(ct, []byte("ct:"))
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"__type":"AccessDeniedException","message":"not authorized to perform: kms:Decrypt"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"Plaintext": base64.StdEncoding.EncodeToString(pt)})
		default:
			t.Errorf("unexpected target %q", c.target)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cfg := sdkaws.Config{
		Region:       "us-east-1",
		BaseEndpoint: sdkaws.String(srv.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("AKIATEST", "secret", ""),
		Retryer:      func() sdkaws.Retryer { return sdkaws.NopRetryer{} },
	}
	s := NewFromConfig(cfg, "alias/app")
	ctx := context.Background()

	all := make([]byte, 0, 4096)
	for len(all) < cap(all) {
		all = append(all, byte(len(all)))
	}
	for _, pt := range [][]byte{[]byte("pw"), all} {
		ct, err := s.Encrypt(ctx, pt)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ct, append([]byte("ct:"), pt...)) {
			t.Fatalf("ciphertext of %d bytes did not round-trip", len(pt))
		}
		got, err := s.Decrypt(ctx, ct)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, pt) {
			t.Fatalf("plaintext of %d bytes did not round-trip", len(pt))
		}
	}

	_, err := s.Decrypt(ctx, []byte("other"))
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "AccessDeniedException" || !strings.Contains(apiErr.ErrorMessage(), "kms:Decrypt") {
		t.Fatalf("modeled error: %v", err)
	}

	if len(calls) != 5 {
		t.Fatalf("calls: %d", len(calls))
	}
	for _, c := range calls {
		if c.contentType != "application/x-amz-json-1.1" {
			t.Errorf("content type %q", c.contentType)
		}
		if !strings.Contains(c.auth, "AWS4-HMAC-SHA256 Credential=AKIATEST/") || !strings.Contains(c.auth, "/us-east-1/kms/aws4_request") {
			t.Errorf("authorization %q", c.auth)
		}
	}
	if calls[0].body["KeyId"] != "alias/app" {
		t.Errorf("key: %v", calls[0].body["KeyId"])
	}
}
