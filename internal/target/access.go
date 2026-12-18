package target

import (
	"context"
	"errors"
	"fmt"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"github.com/ympons/hilo/internal/cloud/aws"
	"github.com/ympons/hilo/internal/config"
	"github.com/ympons/hilo/internal/kube"
)

// Cloud is the cloud API surface targets need. Tests replace it.
type Cloud interface {
	Config(ctx context.Context, region string) (sdkaws.Config, error)
	DescribeCluster(ctx context.Context, cfg sdkaws.Config, name string) (aws.Cluster, error)
	Token(ctx context.Context, cfg sdkaws.Config, cluster string) (string, time.Time, error)
}

type awsCloud struct{}

func (awsCloud) Config(ctx context.Context, region string) (sdkaws.Config, error) {
	return aws.Load(ctx, region)
}

func (awsCloud) DescribeCluster(ctx context.Context, cfg sdkaws.Config, name string) (aws.Cluster, error) {
	return aws.DescribeCluster(ctx, cfg, name)
}

func (awsCloud) Token(ctx context.Context, cfg sdkaws.Config, cluster string) (string, time.Time, error) {
	return aws.EKSToken(ctx, cfg, cluster)
}

var DefaultCloud Cloud = awsCloud{}

// SessionName returns the assumed-role session name for t.
func (s *Set) SessionName(t *Target, getenv func(string) (string, bool)) string {
	tpl := s.cfg.Targets.SessionName
	if tpl == "" {
		tpl = "hilo-%{name}"
	}
	v, err := config.Expand(tpl, config.Context{Vars: t.Vars(), Lenient: true, Getenv: getenv})
	if err != nil {
		return "hilo-" + t.Name
	}
	return aws.SessionName(v)
}

// AWSConfig returns AWS configuration for t: the default chain in the
// target's region, assuming the target's role when it has one.
func (s *Set) AWSConfig(ctx context.Context, cloud Cloud, t *Target, getenv func(string) (string, bool)) (sdkaws.Config, error) {
	cfg, err := cloud.Config(ctx, t.Field("region"))
	if err != nil {
		return sdkaws.Config{}, err
	}
	if role := t.Field("role"); role != "" {
		cfg = aws.AssumeRole(cfg, role, s.SessionName(t, getenv), 0)
	}
	return cfg, nil
}

// Getter returns Kubernetes access for t: its kubeconfig context, its EKS
// cluster, or the current kubeconfig context.
func (s *Set) Getter(ctx context.Context, cloud Cloud, t *Target, kubeconfig, namespace string, getenv func(string) (string, bool)) (genericclioptions.RESTClientGetter, error) {
	if kc := t.Field("context"); kc != "" {
		return kube.FromKubeconfig(kubeconfig, kc, namespace), nil
	}
	cluster := t.Field("cluster")
	if cluster == "" {
		return kube.FromKubeconfig(kubeconfig, "", namespace), nil
	}
	cfg, err := s.AWSConfig(ctx, cloud, t, getenv)
	if err != nil {
		return nil, err
	}
	c, err := cloud.DescribeCluster(ctx, cfg, cluster)
	if err != nil {
		return nil, fmt.Errorf("target %s: %w", t.Name, err)
	}
	return kube.FromToken(c.Endpoint, c.CA, namespace, func(ctx context.Context) (string, time.Time, error) {
		return cloud.Token(ctx, cfg, cluster)
	}), nil
}

// Token returns an EKS token for t's cluster.
func (s *Set) Token(ctx context.Context, cloud Cloud, t *Target, getenv func(string) (string, bool)) (string, time.Time, error) {
	cluster := t.Field("cluster")
	if cluster == "" {
		return "", time.Time{}, errors.New("target " + t.Name + " has no cluster")
	}
	cfg, err := s.AWSConfig(ctx, cloud, t, getenv)
	if err != nil {
		return "", time.Time{}, err
	}
	return cloud.Token(ctx, cfg, cluster)
}
