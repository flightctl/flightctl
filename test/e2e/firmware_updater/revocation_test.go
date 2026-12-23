//go:build firmware_e2e

package firmware_updater_test

import (
	"context"
	"reflect"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/updatercatalog"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func (c *catalogFixture) revoke(ctx context.Context, release updatercatalog.ReleaseBinding, reason string) policy.Tombstone {
	GinkgoHelper()
	binding := catalogPolicyBinding(release)
	c.config.Releases = slices.DeleteFunc(c.config.Releases, func(candidate updatercatalog.ReleaseBinding) bool {
		return candidate.Name == release.Name && candidate.Version == release.Version
	})
	c.config.Revocations = append(c.config.Revocations, updatercatalog.Revocation{
		Name: binding.Name, Version: binding.Version, DescriptorDigest: binding.DescriptorDigest, Reason: reason,
	})
	return policy.Tombstone{
		Name: binding.Name, Version: binding.Version, DescriptorDigest: binding.DescriptorDigest,
		Reason: reason, Revision: c.activate(ctx),
	}
}

func verifyRevokedPolicyRetention(ctx context.Context, catalog *catalogFixture) {
	GinkgoHelper()
	harness := e2e.GetWorkerHarness()

	By("Enrolling a device with approved intent and recording the first policy")
	release := newCatalogRelease("catalog-" + harness.GetTestIDFromContext())
	catalog.approve(release)
	revision := catalog.activate(ctx)
	deviceID := enrollWithFirmwareIntent(ctx, harness, firmwareIntent(release))
	_, document := baselinePolicy(harness, revision, release)
	baseline, err := harness.GetDevice(deviceID)
	Expect(err == nil && baseline != nil && baseline.Spec != nil && baseline.Spec.Firmware != nil).To(BeTrue(), "record the accepted firmware intent")

	By("Revoking the selected release in the next catalog revision")
	tombstone := catalog.revoke(ctx, release, "revoked by the catalog administrator")
	// Revocation preserves binding history and adds a tombstone to the policy.
	expected, err := policy.New(tombstone.Revision, document.Bindings, append(document.Tombstones, tombstone))
	Expect(err).NotTo(HaveOccurred())
	view := waitForPolicy(harness, expected.Revision, expected.Digest)
	assertPolicyTombstone(view, tombstone)

	By("Restarting the agent and waiting for a fresh heartbeat")
	fileIdentity := retainedPolicyFileIdentity(ctx, harness)
	Expect(harness.RestartFlightCtlAgent()).To(Succeed())
	Eventually(func(g Gomega) {
		out, err := harness.VM.RunSSHContext(ctx,
			[]string{"systemctl", "show", "--property=StatusText", "--value", util.FLIGHTCTL_AGENT_SERVICE}, nil)
		g.Expect(err == nil).To(BeTrue(), "read the restarted agent's connectivity status")
		g.Expect(strings.TrimSpace(out.String()) == "Connected").To(BeTrue(), "the restarted agent should complete bootstrap")
	}, util.LONG_TIMEOUT, util.POLLING).Should(Succeed())
	// Sample after the restarted process reports connectivity. A heartbeat
	// queued by the old process could advance last seen during restart.
	seen, err := harness.Client.GetDeviceLastSeenWithResponse(ctx, deviceID)
	Expect(err == nil && seen != nil && seen.JSON200 != nil).To(BeTrue(), "record last seen after the restarted agent reconnects")
	Eventually(func(g Gomega) {
		current, err := harness.Client.GetDeviceLastSeenWithResponse(ctx, deviceID)
		g.Expect(err == nil && current != nil && current.JSON200 != nil).To(BeTrue(), "read the device heartbeat")
		g.Expect(current.JSON200.LastSeen.After(seen.JSON200.LastSeen)).To(BeTrue(), "wait for agent activity after restart")
		device, err := harness.GetDevice(deviceID)
		g.Expect(err == nil && device != nil && device.Status != nil).To(BeTrue(), "read post-restart device status")
		g.Expect(device.Status.Summary.Status).To(Equal(v1beta1.DeviceSummaryStatusOnline))
	}, util.LONG_TIMEOUT, util.POLLING).Should(Succeed())

	By("Verifying that the agent kept the same receipt and the device kept its intent")
	after, err := readRetainedPolicy(harness)
	Expect(err).NotTo(HaveOccurred())
	Expect(after.Revision).To(Equal(expected.Revision))
	Expect(after.Digest).To(Equal(expected.Digest))
	assertPolicyTombstone(after, tombstone)
	// A new download could produce the same digest. Check that the receipt file
	// itself survived restart without replacement.
	Expect(retainedPolicyFileIdentity(ctx, harness)).To(Equal(fileIdentity))
	current, err := harness.GetDevice(deviceID)
	Expect(err == nil && current != nil && current.Spec != nil).To(BeTrue(), "read device intent after restart")
	Expect(reflect.DeepEqual(current.Spec.Firmware, baseline.Spec.Firmware)).To(BeTrue(), "revocation and restart must preserve the accepted firmware intent")
}

func assertPolicyTombstone(view policy.View, expected policy.Tombstone) {
	GinkgoHelper()
	document, err := policy.Decode(view)
	Expect(err).NotTo(HaveOccurred())
	Expect(slices.Contains(document.Tombstones, expected)).To(BeTrue(), "retained policy must include the selected release tombstone")
}

func retainedPolicyFileIdentity(ctx context.Context, harness *e2e.Harness) string {
	GinkgoHelper()
	out, err := harness.VM.RunSSHContext(ctx,
		[]string{"sudo", "stat", "--format=%i:%y", retainedPolicyPath}, nil)
	Expect(err == nil).To(BeTrue(), "read retained policy inode and modification time")
	identity := strings.TrimSpace(out.String())
	Expect(identity).NotTo(BeEmpty())
	return identity
}
