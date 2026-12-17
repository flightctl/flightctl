package nvidia

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/firmwaretransport"
)

var errRepositoryOrigin = errors.New("request outside admitted HTTPS Repository")

type repositoryClient struct {
	base   *url.URL
	auth   *firmwaretransport.Auth
	client *http.Client
}

func acquisitionClients(input firmwaretransport.AcquisitionInput, objects []acquisitionObject) (map[string]*repositoryClient, error) {
	names := make(map[string]bool)
	for _, object := range objects {
		names[object.artifact.Source.Repository] = true
	}
	if len(names) == 0 || len(input.Binding.Sources) != len(names) || len(input.Dial) != len(names) {
		return nil, acquisitionFailure("SourceRejected")
	}
	clients := make(map[string]*repositoryClient, len(names))
	for _, source := range input.Binding.Sources {
		if !names[source.Repository] || clients[source.Repository] != nil {
			return nil, acquisitionFailure("SourceRejected")
		}
		repo, err := newRepositoryClient(source, input.Dial[source.Repository], input.SystemTrust)
		if err != nil {
			return nil, err
		}
		clients[source.Repository] = repo
	}
	return clients, nil
}

func newRepositoryClient(source firmwaretransport.Source, addresses []netip.Addr, systemTrust []byte) (*repositoryClient, error) {
	base, err := firmwaretransport.CanonicalURL(source.URL)
	if err != nil || len(addresses) == 0 {
		return nil, acquisitionFailure("SourceRejected")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: base.Hostname()}
	trust := systemTrust
	if source.CACrt != "" {
		trust, err = base64.StdEncoding.DecodeString(source.CACrt)
		if err != nil {
			return nil, acquisitionFailure("SourceRejected")
		}
	}
	tlsConfig.RootCAs = x509.NewCertPool()
	if !tlsConfig.RootCAs.AppendCertsFromPEM(trust) {
		return nil, acquisitionFailure("SourceRejected")
	}
	auth := source.Auth
	if auth != nil && auth.TLSCrt != "" {
		cert, certErr := base64.StdEncoding.DecodeString(auth.TLSCrt)
		key, keyErr := base64.StdEncoding.DecodeString(auth.TLSKey)
		pair, err := tls.X509KeyPair(cert, key)
		if errors.Join(certErr, keyErr, err) != nil {
			return nil, acquisitionFailure("SourceRejected")
		}
		tlsConfig.Certificates = []tls.Certificate{pair}
	}
	port := base.Port()
	if port == "" {
		port = "443"
	}
	repo := &repositoryClient{base: base, auth: auth}
	repo.client = &http.Client{
		CheckRedirect: repo.redirect,
		Transport: &http.Transport{
			DisableCompression: true, TLSClientConfig: tlsConfig, MaxResponseHeaderBytes: 64 << 10,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if network != "tcp" || address != net.JoinHostPort(base.Hostname(), port) {
					return nil, errRepositoryOrigin
				}
				dialer := net.Dialer{Timeout: 5 * time.Second}
				for _, ip := range addresses {
					conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
					if ctx.Err() != nil {
						break
					}
				}
				return nil, errors.New("admitted Repository addresses unreachable")
			},
		},
	}
	return repo, nil
}

func (repo *repositoryClient) allows(target *url.URL) bool {
	canonical, err := firmwaretransport.CanonicalURL(target.String())
	if err != nil || canonical.Host != repo.base.Host {
		return false
	}
	return strings.HasPrefix(canonical.Path, strings.TrimSuffix(repo.base.Path, "/")+"/")
}

func (repo *repositoryClient) redirect(req *http.Request, via []*http.Request) error {
	raw := req.Response.Header.Get("Location")
	location, err := url.Parse(raw)
	if err != nil || strings.ContainsAny(raw, "%#\\") ||
		slices.Contains(strings.Split(location.Path, "/"), "..") || slices.Contains(strings.Split(location.Path, "/"), ".") ||
		len(via) >= 5 || !repo.allows(req.URL) {
		return errRepositoryOrigin
	}
	req.Header.Del("Referer")
	repo.authorize(req)
	return nil
}

func (repo *repositoryClient) authorize(req *http.Request) {
	if repo.auth == nil {
		return
	}
	if repo.auth.Token != "" {
		req.Header.Set("Authorization", "Bearer "+repo.auth.Token)
	} else if repo.auth.Username != "" {
		req.SetBasicAuth(repo.auth.Username, repo.auth.Password)
	}
}

func (repo *repositoryClient) download(ctx context.Context, suffix string) (*http.Response, error) {
	target := *repo.base
	target.Path = strings.TrimSuffix(target.Path, "/") + "/" + suffix
	if !repo.allows(&target) {
		return nil, acquisitionFailure("SourceRejected")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, acquisitionFailure("SourceRejected")
	}
	repo.authorize(req)
	response, err := repo.client.Do(req)
	if err != nil {
		var certErr *tls.CertificateVerificationError
		if errors.Is(err, errRepositoryOrigin) || errors.As(err, &certErr) {
			return nil, acquisitionFailure("SourceRejected")
		}
		return nil, acquisitionFailure("ArtifactUnavailable")
	}
	encoding := response.Header.Get("Content-Encoding")
	if response.StatusCode == http.StatusOK && (encoding == "" || encoding == "identity") {
		return response, nil
	}
	// The rejected response body is read-only; a close error cannot change the
	// rejection result.
	_ = response.Body.Close()
	// A missing object can be transient while the Repository syncs, so retry it
	// like the other recoverable HTTP failures. The attempt budget still bounds
	// repeated failures.
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusTooManyRequests ||
		response.StatusCode == http.StatusUnauthorized ||
		response.StatusCode == http.StatusForbidden || response.StatusCode >= 500 {
		return nil, acquisitionFailure("ArtifactUnavailable")
	}
	return nil, acquisitionFailure("SourceRejected")
}
