package domain

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/getkin/kin-openapi/openapi3"
)

const maxPrivateBase64CertificateLength = 20 * 1024 * 1024

var (
	privateRegistryScopeRegexp  = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	privateConsumerDigestRegexp = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ValidateConfigResources validates rendered configuration intent and collection-wide identities.
func ValidateConfigResources(resources []ConfigResource) []error {
	return validatePrivateConfigResources(resources, false)
}

// ValidateConfigResourcesInternal validates rendered configuration that may
// include internal firmware consumer bindings.
func ValidateConfigResourcesInternal(resources []ConfigResource) []error {
	return validatePrivateConfigResources(resources, true)
}

func validatePrivateConfigResources(resources []ConfigResource, internal bool) []error {
	var errs []error
	names, endpoints := map[string]bool{}, map[string]bool{}
	for i, resource := range resources {
		for _, err := range resource.validate(internal) {
			errs = append(errs, fmt.Errorf("configResources[%d]: %w", i, err))
		}
		var name string
		kind, _ := resource.Discriminator()
		switch kind {
		case string(PrivateRegistry):
			registry, err := resource.AsPrivateRegistryConfigResource()
			if err != nil {
				continue
			}
			name = registry.Name
			if endpoints[registry.Registry] {
				errs = append(errs, fmt.Errorf("configResources[%d].registry must be unique", i))
			}
			endpoints[registry.Registry] = true
		case string(PrivateHttpConfigResourceTypeHttp):
			repository, err := resource.AsPrivateHttpConfigResource()
			if err != nil {
				continue
			}
			name = repository.Name
		default:
			continue
		}
		if names[name] {
			errs = append(errs, fmt.Errorf("configResources[%d].name must be unique", i))
		}
		names[name] = true
	}
	return errs
}

func (resource PrivateConfigResource) Validate() []error {
	return resource.validate(false)
}

// AsRegistryConfigResource returns the private registry union member.
func (resource PrivateConfigResource) AsRegistryConfigResource() (RegistryConfigResource, error) {
	return resource.AsPrivateRegistryConfigResource()
}

// ValidateInternal validates an internal rendered resource, including the
// firmware consumer binding that is absent from the public schema.
func (resource PrivateConfigResource) ValidateInternal() []error {
	return resource.validate(true)
}

func (resource PrivateConfigResource) validate(internal bool) []error {
	kind, _ := resource.Discriminator()
	var errs []error
	switch kind {
	case string(PrivateRegistry):
		registry, err := resource.AsPrivateRegistryConfigResource()
		if err != nil {
			return []error{errors.New("registry resource has invalid field types")}
		}
		errs = registry.Validate()
	case string(PrivateHttpConfigResourceTypeHttp):
		repository, err := resource.AsPrivateHttpConfigResource()
		if err != nil {
			return []error{errors.New("http resource has invalid field types")}
		}
		if repository.Name != "http:"+repository.Repository {
			errs = append(errs, errors.New("name must equal http: followed by the Repository name"))
		}
		u, err := url.Parse(repository.Url)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, errors.New("url must be an HTTPS Repository base URL"))
		}
		if cfg := repository.HttpConfig; cfg != nil && cfg.SkipServerVerification != nil && *cfg.SkipServerVerification {
			errs = append(errs, errors.New("httpConfig must verify the server certificate"))
		}
		if internal {
			if repository.Consumer == nil {
				errs = append(errs, errors.New("consumer is required for internal firmware resources"))
				break
			}
			if repository.Consumer.Type != PrivateHttpConfigResourceConsumerTypeFirmware {
				errs = append(errs, errors.New("consumer type must be firmware"))
			}
			if !privateConsumerDigestRegexp.MatchString(repository.Consumer.IntentDigest) {
				errs = append(errs, errors.New("consumer intentDigest must be a sha256 digest"))
			}
			if !privateConsumerDigestRegexp.MatchString(repository.Consumer.DescriptorDigest) {
				errs = append(errs, errors.New("consumer descriptorDigest must be a sha256 digest"))
			}
		}
	default:
		return []error{errors.New("type must be registry or http")}
	}
	var value any
	if err := json.Unmarshal(resource.union, &value); err != nil {
		return append(errs, errors.New("configuration resource must be a JSON object"))
	}
	spec, err := getPrivateSpec()
	schemaName := "PrivateConfigResource"
	if !internal {
		spec, err = v1beta1.GetSpec()
		schemaName = "ConfigResource"
	}
	if err != nil {
		return append(errs, errors.New("configuration resource schema unavailable"))
	}
	if err := spec.Components.Schemas[schemaName].Value.VisitJSON(value); err != nil {
		var schemaErr *openapi3.SchemaError
		path := "resource"
		if errors.As(err, &schemaErr) && len(schemaErr.JSONPointer()) > 0 {
			path = strings.Join(schemaErr.JSONPointer(), ".")
		}
		errs = append(errs, fmt.Errorf("%s does not match the configuration resource schema", path))
	}
	return errs
}

func (resource PrivateRegistryConfigResource) Validate() []error {
	var errs []error
	add := func(field, reason string) { errs = append(errs, fmt.Errorf("%s %s", field, reason)) }
	if resource.Type != PrivateRegistry {
		add("type", "must be registry")
	}
	if resource.Name == "" || resource.Name != "registry:"+resource.Registry {
		add("name", "must equal registry: followed by the normalized endpoint")
	}
	if resource.Registry != strings.ToLower(resource.Registry) || len(validation.ValidateHostIPOrFQDNWithOptionalPort(&resource.Registry, "registry")) != 0 {
		add("registry", "must be a normalized host with an optional valid port")
	}
	if resource.Scheme != PrivateRegistrySchemeHTTP && resource.Scheme != PrivateRegistrySchemeHTTPS {
		add("scheme", "must be https or http")
	}
	if resource.SkipServerVerification == nil {
		add("skipServerVerification", "is required")
	}
	if len(resource.Access) == 0 {
		add("access", "must be nonempty")
	}
	for i, access := range resource.Access {
		path := fmt.Sprintf("access[%d]", i)
		if access.Scope == nil {
			add(path+".scope", "is required")
		} else if *access.Scope != "" && !privateRegistryScopeRegexp.MatchString(*access.Scope) {
			add(path+".scope", "must be a relative OCI repository path or the empty string")
		}
		if len(access.Consumers) == 0 {
			add(path+".consumers", "must be nonempty")
		}
		for j, consumer := range access.Consumers {
			switch consumer.Type {
			case v1beta1.Container, v1beta1.HelmChart, v1beta1.HelmImage, v1beta1.Os:
			default:
				add(fmt.Sprintf("%s.consumers[%d].type", path, j), "must be container, helm-chart, helm-image or os")
			}
		}
		if access.Authentication != nil {
			kind, err := access.Authentication.Discriminator()
			auth, decodeErr := access.Authentication.AsDockerAuth()
			if err != nil || kind != "docker" || decodeErr != nil {
				add(path+".authentication", "must be valid docker authentication")
			} else {
				if len(auth.Username) < 1 || len(auth.Username) > 256 {
					add(path+".authentication.username", "must contain 1 to 256 characters")
				}
				if len(auth.Password) < 1 || len(auth.Password) > 8192 {
					add(path+".authentication.password", "must contain 1 to 8192 characters")
				}
			}
		}
	}
	if resource.CaCrt != nil && !validPrivateRegistryCABundle(*resource.CaCrt) {
		add("ca.crt", "must be a base64-encoded PEM certificate bundle")
	}
	return errs
}

func validPrivateRegistryCABundle(encoded string) bool {
	if len(encoded) == 0 || len(encoded) > maxPrivateBase64CertificateLength {
		return false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	count := 0
	for data = bytes.TrimSpace(data); len(data) > 0; data = bytes.TrimSpace(data) {
		if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return false
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) > 0 {
			return false
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return false
		}
		count++
		data = rest
	}
	return count > 0
}
