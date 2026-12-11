package registryconfig

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/util/validation"
)

const (
	containerdCertsDir = "/etc/containerd/flightctl-certs.d"
	containerdHosts    = "hosts.toml"
)

func containerdPaths(reg v1beta1.RegistryConfigResource, authored config.AuthoredFiles) (hosts, ca string) {
	if containerdUsesDefaultTrust(reg) {
		return "", ""
	}
	dir := filepath.Join(containerdCertsDir, reg.Registry)
	hostsPath := filepath.Join(dir, containerdHosts)
	if _, ok := authored.File(hostsPath); !ok {
		hosts = hostsPath
	}
	caPath := filepath.Join(dir, caName)
	if _, ok := authored.File(caPath); containerdUsesCA(reg) && !ok {
		ca = caPath
	}
	return hosts, ca
}

func containerdDefaultEndpoints(registries []v1beta1.RegistryConfigResource) map[string]bool {
	defaults := make(map[string]bool)
	for _, reg := range registries {
		if usesRegistryConfig(reg, v1beta1.HelmImage) && containerdUsesDefaultTrust(reg) {
			defaults[reg.Registry] = true
		}
	}
	return defaults
}

func containerdUsesDefaultTrust(reg v1beta1.RegistryConfigResource) bool {
	return reg.CaCrt == nil && !transportInsecure(reg)
}

func planContainerdTrust(registries []v1beta1.RegistryConfigResource, plan *desiredOutputs) error {
	for _, reg := range registries {
		if !usesRegistryConfig(reg, v1beta1.HelmImage) {
			continue
		}
		hosts, ca := containerdPaths(reg, plan.authored)
		if ca != "" {
			data, err := base64.StdEncoding.DecodeString(*reg.CaCrt)
			if err != nil {
				return fmt.Errorf("%w: decode CA bundle for %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(reg.Registry))
			}
			plan.files[ca] = output{kind: kindContainerdCA, path: ca, data: data}
		}
		if hosts != "" {
			plan.files[hosts] = output{kind: kindContainerdHosts, path: hosts, data: encodeContainerdHosts(reg)}
		}
	}
	return nil
}

func encodeContainerdHosts(reg v1beta1.RegistryConfigResource) []byte {
	server := reg.Registry
	if server == "docker.io" {
		server = "registry-1.docker.io"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "server = %q\ncapabilities = [\"pull\", \"resolve\"]\n", string(reg.Scheme)+"://"+server)
	if containerdUsesCA(reg) {
		fmt.Fprintf(&b, "ca = %q\n", caName)
	}
	if reg.Scheme == v1beta1.RegistrySchemeHTTPS && reg.SkipServerVerification != nil && *reg.SkipServerVerification {
		b.WriteString("skip_verify = true\n")
	}
	return []byte(b.String())
}

func containerdUsesCA(reg v1beta1.RegistryConfigResource) bool {
	return reg.Scheme == v1beta1.RegistrySchemeHTTPS && reg.CaCrt != nil
}

func validContainerdTarget(file output) bool {
	name := containerdHosts
	if file.kind == kindContainerdCA {
		name = caName
	}
	host := filepath.Base(filepath.Dir(file.path))
	return host == strings.ToLower(host) && len(validation.ValidateHostIPOrFQDNWithOptionalPort(&host, "registry")) == 0 &&
		file.path == filepath.Join(containerdCertsDir, host, name)
}

func containerdSibling(file output) string {
	name := caName
	if file.kind == kindContainerdCA {
		name = containerdHosts
	}
	return filepath.Join(filepath.Dir(file.path), name)
}
