package vm

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/template"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/sirupsen/logrus"
	"libvirt.org/go/libvirt"
)

// Default disk size in GB for VM instances
const DefaultDiskSizeGB = 10

// memoryNamespace returns a per-run directory name for tmpfs snapshot memory.
// CI sets E2E_VM_MEMORY_NAMESPACE so shards sharing a host never touch the same
// memory image. Local runs derive a stable namespace from the worker
// directory so prewarm and suite processes agree.
func memoryNamespace(testDir string) string {
	if ns := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_NAMESPACE")); ns != "" {
		return strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
				return r
			case r == '-', r == '_', r == '.':
				return r
			default:
				return '_'
			}
		}, ns)
	}
	h := fnv.New32a()
	// hash.Hash.Write never returns an error.
	_, _ = h.Write([]byte(testDir))
	return fmt.Sprintf("uid-%d-%08x", os.Getuid(), h.Sum32())
}

// memoryMiBOrDefault returns the guest memory size, defaulting to 2 GiB.
func memoryMiBOrDefault(memoryMiB int) int {
	if memoryMiB <= 0 {
		return 2048
	}
	return memoryMiB
}

// hasMemoryFileRoom reports whether dir can hold one guest memory image plus
// 1 GiB of headroom. Snapshots are checked individually so a VM that creates
// several named snapshots falls back to disk instead of filling tmpfs. On
// tmpfs the image also occupies RAM, so the host needs that much available
// memory too; otherwise the image would push the runner towards an OOM kill.
func hasMemoryFileRoom(dir string, memoryMiB int) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return false
	}
	free := stat.Bavail * uint64(stat.Bsize)
	needed := uint64(memoryMiBOrDefault(memoryMiB)+1024) << 20
	if free <= needed {
		return false
	}
	if stat.Type != tmpfsMagic {
		return true
	}
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return false
	}
	available, ok := memAvailableBytes(string(meminfo))
	return ok && available > needed
}

// tmpfsMagic is the statfs type of tmpfs (TMPFS_MAGIC in linux/magic.h).
const tmpfsMagic = 0x01021994

// memAvailableBytes returns the MemAvailable value from /proc/meminfo content.
func memAvailableBytes(meminfo string) (uint64, bool) {
	for _, line := range strings.Split(meminfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kib, err := strconv.ParseUint(fields[1], 10, 64)
			return kib << 10, err == nil
		}
	}
	return 0, false
}

// defaultMemoryFilePath returns where the external snapshot memory image
// should live. CI can point E2E_VM_MEMORY_DIR at tmpfs (e.g. /dev/shm) to make
// snapshot create/revert memory-bandwidth bound instead of disk bound. If the
// directory is unavailable or low on space, fall back to the VM's test dir.
func defaultMemoryFilePath(testDir, vmName string, memoryMiB int) string {
	if dir := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_DIR")); dir != "" {
		dir = filepath.Join(dir, memoryNamespace(testDir))
		if hasMemoryFileRoom(dir, memoryMiB) {
			return filepath.Join(dir, vmName+".mem")
		}
	}
	return filepath.Join(testDir, vmName+".mem")
}

//go:embed domain-template.xml
var domainTemplate string

type VMInLibvirt struct {
	domain              *libvirt.Domain
	libvirtUri          string
	libvirtConn         *libvirt.Connect
	consoleOutput       *bytes.Buffer
	consoleMutex        sync.Mutex
	consoleStream       *libvirt.Stream
	consoleOutputString string
	// revertVerified is true after the first successful revert verification in
	// this process. Verifying every spec costs several SSH round-trips; one
	// verification per VM per suite process is enough to catch a broken
	// snapshot while keeping the per-spec path cheap.
	revertVerified bool
	TestVM
}

func getLibvirtUri() string {
	return "qemu:///session"
}

func NewVM(params TestVM) (vm *VMInLibvirt, err error) {

	if params.LibvirtUri == "" {
		params.LibvirtUri = getLibvirtUri()
	}

	// Set default memory file path if not provided
	if params.MemoryFilePath == "" {
		params.MemoryFilePath = defaultMemoryFilePath(params.TestDir, params.VMName, params.MemoryMiB)
	}

	vm = &VMInLibvirt{
		libvirtUri: params.LibvirtUri,
		TestVM:     params}

	vm.pidFile = filepath.Join(params.TestDir, params.VMName+".pid")

	return vm, nil
}

// CreateDomain creates the libvirt domain without starting the VM
func (v *VMInLibvirt) CreateDomain() error {
	logrus.Infof("Creating VM domain %s", v.TestVM.VMName)
	conn, err := libvirt.NewConnect(v.libvirtUri)
	if err != nil {
		return err
	}
	v.libvirtConn = conn // Store the connection for reuse

	// Proactively destroy and undefine any existing domain with the same name
	existingDomain, err := conn.LookupDomainByName(v.TestVM.VMName)
	if err == nil {
		state, _, _ := existingDomain.GetState()
		if state == libvirt.DOMAIN_RUNNING || state == libvirt.DOMAIN_PAUSED {
			_ = existingDomain.Destroy()
		}
		_ = existingDomain.UndefineFlags(libvirt.DOMAIN_UNDEFINE_SNAPSHOTS_METADATA | libvirt.DOMAIN_UNDEFINE_MANAGED_SAVE | libvirt.DOMAIN_UNDEFINE_NVRAM)
		_ = existingDomain.Free()
	}

	domainXML, err := v.parseDomainTemplate()
	if err != nil {
		return fmt.Errorf("unable to parse domain template: %w", err)
	}

	logrus.Debugf("domainXML:\n%s\n\n", domainXML)

	if err := v.defineDomain(conn, domainXML); err != nil {
		return err
	}

	logrus.Infof("Created VM domain %s", v.TestVM.VMName)
	return nil
}

// withDomainLock serializes domain definitions and starts across goroutines
// and suite processes. The libvirt session daemon does not tolerate concurrent
// ones: validated definitions fail with "Unable to parse RelaxNG schema", and
// first starts fail with "File exists" on the shared swtpm directory.
func withDomainLock(operation func() error) error {
	lockPath := filepath.Join(os.TempDir(), fmt.Sprintf("flightctl-e2e-domain-%d.lock", os.Getuid()))
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open domain lock: %w", err)
	}
	// Closing the file releases the lock.
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire domain lock: %w", err)
	}
	return operation()
}

// defineDomain defines the VM from its schema-validated XML.
func (v *VMInLibvirt) defineDomain(conn *libvirt.Connect, domainXML string) error {
	return withDomainLock(func() error {
		domain, err := conn.DomainDefineXMLFlags(domainXML, libvirt.DOMAIN_DEFINE_VALIDATE)
		if err != nil {
			return fmt.Errorf("unable to define virtual machine domain: %w", err)
		}
		v.domain = domain
		return nil
	})
}

func (v *VMInLibvirt) Run() error {

	logrus.Infof("Starting VM %s", v.TestVM.VMName)

	// Use existing connection if available, otherwise create new one
	var conn *libvirt.Connect
	var err error
	if v.libvirtConn != nil {
		conn = v.libvirtConn
	} else {
		conn, err = libvirt.NewConnect(v.libvirtUri)
		if err != nil {
			return err
		}
		v.libvirtConn = conn
	}

	// If domain is not created yet, try to get existing one or create it
	if v.domain == nil {
		// First try to lookup existing domain by name
		v.domain, err = conn.LookupDomainByName(v.TestVM.VMName)
		if err != nil {
			// Domain doesn't exist, create it
			domainXML, err := v.parseDomainTemplate()
			if err != nil {
				return fmt.Errorf("unable to parse domain template: %w", err)
			}

			logrus.Debugf("domainXML:\n%s\n\n", domainXML)

			if err := v.defineDomain(conn, domainXML); err != nil {
				return err
			}
		} else {
			logrus.Infof("Reusing existing domain %s", v.TestVM.VMName)
		}
	}

	// Check if domain is already running before trying to start it
	state, _, err := v.domain.GetState()
	if err != nil {
		return fmt.Errorf("unable to get domain state: %w", err)
	}

	if state != libvirt.DOMAIN_RUNNING {
		err = withDomainLock(v.domain.Create)
		if err != nil {
			return fmt.Errorf("unable to start virtual machine domain: %w", err)
		}
	} else {
		logrus.Infof("Domain %s is already running", v.TestVM.VMName)
	}

	err = v.waitForVMToBeRunning()
	if err != nil {
		return fmt.Errorf("unable to wait for VM to be running: %w", err)
	}

	v.consoleStream, err = conn.NewStream(0)
	if err != nil {
		return fmt.Errorf("unable to create new stream: %w", err)
	}

	err = v.domain.OpenConsole("", v.consoleStream, libvirt.DOMAIN_CONSOLE_FORCE)

	if err != nil {
		return fmt.Errorf("unable to open console: %w", err)
	}

	v.consoleOutput = &bytes.Buffer{}
	v.consoleOutput.Grow(256 * 1024) // grow the buffer to 256kB

	// VM seems to freeze if we request a console and we don't keep reading from it
	go func() {
		defer ginkgo.GinkgoRecover()
		debugConsole := os.Getenv("DEBUG_VM_CONSOLE") == "1"
		if debugConsole {
			fmt.Println("DEBUG_VM_CONSOLE is enabled")
		}

		var buffer [256]byte
		for {
			n, err := v.consoleStream.Recv(buffer[:])
			if err != nil {
				return
			}
			v.consoleMutex.Lock()
			v.consoleOutput.Write(buffer[:n])
			v.consoleMutex.Unlock()

			if debugConsole {
				fmt.Print(string(buffer[:n]))
			}
		}
	}()
	return nil

}

// read console output from the VM
func (v *VMInLibvirt) readConsole() string {
	// under some situations we will try to get output from the console
	// but the VM had failed to start.
	if v.consoleOutput == nil {
		return ""
	}
	v.consoleMutex.Lock()
	defer v.consoleMutex.Unlock()
	rdbuf := make([]byte, 1024)
	str := ""

	for v.consoleOutput.Len() > 0 {
		n, err := v.consoleOutput.Read(rdbuf)
		if err != io.EOF && err != nil {
			logrus.Errorf("Error reading console output: %v", err)
			return str
		}
		str = str + string(rdbuf[:n])
	}

	return str
}

// cummulatively read console output from the VM
func (v *VMInLibvirt) GetConsoleOutput() string {
	// Ensure console output is being captured
	if v.consoleOutput == nil {
		logrus.Warnf("Console output buffer is nil for VM %s - console may not be initialized", v.TestVM.VMName)
		return v.consoleOutputString
	}

	// Read any new console output and add it to the accumulated string
	newOutput := v.readConsole()
	if newOutput != "" {
		logrus.Debugf("VM %s: Read %d bytes of new console output", v.TestVM.VMName, len(newOutput))
	}
	v.consoleOutputString += newOutput
	return v.consoleOutputString
}

// EnsureConsoleStream ensures the console stream is properly established
func (v *VMInLibvirt) EnsureConsoleStream() error {
	// If console stream is already established, return
	if v.consoleStream != nil && v.consoleOutput != nil {
		return nil
	}

	// Check if VM is running
	isRunning, err := v.IsRunning()
	if err != nil {
		return fmt.Errorf("failed to check VM state: %w", err)
	}

	if !isRunning {
		return fmt.Errorf("VM is not running, cannot establish console stream")
	}

	// Use existing connection if available, otherwise create new one
	var conn *libvirt.Connect
	if v.libvirtConn != nil {
		conn = v.libvirtConn
	} else {
		conn, err = libvirt.NewConnect(v.libvirtUri)
		if err != nil {
			return fmt.Errorf("failed to connect to libvirt: %w", err)
		}
		v.libvirtConn = conn
	}

	// Create new console stream
	v.consoleStream, err = conn.NewStream(0)
	if err != nil {
		return fmt.Errorf("failed to create new stream: %w", err)
	}

	err = v.domain.OpenConsole("", v.consoleStream, libvirt.DOMAIN_CONSOLE_FORCE)
	if err != nil {
		return fmt.Errorf("failed to open console: %w", err)
	}

	v.consoleOutput = &bytes.Buffer{}
	v.consoleOutput.Grow(256 * 1024) // grow the buffer to 256kB

	// VM seems to freeze if we request a console and we don't keep reading from it
	go func() {
		defer ginkgo.GinkgoRecover()
		debugConsole := os.Getenv("DEBUG_VM_CONSOLE") == "1"
		if debugConsole {
			fmt.Println("DEBUG_VM_CONSOLE is enabled")
		}

		var buffer [256]byte
		for {
			n, err := v.consoleStream.Recv(buffer[:])
			if err != nil {
				return
			}
			v.consoleMutex.Lock()
			v.consoleOutput.Write(buffer[:n])
			v.consoleMutex.Unlock()

			if debugConsole {
				fmt.Print(string(buffer[:n]))
			}
		}
	}()

	return nil
}

func (v *VMInLibvirt) parseDomainTemplate() (domainXML string, err error) {
	tmpl, err := template.New("domain-template").Parse(domainTemplate)
	if err != nil {
		return "", fmt.Errorf("unable to parse domain template: %w", err)
	}

	var domainXMLBuf bytes.Buffer

	type TemplateParams struct {
		DiskImagePath   string
		Port            string
		PIDFile         string
		SMBios          string
		Name            string
		CloudInitCDRom  string
		CloudInitSMBios string
		DiskSize        string
		MemoryMiB       int
		TPMConfig       string
	}

	diskSize := v.TestVM.DiskSizeGB
	if diskSize <= 0 {
		diskSize = DefaultDiskSizeGB
	}

	memoryMiB := v.TestVM.MemoryMiB
	if memoryMiB <= 0 {
		memoryMiB = 2048
	}

	tpmConfig := `<tpm model='tpm-tis'>
      <backend type='emulator' version='2.0'>
        <active_pcr_banks>
            <sha256/>
        </active_pcr_banks>
      </backend>
    </tpm>`
	if v.TestVM.TPMDevice != "" {
		tpmConfig = fmt.Sprintf(`<tpm model='tpm-tis'>
      <backend type='passthrough'>
        <device path='%s'/>
      </backend>
    </tpm>`, v.TestVM.TPMDevice)
	}

	templateParams := TemplateParams{
		DiskImagePath: v.TestVM.DiskImagePath,
		Port:          strconv.Itoa(v.TestVM.SSHPort),
		PIDFile:       v.pidFile,
		Name:          v.TestVM.VMName,
		DiskSize:      strconv.Itoa(diskSize),
		MemoryMiB:     memoryMiB,
		TPMConfig:     tpmConfig,
	}

	err = v.ParseCloudInit()
	if err != nil {
		return "", fmt.Errorf("unable to set cloud-init: %w", err)
	}

	if v.hasCloudInit {
		templateParams.CloudInitCDRom = fmt.Sprintf(`
			<disk type="file" device="cdrom">
				<driver name="qemu" type="raw"/>
				<source file="%s"></source>
				<target dev="sda" bus="sata"/>
				<readonly/>
			</disk>
		`, v.cloudInitArgs)
	}

	err = tmpl.Execute(&domainXMLBuf, templateParams)
	if err != nil {
		return "", fmt.Errorf("unable to execute domain template: %w", err)
	}

	return domainXMLBuf.String(), nil
}

func (v *VMInLibvirt) waitForVMToBeRunning() error {
	timeout := 60 * time.Second
	elapsed := 0 * time.Second

	for elapsed < timeout {
		state, _, err := v.domain.GetState()

		if err != nil {
			return fmt.Errorf("unable to get VM state: %w", err)
		}

		if state == libvirt.DOMAIN_RUNNING {
			return nil
		}

		time.Sleep(1 * time.Second)
		elapsed += 1 * time.Second
	}

	return fmt.Errorf("VM did not start in %s seconds", timeout)
}

// Delete the VM definition
func (v *VMInLibvirt) Delete() (err error) {
	if v.domain == nil {
		// Try to look up the domain by name
		conn, err := libvirt.NewConnect(v.libvirtUri)
		if err != nil {
			return fmt.Errorf("unable to connect to libvirt: %w", err)
		}
		defer conn.Close()
		domain, err := conn.LookupDomainByName(v.TestVM.VMName)
		if err != nil {
			// If not found, nothing to delete
			return nil
		}
		v.domain = domain
	}

	domainExists, err := v.Exists()
	if err != nil {
		return fmt.Errorf("unable to check if VM exists: %w", err)
	}

	if domainExists {
		err = v.domain.UndefineFlags(libvirt.DOMAIN_UNDEFINE_SNAPSHOTS_METADATA | libvirt.DOMAIN_UNDEFINE_MANAGED_SAVE | libvirt.DOMAIN_UNDEFINE_NVRAM)
		if errors.As(err, &libvirt.Error{Code: libvirt.ERR_INVALID_ARG}) {
			err = v.domain.Undefine()
		}
		if err != nil {
			return fmt.Errorf("unable to undefine VM: %w", err)
		}
	}

	return
}

// Shutdown the VM
func (v *VMInLibvirt) Shutdown() (err error) {
	//check if domain is running and shut it down
	isRunning, err := v.IsRunning()
	if err != nil {
		return fmt.Errorf("unable to check if VM is running: %w", err)
	}

	if isRunning {
		err := v.domain.Destroy()
		if err != nil {
			return fmt.Errorf("unable to destroy VM: %w", err)
		}
	}

	return
}

// removeMemoryFiles deletes external snapshot memory images, including the
// per-snapshot files created for named snapshots. It is safe to call when no
// files exist.
func (v *VMInLibvirt) removeMemoryFiles() {
	if v.TestVM.MemoryFilePath == "" {
		return
	}
	// Named snapshots may have fallen back to the test directory when tmpfs
	// ran low, so clean both locations.
	dirs := map[string]struct{}{filepath.Dir(v.TestVM.MemoryFilePath): {}}
	if v.TestVM.TestDir != "" {
		dirs[v.TestVM.TestDir] = struct{}{}
	}
	// Named snapshots may have been placed in the per-run tmpfs namespace
	// even when the base image fell back to the test directory.
	if dir := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_DIR")); dir != "" {
		dirs[filepath.Join(dir, memoryNamespace(v.TestVM.TestDir))] = struct{}{}
	}
	for dir := range dirs {
		if err := os.Remove(filepath.Join(dir, v.TestVM.VMName+".mem")); err != nil && !os.IsNotExist(err) {
			logrus.Warnf("Could not remove VM memory image in %s: %v", dir, err)
		}
		matches, err := filepath.Glob(filepath.Join(dir, v.TestVM.VMName+"-*.mem"))
		if err != nil {
			// The pattern is derived from the VM name; skip malformed patterns.
			continue
		}
		for _, match := range matches {
			if err := os.Remove(match); err != nil && !os.IsNotExist(err) {
				logrus.Warnf("Could not remove VM memory image %s: %v", match, err)
			}
		}
	}
}

// ForceDelete stops and removes the VM
func (v *VMInLibvirt) ForceDelete() (err error) {
	if v.domain == nil {
		// Try to look up the domain by name
		conn, err := libvirt.NewConnect(v.libvirtUri)
		if err != nil {
			return fmt.Errorf("unable to connect to libvirt: %w", err)
		}
		defer conn.Close()
		domain, err := conn.LookupDomainByName(v.TestVM.VMName)
		if err != nil {
			// The domain is already gone, but its tmpfs memory images may
			// remain. Remove them so repeated runs do not pin RAM.
			v.removeMemoryFiles()
			return nil
		}
		v.domain = domain
	}

	err = v.Shutdown()
	if err != nil {
		return fmt.Errorf("unable to shutdown VM: %w", err)
	}

	err = v.Delete()
	if err != nil {
		return fmt.Errorf("unable to remove VM: %w", err)
	}
	// External snapshot memory files live outside the worker directory when
	// E2E_VM_MEMORY_DIR is used; remove them with the VM.
	v.removeMemoryFiles()

	// Clean up the connection
	if v.libvirtConn != nil {
		v.libvirtConn.Close()
		v.libvirtConn = nil
	}
	if v.consoleStream != nil {
		_ = v.consoleStream.Abort()
		_ = v.consoleStream.Free()
		v.consoleStream = nil
	}
	v.consoleOutput = nil

	return
}

func (v *VMInLibvirt) Exists() (bool, error) {
	conn, err := libvirt.NewConnect(v.libvirtUri)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	var flags libvirt.ConnectListAllDomainsFlags
	domains, err := conn.ListAllDomains(flags)
	if err != nil {
		return false, err

	}
	for _, domain := range domains {
		name, err := domain.GetName()
		if err != nil {
			return false, err
		}

		if name == v.TestVM.VMName {
			return true, nil
		}
	}

	return false, nil
}

func (v *VMInLibvirt) IsRunning() (exists bool, err error) {

	if v.domain == nil {
		return false, nil
	}

	state, _, err := v.domain.GetState()
	if err != nil {
		return false, fmt.Errorf("unable to get VM state: %w", err)
	}

	if state == libvirt.DOMAIN_RUNNING {
		return true, nil
	} else {
		return false, nil
	}
}

func (v *VMInLibvirt) RunAndWaitForSSH() error {
	//check if its running first if it is do not run it again:
	isRunning, err := v.IsRunning()
	if err != nil {
		return fmt.Errorf("failed to check if VM is running: %w", err)
	}

	if !isRunning {
		err := v.Run()
		if err != nil {
			return fmt.Errorf("failed to run VM: %w", err)
		}
	}

	err = v.WaitForSSHToBeReady()
	if err != nil {
		consoleOut := v.GetConsoleOutput()
		ginkgo.GinkgoWriter.Printf("\n============ VM console output (SSH wait failed: %v) ============\n%s\n========================================\n", err, consoleOut)
		return fmt.Errorf("waiting for SSH: %w", err)
	}
	return nil
}

// snapshotMemoryPath returns the memory image path for a named snapshot.
// The pristine snapshot keeps the historical path so existing callers and
// tests are unaffected; additional named snapshots get their own file so
// creating one does not overwrite another's memory image.
func (v *VMInLibvirt) snapshotMemoryPath(name string) string {
	if name == "pristine" || v.TestVM.MemoryFilePath == "" {
		return v.TestVM.MemoryFilePath
	}
	ext := filepath.Ext(v.TestVM.MemoryFilePath)
	filename := fmt.Sprintf("%s-%s%s", v.TestVM.VMName, name, ext)
	if dir := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_DIR")); dir != "" {
		dir = filepath.Join(dir, memoryNamespace(v.TestVM.TestDir))
		if hasMemoryFileRoom(dir, v.TestVM.MemoryMiB) {
			return filepath.Join(dir, filename)
		}
		// The base image is on tmpfs but there is not enough room for another
		// named snapshot; keep this one on disk.
		return filepath.Join(v.TestVM.TestDir, filename)
	}
	return filepath.Join(filepath.Dir(v.TestVM.MemoryFilePath), filename)
}

// tmpfsMemoryDir returns the per-run tmpfs directory when it has room for
// another memory image and is writable, or false to use the disk path.
func (v *VMInLibvirt) tmpfsMemoryDir() (string, bool) {
	dir := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_DIR"))
	if dir == "" {
		return "", false
	}
	dir = filepath.Join(dir, memoryNamespace(v.TestVM.TestDir))
	if !hasMemoryFileRoom(dir, v.TestVM.MemoryMiB) {
		return "", false
	}
	probe, err := os.CreateTemp(dir, ".write-probe-")
	if err != nil {
		logrus.Warnf("Tmpfs memory directory %s is not writable, using disk: %v", dir, err)
		return "", false
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(name) // best-effort; the probe already failed
		return "", false
	}
	if err := os.Remove(name); err != nil {
		return "", false
	}
	return dir, true
}

// memoryImagePathLock serializes the tmpfs admission check with the snapshot
// write. Without it, two processes can both see room for their image and then
// overrun tmpfs when both writes land. The lock is selected independently of
// the target path so a process that falls back to disk cannot write to tmpfs
// outside the namespace lock.
func (v *VMInLibvirt) memoryImagePathLock() string {
	if dir := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_DIR")); dir != "" {
		return filepath.Join(os.TempDir(), "flightctl-e2e-memory-"+memoryNamespace(v.TestVM.TestDir)+".lock")
	}
	return filepath.Join(v.TestVM.TestDir, ".memory-image.lock")
}

func withMemoryImageLock(path string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create memory image lock directory: %w", err)
	}
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open memory image lock: %w", err)
	}
	// Closing the descriptor releases the lock.
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock memory image path: %w", err)
	}
	// Best-effort unlock; closing the descriptor also releases the flock.
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// snapshotMemoryPathAtWrite re-checks tmpfs room and writability while the
// caller holds the memory image lock. The path chosen at VM creation may no
// longer fit after another process wrote its image.
func (v *VMInLibvirt) snapshotMemoryPathAtWrite(name string) string {
	path := v.snapshotMemoryPath(name)
	nominalTmpfs := ""
	if dir := strings.TrimSpace(os.Getenv("E2E_VM_MEMORY_DIR")); dir != "" {
		nominalTmpfs = filepath.Join(dir, memoryNamespace(v.TestVM.TestDir))
	}
	if dir, ok := v.tmpfsMemoryDir(); ok {
		if nominalTmpfs != "" && filepath.Dir(path) == nominalTmpfs {
			return filepath.Join(dir, filepath.Base(path))
		}
		return path
	}
	if nominalTmpfs != "" && filepath.Dir(path) == nominalTmpfs {
		return filepath.Join(v.TestVM.TestDir, filepath.Base(path))
	}
	return path
}

// CreateSnapshot creates an external snapshot of the VM with memory state
func (v *VMInLibvirt) CreateSnapshot(name string) error {
	if v.domain == nil {
		return fmt.Errorf("VM domain is not initialized")
	}

	return withMemoryImageLock(v.memoryImagePathLock(), func() error {
		memoryPath := v.snapshotMemoryPathAtWrite(name)
		// Create external snapshot XML with memory state
		snapshotXML := fmt.Sprintf(`
		<domainsnapshot>
			<name>%s</name>
			<description>Test snapshot for %s</description>
			<memory file="%s" snapshot="external"/>
		</domainsnapshot>
	`, name, v.TestVM.VMName, memoryPath)

		if _, err := v.domain.CreateSnapshotXML(snapshotXML, 0); err != nil {
			return fmt.Errorf("failed to create external snapshot %s: %w", name, err)
		}

		logrus.Infof("Created external snapshot %s for VM %s with memory file %s", name, v.TestVM.VMName, memoryPath)
		return nil
	})
}

// RevertToSnapshot reverts the VM to a specific snapshot with retry logic
func (v *VMInLibvirt) RevertToSnapshot(name string) error {
	if v.domain == nil {
		return fmt.Errorf("VM domain is not initialized")
	}

	// Retry the entire revert operation up to 5 times. The domain/snapshot
	// lookups in performRevertCore provide the same error signal as the old
	// Exists() pre-check without opening and leaking a second libvirt
	// connection on every spec.
	var lastErr error
	for attempt := 1; attempt <= 5; attempt++ {
		logrus.Infof("Revert attempt %d/5 for VM %s to snapshot %s", attempt, v.TestVM.VMName, name)

		err := v.performRevertOperation(name)
		if err == nil {
			logrus.Infof("Successfully reverted VM %s to snapshot %s on attempt %d", v.TestVM.VMName, name, attempt)
			return nil
		}

		lastErr = err
		logrus.Warnf("Revert attempt %d/5 failed: %v", attempt, err)

		if attempt < 5 {
			// Wait before retrying, with exponential backoff
			waitTime := time.Duration(attempt) * time.Second
			logrus.Infof("Waiting %v before retry attempt %d", waitTime, attempt+1)
			time.Sleep(waitTime)
		}
	}

	return fmt.Errorf("failed to revert to snapshot %s after 5 attempts: %w", name, lastErr)
}

// performRevertCore pauses the domain and reverts to snapshot name (libvirt only).
func (v *VMInLibvirt) performRevertCore(name string) error {
	err := v.Pause()
	if err != nil {
		return fmt.Errorf("failed to pause VM before revert: %w", err)
	}

	snapshot, err := v.domain.SnapshotLookupByName(name, 0)
	if err != nil {
		return fmt.Errorf("failed to find snapshot %s: %w", name, err)
	}

	flags := libvirt.DOMAIN_SNAPSHOT_REVERT_RUNNING | libvirt.DOMAIN_SNAPSHOT_REVERT_FORCE
	err = snapshot.RevertToSnapshot(flags)
	if err != nil {
		return fmt.Errorf("failed to revert to snapshot %s: %w", name, err)
	}

	return nil
}

// performRevertOperation performs a single revert operation attempt.
//
// The first successful revert in a process also verifies that the snapshot
// really discarded guest state. Subsequent reverts skip the verification
// writes/reads: they cost several SSH round-trips per spec and the snapshot
// does not change during a suite.
func (v *VMInLibvirt) performRevertOperation(name string) error {
	verify := !v.revertVerified
	if verify {
		// Wait for SSH to be ready before attempting verification data creation.
		// Uses a shorter timeout than the full WaitForSSHToBeReady since this runs
		// inside a retry loop with exponential backoff.
		origTimeout := v.TestVM.SSHWaitTimeout
		v.TestVM.SSHWaitTimeout = 30 * time.Second
		defer func() { v.TestVM.SSHWaitTimeout = origTimeout }()
		if err := v.TestVM.WaitForSSHToBeReady(); err != nil {
			return fmt.Errorf("SSH not ready before revert verification: %w", err)
		}

		if err := v.createRevertVerificationData(); err != nil {
			return fmt.Errorf("failed to create revert verification data: %w", err)
		}
	}

	if err := v.performRevertCore(name); err != nil {
		return err
	}

	// Ensure console stream is properly established after revert
	if err := v.EnsureConsoleStream(); err != nil {
		logrus.Warnf("Failed to ensure console stream after revert: %v", err)
		// Don't fail the revert operation, just log the warning
	}

	if verify {
		// The revert resumes the guest from its snapshot memory image; sshd
		// may need a moment before verification commands can run.
		if err := v.TestVM.WaitForSSHToBeReady(); err != nil {
			return fmt.Errorf("SSH not ready after revert verification: %w", err)
		}
		if err := v.verifyRevert(); err != nil {
			return fmt.Errorf("failed to verify revert: %w", err)
		}
		v.revertVerified = true
	}

	return nil
}

// RevertPristineForPoolBootstrap reverts to the pristine snapshot when reusing an existing
// domain (e.g. new e2e process / next suite) without SSH-based verification. The normal
// RevertToSnapshot path requires SSH first; pool BeforeSuite must reset guest state before
// WaitForSSH when a prior suite left a different bootc deployment or an unhealthy guest.
// RevertPristineForPoolBootstrap reverts to the pristine snapshot when reusing an existing
// domain (e.g. new e2e process / next suite) without SSH-based verification. It reports
// whether the guest was actually restored to pristine; callers must not mark a
// VM pristine when this returns false (for example when the domain is shut off
// and booting it would expose dirty state).
func (v *VMInLibvirt) RevertPristineForPoolBootstrap() (bool, error) {
	conn, err := libvirt.NewConnect(v.libvirtUri)
	if err != nil {
		return false, fmt.Errorf("libvirt connect: %w", err)
	}

	domain, err := conn.LookupDomainByName(v.TestVM.VMName)
	if err != nil {
		// Best-effort close; the domain lookup already failed.
		_, _ = conn.Close()
		logrus.Infof("[VMPool-bootstrap] vm=%s: no existing libvirt domain, skipping pristine revert before SSH", v.TestVM.VMName)
		return false, nil
	}

	v.libvirtConn = conn
	v.domain = domain

	state, _, err := v.domain.GetState()
	if err != nil {
		return false, fmt.Errorf("get domain state: %w", err)
	}

	if state != libvirt.DOMAIN_RUNNING && state != libvirt.DOMAIN_PAUSED {
		logrus.Infof("[VMPool-bootstrap] vm=%s: domain state=%d (not running/paused), skipping pristine revert before SSH", v.TestVM.VMName, state)
		return false, nil
	}

	has, err := v.HasSnapshot("pristine")
	if err != nil {
		return false, err
	}
	if !has {
		logrus.Infof("[VMPool-bootstrap] vm=%s: no pristine snapshot yet, skipping revert before SSH", v.TestVM.VMName)
		return false, nil
	}

	logrus.Infof("[VMPool-bootstrap] vm=%s: reverting to pristine snapshot before SSH (reused domain / between-suite reset)", v.TestVM.VMName)

	var lastErr error
	for attempt := 1; attempt <= 5; attempt++ {
		err = v.performRevertCore("pristine")
		if err == nil {
			logrus.Infof("[VMPool-bootstrap] vm=%s: pristine revert succeeded (attempt %d/5)", v.TestVM.VMName, attempt)
			return true, nil
		}
		lastErr = err
		logrus.Warnf("[VMPool-bootstrap] vm=%s: pristine revert attempt %d/5 failed: %v", v.TestVM.VMName, attempt, err)
		if attempt < 5 {
			wait := time.Duration(attempt) * time.Second
			logrus.Infof("[VMPool-bootstrap] vm=%s: waiting %v before next revert attempt", v.TestVM.VMName, wait)
			time.Sleep(wait)
		}
	}

	logrus.Errorf("[VMPool-bootstrap] vm=%s: pristine revert failed after 5 attempts: %v", v.TestVM.VMName, lastErr)
	return false, fmt.Errorf("pool bootstrap revert to pristine: %w", lastErr)
}

func (v *VMInLibvirt) verifyRevert() error {
	// A marker in guest tmpfs is part of the memory image, so it proves the
	// snapshot restored memory state. One SSH call replaces the old file and
	// journal checks.
	if _, err := v.RunSSH([]string{"sudo", "test", "! -e /dev/shm/e2e-revert-marker"}, nil); err != nil {
		return fmt.Errorf("revert verification failed: memory marker still exists")
	}
	return nil
}

func (v *VMInLibvirt) createRevertVerificationData() error {
	if _, err := v.RunSSH([]string{"sudo", "touch", "/dev/shm/e2e-revert-marker"}, nil); err != nil {
		return fmt.Errorf("failed to create revert verification marker: %w", err)
	}
	return nil
}

// DeleteSnapshot deletes a specific snapshot
func (v *VMInLibvirt) DeleteSnapshot(name string) error {
	if v.domain == nil {
		return fmt.Errorf("VM domain is not initialized")
	}

	// Get the snapshot
	snapshot, err := v.domain.SnapshotLookupByName(name, 0)
	if err != nil {
		return fmt.Errorf("failed to find snapshot %s: %w", name, err)
	}

	// Delete the snapshot
	err = snapshot.Delete(libvirt.DOMAIN_SNAPSHOT_DELETE_CHILDREN)
	if err != nil {
		return fmt.Errorf("failed to delete snapshot %s: %w", name, err)
	}

	logrus.Infof("Deleted snapshot %s from VM %s", name, v.TestVM.VMName)
	return nil
}

// Pause pauses the VM
func (v *VMInLibvirt) Pause() error {
	if v.domain == nil {
		return fmt.Errorf("VM domain is not initialized")
	}

	state, _, err := v.domain.GetState()
	if err != nil {
		return fmt.Errorf("failed to get VM state: %w", err)
	}

	if state == libvirt.DOMAIN_PAUSED {
		logrus.Debugf("VM %s is already paused", v.TestVM.VMName)
		return nil
	}

	err = v.domain.Suspend()
	if err != nil {
		return fmt.Errorf("failed to pause VM %s: %w", v.TestVM.VMName, err)
	}

	logrus.Infof("Paused VM %s", v.TestVM.VMName)
	return nil
}

// Resume resumes the VM
func (v *VMInLibvirt) Resume() error {
	if v.domain == nil {
		return fmt.Errorf("VM domain is not initialized")
	}

	state, _, err := v.domain.GetState()
	if err != nil {
		return fmt.Errorf("failed to get VM state: %w", err)
	}

	if state == libvirt.DOMAIN_RUNNING {
		logrus.Debugf("VM %s is already running", v.TestVM.VMName)
		return nil
	}

	err = v.domain.Resume()
	if err != nil {
		return fmt.Errorf("failed to resume VM %s: %w", v.TestVM.VMName, err)
	}

	logrus.Infof("Resumed VM %s", v.TestVM.VMName)
	return nil
}

// HasSnapshot checks if a snapshot exists
func (v *VMInLibvirt) HasSnapshot(name string) (bool, error) {
	if v.domain == nil {
		return false, fmt.Errorf("VM domain is not initialized")
	}

	// Check libvirt metadata for snapshot (snapshots are created with metadata)
	_, err := v.domain.SnapshotLookupByName(name, 0)
	if err != nil {
		var libvirtErr libvirt.Error
		if errors.As(err, &libvirtErr) && libvirtErr.Code == libvirt.ERR_NO_DOMAIN_SNAPSHOT {
			return false, nil
		}
		return false, fmt.Errorf("failed to check snapshot %s: %w", name, err)
	}

	return true, nil
}
