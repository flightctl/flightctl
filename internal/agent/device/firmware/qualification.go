package firmware

import (
	"math"
	"slices"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/systeminfo"
	"github.com/flightctl/flightctl/internal/domain"
)

type qualificationIdentity struct {
	image, bootStack, security, toolchain, trust, recovery string
	agent, runner, rollbackAgent                           string
}

func (i qualificationIdentity) complete() bool {
	return i.image != "" && i.bootStack != "" && i.security != "" &&
		i.toolchain != "" && i.trust != "" && i.recovery != "" &&
		i.agent != "" && i.runner != "" && i.rollbackAgent != ""
}

type qualificationBudgets struct {
	artifactBytes, items, itemBytes, signatureBytes, certificates int64
	asn1Depth, asn1Nodes, scratchBytes, opensslSeconds            int64
	bootRetries, reconnectSeconds                                 int64
}

func (b qualificationBudgets) valid() bool {
	for _, value := range []int64{b.artifactBytes, b.items, b.itemBytes, b.signatureBytes,
		b.certificates, b.asn1Depth, b.asn1Nodes, b.scratchBytes, b.opensslSeconds, b.bootRetries, b.reconnectSeconds} {
		if value <= 0 {
			return false
		}
	}
	return b.itemBytes <= b.artifactBytes && b.signatureBytes <= b.itemBytes &&
		b.asn1Depth <= b.asn1Nodes &&
		b.opensslSeconds <= math.MaxInt64/int64(time.Second) &&
		b.reconnectSeconds <= math.MaxInt64/int64(time.Second)
}

type qualificationProfile struct {
	name, revision, compatible string
	allowDMIFallback           bool
	host                       systeminfo.FirmwareHostInfo
	identity                   qualificationIdentity
	updater                    domain.FirmwareSupportedUpdater
	budgets                    qualificationBudgets
}

type qualificationEvidence struct {
	bootID   string
	identity qualificationIdentity
	updaters []domain.FirmwareSupportedUpdater
}

func (p qualificationProfile) matchesBoard(h systeminfo.FirmwareHostInfo) bool {
	if len(h.BoardCompatible) == 0 {
		return p.allowDMIFallback && p.host.Carrier == h.Carrier && p.host.SKU == h.SKU
	}
	return p.compatible != "" && slices.Contains(h.BoardCompatible, p.compatible)
}

func (p qualificationProfile) qualified(h systeminfo.FirmwareHostInfo, evidence qualificationEvidence) bool {
	return evidence.bootID == h.BootID && p.name != "" && p.revision != "" && p.host.Carrier == h.Carrier &&
		p.host.SKU == h.SKU && p.host.OSID == h.OSID && p.host.OSVersion == h.OSVersion &&
		p.host.KernelRelease == h.KernelRelease && p.host.FirmwareBuild == h.FirmwareBuild &&
		p.budgets.valid() && p.identity.complete() && p.identity == evidence.identity
}

func (p qualificationProfile) approvedUpdater(evidence qualificationEvidence) (domain.FirmwareSupportedUpdater, bool) {
	for _, updater := range evidence.updaters {
		if updater.Name != "" && updater.Version != "" && updater.BuildDigest != "" &&
			updater.SchemaDigest != "" && updater.Protocol == 1 &&
			updater.Name == p.updater.Name && updater.Version == p.updater.Version &&
			updater.Protocol == p.updater.Protocol && updater.BuildDigest == p.updater.BuildDigest &&
			updater.SchemaDigest == p.updater.SchemaDigest {
			return updater, true
		}
	}
	return domain.FirmwareSupportedUpdater{}, false
}
