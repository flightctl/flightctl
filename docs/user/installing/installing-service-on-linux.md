# Flight Control quadlet-based installation

Containerized Flight Control services can be installed on a Fedora or RHEL host by running [Podman quadlet systemd units](https://docs.podman.io/en/latest/markdown/podman-systemd.unit.5.html).

## Prerequisites

The system hostname is used as the default `baseDomain` for Flight Control services. It must be a valid DNS name:

- Only lowercase letters, digits, and hyphens (e.g. `my-host`, `flightctl.example.com`)
- Must start and end with a letter or digit (not a hyphen)
- Must not be an IP address
- The first label must not be `api` or `agent-api`, and must not begin with `api-` or `agent-api-`

> [!NOTE]
> Uppercase letters in the hostname (e.g. `rhel9-GA`) are automatically normalized to lowercase. However, other invalid characters such as underscores will cause service startup failures.

> [!IMPORTANT]
> A quadlet installation serves every service from the `baseDomain` host. The CLI and the agent treat an `api` or `agent-api` first label as a per-service hostname of a Kubernetes deployment, and derive sibling hostnames such as `remote-access-<rest>` that this host does not answer on. If you cannot rename the host, set `global.baseDomain` in `/etc/flightctl/service-config.yaml` to a different name that resolves to it.

To check your hostname:

```bash
hostname -f
```

To rename a host with an invalid hostname:

```bash
sudo hostnamectl set-hostname <valid-hostname>
```

Alternatively, you can set `global.baseDomain` explicitly in `/etc/flightctl/service-config.yaml` to override the system hostname.

## Installing the RPM

Services rpm files are hosted at [rpm.flightctl.io](https://rpm.flightctl.io/).  To install the latest release of flightctl-services enable the repo and install the rpm package.

Please note depending on your dnf version (4 or 5) the syntax for adding a repo changes:

Get dnf version:

```bash
dnf --version
```

Install with dnf 4:

```bash
sudo dnf config-manager --add-repo https://rpm.flightctl.io/flightctl-epel.repo
sudo dnf install -y flightctl-services
```

Install with dnf 5:

```bash
sudo dnf config-manager addrepo --from-repofile=https://rpm.flightctl.io/flightctl-epel.repo
sudo dnf install -y flightctl-services
```

Flight Control services can be configured through a central configuration file located at `/etc/flightctl/service-config.yaml`.

Quadlet deployments also provide an initial `LabelSyncMapping` manifest at `/etc/flightctl/label-sync/mappings.yaml`. To replace the packaged defaults or configure initial mappings, see [Configuring initial mappings](../using/managing-dynamic-mappings.md#configure-initial-mappings). Editing or redeploying this manifest does not update mappings that already exist. To update mappings in an existing organization, use the CLI or REST API as described in [Update existing organizations](../using/managing-dynamic-mappings.md#update-existing-organizations).

To spin up services quickly for testing or development purposes, you can leave this file's defaults. This sets the base domain of the services to the host's fully qualified domain name (FQDN) (from `hostname -f`) and generates a self-signed certificate authority (CA) from which required certificates are issued.

For a production environment, set the base domain (`global.baseDomain`) to your own fully qualified domain name (FQDN) and configure certificates from your own PKI (see [Custom Certificates](#custom-certificates)).

For OS and application delta generation, configure a writable OCI target through either the deployment's `deltaGeneration.defaultRepository` or a runtime OCI Repository with `deltaStorageTarget: true`. An organization's Repository takes precedence over the deployment default. See [Delta generation configuration](installing-service-on-linux-configuration.md#delta-generation-configuration) for both options and credentials. Ensure the delta registry is reachable from both the control plane and the device agent; see [Delta storage target access requirements](../using/managing-repositories.md#configuring-a-delta-storage-target).

For VM applications that use `registry.redhat.io`, you can seed the installation registry credential into each organization. See [Configuring installation registry credential seeding](configuring-registry-credential-seeding.md).

You can then start the Flight Control services by running

```bash
sudo systemctl start flightctl.target
```

Monitor that all `systemd` services come up correctly by running

```bash
sudo systemctl list-units flightctl-*.service
```

or by checking the running containers with

```bash
sudo podman ps
```

## Configure Authentication

Before accessing Flight Control (via the UI or CLI), you need to configure authentication for the service. By default, the deployment includes an OIDC provider called [PAM Issuer](configuring-auth/auth-pam.md).

See the [Authentication Overview](configuring-auth/overview.md) for detailed information about available authentication methods and how to configure them for your deployment.

Once authentication is configured, you can access the UI at `https://BASE_DOMAIN` (where `BASE_DOMAIN` is what you configured in `global.baseDomain` or your hostname FQDN).

## Helpful Commands

### Service management and monitoring

Start all services

```bash
sudo systemctl start flightctl.target
```

### Updating container images

Flight Control Quadlet units use Podman's `newer` pull policy. When a service
starts, Podman compares the local image with the registry image and pulls the
registry image when its digest is newer. If the registry is unavailable but a
local image exists, Podman continues with the local image.

To check for updated images and restart the services with the newer images:

```bash
sudo systemctl restart flightctl.target
```

If the observability stack is enabled, restart it separately:

```bash
sudo systemctl restart flightctl-observability.target
```

Use the same procedure after installing a newer `flightctl-services` RPM. The
RPM updates the image references for release-managed image tags; the pull
policy also handles registries that publish a newer digest under an existing
tag.

Enable automatic restarts on reboot

```bash
sudo systemctl enable flightctl.target
```

Get systemd status of the .target

```bash
sudo systemctl status flightctl.target
```

Get systemd status of a specific service

```bash
sudo systemctl status flightctl-api.service --no-pager
```

View systemd logs for a specific service

```bash
sudo journalctl -u flightctl-api --no-pager
```

List service tree dependencies of the .target

```bash
systemctl list-dependencies flightctl.target
```

List related systemd units

```bash
sudo systemctl list-units "flightctl*"
```

Stop all services

```bash
sudo systemctl stop flightctl.target
```

### View generated Secrets

As a part of the service startup passwords are generated and stored as podman secrets.

View secrets

```bash
sudo podman secret ls | grep flightctl
```

View secret data (please note this outputs the secret in plain text)

```bash
sudo podman secret inspect flightctl-postgresql-user-password --showsecret | jq '.[] | .SecretData'
```

## Certificate Management

Required certificates are stored in the `/etc/flightctl/pki` directory. The certificate structure includes:

```bash
/etc/flightctl/pki/
├── ca.crt                                # Root CA certificate
├── ca.key                                # Root CA private key
├── ca-bundle.crt                         # CA bundle (ca.crt + client-signer.crt)
└── flightctl-api/
    ├── server.crt                        # API server TLS certificate
    ├── server.key                        # API server private key
    ├── client-signer.crt                 # Client certificate signing CA
    └── client-signer.key                 # Client signer private key
```

For general info on the certificate architecture, see [Certificate Architecture](../references/certificate-architecture.md).

### Automatic Certificate Generation

When `global.generateCertificates` is set to `builtin` certificates are generated with the following behavior:

- A self-signed root CA is created if not already present
- An intermediate client-signer CA is generated for managing client certificates
- The API server certificate is created with the configured `baseDomain` as a Subject Alternative Name (SAN)

> [!WARNING]
> Using builtin is a destructive action.  Doing so will result in previously issued certificates becoming unverifiable and devices must be re-enrolled.

### Custom Certificates

For production deployments or environments with existing PKI infrastructure, you can provide your own certificates instead of using automatically generated self-signed certificates.

#### Using all custom certificates

To use fully custom certificates, **all**  of the certificates specified above must be supplied or services will fail to start.

Ensure that the `global.generateCertificates` value in `service-config.yaml` is set to `none`

```yaml
global:
  generateCertificates: none
```

Populate `/etc/flightctl/pki` with the following certificates:

| File | Description |
|------|-------------|
| `ca.crt` | Root CA certificate |
| `ca.key` | Root CA private key |
| `flightctl-api/server.crt` | API server TLS certificate, signed by the root CA. **Must include a SAN** matching the API domain (must match the configured baseDomain) |
| `flightctl-api/server.key` | API server private key |
| `flightctl-api/client-signer.crt` | Intermediate CA for signing device/client certificates, signed by the root CA |
| `flightctl-api/client-signer.key` | Client signer CA private key |
| `ca-bundle.crt` | Concatenation of `ca.crt` + `client-signer.crt` |

Start the Services

```bash
sudo systemctl start flightctl.target
```

> [!NOTE]
> Services do not currently support automatic reloading of certificates and will need to be restarted to load new certificates.

#### Using an existing Certificate Authority

To use an existing CA instead of the automatically generated self-signed CA:

Ensure that the `global.generateCertificates` value in `service-config.yaml` is set to `builtin`

```yaml
global:
  generateCertificates: builtin
```

Place the existing CA key and cert files in the following locations, also ensuring they are readable:

- `/etc/flightctl/pki/ca.crt`
- `/etc/flightctl/pki/ca.key`

```bash
# BEFORE starting flightctl services, place your CA certificates
sudo cp your-ca.crt /etc/flightctl/pki/ca.crt
sudo cp your-ca.key /etc/flightctl/pki/ca.key
sudo chown root:root /etc/flightctl/pki/ca.*
sudo chmod 600 /etc/flightctl/pki/ca.key
sudo chmod 644 /etc/flightctl/pki/ca.crt
```

Start the services:

```bash
sudo systemctl start flightctl.target
```

The services will detect the existing CA certificates and use them to generate the intermediate client-signer CA and server certificates.

Set the `global.generateCertificates` value to none to prevent rewriting certificates in the future.

```yaml
global:
  generateCertificates: none
```

> [!WARNING]
> Using builtin is a destructive action. Doing so will result in previously issued certificates becoming unverifiable and devices must be re-enrolled.

### Authentication Provider CA

A custom CA certificate for use with configured authentication providers can be placed in the following location:

```bash
/etc/flightctl/pki/auth/ca.crt
```

## Troubleshooting

### Must-Gather Script

For troubleshooting and support purposes, the `flightctl-services-must-gather` script is available to collect comprehensive system information, logs, and configuration details.  This script is shipped in the rpm, and requires `sudo` privileges to run.

Run the must-gather script:

```bash
/usr/bin/flightctl-services-must-gather
```

The script will:

- Prompt for confirmation due to potentially large file generation
- Collect system information (OS, SELinux status, package versions)
- Gather systemd service status and logs from the last 24 hours
- Collect Podman container, image, volume, and network information
- Create a timestamped tarball with all collected data

The generated tarball (named `flightctl-services-must-gather-YYYYMMDD-HHMMSS.tgz`) contains all the diagnostic information and can be shared for troubleshooting assistance.
