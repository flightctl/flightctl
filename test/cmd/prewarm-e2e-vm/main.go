// Command prewarm-e2e-vm boots the worker VMs and creates their pristine
// snapshots before the e2e suite starts, so the first suites do not pay the
// cold-boot cost on the critical path.
//
// GINKGO_PROCS is the number of workers. PREWARM_EXTRA_VMS is the number of VMs
// that each worker needs next to its own; their IDs are worker*100+1 and up, as
// in the specs that use them.
package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/flightctl/flightctl/test/harness/e2e"
	"golang.org/x/sync/errgroup"
)

// envInt returns the positive integer in the variable, or fallback without one.
func envInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil && value > 0 {
		return value
	}
	return fallback
}

// vmIDs lists the VM of every worker, each followed by its extra VMs.
func vmIDs(procs, extra int) []int {
	var ids []int
	for worker := 1; worker <= procs; worker++ {
		ids = append(ids, worker)
		for i := 1; i <= extra; i++ {
			ids = append(ids, worker*100+i)
		}
	}
	return ids
}

func main() {
	var g errgroup.Group
	for _, worker := range vmIDs(envInt("GINKGO_PROCS", 1), envInt("PREWARM_EXTRA_VMS", 0)) {
		g.Go(func() error {
			if _, err := e2e.SetupVMForWorker(worker, os.TempDir(), 2233); err != nil {
				return fmt.Errorf("worker %d: %w", worker, err)
			}
			fmt.Printf("worker-%d VM prewarmed and pristine snapshot created\n", worker)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		fmt.Fprintf(os.Stderr, "prewarm VM: %v\n", err)
		os.Exit(1)
	}
}
