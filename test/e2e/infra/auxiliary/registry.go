package auxiliary

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // G505: required for Apache-style htpasswd {SHA} format
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/flightctl/flightctl/test/harness/containers"
	"github.com/flightctl/flightctl/test/util"
	"github.com/sirupsen/logrus"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	registryImage         = "quay.io/flightctl/e2eregistry:2"
	registryContainerName = "e2e-registry"
	registryPort          = "5000/tcp"
	registryHostPort      = "5000"
	registriesConfPath    = "/etc/containers/registries.conf.d/flightctl-e2e.conf"

	privateRegistryNginxImage    = "quay.io/flightctl-tests/nginx:1.28-alpine-slim"
	privateRegistryContainerName = "e2e-registry-auth"
	privateRegistryPort          = "5002/tcp"
	privateRegistryHostPort      = "5002"
	defaultAuthUsername          = "testuser"
	defaultAuthPassword          = "testpassword"
	alternateAuthUsername        = "testuser-alt"
	alternateAuthPassword        = "testpassword-alt"
	registryAccessLogPrefix      = "registry-access "
)

// AuthenticatedEndpoint holds connection details for the credential-required view of this registry (same backend, nginx + basic auth on another port).
// HostPort is for docker:// / oci:// style refs (host:port), not an OAuth issuer or login URL.
type AuthenticatedEndpoint struct {
	RegistryEndpoint
	Port              string
	Username          string
	Password          string
	AlternateUsername string
	AlternatePassword string
}

// RegistryEndpoint is a proxy into the shared registry store with scoped access observations.
type RegistryEndpoint struct {
	HostPort string

	container testcontainers.Container
}

// RegistryRequest records one response from the registry proxy. Username is the
// claimed Basic Auth identity; Status indicates whether the request succeeded.
type RegistryRequest struct {
	UnixSeconds float64 `json:"time"`
	Source      string  `json:"source"`
	Username    string  `json:"username"`
	Method      string  `json:"method"`
	Path        string  `json:"path"`
	Scheme      string  `json:"scheme"`
	Status      int     `json:"status"`
}

// Requests returns proxy access records for an exact OCI repository (such as
// team/image) since the supplied time. Source is the peer address seen by nginx.
func (e RegistryEndpoint) Requests(ctx context.Context, repository string, since time.Time) (requests []RegistryRequest, err error) {
	if e.container == nil {
		return nil, fmt.Errorf("registry proxy is not started")
	}
	logs, err := e.container.Logs(ctx)
	if err != nil {
		return nil, fmt.Errorf("read registry proxy logs: %w", err)
	}
	defer func() {
		if closeErr := logs.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close registry proxy logs: %w", closeErr))
		}
	}()

	minTime := float64(since.UnixMilli()) / 1000
	manifestPrefix := "/v2/" + repository + "/manifests/"
	blobPrefix := "/v2/" + repository + "/blobs/"
	foundAccessLog := false
	scanner := bufio.NewScanner(logs)
	for scanner.Scan() {
		payload, found := strings.CutPrefix(scanner.Text(), registryAccessLogPrefix)
		if !found {
			continue
		}
		foundAccessLog = true
		var request RegistryRequest
		if err := json.Unmarshal([]byte(payload), &request); err != nil {
			return nil, fmt.Errorf("decode registry access record: %w", err)
		}
		if request.UnixSeconds >= minTime && (strings.HasPrefix(request.Path, manifestPrefix) || strings.HasPrefix(request.Path, blobPrefix)) {
			requests = append(requests, request)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan registry proxy logs: %w", err)
	}
	if !foundAccessLog {
		return nil, fmt.Errorf("proxy access records unavailable: start a fresh auxiliary registry on the dedicated test host")
	}
	return requests, nil
}

// Registry holds connection info and the container for the aux registry.
type Registry struct {
	URL  string
	Host string
	Port string
	// Reused is true when reuse=true and registryContainerName is already running (not merely
	// present or stopped). Image bundles are still uploaded so manifests match the current bundle.
	Reused        bool
	Authenticated AuthenticatedEndpoint

	// deferRemap leaves the workers of the deployment alone, for a registry that
	// starts before Flight Control is deployed. A later start applies the remap.
	deferRemap bool
	container  testcontainers.Container
}

// instanceID returns the ID of the running registry container, or "" when the
// registry has not been started in this process.
func (r *Registry) instanceID() string {
	if r == nil || r.container == nil {
		return ""
	}
	return r.container.GetContainerID()
}

// getContainerLogs fetches combined stdout/stderr logs for a container by name,
// trying podman first and falling back to docker.
func getContainerLogs(name string) (string, error) {
	cmd := exec.Command("podman", "logs", name)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), nil
	}
	cmd = exec.Command("docker", "logs", name)
	out, err = cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("container logs failed: %w", err)
	}
	return string(out), nil
}

// Start starts the TLS registry container, then the authenticated (nginx + basic auth) endpoint, and sets URL, Host, Port, Reused, Authenticated.
func (r *Registry) Start(ctx context.Context, network string, reuse bool) error {
	logrus.Infof("Starting registry container (reuse=%v)", reuse)
	r.Reused = reuse && containers.ContainerRunningByName(registryContainerName)
	hostIP := GetHostIP()
	certDir, err := ensureRegistryCerts()
	if err != nil {
		return fmt.Errorf("failed to ensure registry certs: %w", err)
	}
	certPath := filepath.Join(certDir, "registry.crt")
	keyPath := filepath.Join(certDir, "registry.key")
	req := testcontainers.ContainerRequest{
		Image:        registryImage,
		Name:         registryContainerName,
		ExposedPorts: []string{registryHostPort + ":" + registryPort},
		Env: map[string]string{
			"REGISTRY_HTTP_TLS_CERTIFICATE":   "/certs/registry.crt",
			"REGISTRY_HTTP_TLS_KEY":           "/certs/registry.key",
			"REGISTRY_STORAGE_DELETE_ENABLED": "true",
		},
		Files: []testcontainers.ContainerFile{
			{HostFilePath: certPath, ContainerFilePath: "/certs/registry.crt", FileMode: 0644},
			{HostFilePath: keyPath, ContainerFilePath: "/certs/registry.key", FileMode: 0600},
		},
		WaitingFor: wait.ForHTTP("/v2/").WithPort("5000").WithTLS(true).WithAllowInsecure(true),
		SkipReaper: reuse,
	}
	container, err := CreateContainer(ctx, req, reuse, WithNetwork(network), WithHostAccess())
	if err != nil {
		return fmt.Errorf("failed to start registry container: %w", err)
	}
	containerInfo, err := container.Inspect(ctx)
	if err != nil {
		return fmt.Errorf("inspect registry container: %w", err)
	}
	if containerInfo == nil || containerInfo.Config == nil || !registryStorageDeleteEnabled(containerInfo.Config.Env) {
		logrus.Infof("Recreating registry container because storage deletion is not enabled")
		if err := container.Terminate(ctx); err != nil {
			return fmt.Errorf("remove registry container with incompatible configuration: %w", err)
		}
		req.SkipReaper = false
		container, err = CreateContainer(ctx, req, false, WithNetwork(network), WithHostAccess())
		if err != nil {
			return fmt.Errorf("restart registry container with deletion enabled: %w", err)
		}
		r.Reused = false
	}
	if r.Reused {
		certificateMatches, certErr := registryContainerCertificateMatchesHost(ctx, container, hostIP)
		if certErr != nil {
			logrus.Warnf("Could not validate reused registry certificate: %v; recreating registry container", certErr)
			certificateMatches = false
		}
		if !certificateMatches {
			logrus.Infof("Recreating registry container because its certificate does not contain host %s", hostIP)
			if err := container.Terminate(ctx); err != nil {
				return fmt.Errorf("remove registry container with stale certificate: %w", err)
			}
			req.SkipReaper = false
			container, err = CreateContainer(ctx, req, false, WithNetwork(network), WithHostAccess())
			if err != nil {
				return fmt.Errorf("restart registry container with current certificate: %w", err)
			}
			r.Reused = false
		}
	}
	r.container = container
	r.Port = registryHostPort
	// For IPv6: use localhost for host-side podman and container name for container-to-container DNS.
	// IPv6 addresses in image names are parsed as transport prefixes (e.g., "fd2e:" looks like "docker:")
	if strings.Contains(hostIP, ":") {
		r.URL = fmt.Sprintf("localhost:%s", r.Port)
		r.Host = registryContainerName
		logrus.Infof("IPv6 detected (%s) - using localhost:%s for host, %s for containers",
			hostIP, r.Port, r.Host)
	} else {
		r.Host = hostIP
		r.URL = fmt.Sprintf("%s:%s", r.Host, r.Port)
	}
	if err := configureInsecureRegistry(r.URL); err != nil {
		logrus.Warnf("Failed to configure insecure registry: %v", err)
	}
	if r.deferRemap {
		logrus.Info("Deferring the delta worker registry remap until Flight Control is deployed")
	} else if err := r.applyRemapOnce(ctx); err != nil {
		return err
	}
	logrus.Infof("Registry container started: %s (TLS enabled)", r.URL)

	if err := r.startAuthenticatedEndpoint(ctx, certDir, network, r.Reused); err != nil {
		return fmt.Errorf("failed to start authenticated registry endpoint: %w", err)
	}
	return nil
}

// applyRemapOnce points the workers of the deployment to this registry. It does
// so once per run when E2E_AUX_SEED_MARKER is set.
func (r *Registry) applyRemapOnce(ctx context.Context) error {
	if ApplyDeltaWorkerRegistryRemap == nil {
		return fmt.Errorf("delta worker registry remap: infra hook not registered")
	}
	seedPath := seedMarkerPath()
	if seedPath == "" {
		if err := ApplyDeltaWorkerRegistryRemap(ctx, r.URL); err != nil {
			return fmt.Errorf("configure registry remap: %w", err)
		}
		return nil
	}
	// The marker is written only after a successful remap, so a reused registry
	// with a marker has already configured the workers for this run. With
	// GINKGO_PROCS>1, coordinate the first remap across suite processes so
	// worker/delta-worker are not restarted concurrently.
	remapMarker := seedPath + ".remap"
	return withFileLock(remapMarker+".lock", func() error {
		if r.Reused {
			if _, err := os.Stat(remapMarker); err == nil {
				logrus.Info("Skipping delta worker registry remap (already applied for this run)")
				return nil
			}
		}
		if err := ApplyDeltaWorkerRegistryRemap(ctx, r.URL); err != nil {
			return fmt.Errorf("configure registry remap: %w", err)
		}
		if err := writeFileAtomic(remapMarker, []byte("remapped\n"), 0o600); err != nil {
			logrus.Warnf("Failed to write registry remap marker %s: %v", remapMarker, err)
		}
		return nil
	})
}

func registryStorageDeleteEnabled(env []string) bool {
	for _, entry := range env {
		if entry == "REGISTRY_STORAGE_DELETE_ENABLED=true" {
			return true
		}
	}
	return false
}

// startAuthenticatedEndpoint starts an nginx container that wraps the TLS registry
// with HTTP Basic Auth on privateRegistryPort, populating r.Authenticated on success.
func (r *Registry) startAuthenticatedEndpoint(ctx context.Context, certDir, network string, reuse bool) error {
	logrus.Info("Starting authenticated registry endpoint (nginx + basic auth)")
	logrus.Infof("Authenticated endpoint upstream: %s:%s (network: %s)", r.Host, r.Port, network)
	if !reuse && containers.ContainerExistsByName(privateRegistryContainerName) {
		if err := containers.RemoveContainerByName(privateRegistryContainerName); err != nil {
			return fmt.Errorf("remove existing authenticated registry endpoint: %w", err)
		}
	}

	certPath := filepath.Join(certDir, "registry.crt")
	keyPath := filepath.Join(certDir, "registry.key")

	htpasswdContent := generateHtpasswd(defaultAuthUsername, defaultAuthPassword) + generateHtpasswd(alternateAuthUsername, alternateAuthPassword)
	nginxConf := generateNginxConf(net.JoinHostPort(r.Host, r.Port), true, true)
	logrus.Debugf("Nginx config:\n%s", nginxConf)

	req := testcontainers.ContainerRequest{
		Image:        privateRegistryNginxImage,
		Name:         privateRegistryContainerName,
		ExposedPorts: []string{privateRegistryHostPort + ":" + privateRegistryPort},
		Files: []testcontainers.ContainerFile{
			{HostFilePath: certPath, ContainerFilePath: "/certs/registry.crt", FileMode: 0644},
			{HostFilePath: keyPath, ContainerFilePath: "/certs/registry.key", FileMode: 0600},
			{Reader: strings.NewReader(htpasswdContent), ContainerFilePath: "/auth/htpasswd", FileMode: 0644},
			{Reader: strings.NewReader(nginxConf), ContainerFilePath: "/etc/nginx/nginx.conf", FileMode: 0644},
		},
		WaitingFor: wait.ForHTTP("/v2/").WithPort(privateRegistryHostPort).WithTLS(true).WithAllowInsecure(true).WithBasicAuth(defaultAuthUsername, defaultAuthPassword),
		SkipReaper: reuse,
	}

	container, err := CreateContainer(ctx, req, reuse, WithNetwork(network), WithHostAccess())
	if err != nil {
		logrus.Errorf("Authenticated registry endpoint container failed to start. Attempting to fetch logs...")
		if logs, logErr := getContainerLogs(privateRegistryContainerName); logErr == nil {
			logrus.Errorf("Authenticated registry endpoint container logs:\n%s", logs)
		} else {
			logrus.Errorf("Could not fetch container logs: %v", logErr)
		}
		return fmt.Errorf("failed to start authenticated registry endpoint container: %w", err)
	}

	r.Authenticated = AuthenticatedEndpoint{
		RegistryEndpoint: RegistryEndpoint{
			HostPort:  net.JoinHostPort(r.Host, privateRegistryHostPort),
			container: container,
		},
		Port:              privateRegistryHostPort,
		Username:          defaultAuthUsername,
		Password:          defaultAuthPassword,
		AlternateUsername: alternateAuthUsername,
		AlternatePassword: alternateAuthPassword,
	}

	logrus.Infof("Authenticated registry endpoint started: %s", r.Authenticated.HostPort)
	return nil
}

func registryContainerCertificateMatchesHost(ctx context.Context, container testcontainers.Container, host string) (bool, error) {
	if container == nil {
		return false, fmt.Errorf("registry container is nil")
	}
	if strings.TrimSpace(host) == "" {
		return false, fmt.Errorf("registry host is empty")
	}
	certFile, err := container.CopyFileFromContainer(ctx, "/certs/registry.crt")
	if err != nil {
		return false, fmt.Errorf("copy registry certificate from container: %w", err)
	}
	defer func() {
		if closeErr := certFile.Close(); closeErr != nil {
			logrus.Warnf("Failed to close copied registry certificate: %v", closeErr)
		}
	}()
	certPEM, err := io.ReadAll(certFile)
	if err != nil {
		return false, fmt.Errorf("read registry certificate from container: %w", err)
	}
	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return false, fmt.Errorf("decode registry certificate from container")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return false, fmt.Errorf("parse registry certificate from container: %w", err)
	}
	return registryCertificateMatchesHost(cert, host)
}

func registryCertificateMatchesHost(cert *x509.Certificate, host string) (bool, error) {
	if cert == nil {
		return false, fmt.Errorf("registry certificate is nil")
	}
	return cert.VerifyHostname(host) == nil, nil
}

// generateNginxConf serves the shared TLS backend via an HTTP or HTTPS listener.
func generateNginxConf(upstreamAddr string, useTLS, requireAuth bool) string {
	listener := `listen 5002;
    listen [::]:5002;`
	if useTLS {
		listener = `listen 5002 ssl;
    listen [::]:5002 ssl;
    ssl_certificate /certs/registry.crt;
    ssl_certificate_key /certs/registry.key;`
	}
	var auth string
	if requireAuth {
		auth = `auth_basic "Private Registry";
      auth_basic_user_file /auth/htpasswd;`
	}
	return fmt.Sprintf(`error_log /dev/stderr warn;

events {
  worker_connections 1024;
}

http {
  log_format registry_access escape=json '%s{"time":$msec,"source":"$remote_addr","username":"$remote_user",'
    '"method":"$request_method","path":"$uri","scheme":"$scheme","status":$status}';
  access_log /dev/stdout registry_access;

  upstream registry {
    server %s;
  }

  server {
    %s

    client_max_body_size 0;
    chunked_transfer_encoding on;

    location / {
      %s
      proxy_pass https://registry;
      proxy_ssl_verify off;
      proxy_set_header Host $http_host;
      proxy_set_header X-Real-IP $remote_addr;
      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      proxy_set_header X-Forwarded-Proto $scheme;
    }
  }
}
`, registryAccessLogPrefix, upstreamAddr, listener, auth)
}

// generateHtpasswd creates an Apache-style htpasswd entry using SHA1.
func generateHtpasswd(username, password string) string {
	hash := sha1.Sum([]byte(password)) //nolint:gosec
	encoded := base64.StdEncoding.EncodeToString(hash[:])
	return fmt.Sprintf("%s:{SHA}%s\n", username, encoded)
}

// registryCertDir locates the deployment CA and registry leaf certificates.
func registryCertDir() (string, error) {
	projectRoot, err := getProjectRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(projectRoot, "bin", "e2e-certs", "pki", "CA"), nil
}

// ensureRegistryCerts generates a TLS leaf certificate for the registry signed by
// the e2e CA (created by prepare-e2e-test). Returns the cert directory path.
func ensureRegistryCerts() (string, error) {
	certDir, err := registryCertDir()
	if err != nil {
		return "", err
	}
	caKeyPath := filepath.Join(certDir, "ca.key")
	caCertPath := filepath.Join(certDir, "ca.crt")
	registryKeyPath := filepath.Join(certDir, "registry.key")
	registryCertPath := filepath.Join(certDir, "registry.crt")
	if !fileExists(caKeyPath) || !fileExists(caCertPath) {
		return "", fmt.Errorf("CA certificates not found at %s - run 'make prepare-e2e-test' first", certDir)
	}

	// Multiple suite processes can start the registry concurrently when a
	// shard runs GINKGO_PROCS>1. Serialize certificate creation and reuse a
	// valid certificate instead of rewriting it in every process.
	lockPath := filepath.Join(certDir, ".registry-cert.lock")
	if err := withFileLock(lockPath, func() error {
		if fileExists(registryKeyPath) && fileExists(registryCertPath) &&
			registryKeyPairLoads(registryCertPath, registryKeyPath) &&
			registryCertMatchesHost(registryCertPath, GetHostIP()) &&
			registryCertSignedByCA(registryCertPath, caCertPath) {
			logrus.Info("Reusing existing registry certificate")
			return nil
		}

		logrus.Info("Generating registry (leaf) certificate from existing CA for current host IP...")
		caKeyPEM, err := os.ReadFile(caKeyPath)
		if err != nil {
			return fmt.Errorf("failed to read CA key: %w", err)
		}
		caKeyBlock, _ := pem.Decode(caKeyPEM)
		if caKeyBlock == nil {
			return fmt.Errorf("failed to decode CA key PEM")
		}
		var caKey *rsa.PrivateKey
		caKey, err = x509.ParsePKCS1PrivateKey(caKeyBlock.Bytes)
		if err != nil {
			key, err2 := x509.ParsePKCS8PrivateKey(caKeyBlock.Bytes)
			if err2 != nil {
				return fmt.Errorf("failed to parse CA key: %w", err2)
			}
			var ok bool
			caKey, ok = key.(*rsa.PrivateKey)
			if !ok {
				return fmt.Errorf("CA key is not RSA")
			}
		}
		caCertPEM, err := os.ReadFile(caCertPath)
		if err != nil {
			return err
		}
		caCertBlock, _ := pem.Decode(caCertPEM)
		if caCertBlock == nil {
			return fmt.Errorf("failed to decode CA cert PEM")
		}
		caCert, err := x509.ParseCertificate(caCertBlock.Bytes)
		if err != nil {
			return err
		}
		registryKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return err
		}
		hostIP := GetHostIP()
		dnsNames, ipAddresses := registryCertificateSANs(hostIP)
		serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
		if err != nil {
			return fmt.Errorf("failed to generate registry certificate serial: %w", err)
		}
		template := &x509.Certificate{
			SerialNumber: serialNumber,
			Subject:      pkix.Name{CommonName: "e2e-registry"},
			NotBefore:    time.Now(),
			NotAfter:     time.Now().AddDate(1, 0, 0),
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			DNSNames:     dnsNames,
			IPAddresses:  ipAddresses,
		}
		certDER, err := x509.CreateCertificate(rand.Reader, template, caCert, &registryKey.PublicKey, caKey)
		if err != nil {
			return err
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(registryKey)})
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
		if err := writeFileAtomic(registryKeyPath, keyPEM, 0o600); err != nil {
			return err
		}
		if err := writeFileAtomic(registryCertPath, certPEM, 0o644); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return "", err
	}
	logrus.Infof("Registry certificate ready in %s", certDir)
	return certDir, nil
}

func registryCertMatchesHost(certPath, hostIP string) bool {
	data, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || time.Now().After(cert.NotAfter) {
		return false
	}
	if hostIP == "" {
		return true
	}
	for _, ip := range cert.IPAddresses {
		if ip.String() == hostIP {
			return true
		}
	}
	for _, dns := range cert.DNSNames {
		if dns == hostIP {
			return true
		}
	}
	return false
}

// registryKeyPairLoads reports whether the certificate and private key form a
// usable pair. A partial write can leave a new key next to an old certificate,
// which the host and CA checks alone would not catch.
func registryKeyPairLoads(certPath, keyPath string) bool {
	_, err := tls.LoadX509KeyPair(certPath, keyPath)
	return err == nil
}

// registryCertSignedByCA reports whether the registry leaf certificate is
// signed by the current e2e CA. A CA regenerated after the leaf was created
// must not keep using the old leaf.
func registryCertSignedByCA(certPath, caCertPath string) bool {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	caPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		return false
	}
	certBlock, _ := pem.Decode(certPEM)
	caBlock, _ := pem.Decode(caPEM)
	if certBlock == nil || caBlock == nil {
		return false
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return false
	}
	ca, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		return false
	}
	return cert.CheckSignatureFrom(ca) == nil
}

func withFileLock(path string, fn func() error) error {
	lockFile, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock file %s: %w", path, err)
	}
	// Closing the file releases the lock, so a close error needs no handling.
	defer func() { _ = lockFile.Close() }()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock file %s: %w", path, err)
	}
	// Best-effort unlock; closing the descriptor also releases the flock.
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".registry-cert-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	// Best-effort cleanup; the file may already have been renamed.
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close() // best-effort; the chmod error is the real failure
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close() // best-effort; the write error is the real failure
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// registryCertificateSANs returns the default registry SANs plus the configured host.
func registryCertificateSANs(host string) ([]string, []net.IP) {
	dnsNames := []string{"localhost", "e2e-registry"}
	ipAddresses := []net.IP{net.ParseIP("127.0.0.1")}
	if ip := net.ParseIP(host); ip != nil {
		ipAddresses = append(ipAddresses, ip)
	} else if host != "" {
		dnsNames = append(dnsNames, host)
	}
	return dnsNames, ipAddresses
}

// configureInsecureRegistry writes a registries.conf.d snippet marking registryURL
// as insecure so that the local podman/docker daemon can push and pull without TLS
// verification. It is idempotent: if the file already exists and is non-empty it does nothing.
func configureInsecureRegistry(registryURL string) error {
	if existingConfig, err := os.ReadFile(registriesConfPath); err == nil && string(existingConfig) != "" {
		return nil
	}
	config := fmt.Sprintf(`[[registry]]
location = "%s"
insecure = true
`, registryURL)
	cmd := exec.Command("sudo", "tee", registriesConfPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_, writeErr := stdin.Write([]byte(config))
	closeErr := stdin.Close()
	waitErr := cmd.Wait()
	if writeErr != nil {
		return fmt.Errorf("write registry config: %w", errors.Join(writeErr, waitErr))
	}
	if closeErr != nil {
		return fmt.Errorf("close registry config pipe: %w", errors.Join(closeErr, waitErr))
	}
	if waitErr != nil {
		return fmt.Errorf("write registry config: %w", waitErr)
	}
	return nil
}

// GetRegistrySSHPrivateKeyPath returns the path to the pre-generated SSH private key in bin/.ssh.
// For registry use only. Created by create_e2e_certs.sh.
func (s *Services) GetRegistrySSHPrivateKeyPath() (util.SSHPrivateKeyPath, error) {
	projectRoot, err := getProjectRoot()
	if err != nil {
		return "", err
	}
	p := filepath.Join(projectRoot, "bin", ".ssh", "id_rsa")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("registry SSH private key not found at %s: %w (run create_e2e_certs.sh)", p, err)
	}
	return util.SSHPrivateKeyPath(p), nil
}

// GetRegistrySSHPublicKeyPath returns the path to the pre-generated SSH public key in bin/.ssh.
// For registry use only. Created by create_e2e_certs.sh.
func (s *Services) GetRegistrySSHPublicKeyPath() (string, error) {
	projectRoot, err := getProjectRoot()
	if err != nil {
		return "", err
	}
	p := filepath.Join(projectRoot, "bin", ".ssh", "id_rsa.pub")
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("registry SSH public key not found at %s: %w (run create_e2e_certs.sh)", p, err)
	}
	return p, nil
}
