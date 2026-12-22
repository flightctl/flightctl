package firmware

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/executer"
)

func acquisitionGrant(d *policy.ReleaseDescriptor, action phaseAction, source *phaseSource, local config.UpdaterAccessPolicy) (*policy.AccessGrant, error) {
	if d.Access == nil || d.Access.Prepare == nil || action != phasePrepare || !d.AcquisitionContinuation {
		return nil, errors.New("release does not authorize acquisition prepare")
	}
	grant := &policy.AccessGrant{}
	if source == nil {
		return grant, nil
	}
	if source.binding == nil || source.file != nil {
		return nil, errors.New("acquisition requires a private Repository binding")
	}
	maximum := d.Access.Prepare
	if !maximum.WorkspaceWrite {
		return nil, errors.New("acquisition workspace is outside the approved release grant")
	}
	grant.WorkspaceWrite = true
	for _, entry := range source.binding.Sources {
		if !slices.Contains(maximum.NetworkRepositories, entry.Repository) ||
			(entry.Auth != nil && !slices.Contains(maximum.CredentialRepositories, entry.Repository)) {
			return nil, errors.New("acquisition Repository is outside the approved release grant")
		}
		grant.NetworkRepositories = append(grant.NetworkRepositories, entry.Repository)
		if entry.Auth != nil {
			grant.CredentialRepositories = append(grant.CredentialRepositories, entry.Repository)
		}
	}
	if !validRequestedRepositories(grant.NetworkRepositories) || deniedGrant(grant, local.Prepare) != "" {
		return nil, errors.New("acquisition Repository is outside the local prepare grant")
	}
	return grant, nil
}

func prepareAcquisitionInput(ctx context.Context, binding firmwaretransport.Binding, grant *policy.AccessGrant, id phaseIdentity, record phaseRecord, workspace string, workspaceBytes int64,
	qualifiedLauncherDigest string, rw fileio.Reader, checkWorkspace func(string) error) ([]byte, *executer.PhaseAcquisitionSpec, error) {
	if record.Acquisition == nil || !slices.Equal(record.Acquisition.Repositories, grant.NetworkRepositories) {
		return nil, nil, errors.New("private Repository binding differs from the durably selected sources")
	}
	digest, err := firmwaretransport.IdentityDigest(binding)
	if err != nil || digest != id.SourceIdentityDigest {
		return nil, nil, errors.New("private Repository binding differs from the pinned source identity")
	}
	if checkWorkspace == nil {
		checkWorkspace = executer.CheckAcquisitionWorkspace
	}
	if err := checkWorkspace(workspace); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	input := firmwaretransport.AcquisitionInput{Binding: binding, Dial: make(map[string][]netip.Addr), WorkspaceBytes: workspaceBytes}
	spec := &executer.PhaseAcquisitionSpec{AttemptID: id.AttemptID, WorkspaceRoot: workspace, LauncherDigest: qualifiedLauncherDigest}
	for _, source := range binding.Sources {
		base, err := firmwaretransport.CanonicalURL(source.URL)
		if err != nil {
			return nil, nil, err
		}
		addresses, err := resolveAcquisitionHost(ctx, base.Hostname())
		if err != nil {
			return nil, nil, err
		}
		input.Dial[source.Repository] = addresses
		port := uint64(443)
		if value := base.Port(); value != "" {
			parsed, err := strconv.ParseUint(value, 10, 16)
			if err != nil {
				return nil, nil, fmt.Errorf("parse acquisition Repository port: %w", err)
			}
			if parsed == 0 {
				return nil, nil, errors.New("invalid acquisition Repository port")
			}
			port = parsed
		}
		for _, addr := range addresses {
			spec.Destinations = append(spec.Destinations, netip.AddrPortFrom(addr, uint16(port)))
		}
		if len(spec.Destinations) > firmwaretransport.MaxAcquisitionEndpoints {
			return nil, nil, errors.New("acquisition destination count exceeds its bound")
		}
	}
	if slices.ContainsFunc(binding.Sources, func(s firmwaretransport.Source) bool { return s.CACrt == "" }) {
		var err error
		input.SystemTrust, err = acquisitionSystemTrust(rw)
		if err != nil {
			return nil, nil, err
		}
	}
	slices.SortFunc(spec.Destinations, netip.AddrPort.Compare)
	spec.Destinations = slices.Compact(spec.Destinations)
	data, err := input.Marshal()
	return data, spec, err
}

func acquisitionSystemTrust(rw fileio.Reader) ([]byte, error) {
	const caBundlePath = "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"
	data, err := rw.ReadFileLimited(caBundlePath, firmwaretransport.MaxSystemTrustBytes)
	if err != nil {
		return nil, errors.New("acquisition system trust bundle is unavailable")
	}
	return data, nil
}

func resolveAcquisitionHost(ctx context.Context, host string) ([]netip.Addr, error) {
	if literal, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{literal.Unmap()}, nil
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host+".")
	if err != nil || len(addresses) == 0 || len(addresses) > firmwaretransport.MaxAcquisitionEndpoints {
		return nil, errors.New("acquisition Repository host has no bounded address resolution")
	}
	for i := range addresses {
		addresses[i] = addresses[i].Unmap()
	}
	slices.SortFunc(addresses, netip.Addr.Compare)
	return slices.Compact(addresses), nil
}
