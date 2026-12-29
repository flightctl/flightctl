// Command prewarm-e2e-vm boots the worker VMs and creates their pristine
// snapshots before the e2e suite starts, so the first suites do not pay the
// cold-boot cost on the critical path.
package main

import (
	"fmt"
	"os"
	"strconv"

	"github.com/flightctl/flightctl/test/harness/e2e"
	"golang.org/x/sync/errgroup"
)

func main() {
	procs := 1
	if value := os.Getenv("GINKGO_PROCS"); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
			procs = parsed
		}
	}

	var g errgroup.Group
	for worker := 1; worker <= procs; worker++ {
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
