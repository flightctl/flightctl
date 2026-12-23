package registryconfig

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/userutil"
)

const (
	authName       = "auth.json"
	authMode       = 0o600
	caName         = "ca.crt"
	rootHome       = "/root"
	systemFileMode = 0o644
	systemDirMode  = 0o755
)

var (
	containersConfigDir      = filepath.Dir(consts.ContainersRegistriesConfPath)
	errUnsafeDestinationLeaf = fmt.Errorf("%w: invalid registry output leaf", deviceerrors.ErrUnsafeFileType)
)

// outputKind identifies a native file type written by the handler. The empty
// value is container authentication.
type outputKind string

const (
	kindAuth            outputKind = ""
	kindOSAuth          outputKind = "os-auth"
	kindHelmAuth        outputKind = "helm-auth"
	kindCA              outputKind = "ca"
	kindPolicy          outputKind = "policy"
	kindContainerdHosts outputKind = "containerd-hosts"
	kindContainerdCA    outputKind = "containerd-ca"
)

func (k outputKind) isAuth() bool        { return k == kindAuth || k == kindOSAuth || k == kindHelmAuth }
func (k outputKind) isContainerd() bool  { return k == kindContainerdHosts || k == kindContainerdCA }
func (k outputKind) isNativeTrust() bool { return k == kindCA || k.isContainerd() }

type output struct {
	kind    outputKind
	path    string
	account userutil.Account
	data    []byte
}

func (o output) name() string { return filepath.Base(o.path) }

func (o output) mode() fs.FileMode {
	if o.kind.isAuth() {
		return authMode
	}
	return systemFileMode
}

// owner returns the required ownership of a credential file.
func (o output) owner() *fileio.Ownership {
	switch o.kind {
	case kindAuth:
		return &fileio.Ownership{UID: o.account.UID, GID: o.account.GID}
	case kindOSAuth, kindHelmAuth:
		return &fileio.Ownership{UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}
	default:
		return nil
	}
}

// openOutputDir opens the directory that holds file. It returns a nil anchor
// when only intermediate directories are absent and opts does not create them.
func openOutputDir(rw fileio.ReadWriter, file output, opts destinationOptions) (fileio.Anchor, error) {
	switch file.kind {
	case kindAuth, kindHelmAuth:
		return openDestination(rw, file, opts)
	case kindOSAuth, kindContainerdHosts, kindContainerdCA:
		return openSystemDir(rw, "/etc", filepath.Dir(file.path), file.name(), opts)
	default:
		return openSystemDir(rw, containersConfigDir, filepath.Dir(file.path), file.name(), opts)
	}
}

type desiredOutputs struct {
	files      map[string]output
	authored   config.AuthoredFiles
	helmCharts map[string]client.HelmChartTransport
	helmCAs    map[string]output
	// insecure holds the endpoints that use containers/image insecure mode.
	insecure map[string]bool
	// helmInsecure is the subset required by the runtime during preparation.
	helmInsecure map[string]bool
	// containerdDefaults identifies Helm image endpoints that use default runtime trust.
	containerdDefaults map[string]bool
	runtime            string
	runtimeSpec        *v1beta1.DeviceSpec
	// policySuppressed is set when authored policy owns all registry policy.
	policySuppressed bool
}

type authEntry struct {
	Auth string `json:"auth"`
}

type authGroup struct {
	file    output
	entries map[string]authEntry
}

func (m *manager) plan(ctx context.Context, desired, runtimeSpec *v1beta1.DeviceSpec) (desiredOutputs, error) {
	if err := ctx.Err(); err != nil {
		return desiredOutputs{}, err
	}
	registries, plan, err := planTrust(desired)
	if err != nil {
		return desiredOutputs{}, err
	}
	plan.containerdDefaults = containerdDefaultEndpoints(registries)
	plan.runtimeSpec = runtimeSpec
	plan.runtime, err = m.helmRuntime(ctx, registries, plan)
	if err != nil {
		return desiredOutputs{}, err
	}
	switch plan.runtime {
	case client.CRIRuntimeCRIO:
		err = planCRITrust(registries, &plan)
	case client.CRIRuntimeContainerd:
		err = planContainerdTrust(registries, &plan)
	}
	if err != nil {
		return desiredOutputs{}, err
	}
	if err := m.planAuth(ctx, registries, &plan); err != nil {
		return desiredOutputs{}, err
	}
	return plan, nil
}

func (m *manager) helmRuntime(ctx context.Context, registries []v1beta1.RegistryConfigResource, plan desiredOutputs) (string, error) {
	var needsNative bool
	for _, reg := range registries {
		if !usesRegistryConfig(reg, v1beta1.HelmImage) {
			continue
		}
		_, authoredCA := plan.authored.File(certificatePath(reg.Registry))
		needsCRIO := (reg.CaCrt != nil && !authoredCA) || (transportInsecure(reg) && !plan.policySuppressed)
		hosts, ca := containerdPaths(reg, plan.authored)
		if needsCRIO || hosts != "" || ca != "" {
			needsNative = true
			break
		}
	}
	// Credentials travel with the pull request and work across CRI runtimes.
	if !needsNative {
		return "", nil
	}
	runtime, err := m.detectRuntime(ctx, plan.runtimeSpec)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("%w: detect CRI runtime for Helm image configuration: %w", deviceerrors.ErrInvalidConfigResource, err)
	}
	if runtime != client.CRIRuntimeCRIO && runtime != client.CRIRuntimeContainerd {
		return "", fmt.Errorf("%w: unsupported CRI runtime %q for Helm image configuration", deviceerrors.ErrInvalidConfigResource, runtime)
	}
	return runtime, nil
}

func (m *manager) detectRuntime(ctx context.Context, runtimeSpec *v1beta1.DeviceSpec) (string, error) {
	if m.runtimeInfo == nil {
		return "", fmt.Errorf("runtime lookup is unavailable")
	}
	info, err := m.runtimeInfo(ctx, runtimeSpec)
	if err != nil {
		return "", err
	}
	return info.Name, nil
}

func (m *manager) planAuth(ctx context.Context, registries []v1beta1.RegistryConfigResource, plan *desiredOutputs) error {
	groups, err := m.groupAccess(ctx, registries)
	if err != nil || len(groups) == 0 {
		return err
	}
	rw, err := m.factory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return err
	}
	for _, path := range slices.Sorted(maps.Keys(groups)) {
		group := groups[path]
		if len(group.entries) == 0 {
			continue
		}
		file := group.file
		paths := []string{file.path}
		switch file.kind {
		case kindAuth:
			paths = ContainerAuthPaths(file.account.HomeDir)
		case kindHelmAuth:
			paths = append(paths, consts.RootContainersAuthPath)
		}
		if _, ok := plan.authored.First(paths); ok {
			continue
		}
		if file.kind == kindAuth {
			if err := m.checkResolvedHome(rw, file.account.HomeDir); err != nil {
				return err
			}
		}
		a, err := openOutputDir(rw, file, destinationOptions{readOnly: true, checkParentOwner: true})
		if err != nil {
			return fmt.Errorf("%w: resolve destination: %w", deviceerrors.ErrInvalidConfigResource, err)
		}
		if a != nil {
			_ = a.Close() // The read-only destination check has finished.
		}
		data, err := json.Marshal(struct {
			Auths map[string]authEntry `json:"auths"`
		}{group.entries})
		if err != nil {
			return fmt.Errorf("encode registry authentication: %w", err)
		}
		file.data = data
		plan.files[path] = file
	}
	return nil
}

func planTrust(spec *v1beta1.DeviceSpec) ([]v1beta1.RegistryConfigResource, desiredOutputs, error) {
	registries, err := validateResources(spec.ConfigResources)
	if err != nil {
		return nil, desiredOutputs{}, err
	}
	authored, err := config.NewAuthoredFiles(spec.Config)
	if err != nil {
		return nil, desiredOutputs{}, fmt.Errorf("%w: %w", deviceerrors.ErrInvalidConfigResource, err)
	}
	plan := desiredOutputs{files: make(map[string]output), authored: authored, policySuppressed: policySuppressed(authored)}
	if err := planCertificates(registries, authored, plan.files, v1beta1.Container, v1beta1.Os); err != nil {
		return nil, desiredOutputs{}, err
	}
	if !plan.policySuppressed {
		planPolicy(registries, &plan)
	}
	if err := planHelmTransport(registries, &plan); err != nil {
		return nil, desiredOutputs{}, err
	}
	return registries, plan, nil
}

func validateResources(resources *[]v1beta1.ConfigResource) ([]v1beta1.RegistryConfigResource, error) {
	if resources == nil {
		return nil, nil
	}
	if err := errors.Join(v1beta1.ValidateConfigResourcesInternal(*resources)...); err != nil {
		return nil, fmt.Errorf("%w: %w", deviceerrors.ErrInvalidConfigResource, err)
	}
	registries := make([]v1beta1.RegistryConfigResource, 0, len(*resources))
	for _, resource := range *resources {
		kind, _ := resource.Discriminator()
		if kind != string(v1beta1.Registry) {
			continue // Other resource kinds are consumed by their own reconciler.
		}
		reg, err := resource.AsRegistryConfigResource()
		if err != nil {
			return nil, fmt.Errorf("%w: decode registry resource", deviceerrors.ErrInvalidConfigResource)
		}
		for _, access := range reg.Access {
			for _, consumer := range access.Consumers {
				switch consumer.Type {
				case v1beta1.Container:
				case v1beta1.Os, v1beta1.HelmChart, v1beta1.HelmImage:
					if consumer.User != nil && !consumer.User.IsCurrentProcessUser() && *consumer.User != v1beta1.RootUsername {
						return nil, fmt.Errorf("%w: %s registry consumer requires the system account", deviceerrors.ErrInvalidConfigResource, consumer.Type)
					}
					if consumer.Type == v1beta1.HelmChart && *access.Scope != "" {
						return nil, fmt.Errorf("%w: Helm chart registry access requires registry-wide scope", deviceerrors.ErrInvalidConfigResource)
					}
				default:
					return nil, fmt.Errorf("%w: unsupported registry consumer %q", deviceerrors.ErrInvalidConfigResource, consumer.Type)
				}
			}
		}
		registries = append(registries, reg)
	}
	return registries, nil
}

// planCertificates adds the CA bundle of each endpoint unless its destination
// is authored.
func planCertificates(registries []v1beta1.RegistryConfigResource, authored config.AuthoredFiles, files map[string]output, consumers ...v1beta1.RegistryConfigConsumerType) error {
	for _, reg := range registries {
		if reg.CaCrt == nil || !usesRegistryConfig(reg, consumers...) {
			continue
		}
		if !validEndpointDir(reg.Registry) {
			return fmt.Errorf("%w: invalid registry endpoint %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(reg.Registry))
		}
		data, err := base64.StdEncoding.DecodeString(*reg.CaCrt)
		if err != nil {
			return fmt.Errorf("%w: decode CA bundle for %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(reg.Registry))
		}
		path := certificatePath(reg.Registry)
		if _, ok := authored.File(path); ok {
			continue
		}
		files[path] = output{kind: kindCA, path: path, data: data}
	}
	return nil
}

// planPolicy adds the policy aggregate when any endpoint uses insecure mode.
func planPolicy(registries []v1beta1.RegistryConfigResource, plan *desiredOutputs) {
	for _, reg := range registries {
		if usesRegistryConfig(reg, v1beta1.Container, v1beta1.Os) && transportInsecure(reg) {
			if plan.insecure == nil {
				plan.insecure = make(map[string]bool)
			}
			plan.insecure[reg.Registry] = true
		}
	}
	if len(plan.insecure) == 0 {
		return
	}
	path := consts.ContainersPolicyAggregatePath
	plan.files[path] = output{kind: kindPolicy, path: path, data: encodePolicyAggregate(plan.insecure)}
}

func planCRITrust(registries []v1beta1.RegistryConfigResource, plan *desiredOutputs) error {
	if err := planCertificates(registries, plan.authored, plan.files, v1beta1.HelmImage); err != nil {
		return err
	}
	if plan.policySuppressed {
		return nil
	}
	for _, reg := range registries {
		if usesRegistryConfig(reg, v1beta1.HelmImage) && transportInsecure(reg) {
			if plan.helmInsecure == nil {
				plan.helmInsecure = make(map[string]bool)
			}
			plan.helmInsecure[reg.Registry] = true
		}
	}
	if len(plan.helmInsecure) > 0 {
		if plan.insecure == nil {
			plan.insecure = make(map[string]bool)
		}
		maps.Copy(plan.insecure, plan.helmInsecure)
		path := consts.ContainersPolicyAggregatePath
		plan.files[path] = output{kind: kindPolicy, path: path, data: encodePolicyAggregate(plan.insecure)}
	}
	return nil
}

// policySuppressed reports whether an authored file at the main
// registries.conf or directly in its drop-in directory with a .conf suffix
// exists. Its presence alone makes all registry policy operator-owned; its
// contents are never read.
func policySuppressed(authored config.AuthoredFiles) bool {
	for path := range authored {
		if path == consts.ContainersRegistriesConfPath || (filepath.Dir(path) == consts.ContainersRegistriesConfDir && strings.HasSuffix(path, ".conf")) {
			return true
		}
	}
	return false
}

func planHelmTransport(registries []v1beta1.RegistryConfigResource, plan *desiredOutputs) error {
	for _, reg := range registries {
		if !usesRegistryConfig(reg, v1beta1.HelmChart) {
			continue
		}
		profile := client.HelmChartTransport{
			PlainHTTP:     reg.Scheme == v1beta1.RegistrySchemeHTTP,
			SkipTLSVerify: reg.SkipServerVerification != nil && *reg.SkipServerVerification,
		}
		if !profile.PlainHTTP && !profile.SkipTLSVerify {
			if reg.CaCrt == nil {
				continue
			}
			path := certificatePath(reg.Registry)
			ca, exists := plan.files[path]
			if !exists {
				var data []byte
				var err error
				if file, authored := plan.authored.File(path); authored {
					data, err = file.ContentsDecoded()
				} else {
					data, err = base64.StdEncoding.DecodeString(*reg.CaCrt)
				}
				if err != nil {
					return fmt.Errorf("%w: decode Helm CA bundle for %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(reg.Registry))
				}
				ca = output{kind: kindCA, path: path, data: data}
			}
			if plan.helmCAs == nil {
				plan.helmCAs = make(map[string]output)
			}
			plan.helmCAs[reg.Registry] = ca
		}
		if plan.helmCharts == nil {
			plan.helmCharts = make(map[string]client.HelmChartTransport)
		}
		plan.helmCharts[reg.Registry] = profile
	}
	return nil
}

func usesRegistryConfig(reg v1beta1.RegistryConfigResource, consumers ...v1beta1.RegistryConfigConsumerType) bool {
	for _, access := range reg.Access {
		for _, consumer := range access.Consumers {
			if slices.Contains(consumers, consumer.Type) {
				return true
			}
		}
	}
	return false
}

// transportInsecure maps rendered transport settings to containers/image
// insecure mode, which is also the only way containers/image permits HTTP.
// A CA or credential never relaxes verification.
func transportInsecure(reg v1beta1.RegistryConfigResource) bool {
	return reg.Scheme == v1beta1.RegistrySchemeHTTP || (reg.SkipServerVerification != nil && *reg.SkipServerVerification)
}

// encodePolicyAggregate renders one registries.conf table per endpoint in
// sorted order, so equivalent inputs always produce identical bytes. Endpoints
// are validated host[:port] values, which need no TOML escaping beyond quoting.
func encodePolicyAggregate(insecure map[string]bool) []byte {
	var b strings.Builder
	b.WriteString("# Generated by the Flight Control agent. Local changes are overwritten.\n")
	for _, registry := range slices.Sorted(maps.Keys(insecure)) {
		fmt.Fprintf(&b, "\n[[registry]]\nlocation = %q\ninsecure = true\n", registry)
	}
	return []byte(b.String())
}

// decodePolicyAggregate recovers the endpoints of an aggregate produced by
// encodePolicyAggregate. It returns nil for any other content.
func decodePolicyAggregate(data []byte) map[string]bool {
	insecure := make(map[string]bool)
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "location = "); ok {
			registry, err := strconv.Unquote(value)
			if err != nil {
				return nil
			}
			insecure[registry] = true
		}
	}
	if !bytes.Equal(encodePolicyAggregate(insecure), data) {
		return nil
	}
	return insecure
}

func certificatePath(registry string) string {
	return filepath.Join(consts.ContainersCertsDir, registry, caName)
}

// validEndpointDir reports whether name is usable as a single directory entry.
func validEndpointDir(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// ContainerAuthPaths lists the persistent authored authentication candidates for a container account.
func ContainerAuthPaths(home string) []string {
	return []string{
		filepath.Join(home, consts.ContainersAuthRelativePath),
		filepath.Join(home, ".docker", "config.json"),
	}
}

func (m *manager) groupAccess(ctx context.Context, registries []v1beta1.RegistryConfigResource) (map[string]*authGroup, error) {
	groups := make(map[string]*authGroup)
	accounts := make(map[v1beta1.Username]userutil.Account)
	for _, reg := range registries {
		for _, access := range reg.Access {
			key := reg.Registry
			if *access.Scope != "" {
				key += "/" + *access.Scope
			}
			var entry authEntry
			if access.Authentication != nil {
				credential, err := access.Authentication.AsDockerAuth()
				if err != nil {
					return nil, fmt.Errorf("%w: decode registry authentication", deviceerrors.ErrInvalidConfigResource)
				}
				entry.Auth = base64.StdEncoding.EncodeToString([]byte(credential.Username + ":" + credential.Password))
			}
			for _, consumer := range access.Consumers {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if consumer.Type == v1beta1.Os || consumer.Type == v1beta1.HelmChart {
					file := output{kind: kindOSAuth, path: consts.OSTreeAuthPath}
					if consumer.Type == v1beta1.HelmChart {
						file = output{kind: kindHelmAuth, path: consts.HelmRegistryConfigPath, account: userutil.Account{HomeDir: rootHome}}
					}
					if err := addAccess(groups, file, key, entry); err != nil {
						return nil, err
					}
					continue
				}
				var user v1beta1.Username
				if consumer.Type == v1beta1.HelmImage {
					user = v1beta1.RootUsername
				} else if consumer.User != nil {
					user = *consumer.User
				}
				account, ok := accounts[user]
				if !ok {
					var err error
					account, err = m.lookup(user)
					if err != nil {
						return nil, fmt.Errorf("%w: resolve execution account %q", deviceerrors.ErrInvalidConfigResource, user)
					}
					accounts[user] = account
				}
				if !m.allowedHome(account.HomeDir) {
					return nil, fmt.Errorf("%w: invalid or protected home %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(account.HomeDir))
				}
				file := output{kind: kindAuth, path: filepath.Join(account.HomeDir, consts.ContainersAuthRelativePath), account: account}
				if err := addAccess(groups, file, key, entry); err != nil {
					return nil, err
				}
			}
		}
	}
	return groups, nil
}

func addAccess(groups map[string]*authGroup, file output, key string, entry authEntry) error {
	path := file.path
	group := groups[path]
	if group == nil {
		group = &authGroup{file: file, entries: make(map[string]authEntry)}
		groups[path] = group
	}
	if group.file.account != file.account {
		return fmt.Errorf("%w: conflicting owners for %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(path))
	}
	if entry.Auth != "" {
		if prior, ok := group.entries[key]; ok && prior != entry {
			return fmt.Errorf("%w: conflicting authentication for registry scope %q at %w", deviceerrors.ErrInvalidConfigResource, key, deviceerrors.WithElement(path))
		}
		group.entries[key] = entry
	}
	return nil
}

func (m *manager) allowedHome(home string) bool {
	if !filepath.IsAbs(home) || filepath.Clean(home) != home || home == "/" || strings.ContainsRune(home, 0) {
		return false
	}
	protected := filepath.Clean(m.dataDir)
	return !within(protected, home) && !within(protected, filepath.Join(home, consts.ContainersAuthRelativePath))
}

// checkResolvedHome applies the protected-home check to the directory that a
// home reached through trusted links actually names.
func (m *manager) checkResolvedHome(rw fileio.ReadWriter, home string) error {
	resolved, err := rw.ResolveTrustedPath(home)
	if err != nil {
		return fmt.Errorf("%w: resolve destination: %w", deviceerrors.ErrInvalidConfigResource, err)
	}
	if !m.allowedHome(resolved) {
		return fmt.Errorf("%w: invalid or protected home %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(home))
	}
	return nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// openDirectory keeps each lookup relative to an opened parent, including the
// components leading to a named user's home.
func openDirectory(rw fileio.ReadWriter, path string, readOnly bool) (fileio.Anchor, error) {
	opts := fileio.DirOptions{ReadOnly: readOnly}
	a, err := rw.OpenAnchor("/", opts)
	if err != nil {
		return nil, err
	}
	if path == "/" {
		return a, nil
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		next, err := a.OpenDir(part, opts)
		_ = a.Close() // The child has its own descriptor.
		if err != nil {
			return nil, err
		}
		a = next
	}
	return a, nil
}

// openResolvedDirectory follows only links that root or the agent placed,
// such as /root -> var/roothome on image-mode systems. openDirectory then
// opens the result without following links, so a link added later is refused.
func openResolvedDirectory(rw fileio.ReadWriter, path string, readOnly bool) (fileio.Anchor, error) {
	resolved, err := rw.ResolveTrustedPath(path)
	if err != nil {
		return nil, err
	}
	return openDirectory(rw, resolved, readOnly)
}

type destinationOptions struct {
	create           bool
	readOnly         bool
	checkParentOwner bool
}

// openDestination returns a nil anchor when only the auth subdirectories are absent.
func openDestination(rw fileio.ReadWriter, file output, opts destinationOptions) (fileio.Anchor, error) {
	home := file.account.HomeDir
	rel, err := filepath.Rel(home, filepath.Dir(file.path))
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%w: invalid destination %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(file.path))
	}
	a, err := openResolvedDirectory(rw, home, opts.readOnly)
	if err != nil {
		return nil, err
	}
	owner := file.owner()
	if err := checkDirectoryOwner(a, owner.UID); err != nil {
		_ = a.Close() // Preserve the home validation error.
		return nil, err
	}
	for component := range strings.SplitSeq(rel, "/") {
		if opts.create {
			if err := a.Revalidate(); err != nil {
				_ = a.Close() // Preserve the path validation error.
				return nil, err
			}
		}
		next, err := a.OpenDir(component, fileio.DirOptions{Create: opts.create, Owner: owner})
		_ = a.Close() // OpenDir handles durability before returning.
		if !opts.create && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		a = next
		if opts.checkParentOwner {
			if err := checkDirectoryOwner(a, owner.UID); err != nil {
				_ = a.Close() // Preserve the directory validation error.
				return nil, err
			}
		}
	}
	return checkDestinationFile(a, file.name(), file.path)
}

// openSystemDir opens dir beneath an existing base. It returns a nil anchor
// when a directory beneath base is absent and opts does not create it.
func openSystemDir(rw fileio.ReadWriter, base, dir, name string, opts destinationOptions) (fileio.Anchor, error) {
	rel, err := filepath.Rel(base, dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%w: invalid destination %w", deviceerrors.ErrInvalidConfigResource, deviceerrors.WithElement(dir))
	}
	a, err := openResolvedDirectory(rw, base, opts.readOnly)
	if err != nil {
		return nil, err
	}
	for component := range strings.SplitSeq(rel, "/") {
		if opts.create {
			if err := a.Revalidate(); err != nil {
				_ = a.Close() // Preserve the path validation error.
				return nil, err
			}
		}
		next, err := a.OpenDir(component, fileio.DirOptions{Create: opts.create, Perm: systemDirMode})
		_ = a.Close() // OpenDir handles durability before returning.
		if !opts.create && errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		a = next
	}
	return checkDestinationFile(a, name, filepath.Join(dir, name))
}

// checkDestinationFile returns dir when name is absent or a regular file with
// a single link, and closes dir otherwise.
func checkDestinationFile(dir fileio.Anchor, name, path string) (fileio.Anchor, error) {
	info, err := dir.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && info.IsRegular() && info.Nlink == 1) {
		return dir, nil
	}
	_ = dir.Close() // Preserve the destination validation error.
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: %w", errUnsafeDestinationLeaf, deviceerrors.WithElement(path))
}

func checkDirectoryOwner(dir fileio.Anchor, uid uint32) error {
	info, err := dir.Lstat(".")
	if err != nil {
		return err
	}
	if info.UID != uid {
		return fmt.Errorf("unexpected owner of %w", deviceerrors.WithElement(dir.Path()))
	}
	return nil
}
