package reporter

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/url"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
)

const (
	instanceAPIVersion     = "v1"
	instanceVersionMetaKey = "flightctl-api-version"
	defaultUnaryRPCTimeout = 30 * time.Second
)

type Client interface {
	Register(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error)
	GetRegistration(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error)
	OpenChannel(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error)
	Close() error
}

type ClientFactory interface {
	NewClient(serverURL string, caBundle []byte, cert tls.Certificate) (Client, error)
}

type GRPCClientFactory struct{}

func NewClientFactory() ClientFactory {
	return &GRPCClientFactory{}
}

func (f *GRPCClientFactory) NewClient(serverURL string, caBundle []byte, cert tls.Certificate) (Client, error) {
	parsed, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("parse parent URL: %w", err)
	}
	if parsed.Scheme != "https" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("parent URL must be a valid https URL")
	}
	if len(caBundle) == 0 {
		return nil, fmt.Errorf("CA bundle is required")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caBundle) {
		return nil, fmt.Errorf("CA bundle contains no valid certificates")
	}

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    roots,
		ServerName: parsed.Hostname(),
	}
	if len(cert.Certificate) > 0 {
		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	target := parsed.Host
	if parsed.Port() == "" {
		target = net.JoinHostPort(parsed.Hostname(), "443")
	}
	conn, err := grpc.NewClient(target,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: false,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("create instance client: %w", err)
	}
	return &grpcClient{
		conn:   conn,
		client: instancev1.NewInstanceServiceClient(conn),
	}, nil
}

type grpcClient struct {
	conn       *grpc.ClientConn
	client     instancev1.InstanceServiceClient
	rpcTimeout time.Duration
}

func (c *grpcClient) Register(ctx context.Context, req *instancev1.RegisterRequest) (*instancev1.RegisterResponse, error) {
	ctx, cancel := context.WithTimeout(withInstanceVersion(ctx), c.unaryRPCTimeout())
	defer cancel()
	return c.client.Register(ctx, req)
}

func (c *grpcClient) GetRegistration(ctx context.Context, req *instancev1.GetRegistrationRequest) (*instancev1.GetRegistrationResponse, error) {
	ctx, cancel := context.WithTimeout(withInstanceVersion(ctx), c.unaryRPCTimeout())
	defer cancel()
	return c.client.GetRegistration(ctx, req)
}

func (c *grpcClient) unaryRPCTimeout() time.Duration {
	if c.rpcTimeout > 0 {
		return c.rpcTimeout
	}
	return defaultUnaryRPCTimeout
}

func (c *grpcClient) OpenChannel(ctx context.Context) (instancev1.InstanceService_InstanceChannelClient, error) {
	return c.client.InstanceChannel(withInstanceVersion(ctx))
}

func (c *grpcClient) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

func withInstanceVersion(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, instanceVersionMetaKey, instanceAPIVersion)
}

var _ ClientFactory = (*GRPCClientFactory)(nil)
