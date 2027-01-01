package e2e

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/test/harness/e2e/vm"
)

const (
	greenbootTimeout      = 2 * time.Minute
	greenbootPollInterval = 200 * time.Millisecond
)

// VMPool manages VMs across all test suites
type VMPool struct {
	vms             map[int]vm.TestVMInterface // Regular VMs with snapshots
	freshVMs        map[int]vm.TestVMInterface // Fresh VMs without snapshots
	mutex           sync.RWMutex
	config          VMPoolConfig
	sharedDiskOnce  sync.Once
	sharedDiskError error
}

// VMPoolConfig holds configuration for the VM pool
type VMPoolConfig struct {
	BaseDiskPath string
	TempDir      string
	SSHPortBase  int
}

var (
	globalVMPool *VMPool
	poolOnce     sync.Once
)

// GetOrCreateVMPool returns the global VM pool instance, creating it if necessary
func GetOrCreateVMPool(config VMPoolConfig) *VMPool {
	poolOnce.Do(func() {
		globalVMPool = &VMPool{
			vms:      make(map[int]vm.TestVMInterface),
			freshVMs: make(map[int]vm.TestVMInterface),
			config:   config,
		}
	})

	return globalVMPool
}

// GetVMForWorker returns a VM for the given worker ID, creating it on-demand if it doesn't exist.
// This method supports lazy VM creation to optimize resource usage.
func (p *VMPool) GetVMForWorker(workerID int) (vm.TestVMInterface, error) {
	p.mutex.RLock()
	if vm, exists := p.vms[workerID]; exists {
		p.mutex.RUnlock()
		return vm, nil
	}
	p.mutex.RUnlock()

	// Create new VM for this worker (outside of lock)
	newVM, err := p.createVMForWorker(workerID)
	if err != nil {
		return nil, fmt.Errorf("failed to create VM for worker %d: %w", workerID, err)
	}

	// Lock only when accessing the map
	p.mutex.Lock()
	defer p.mutex.Unlock()

	// Double-check after acquiring write lock in case another goroutine created it
	if vm, exists := p.vms[workerID]; exists {
		// Another goroutine created the VM while we were creating ours
		// Clean up our VM and return the existing one
		if cleanupErr := newVM.ForceDelete(); cleanupErr != nil {
			// Log cleanup error but don't fail the operation
			fmt.Printf("⚠️  [VMPool] Worker %d: Failed to cleanup redundant VM: %v\n", workerID, cleanupErr)
		}
		return vm, nil
	}

	p.vms[workerID] = newVM
	return newVM, nil
}

// GetFreshVMForWorker returns a fresh VM without snapshots for the given worker ID.
// Fresh VMs use qcow2 overlays (like regular VMs) but don't support snapshot/revert.
// This is useful for tests that need clean VMs without snapshot complexity or where snapshot revert causes issues.
func (p *VMPool) GetFreshVMForWorker(workerID int) (vm.TestVMInterface, error) {
	p.mutex.RLock()
	if vm, exists := p.freshVMs[workerID]; exists {
		p.mutex.RUnlock()
		return vm, nil
	}
	p.mutex.RUnlock()

	// Create new fresh VM for this worker (outside of lock)
	newVM, err := p.createFreshVMForWorker(workerID)
	if err != nil {
		return nil, fmt.Errorf("failed to create fresh VM for worker %d: %w", workerID, err)
	}

	// Lock only when accessing the map
	p.mutex.Lock()
	defer p.mutex.Unlock()

	// Double-check after acquiring write lock in case another goroutine created it
	if vm, exists := p.freshVMs[workerID]; exists {
		// Another goroutine created the VM while we were creating ours
		// Clean up our VM and return the existing one
		if cleanupErr := newVM.ForceDelete(); cleanupErr != nil {
			// Log cleanup error but don't fail the operation
			fmt.Printf("⚠️  [VMPool] Worker %d: Failed to cleanup redundant fresh VM: %v\n", workerID, cleanupErr)
		}
		return vm, nil
	}

	p.freshVMs[workerID] = newVM
	return newVM, nil
}

// sharedBaseDiskCurrent reports whether dst is a complete copy of src. The
// fingerprint is written only after the atomic rename that publishes dst, so a
// crash can cause an extra copy but never a false skip.
func sharedBaseDiskCurrent(src, dst, metaPath string) bool {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false
	}
	dstInfo, err := os.Stat(dst)
	if err != nil || dstInfo.Size() != srcInfo.Size() {
		return false
	}
	meta, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var size, mtime int64
	if _, err := fmt.Sscanf(string(meta), "%d %d", &size, &mtime); err != nil {
		return false
	}
	return size == srcInfo.Size() && mtime == srcInfo.ModTime().UnixNano()
}

// placeSharedBaseDisk makes the content of src available at the existing file dst.
// It copies the disk, because a local rebuild changes src in place while VMs may
// still use dst. A CI shard with prebuilt artifacts never changes it again after
// the VMs start, so there a hard link saves copying more than a gigabyte.
func placeSharedBaseDisk(src, dst string) error {
	if os.Getenv("E2E_PREBUILT") == "true" {
		output, err := exec.Command("cp", "--link", "--force", src, dst).CombinedOutput()
		if err == nil {
			return nil
		}
		// For example when both are on different filesystems.
		fmt.Printf("⚠️ [VMPool] Cannot link the shared base disk, copying it: %s\n", output)
	}
	if output, err := exec.Command("cp", "--reflink=auto", "--sparse=always", src, dst).CombinedOutput(); err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	return nil
}

// cleanupTempFile removes a temporary file and reports a cleanup failure
// without hiding the operation's primary error.
func cleanupTempFile(path string, workerID int) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Printf("⚠️ [VMPool] Worker %d: failed to remove temporary file %s: %v\n", workerID, path, err)
	}
}

// createVMForWorker creates a new VM for the specified worker
func (p *VMPool) createVMForWorker(workerID int) (vm.TestVMInterface, error) {
	vmName := fmt.Sprintf("flightctl-e2e-worker-%d", workerID)

	fmt.Printf("🔄 [VMPool] Worker %d: Creating VM %s\n", workerID, vmName)

	// Create worker-specific temp directory
	workerDir := filepath.Join(p.config.TempDir, fmt.Sprintf("flightctl-e2e-worker-%d", workerID))
	if err := os.MkdirAll(workerDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create worker directory: %w", err)
	}

	// Ensure the worker directory has the correct permissions for file creation
	if err := os.Chmod(workerDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to set permissions on worker directory: %w", err)
	}

	// Create a shared base disk in /tmp using sync.Once to prevent race conditions
	// This saves massive disk space while working around libvirt session mode security restrictions
	sharedBaseDisk := filepath.Join(p.config.TempDir, "shared-base-disk.qcow2")

	// The file lives in /tmp and is shared by every suite process on the shard.
	// Copy to a unique temporary file and atomically rename it, so a concurrent
	// suite can never observe a partially written image. A fingerprint of the
	// source lets later suite processes skip the copy safely.
	p.sharedDiskOnce.Do(func() {
		metaPath := sharedBaseDisk + ".source"
		if sharedBaseDiskCurrent(p.config.BaseDiskPath, sharedBaseDisk, metaPath) {
			fmt.Printf("✅ [VMPool] Worker %d: Shared base disk already up to date at %s, skipping copy\n", workerID, sharedBaseDisk)
			return
		}

		fmt.Printf("🔄 [VMPool] Worker %d: Creating shared base disk at %s\n", workerID, sharedBaseDisk)
		tmp, err := os.CreateTemp(p.config.TempDir, ".shared-base-disk-*.tmp")
		if err != nil {
			p.sharedDiskError = fmt.Errorf("failed to create temporary shared base disk: %w", err)
			return
		}
		tmpPath := tmp.Name()
		if err := tmp.Close(); err != nil {
			p.sharedDiskError = fmt.Errorf("failed to close temporary shared base disk: %w", err)
			return
		}
		// Best-effort cleanup; the file is renamed on success. Report a
		// cleanup failure without hiding the copy error.
		defer cleanupTempFile(tmpPath, workerID)

		if err := placeSharedBaseDisk(p.config.BaseDiskPath, tmpPath); err != nil {
			p.sharedDiskError = fmt.Errorf("failed to create shared base disk: %w", err)
			return
		}
		if err := os.Chmod(tmpPath, 0644); err != nil {
			p.sharedDiskError = fmt.Errorf("failed to set permissions on shared base disk: %w", err)
			return
		}
		if err := os.Rename(tmpPath, sharedBaseDisk); err != nil {
			p.sharedDiskError = fmt.Errorf("failed to publish shared base disk: %w", err)
			return
		}

		srcInfo, err := os.Stat(p.config.BaseDiskPath)
		if err != nil {
			p.sharedDiskError = fmt.Errorf("failed to stat source base disk: %w", err)
			return
		}
		fingerprint := fmt.Sprintf("%d %d\n", srcInfo.Size(), srcInfo.ModTime().UnixNano())
		metaFile, err := os.CreateTemp(p.config.TempDir, ".shared-base-disk-source-*.tmp")
		if err != nil {
			p.sharedDiskError = fmt.Errorf("failed to create shared base disk fingerprint: %w", err)
			return
		}
		metaTmp := metaFile.Name()
		if err := metaFile.Chmod(0o600); err != nil {
			_ = metaFile.Close()   // best-effort; the chmod error is the real failure
			_ = os.Remove(metaTmp) // best-effort; the temp file may already be gone
			p.sharedDiskError = fmt.Errorf("failed to set fingerprint permissions: %w", err)
			return
		}
		if _, err := metaFile.WriteString(fingerprint); err != nil {
			_ = metaFile.Close()   // best-effort; the write error is the real failure
			_ = os.Remove(metaTmp) // best-effort; the temp file may already be gone
			p.sharedDiskError = fmt.Errorf("failed to write shared base disk fingerprint: %w", err)
			return
		}
		if err := metaFile.Close(); err != nil {
			_ = os.Remove(metaTmp) // best-effort; the temp file may already be gone
			p.sharedDiskError = fmt.Errorf("failed to close shared base disk fingerprint: %w", err)
			return
		}
		if err := os.Rename(metaTmp, metaPath); err != nil {
			_ = os.Remove(metaTmp) // best-effort; the temp file may already be gone
			p.sharedDiskError = fmt.Errorf("failed to publish shared base disk fingerprint: %w", err)
			return
		}
		fmt.Printf("✅ [VMPool] Worker %d: Shared base disk created successfully\n", workerID)
	})

	// Check if there was an error during shared disk creation
	if p.sharedDiskError != nil {
		return nil, p.sharedDiskError
	}

	workerDiskPath := filepath.Join(workerDir, fmt.Sprintf("worker-%d-disk.qcow2", workerID))

	if _, err := os.Stat(workerDiskPath); err == nil {
		fmt.Printf("🔄 [VMPool] Worker %d: Overlay disk already exists at %s, skipping creation\n", workerID, workerDiskPath)
	} else {
		fmt.Printf("🔄 [VMPool] Worker %d: Creating qcow2 overlay disk with shared backing file at %s\n", workerID, workerDiskPath)
		cmd := exec.Command("qemu-img", "create", "-f", "qcow2", "-b", sharedBaseDisk, "-F", "qcow2", workerDiskPath)
		if output, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("failed to create overlay disk for worker %d: %w, output: %s", workerID, err, string(output))
		}
	}

	// Ensure the copied file has the correct permissions for libvirt access
	if err := os.Chmod(workerDiskPath, 0644); err != nil {
		return nil, fmt.Errorf("failed to set permissions on disk copy for worker %d: %w", workerID, err)
	}

	fmt.Printf("✅ [VMPool] Worker %d: Overlay disk created successfully\n", workerID)

	// Create VM using the worker-specific overlay disk
	newVM, err := vm.NewVM(vm.TestVM{
		TestDir:       workerDir,
		VMName:        vmName,
		DiskImagePath: workerDiskPath, // Use worker-specific overlay disk
		VMUser:        "user",
		SSHPassword:   "user",
		SSHPort:       p.config.SSHPortBase + workerID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create VM: %w", err)
	}
	fmt.Printf("✅ [VMPool] Worker %d: VM struct created\n", workerID)

	// Between e2e packages the libvirt domain may still exist with a dirty guest (e.g. bootc
	// switch). Revert pristine here (no SSH) before the first SSH wait; BeforeEach revert runs too late.
	fmt.Printf("🔄 [VMPool] Worker %d: Pristine revert if reusing existing domain (before SSH)\n", workerID)
	atPristine, err := newVM.RevertPristineForPoolBootstrap()
	if err != nil {
		return nil, fmt.Errorf("pool bootstrap pristine revert: %w", err)
	}

	fmt.Printf("🔄 [VMPool] Worker %d: Starting VM and waiting for SSH\n", workerID)
	if err := newVM.RunAndWaitForSSH(); err != nil {
		return nil, fmt.Errorf("failed to start VM: %w", err)
	}
	fmt.Printf("✅ [VMPool] Worker %d: VM started and SSH ready\n", workerID)

	// Take a snapshot of the running state (VM stayso running)
	exists, err := newVM.HasSnapshot("pristine")
	if err != nil {
		return nil, fmt.Errorf("failed to check if VM has snapshot: %w", err)
	}
	if exists {
		fmt.Printf("✅ [VMPool] Worker %d: Pristine snapshot already exists, skipping creation\n", workerID)
		// Only skip the first spec's revert when the bootstrap path actually
		// restored the running guest to pristine. A shut-off/crashed domain may
		// have booted a dirty overlay, so let the normal setup path revert it.
		if atPristine {
			newVM.MarkPristine()
		}
		return newVM, nil
	}

	fmt.Printf("🔄 [VMPool] Worker %d: Creating pristine snapshot\n", workerID)

	// Wait for greenboot-healthcheck to finish while the agent is still running.
	// If the agent is stopped before the healthcheck completes, the snapshot may
	// capture a pending reboot.
	if err := waitForGreenbootHealthcheck(newVM, greenbootTimeout); err != nil {
		return nil, fmt.Errorf("greenboot-healthcheck failed before snapshot: %w", err)
	}

	// Stop the agent before cleaning files to ensure it's not writing to /var/lib/flightctl
	fmt.Printf("🔄 [VMPool] Worker %d: Stopping flightctl-agent before cleanup\n", workerID)
	if _, err := newVM.RunSSH([]string{"sudo", "systemctl", "stop", "flightctl-agent"}, nil); err != nil {
		// Log warning but don't fail - agent might not be running
		fmt.Printf("⚠️  [VMPool] Worker %d: Warning - failed to stop flightctl-agent: %v (may not be running)\n", workerID, err)
	}

	// Clean up agent identity files in /var/lib/flightctl
	_, err = newVM.RunSSH([]string{"sudo", "rm", "-rf", "/var/lib/flightctl/*"}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to clean state before taking pristine snapshot: %w", err)
	}

	_, err = newVM.RunSSH([]string{"sudo", "journalctl", "--rotate"}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to rotate logs before taking pristine snapshot: %w", err)
	}

	if err := newVM.CreateSnapshot("pristine"); err != nil {
		// Clean up on failure
		_ = newVM.ForceDelete()
		return nil, fmt.Errorf("failed to create pristine snapshot: %w", err)
	}
	fmt.Printf("✅ [VMPool] Worker %d: Pristine snapshot created successfully\n", workerID)

	// Print agent files right after snapshot is taken - current and desired should not exist
	fmt.Printf("🔍 [VMPool] Worker %d: Printing agent files after snapshot creation:\n", workerID)
	printAgentFilesForVM(newVM, "After Snapshot Creation")

	// VM stays running - no shutdown
	// The agent is intentionally left stopped; the first test to use this VM
	// will start it. The guest is already at the pristine snapshot, so the
	// first SetupVMFromPool can skip its usual revert.
	newVM.MarkPristine()
	fmt.Printf("✅ [VMPool] Worker %d: VM setup completed, VM is running\n", workerID)
	return newVM, nil
}

// parseSystemdProperties parses the "Name=value" lines of systemctl show.
// systemctl prints properties in its own order, not the order of the -p flags,
// so callers that need several must look them up by name instead of using --value.
func parseSystemdProperties(output string) map[string]string {
	properties := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		if name, value, found := strings.Cut(strings.TrimSpace(line), "="); found {
			properties[name] = value
		}
	}
	return properties
}

// waitForGreenbootHealthcheck polls greenboot-healthcheck.service until it
// reaches a terminal state. It returns nil when the service completed
// successfully or is not installed, and an error if the service failed,
// timed out, or could not be queried.
func waitForGreenbootHealthcheck(testVM vm.TestVMInterface, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		stdout, err := testVM.RunSSH([]string{"systemctl", "show", "-p", "ActiveState", "-p", "Result", "greenboot-healthcheck.service"}, nil)
		if err != nil {
			return fmt.Errorf("failed to query greenboot-healthcheck state: %w", err)
		}
		properties := parseSystemdProperties(stdout.String())
		state := properties["ActiveState"]
		if state == "activating" || state == "reloading" {
			time.Sleep(greenbootPollInterval)
			continue
		}

		if state == "failed" {
			return fmt.Errorf("greenboot-healthcheck entered failed state")
		}

		result := properties["Result"]
		if result == "success" || result == "" {
			return nil
		}

		return fmt.Errorf("greenboot-healthcheck completed with state=%q result=%q", state, result)
	}
	return fmt.Errorf("timed out after %s waiting for greenboot-healthcheck", timeout)
}

// WaitForGreenbootHealthcheck waits for the guest's greenboot health check to
// reach a successful terminal state. Exported for suite fixtures that build
// their own snapshots, from images whose health checks may take longer.
func WaitForGreenbootHealthcheck(testVM vm.TestVMInterface, timeout time.Duration) error {
	return waitForGreenbootHealthcheck(testVM, timeout)
}

// createFreshVMBase creates a fresh VM with an overlay disk, starts it, waits for SSH,
// stops the agent, and cleans agent state. The returned VM has the agent stopped and
// a clean /var/lib/flightctl directory.
// If tpmDevice is non-empty, it is passed through to the VM instead of using the swtpm emulator.
func (p *VMPool) createFreshVMBase(workerID int, tpmDevice string) (vm.TestVMInterface, error) {
	vmName := fmt.Sprintf("flightctl-e2e-fresh-%d", workerID)

	fmt.Printf("🔄 [VMPool] Worker %d: Creating fresh VM %s (no snapshots)\n", workerID, vmName)

	// Create worker-specific temp directory
	workerDir := filepath.Join(p.config.TempDir, fmt.Sprintf("flightctl-e2e-fresh-%d", workerID))
	if err := os.MkdirAll(workerDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create worker directory: %w", err)
	}

	// Ensure the worker directory has the correct permissions
	if err := os.Chmod(workerDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to set permissions on worker directory: %w", err)
	}

	workerDiskPath := filepath.Join(workerDir, fmt.Sprintf("fresh-%d-disk.qcow2", workerID))

	// Create a qcow2 overlay image with the original base disk as backing file
	// (Regular VMs use an intermediate shared copy; fresh VMs use the original directly)
	// Virtual size inherits from base disk, but actual disk usage is sparse (only written data)
	fmt.Printf("🔄 [VMPool] Worker %d: Creating fresh overlay disk at %s\n", workerID, workerDiskPath)
	cmd := exec.Command("qemu-img", "create", "-f", "qcow2", //nolint:gosec
		"-b", p.config.BaseDiskPath,
		"-F", "qcow2",
		workerDiskPath)
	if output, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("failed to create fresh disk for worker %d: %w, output: %s", workerID, err, string(output))
	}

	// Set correct permissions
	if err := os.Chmod(workerDiskPath, 0644); err != nil {
		return nil, fmt.Errorf("failed to set permissions on disk for worker %d: %w", workerID, err)
	}

	fmt.Printf("✅ [VMPool] Worker %d: Fresh overlay disk created (sparse allocation)\n", workerID)

	// Rollout tests use worker IDs 1000+
	// Nested VMs need sufficient RAM for container image operations
	// Increased from 1024 to 2048 to prevent OOM during image pull/extraction
	memoryMiB := 2048

	// Create VM using the fresh disk copy
	newVM, err := vm.NewVM(vm.TestVM{
		TestDir:       workerDir,
		VMName:        vmName,
		DiskImagePath: workerDiskPath,
		VMUser:        "user",
		SSHPassword:   "user",
		SSHPort:       p.config.SSHPortBase + workerID,
		MemoryMiB:     memoryMiB,
		TPMDevice:     tpmDevice,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create VM: %w", err)
	}
	fmt.Printf("✅ [VMPool] Worker %d: VM struct created\n", workerID)

	// Start the VM and wait for SSH to be ready
	// For nested VMs inside test-vm, we need to give much more time for boot
	fmt.Printf("🔄 [VMPool] Worker %d: Starting VM and waiting for SSH (nested VM may take 3-5 minutes)\n", workerID)

	// Try multiple times with increasing waits for nested VMs
	maxRetries := 5
	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		if attempt == 1 {
			lastErr = newVM.RunAndWaitForSSH()
		} else {
			// WaitForSSHToBeReady already waits out a full SSH window; an
			// additional fixed 60s sleep only lengthens slow nested-VM boots.
			fmt.Printf("🔄 [VMPool] Worker %d: SSH attempt %d/%d...\n", workerID, attempt, maxRetries)
			lastErr = newVM.WaitForSSHToBeReady()
		}

		if lastErr == nil {
			fmt.Printf("✅ [VMPool] Worker %d: VM started and SSH ready (took %d attempt(s))\n", workerID, attempt)
			break
		}

		if attempt < maxRetries {
			fmt.Printf("⚠️  [VMPool] Worker %d: SSH not ready yet, will retry (attempt %d/%d)\n", workerID, attempt, maxRetries)
		}
	}

	if lastErr != nil {
		_ = newVM.ForceDelete()
		return nil, fmt.Errorf("failed to start VM after %d attempts: %w", maxRetries, lastErr)
	}

	// Wait for greenboot-healthcheck to finish while the agent is still running.
	// If the agent is stopped before the healthcheck completes, greenboot may
	// detect an unhealthy state and trigger a reboot.
	if err := waitForGreenbootHealthcheck(newVM, greenbootTimeout); err != nil {
		_ = newVM.ForceDelete()
		return nil, fmt.Errorf("greenboot-healthcheck failed before agent cleanup: %w", err)
	}

	// Clean up any existing agent state from the base disk
	fmt.Printf("🔄 [VMPool] Worker %d: Cleaning agent state\n", workerID)
	if _, err := newVM.RunSSH([]string{"sudo", "systemctl", "stop", "flightctl-agent"}, nil); err != nil {
		fmt.Printf("⚠️  [VMPool] Worker %d: Warning - failed to stop agent: %v (may not be running)\n", workerID, err)
	}

	if _, err := newVM.RunSSH([]string{"sudo", "rm", "-rf", "/var/lib/flightctl/*"}, nil); err != nil {
		_ = newVM.ForceDelete()
		return nil, fmt.Errorf("failed to clean agent state: %w", err)
	}

	if _, err := newVM.RunSSH([]string{"sudo", "journalctl", "--rotate"}, nil); err != nil {
		fmt.Printf("⚠️  [VMPool] Worker %d: Warning - failed to rotate logs: %v\n", workerID, err)
	}

	return newVM, nil
}

// createFreshVMForWorker creates a fresh VM without snapshot support.
// Unlike regular VMs, fresh VMs:
// - Use the original base disk as backing file (not the shared intermediate copy)
// - Do NOT create a "pristine" snapshot
// - Start with the agent running (ready for immediate enrollment)
// Both regular and fresh VMs use qcow2 overlays for efficient disk usage.
func (p *VMPool) createFreshVMForWorker(workerID int) (vm.TestVMInterface, error) {
	newVM, err := p.createFreshVMBase(workerID, "")
	if err != nil {
		return nil, err
	}

	// Start the agent fresh with retry logic for systemd transaction conflicts and cancellations
	// During VM boot, swap.target may conflict with service start, or systemd may cancel
	// the operation due to resource contention - retry to resolve
	fmt.Printf("🔄 [VMPool] Worker %d: Starting flightctl-agent\n", workerID)
	maxStartRetries := 5
	startTimeout := 30 * time.Second
	var startErr error
	for attempt := 1; attempt <= maxStartRetries; attempt++ {
		// Run systemctl start with a timeout to prevent indefinite hangs
		done := make(chan error, 1)
		go func() {
			_, err := newVM.RunSSH([]string{"sudo", "systemctl", "start", "flightctl-agent"}, nil)
			done <- err
		}()

		select {
		case startErr = <-done:
			// Command completed
		case <-time.After(startTimeout):
			startErr = fmt.Errorf("timeout after %v waiting for agent to start", startTimeout)
		}

		if startErr == nil {
			break
		}

		// Retry on transaction conflicts, cancellations, or timeouts
		errStr := startErr.Error()
		isRetryableError := strings.Contains(errStr, "Transaction") ||
			strings.Contains(errStr, "canceled") ||
			strings.Contains(errStr, "timeout")

		if isRetryableError && attempt < maxStartRetries {
			fmt.Printf("⚠️  [VMPool] Worker %d: Agent start failed (%s), retrying %d/%d in 5s...\n",
				workerID, errStr, attempt, maxStartRetries)
			time.Sleep(5 * time.Second)
			continue
		}
		// Other errors or final retry - fail immediately
		break
	}
	if startErr != nil {
		_ = newVM.ForceDelete()
		return nil, fmt.Errorf("failed to start agent after %d attempts: %w", maxStartRetries, startErr)
	}

	fmt.Printf("✅ [VMPool] Worker %d: Fresh VM ready with agent running (no snapshots)\n", workerID)
	return newVM, nil
}

// CreateFreshVMWithTPM creates a fresh VM with TPM device passthrough.
// The VM is returned with the agent stopped so TPM configuration can be applied before starting.
// Unlike regular fresh VMs, TPM passthrough VMs are not cached in the pool since they depend
// on external hardware state.
func CreateFreshVMWithTPM(workerID int, tempDir string, sshPortBase int, tpmDevice string) (vm.TestVMInterface, error) {
	baseDiskPath, err := GetBaseDiskPath()
	if err != nil {
		return nil, fmt.Errorf("failed to get base disk path: %w", err)
	}

	vmPool := GetOrCreateVMPool(VMPoolConfig{
		BaseDiskPath: baseDiskPath,
		TempDir:      tempDir,
		SSHPortBase:  sshPortBase,
	})

	return vmPool.createFreshVMBase(workerID, tpmDevice)
}

// cleanupWorkerDirectory removes the entire worker directory and all its contents
// This handles both regular VMs (flightctl-e2e-worker-*) and fresh VMs (flightctl-e2e-fresh-*)
func (p *VMPool) cleanupWorkerDirectory(workerID int) {
	// Try to clean up regular worker directory
	workerDir := filepath.Join(p.config.TempDir, fmt.Sprintf("flightctl-e2e-worker-%d", workerID))
	if err := os.RemoveAll(workerDir); err != nil {
		fmt.Printf("⚠️  [VMPool] Worker %d: Failed to remove worker directory: %v\n", workerID, err)
	}

	// Try to clean up fresh VM directory (RemoveAll returns nil if directory doesn't exist)
	freshDir := filepath.Join(p.config.TempDir, fmt.Sprintf("flightctl-e2e-fresh-%d", workerID))
	if err := os.RemoveAll(freshDir); err != nil {
		fmt.Printf("⚠️  [VMPool] Worker %d: Failed to remove fresh VM directory: %v\n", workerID, err)
	}

	fmt.Printf("✅ [VMPool] Worker %d: Worker directories cleaned up\n", workerID)
}

// CleanupWorkerVM cleans up the VM for a specific worker
func (p *VMPool) CleanupWorkerVM(workerID int) error {
	// Only lock for map access
	p.mutex.Lock()
	vm, exists := p.vms[workerID]
	freshVM, freshExists := p.freshVMs[workerID]
	if exists {
		delete(p.vms, workerID) // Remove from map immediately
		fmt.Printf("🔍 [VMPool] Worker %d: Regular VM removed from pool map (total VMs in map: %d)\n", workerID, len(p.vms))
	}
	if freshExists {
		delete(p.freshVMs, workerID) // Remove from fresh map immediately
		fmt.Printf("🔍 [VMPool] Worker %d: Fresh VM removed from pool map (total fresh VMs in map: %d)\n", workerID, len(p.freshVMs))
	}
	if !exists && !freshExists {
		fmt.Printf("🔍 [VMPool] Worker %d: No VM found in pool maps to remove\n", workerID)
	}
	p.mutex.Unlock() // 🔓 Release mutex before VM operations

	// Clean up regular VM if it exists
	if exists {
		fmt.Printf("🔄 [VMPool] Worker %d: Starting regular VM cleanup\n", workerID)
		if err := p.cleanupVM(workerID, vm); err != nil {
			return err
		}
	}

	// Clean up fresh VM if it exists
	if freshExists {
		fmt.Printf("🔄 [VMPool] Worker %d: Starting fresh VM cleanup\n", workerID)
		if err := p.cleanupVM(workerID, freshVM); err != nil {
			return err
		}
	}

	if !exists && !freshExists {
		fmt.Printf("✅ [VMPool] Worker %d: No VM found to cleanup\n", workerID)
	}

	// Clean up entire worker directory
	p.cleanupWorkerDirectory(workerID)

	return nil
}

// cleanupVM performs the actual VM cleanup operations
func (p *VMPool) cleanupVM(workerID int, vm vm.TestVMInterface) error {
	// Now do VM operations without holding the mutex
	vmExists, err := vm.Exists()
	if err != nil {
		fmt.Printf("⚠️  [VMPool] Worker %d: Failed to check if VM exists: %v\n", workerID, err)
	}

	if vmExists {
		// VM operations that can hang - no mutex held
		if err := vm.Shutdown(); err != nil {
			fmt.Printf("⚠️  [VMPool] Worker %d: Failed to shutdown VM: %v\n", workerID, err)
		}
		// ... rest of cleanup
	}

	return nil
}

// CleanupAll cleans up all VMs in the pool
func (p *VMPool) CleanupAll() error {
	p.mutex.Lock()
	defer p.mutex.Unlock()

	var lastErr error

	// Clean up regular VMs
	for workerID, vm := range p.vms {
		fmt.Printf("🔄 [VMPool] Worker %d: Cleaning up regular VM\n", workerID)

		// Check if VM exists before trying to clean it up
		vmExists, err := vm.Exists()
		if err != nil {
			fmt.Printf("⚠️  [VMPool] Worker %d: Failed to check if VM exists: %v\n", workerID, err)
		}

		if vmExists {
			// Delete snapshot first (ignore errors)
			_ = vm.DeleteSnapshot("pristine")

			// Delete VM
			if err := vm.ForceDelete(); err != nil {
				fmt.Printf("⚠️  [VMPool] Worker %d: Failed to delete VM: %v\n", workerID, err)
				if lastErr != nil {
					lastErr = fmt.Errorf("multiple errors: %w, worker %d: %w", lastErr, workerID, err)
				} else {
					lastErr = fmt.Errorf("failed to delete VM for worker %d: %w", workerID, err)
				}
			}
		} else {
			fmt.Printf("ℹ️  [VMPool] Worker %d: VM no longer exists, skipping cleanup\n", workerID)
		}

		// Clean up worker directory
		p.cleanupWorkerDirectory(workerID)
	}

	// Clean up fresh VMs
	for workerID, vm := range p.freshVMs {
		fmt.Printf("🔄 [VMPool] Worker %d: Cleaning up fresh VM\n", workerID)

		// Check if VM exists before trying to clean it up
		vmExists, err := vm.Exists()
		if err != nil {
			fmt.Printf("⚠️  [VMPool] Worker %d: Failed to check if fresh VM exists: %v\n", workerID, err)
		}

		if vmExists {
			// Fresh VMs don't have snapshots, just delete
			if err := vm.ForceDelete(); err != nil {
				fmt.Printf("⚠️  [VMPool] Worker %d: Failed to delete fresh VM: %v\n", workerID, err)
				if lastErr != nil {
					lastErr = fmt.Errorf("multiple errors: %w, worker %d: %w", lastErr, workerID, err)
				} else {
					lastErr = fmt.Errorf("failed to delete fresh VM for worker %d: %w", workerID, err)
				}
			}
		} else {
			fmt.Printf("ℹ️  [VMPool] Worker %d: Fresh VM no longer exists, skipping cleanup\n", workerID)
		}

		// Clean up worker directory
		p.cleanupWorkerDirectory(workerID)
	}

	fmt.Printf("🔍 [VMPool] Clearing VM pool maps (was %d regular VMs, %d fresh VMs)\n", len(p.vms), len(p.freshVMs))
	p.vms = make(map[int]vm.TestVMInterface)
	p.freshVMs = make(map[int]vm.TestVMInterface)

	// For external snapshots, no overlays to clean up
	// The storage pool manager was designed for internal snapshots

	return lastErr
}

// GetBaseDiskPath finds the base qcow2 disk path
func GetBaseDiskPath() (string, error) {
	if configuredPath := strings.TrimSpace(os.Getenv("E2E_LEGACY_AGENT_BASE_DISK")); configuredPath != "" {
		if _, err := os.Stat(configuredPath); err != nil {
			return "", fmt.Errorf("legacy agent base disk not found at %s: %w", configuredPath, err)
		}
		return configuredPath, nil
	}

	currentWorkDirectory, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}

	parts := strings.Split(currentWorkDirectory, "/")
	topDir := ""
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "test" {
			topDir = strings.Join(parts[:i], "/")
			break
		}
	}

	if topDir == "" {
		// Commands such as the VM prewarm target run from the repository root,
		// where no path component is named "test". Fall back to the module root.
		dir := currentWorkDirectory
		for {
			if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
				topDir = dir
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}

	if topDir == "" {
		return "", fmt.Errorf("could not find top-level directory")
	}

	baseDisk := filepath.Join(topDir, "bin/output/qcow2/disk.qcow2")
	if _, err := os.Stat(baseDisk); os.IsNotExist(err) {
		return "", fmt.Errorf("base disk not found at %s", baseDisk)
	}

	return baseDisk, nil
}

// SetupVMForWorker is a convenience function that initializes the VM pool and returns a VM for the worker.
// VMs are created on-demand if they don't already exist in the pool.
func SetupVMForWorker(workerID int, tempDir string, sshPortBase int) (vm.TestVMInterface, error) {
	baseDiskPath, err := GetBaseDiskPath()
	if err != nil {
		return nil, fmt.Errorf("failed to get base disk path: %w", err)
	}

	vmPool := GetOrCreateVMPool(VMPoolConfig{
		BaseDiskPath: baseDiskPath,
		TempDir:      tempDir,
		SSHPortBase:  sshPortBase,
	})

	return vmPool.GetVMForWorker(workerID)
}

// SetupFreshVMForWorker is a convenience function that initializes the VM pool and returns a fresh VM.
// Fresh VMs use qcow2 overlays (like regular VMs) but don't create snapshots.
// This is useful for tests that need completely clean VMs without snapshot complexity.
func SetupFreshVMForWorker(workerID int, tempDir string, sshPortBase int) (vm.TestVMInterface, error) {
	baseDiskPath, err := GetBaseDiskPath()
	if err != nil {
		return nil, fmt.Errorf("failed to get base disk path: %w", err)
	}

	vmPool := GetOrCreateVMPool(VMPoolConfig{
		BaseDiskPath: baseDiskPath,
		TempDir:      tempDir,
		SSHPortBase:  sshPortBase,
	})

	return vmPool.GetFreshVMForWorker(workerID)
}

// RemoveVMFromPool removes a VM from the global pool for the given worker ID
// Note: This should be called AFTER harness.Cleanup() which handles VM destruction
func RemoveVMFromPool(workerID int) error {
	if globalVMPool == nil {
		return nil // Pool doesn't exist, nothing to remove
	}

	globalVMPool.mutex.Lock()
	defer globalVMPool.mutex.Unlock()

	removed := false
	if _, exists := globalVMPool.vms[workerID]; exists {
		// Remove from the pool (VM should already be destroyed by harness.Cleanup)
		delete(globalVMPool.vms, workerID)
		fmt.Printf("✅ [VMPool] Worker %d: Regular VM removed from pool\n", workerID)
		removed = true
	}

	if _, exists := globalVMPool.freshVMs[workerID]; exists {
		// Remove from the fresh pool (VM should already be destroyed by harness.Cleanup)
		delete(globalVMPool.freshVMs, workerID)
		fmt.Printf("✅ [VMPool] Worker %d: Fresh VM removed from pool\n", workerID)
		removed = true
	}

	if removed {
		// Clean up worker directory
		globalVMPool.cleanupWorkerDirectory(workerID)
	}

	return nil
}

// Cleanup performs standard harness cleanup and removes VMs from the global pool
// This should be used for rollout tests and other scenarios where VMs are created with custom worker IDs
func Cleanup(h *Harness) {
	// First do the standard cleanup (destroys VMs and cleans up resources)
	h.Cleanup(false)

	// Then remove the VM from the global pool (if it exists)
	if h.VM != nil {
		if err := removeVMFromPoolByVM(h.VM); err != nil {
			fmt.Printf("⚠️  Failed to remove VM from pool: %v\n", err)
		}
	}
}

// removeVMFromPoolByVM finds and removes a VM from the global pool by VM instance
// Note: This should be called AFTER harness.Cleanup() which handles VM destruction
func removeVMFromPoolByVM(targetVM vm.TestVMInterface) error {
	if globalVMPool == nil {
		return nil // Pool doesn't exist, nothing to remove
	}

	globalVMPool.mutex.Lock()
	defer globalVMPool.mutex.Unlock()

	// Find the worker ID for this VM instance in regular VMs
	for workerID, poolVM := range globalVMPool.vms {
		if poolVM == targetVM {
			// Remove from the pool (VM should already be destroyed by harness.Cleanup)
			delete(globalVMPool.vms, workerID)
			fmt.Printf("✅ [VMPool] Worker %d: Regular VM removed from pool\n", workerID)

			// Clean up worker directory
			globalVMPool.cleanupWorkerDirectory(workerID)
			return nil
		}
	}

	// Find the worker ID for this VM instance in fresh VMs
	for workerID, poolVM := range globalVMPool.freshVMs {
		if poolVM == targetVM {
			// Remove from the pool (VM should already be destroyed by harness.Cleanup)
			delete(globalVMPool.freshVMs, workerID)
			fmt.Printf("✅ [VMPool] Worker %d: Fresh VM removed from pool\n", workerID)

			// Clean up worker directory
			globalVMPool.cleanupWorkerDirectory(workerID)
			return nil
		}
	}

	// VM not found in pool - this is fine, it might not have been from the pool
	return nil
}
