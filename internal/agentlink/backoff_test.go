package agentlink

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRepeatedRefusalDoesNotFloodTheRequestStream pins the backpressure on the
// re-resolution path.
//
// A request that keeps being refused is retried until its budget runs out.
// Retried as fast as the round trip allows, one such request publishes
// thousands of entries to a stream shared by every device the owner holds,
// and exhausts a capacity bound that exists to protect all of them. The
// refusal itself is correct behaviour; what must not follow from it is one
// caller starving the rest.
func TestRepeatedRefusalDoesNotFloodTheRequestStream(t *testing.T) {
	f := newForwardedFixture(t)

	ctx := context.Background()

	// The device is registered to a link the owner does not hold, so every
	// delivery is refused and the caller re-resolves for its whole budget.
	_, err := f.registry.Register(ctx, testOrg, testDevice, "link-never-held")
	require.NoError(t, err)

	f.runOwner(t)

	window := 2 * time.Second
	submitCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	_, err = f.dispatcher.Submit(submitCtx, testOrg, testDevice, "device.logs.get", nil, nil)
	require.Error(t, err, "a device whose link is never held must not start a request")
	assert.NotErrorIs(t, err, ErrOverloaded,
		"a single caller's retries must not fill the shared stream and report it as capacity")

	// Each attempt publishes one entry, so the ceiling is how many attempts
	// the pause between them allows in the window. A generous allowance
	// still catches an unpaced loop, which manages thousands.
	maxAttempts := int(window/ResolvePollInterval) + 4
	published := f.kv.streamLen(requestStreamKey(testOwnerReplica))
	assert.LessOrEqual(t, published, maxAttempts,
		"re-resolution must be paced; published %d entries in %s", published, window)
	assert.Less(t, published, RequestStreamCapacity,
		"one caller must never exhaust the capacity the whole replica shares")
}
