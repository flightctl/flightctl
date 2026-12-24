//go:build firmware_e2e

package firmware_updater_test

import (
	"errors"
	"strconv"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/test/harness/e2e"
)

const retainedPolicyPath = "/var/lib/flightctl/firmware/policy.json"

func readRetainedPolicy(harness *e2e.Harness) (policy.View, error) {
	out, err := harness.VM.RunSSHContext(harness.Context,
		[]string{"sudo", "head", "-c", strconv.Itoa(policy.MaxWireBytes + 1), retainedPolicyPath}, nil)
	if err != nil {
		return policy.View{}, errors.New("could not read retained firmware policy in guest")
	}
	view, err := policy.ParseView(out.Bytes())
	if err != nil {
		return policy.View{}, errors.New("retained firmware policy has invalid content or digest")
	}
	return view, nil
}
