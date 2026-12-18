package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	tokenPrefix     = "k8s-aws-v1."
	clusterIDHeader = "x-k8s-aws-id"
	tokenLifetime   = 14 * time.Minute
)

// Load returns the SDK configuration from the default chain, with region
// overriding the ambient region when set.
func Load(ctx context.Context, region string) (sdkaws.Config, error) {
	var opts []func(*config.LoadOptions) error
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return sdkaws.Config{}, fmt.Errorf("load AWS configuration: %w", err)
	}
	return cfg, nil
}

var rxSessionChars = regexp.MustCompile(`[^\w+=,.@-]`)

func SessionName(s string) string {
	s = rxSessionChars.ReplaceAllString(s, "-")
	if len(s) > 64 {
		s = s[:64]
	}
	if len(s) < 2 {
		s = "hilo"
	}
	return s
}

// AssumeRole returns a copy of base whose credentials come from assuming
// roleARN. Credentials are cached in memory and refreshed before expiry.
func AssumeRole(base sdkaws.Config, roleARN, sessionName string, duration time.Duration) sdkaws.Config {
	cfg := base.Copy()
	provider := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(base), roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.RoleSessionName = SessionName(sessionName)
		if duration > 0 {
			o.Duration = duration
		}
	})
	cfg.Credentials = sdkaws.NewCredentialsCache(provider)
	return cfg
}

type ProcessCredentials struct {
	Version         int    `json:"Version"`
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	SessionToken    string `json:"SessionToken,omitempty"`
	Expiration      string `json:"Expiration,omitempty"`
}

// CredentialProcess retrieves cfg's credentials in the shape the AWS
// credential_process setting expects.
func CredentialProcess(ctx context.Context, cfg sdkaws.Config) (ProcessCredentials, error) {
	if cfg.Credentials == nil {
		return ProcessCredentials{}, errors.New("no AWS credentials available")
	}
	c, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return ProcessCredentials{}, fmt.Errorf("retrieve AWS credentials: %w", err)
	}
	out := ProcessCredentials{Version: 1, AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken}
	if c.CanExpire {
		out.Expiration = c.Expires.UTC().Format(time.RFC3339)
	}
	return out, nil
}

// EKSToken returns a bearer token for cluster, signed with cfg's
// credentials, and the time it stops being accepted.
func EKSToken(ctx context.Context, cfg sdkaws.Config, cluster string) (string, time.Time, error) {
	client := sts.NewPresignClient(sts.NewFromConfig(cfg))
	req, err := client.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, func(o *sts.PresignOptions) {
		o.ClientOptions = append(o.ClientOptions, func(so *sts.Options) {
			so.APIOptions = append(so.APIOptions,
				smithyhttp.SetHeaderValue(clusterIDHeader, cluster),
				smithyhttp.SetHeaderValue("X-Amz-Expires", "60"),
			)
		})
	})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign EKS token: %w", err)
	}
	token := tokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(req.URL))
	return token, time.Now().Add(tokenLifetime), nil
}

type Cluster struct {
	Endpoint string
	CA       []byte
}

func DescribeCluster(ctx context.Context, cfg sdkaws.Config, name string) (Cluster, error) {
	out, err := eks.NewFromConfig(cfg).DescribeCluster(ctx, &eks.DescribeClusterInput{Name: sdkaws.String(name)})
	if err != nil {
		return Cluster{}, fmt.Errorf("describe EKS cluster %s: %w", name, err)
	}
	if out.Cluster == nil || out.Cluster.Endpoint == nil {
		return Cluster{}, fmt.Errorf("describe EKS cluster %s: no endpoint", name)
	}
	c := Cluster{Endpoint: *out.Cluster.Endpoint}
	if out.Cluster.CertificateAuthority != nil && out.Cluster.CertificateAuthority.Data != nil {
		ca, err := base64.StdEncoding.DecodeString(*out.Cluster.CertificateAuthority.Data)
		if err != nil {
			return Cluster{}, fmt.Errorf("describe EKS cluster %s: certificate authority: %w", name, err)
		}
		c.CA = ca
	}
	return c, nil
}
