package kms

import (
	"context"
	"errors"
	"fmt"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	awskms "github.com/aws/aws-sdk-go-v2/service/kms"
)

const Name = "KMS"

type API interface {
	Decrypt(ctx context.Context, in *awskms.DecryptInput, opts ...func(*awskms.Options)) (*awskms.DecryptOutput, error)
	Encrypt(ctx context.Context, in *awskms.EncryptInput, opts ...func(*awskms.Options)) (*awskms.EncryptOutput, error)
}

type Scheme struct {
	client API
	key    string
}

func New(client API, key string) *Scheme { return &Scheme{client: client, key: key} }

func NewFromConfig(cfg sdkaws.Config, key string) *Scheme {
	return New(awskms.NewFromConfig(cfg), key)
}

func (s *Scheme) Name() string { return Name }

func (s *Scheme) Decrypt(ctx context.Context, ciphertext []byte) ([]byte, error) {
	out, err := s.client.Decrypt(ctx, &awskms.DecryptInput{CiphertextBlob: ciphertext})
	if err != nil {
		return nil, err
	}
	return out.Plaintext, nil
}

func (s *Scheme) Encrypt(ctx context.Context, plaintext []byte) ([]byte, error) {
	if s.key == "" {
		return nil, errors.New("no KMS key configured (set secrets.kms.key or pass --key)")
	}
	if len(plaintext) > 4096 {
		return nil, fmt.Errorf("plaintext is %d bytes; KMS encrypts at most 4096", len(plaintext))
	}
	out, err := s.client.Encrypt(ctx, &awskms.EncryptInput{KeyId: sdkaws.String(s.key), Plaintext: plaintext})
	if err != nil {
		return nil, err
	}
	return out.CiphertextBlob, nil
}
