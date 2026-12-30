package helm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/container"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestHelm(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Helm E2E Suite")
}

const microshiftHealthTimeout = 10 * time.Minute

var auxSvcs *auxiliary.Services

var _ = BeforeSuite(func() {
	auxFuture := e2e.StartAuxServicesAsyncWith(context.Background(), auxiliary.ServiceRegistry)
	_, _, err := e2e.SetupWorkerHarnessWithoutVM()
	auxSvcs = auxFuture.Wait()
	Expect(err).ToNot(HaveOccurred())
})

// microshiftSnapshot is stable for a CI run/shard (E2E_VM_MEMORY_NAMESPACE)
// so it is created once per VM, not once per suite process. Local runs fall
// back to a per-process name. It is always built from the current pristine
// image and validated before use.
var microshiftSnapshot = func() string {
	if ns := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_NAMESPACE")); ns != "" {
		ns = strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
				return r
			case r == '-', r == '_', r == '.':
				return r
			default:
				return '_'
			}
		}, ns)
		return "microshift-" + ns
	}
	return fmt.Sprintf("microshift-%d", os.Getpid())
}()

// ensureMicroshiftSnapshot prepares a VM snapshot with the microshift OS image
// already booted. The OS update is a precondition for the helm tests, not the
// behavior under test, so it is done once per VM instead of once per test.
func ensureMicroshiftSnapshot(harness *e2e.Harness, workerID int) error {
	if _, err := harness.GetVMFromPool(workerID); err != nil {
		return err
	}
	if ok, err := harness.VM.HasSnapshot(microshiftSnapshot); err == nil && ok {
		return nil
	}

	GinkgoWriter.Printf("Preparing microshift snapshot for worker %d\n", workerID)
	if err := harness.SetupVMFromPool(workerID); err != nil {
		return err
	}
	image := util.NewDeviceImageReference(util.DeviceTags.V12).String()
	pullStart := time.Now()
	if _, err := harness.VM.RunSSH([]string{"sudo", "podman", "pull", "--quiet", image}, nil); err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	GinkgoWriter.Printf("Pulled microshift image in %s\n", time.Since(pullStart).Round(time.Second))
	switchStart := time.Now()
	if _, err := harness.VM.RunSSH([]string{"sudo", "bootc", "switch", "--transport", "containers-storage", "--retain", image}, nil); err != nil {
		return fmt.Errorf("bootc switch to %s: %w", image, err)
	}
	GinkgoWriter.Printf("Switched to microshift image in %s\n", time.Since(switchStart).Round(time.Second))
	if err := harness.RebootVMAndWaitForSSH(15*time.Second, 5); err != nil {
		return err
	}
	// On its first boot, microshift pulls the images of its own workloads, and
	// its greenboot check waits for all of them to run.
	start := time.Now()
	if err := e2e.WaitForGreenbootHealthcheck(harness.VM, microshiftHealthTimeout); err != nil {
		return err
	}
	GinkgoWriter.Printf("Microshift was healthy %s after the reboot\n", time.Since(start).Round(time.Second))
	if out, err := harness.VM.RunSSH([]string{"sudo", "cat", "/var/log/microshift-copy-images.log"}, nil); err == nil {
		GinkgoWriter.Printf("MicroShift image copy log:\n%s\n", out.String())
	}
	if out, err := harness.VM.RunSSH([]string{"sudo", "systemctl", "show", "microshift", "greenboot-healthcheck", "-p", "Id", "-p", "ActiveEnterTimestamp", "-p", "ExecMainStartTimestamp", "-p", "ExecMainExitTimestamp"}, nil); err == nil {
		GinkgoWriter.Printf("MicroShift service timing:\n%s\n", out.String())
	}
	// Verify the booted image before capturing it; a failed switch must not
	// produce a snapshot that later tests silently reuse.
	statusOut, err := harness.VM.RunSSH([]string{"sudo", "bootc", "status", "--json"}, nil)
	if err != nil {
		return fmt.Errorf("read bootc status after microshift switch: %w", err)
	}
	var host container.BootcHost
	if err := json.Unmarshal(statusOut.Bytes(), &host); err != nil {
		return fmt.Errorf("parse bootc status: %w", err)
	}
	if booted := host.GetBootedImage(); booted != image {
		return fmt.Errorf("microshift snapshot booted image %q, expected %q", booted, image)
	}
	if !Eventually(func() bool {
		out, err := harness.VM.RunSSH([]string{"sudo", "systemctl", "is-active", "microshift"}, nil)
		return err == nil && strings.TrimSpace(out.String()) == "active"
	}).WithTimeout(5 * time.Minute).WithPolling(2 * time.Second).Should(BeTrue()) {
		return fmt.Errorf("microshift did not become active after switching to %s", image)
	}
	// Leave the snapshot with no agent identity so each test enrolls fresh.
	if _, err := harness.VM.RunSSH([]string{"sudo", "systemctl", "stop", "flightctl-agent"}, nil); err != nil {
		return fmt.Errorf("stop flightctl-agent before microshift snapshot: %w", err)
	}
	if _, err := harness.VM.RunSSH([]string{"sudo", "rm", "-rf", "/var/lib/flightctl/*"}, nil); err != nil {
		return err
	}
	if _, err := harness.VM.RunSSH([]string{"sudo", "journalctl", "--rotate"}, nil); err != nil {
		return err
	}
	// Bake persistent journald into the snapshot so each spec does not pay
	// the journald restart cost.
	if err := configurePersistentJournaldForHelmDiagnostics(harness); err != nil {
		return fmt.Errorf("configure persistent journald for microshift snapshot: %w", err)
	}
	return harness.VM.CreateSnapshot(microshiftSnapshot)
}

var _ = BeforeEach(func() {
	// Get the harness and context directly - no package-level variables
	workerID := GinkgoParallelProcess()
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()

	GinkgoWriter.Printf("🔄 [BeforeEach] Worker %d: Setting up test with VM from pool\n", workerID)

	// Create test-specific context for proper tracing
	ctx := util.StartSpecTracerForGinkgo(suiteCtx)

	// Set the test context in the harness
	harness.SetTestContext(ctx)

	// Most helm tests use the microshift-ready snapshot. The error-handling
	// spec starts on the base image because its first assertion verifies the
	// missing-helm-dependency failure; it updates to microshift later itself.
	snapshot := microshiftSnapshot
	if CurrentSpecReport().LeafNodeText == "should validate helm application error handling across multiple failure scenarios" {
		snapshot = "pristine"
	}
	if snapshot == microshiftSnapshot {
		// Not in BeforeSuite: that runs in every process, also in those that get
		// none of the specs, and two booting microshift VMs slow each other down.
		Expect(ensureMicroshiftSnapshot(harness, workerID)).To(Succeed())
	}
	err := harness.SetupVMFromSnapshotAndStartAgent(workerID, snapshot)
	Expect(err).ToNot(HaveOccurred())
	if snapshot == "pristine" {
		// The microshift snapshot already has persistent journald baked in.
		if err := configurePersistentJournaldForHelmDiagnostics(harness); err != nil {
			GinkgoWriter.Printf("Warning: persistent journal setup failed; continuing without persistent Helm diagnostics: %v\n", err)
		}
	}

	GinkgoWriter.Printf("✅ [BeforeEach] Worker %d: Test setup completed\n", workerID)
})

var _ = AfterEach(func() {
	workerID := GinkgoParallelProcess()
	GinkgoWriter.Printf("🔄 [AfterEach] Worker %d: Cleaning up test resources\n", workerID)

	// Get the harness and context directly - no shared variables needed
	harness := e2e.GetWorkerHarness()
	suiteCtx := e2e.GetWorkerContext()

	// Capture logs if test failed
	captureHelmFailureDiagnostics(harness)
	harness.PrintAgentLogsIfFailed()
	harness.CaptureDeploymentLogsIfFailed()

	// Clean up test resources BEFORE switching back to suite context
	// This ensures we use the correct test ID for resource cleanup
	err := harness.CleanUpAllTestResources()
	Expect(err).ToNot(HaveOccurred())

	// Now restore suite context for any remaining cleanup operations
	harness.SetTestContext(suiteCtx)

	GinkgoWriter.Printf("✅ [AfterEach] Worker %d: Test cleanup completed\n", workerID)
})
