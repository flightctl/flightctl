// Package firmwaretransport defines the private Repository binding shared by the renderer and updater.
package firmwaretransport

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/flightctl/flightctl/internal/firmwarepolicy"
)

const (
	Version         = "firmware-transport/v1"
	MaxBindingBytes = 1 << 20
)

type Binding struct {
	APIVersion string   `json:"apiVersion"`
	Sources    []Source `json:"sources"`
}

type Source struct {
	Repository string `json:"repository"`
	URL        string `json:"url"`
	CACrt      string `json:"caCrt,omitempty"`
	Auth       *Auth  `json:"auth,omitempty"`
}

type Auth struct {
	Modes    []string `json:"modes"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
	Token    string   `json:"token,omitempty"`
	TLSCrt   string   `json:"tlsCrt,omitempty"`
	TLSKey   string   `json:"tlsKey,omitempty"`
}

var (
	repositoryNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	hostLabelPattern      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// ValidRepositoryName reports whether name can identify a Repository in a private binding.
func ValidRepositoryName(name string) bool { return repositoryNamePattern.MatchString(name) }

// Decode validates a bounded private binding and returns its canonical values.
func Decode(data []byte) (Binding, error) {
	var binding Binding
	if len(data) > MaxBindingBytes || jsonv2.Unmarshal(data, &binding, jsonv2.RejectUnknownMembers(true)) != nil {
		return Binding{}, errors.New("invalid firmware transport document")
	}
	return normalize(binding)
}

// Canonicalize returns the bounded, deterministic wire representation of binding.
func Canonicalize(binding Binding) ([]byte, error) {
	canonical, err := normalize(binding)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(canonical)
	if err != nil || len(data) > MaxBindingBytes {
		return nil, errors.New("firmware transport document exceeds its bound")
	}
	return data, nil
}

// IdentityDigest binds the authorized source locations and trust, excluding credentials.
func IdentityDigest(binding Binding) (string, error) {
	canonical, err := normalize(binding)
	if err != nil {
		return "", err
	}
	type sourceIdentity struct {
		Repository string   `json:"repository"`
		URL        string   `json:"url"`
		CA         string   `json:"ca,omitempty"`
		AuthModes  []string `json:"authModes,omitempty"`
	}
	identity := struct {
		APIVersion string           `json:"apiVersion"`
		Sources    []sourceIdentity `json:"sources"`
	}{APIVersion: Version, Sources: make([]sourceIdentity, 0, len(canonical.Sources))}
	for _, source := range canonical.Sources {
		src := sourceIdentity{Repository: source.Repository, URL: source.URL}
		if source.CACrt != "" {
			certificates, err := base64.StdEncoding.DecodeString(source.CACrt)
			if err != nil {
				return "", fmt.Errorf("firmware Repository %q has an invalid CA bundle: %w", source.Repository, err)
			}
			src.CA = firmwarepolicy.Hash(certificates)
		}
		if source.Auth != nil {
			src.AuthModes = source.Auth.Modes
		}
		identity.Sources = append(identity.Sources, src)
	}
	data, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	return firmwarepolicy.Hash(data), nil
}

func normalize(binding Binding) (Binding, error) {
	if binding.APIVersion != Version || len(binding.Sources) == 0 {
		return Binding{}, errors.New("invalid firmware transport version or empty source set")
	}
	canonical := Binding{APIVersion: Version, Sources: slices.Clone(binding.Sources)}
	slices.SortFunc(canonical.Sources, func(a, b Source) int { return strings.Compare(a.Repository, b.Repository) })
	for i := range canonical.Sources {
		source := &canonical.Sources[i]
		if !ValidRepositoryName(source.Repository) || (i > 0 && canonical.Sources[i-1].Repository == source.Repository) {
			return Binding{}, errors.New("invalid or duplicate firmware Repository name")
		}
		canonicalURL, err := CanonicalURL(source.URL)
		if err != nil {
			return Binding{}, fmt.Errorf("firmware Repository %q: %w", source.Repository, err)
		}
		source.URL = canonicalURL.String()
		if source.CACrt != "" {
			ca, err := base64.StdEncoding.DecodeString(source.CACrt)
			if err != nil || !x509.NewCertPool().AppendCertsFromPEM(ca) {
				return Binding{}, fmt.Errorf("firmware Repository %q has an invalid CA bundle", source.Repository)
			}
			source.CACrt = base64.StdEncoding.EncodeToString(ca)
		}
		if source.Auth != nil {
			auth, err := normalizeAuth(*source.Auth)
			if err != nil {
				return Binding{}, fmt.Errorf("firmware Repository %q: %w", source.Repository, err)
			}
			source.Auth = &auth
		}
	}
	return canonical, nil
}

func normalizeAuth(auth Auth) (Auth, error) {
	var modes []string
	if auth.Username != "" || auth.Password != "" {
		if auth.Username == "" || auth.Password == "" || strings.Contains(auth.Username, ":") || auth.Token != "" ||
			strings.ContainsFunc(auth.Username, unicode.IsControl) || strings.ContainsFunc(auth.Password, unicode.IsControl) {
			return Auth{}, errors.New("invalid or conflicting basic authentication")
		}
		modes = append(modes, "basic")
	}
	if auth.Token != "" {
		if strings.ContainsFunc(auth.Token, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return Auth{}, errors.New("invalid bearer authentication")
		}
		modes = append(modes, "bearer")
	}
	if auth.TLSCrt != "" || auth.TLSKey != "" {
		cert, certErr := base64.StdEncoding.DecodeString(auth.TLSCrt)
		key, keyErr := base64.StdEncoding.DecodeString(auth.TLSKey)
		if _, err := tls.X509KeyPair(cert, key); certErr != nil || keyErr != nil || err != nil {
			return Auth{}, errors.New("invalid client TLS authentication")
		}
		auth.TLSCrt = base64.StdEncoding.EncodeToString(cert)
		auth.TLSKey = base64.StdEncoding.EncodeToString(key)
		modes = append(modes, "clientTLS")
	}
	if len(modes) == 0 || (auth.Modes != nil && !slices.Equal(modes, auth.Modes)) {
		return Auth{}, errors.New("invalid firmware authentication modes")
	}
	auth.Modes = modes
	return auth, nil
}

// CanonicalURL validates a Repository HTTPS base and normalizes its host, port, and trailing slash.
func CanonicalURL(raw string) (*url.URL, error) {
	invalid := errors.New("invalid HTTPS base URL")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.RawPath != "" ||
		strings.HasSuffix(u.Host, ":") || !validPath(u.Path) {
		return nil, invalid
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" || addr.Is4In6() {
			return nil, invalid
		}
		host = addr.String()
	} else if !validHost(host) {
		return nil, invalid
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, invalid
		}
		port = strconv.FormatUint(n, 10)
	}
	switch {
	case port != "" && port != "443":
		u.Host = net.JoinHostPort(host, port)
	case strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}

func validHost(host string) bool {
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !hostLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}

func validPath(path string) bool {
	if strings.ContainsAny(path, "\\%?#") || strings.Contains(path, "//") || strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
