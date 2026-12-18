package kms

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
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
