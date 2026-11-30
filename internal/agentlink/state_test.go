package agentlink

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testOwnerReplica = "replica-owner"
	testServing      = "replica-serving"
	testLinkID       = "link-1"
	testRequestID    = "request-1"
)

func newTestState(t *testing.T) (*memKV, stateStore) {
	t.Helper()
	kv := newMemKV()
	return kv, stateStore{kv: kv}
}

// seedRegistration writes the dispatch registration an owner holding linkID
// would have written, which is the guard half of the claim predicate.
func seedRegistration(t *testing.T, kv *memKV, replicaID, linkID string) {
	t.Helper()
	raw, err := json.Marshal(Registration{ReplicaID: replicaID, LinkID: linkID})
	require.NoError(t, err)
	require.NoError(t, kv.Set(context.Background(), dispatchKey(testOrg, testDevice), raw, 0))
}

func seedPending(t *testing.T, state stateStore) {
	t.Helper()
	require.NoError(t, state.createPending(context.Background(), RequestState{
		Phase:            PhasePending,
		RequestID:        testRequestID,
		OrgID:            testOrg.String(),
		DeviceName:       testDevice,
		ServingReplicaID: testServing,
	}))
}

func TestClaimPhase(t *testing.T) {
	ctx := context.Background()

	t.Run("When a first delivery claims a pending request it should win", func(t *testing.T) {
		kv, state := newTestState(t)
		seedRegistration(t, kv, testOwnerReplica, testLinkID)
		seedPending(t, state)

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimWon, outcome)

		after, _, err := state.read(ctx, testRequestID)
		require.NoError(t, err)
		require.NotNil(t, after)
		assert.Equal(t, PhaseClaimed, after.Phase)
	})

	t.Run("When a duplicate delivery claims the same request it should lose and change nothing", func(t *testing.T) {
		kv, state := newTestState(t)
		seedRegistration(t, kv, testOwnerReplica, testLinkID)
		seedPending(t, state)

		first, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		require.Equal(t, ClaimWon, first)

		second, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimAlreadyHeld, second,
			"a redelivery must lose the claim so it writes no second request message")

		after, _, err := state.read(ctx, testRequestID)
		require.NoError(t, err)
		assert.Equal(t, PhaseClaimed, after.Phase, "the phase must not move backwards or forwards on a lost claim")
	})

	t.Run("When the owner no longer holds the named link the claim should report the link lost", func(t *testing.T) {
		kv, state := newTestState(t)
		// The device has moved to a different connection.
		seedRegistration(t, kv, testOwnerReplica, "link-2")
		seedPending(t, state)

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimLinkLost, outcome)

		after, _, err := state.read(ctx, testRequestID)
		require.NoError(t, err)
		assert.Equal(t, PhasePending, after.Phase, "a refused claim must leave the phase alone")
	})

	t.Run("When the registration names another replica the claim should report the link lost", func(t *testing.T) {
		kv, state := newTestState(t)
		seedRegistration(t, kv, "replica-elsewhere", testLinkID)
		seedPending(t, state)

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimLinkLost, outcome)
	})

	t.Run("When no registration exists at all the claim should report the link lost", func(t *testing.T) {
		_, state := newTestState(t)
		seedPending(t, state)

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimLinkLost, outcome)
	})

	t.Run("When the caller state is absent the claim should be refused rather than created", func(t *testing.T) {
		kv, state := newTestState(t)
		seedRegistration(t, kv, testOwnerReplica, testLinkID)

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimStateGone, outcome)

		after, _, err := state.read(ctx, testRequestID)
		require.NoError(t, err)
		assert.Nil(t, after, "a refused claim must never create the state it failed to find")
	})

	t.Run("When the caller state expires mid-flight the claim should be refused", func(t *testing.T) {
		kv, state := newTestState(t)
		seedRegistration(t, kv, testOwnerReplica, testLinkID)
		seedPending(t, state)
		kv.expire(stateKey(testRequestID))

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimStateGone, outcome)
	})

	t.Run("When a closed request is delivered again the claim should lose", func(t *testing.T) {
		kv, state := newTestState(t)
		seedRegistration(t, kv, testOwnerReplica, testLinkID)
		seedPending(t, state)

		require.NoError(t, state.close(ctx, testRequestID))

		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		assert.Equal(t, ClaimAlreadyHeld, outcome)
	})
}

func TestClaimPhaseIsOneWay(t *testing.T) {
	ctx := context.Background()
	kv, state := newTestState(t)
	seedRegistration(t, kv, testOwnerReplica, testLinkID)
	seedPending(t, state)

	require.NoError(t, state.close(ctx, testRequestID))

	t.Run("When a closed request is closed again it should stay closed", func(t *testing.T) {
		require.NoError(t, state.close(ctx, testRequestID))
		after, _, err := state.read(ctx, testRequestID)
		require.NoError(t, err)
		assert.Equal(t, PhaseClosed, after.Phase)
	})

	t.Run("When a closed request is claimed it should never return to pending", func(t *testing.T) {
		outcome, err := state.claim(ctx, testRequestID, testOrg, testDevice, testOwnerReplica, testLinkID)
		require.NoError(t, err)
		require.Equal(t, ClaimAlreadyHeld, outcome)

		after, _, err := state.read(ctx, testRequestID)
		require.NoError(t, err)
		assert.Equal(t, PhaseClosed, after.Phase)
	})
}

func TestRequestStateEncodingIsStable(t *testing.T) {
	// The conditional write compares the encoded state byte for byte, so an
	// unstable encoding would turn the fence into a write that fails for no
	// reason. This pins that the encoding is deterministic.
	state := RequestState{
		Phase:            PhasePending,
		RequestID:        testRequestID,
		OrgID:            testOrg.String(),
		DeviceName:       testDevice,
		ServingReplicaID: testServing,
	}

	first, err := state.encode()
	require.NoError(t, err)
	for i := 0; i < 16; i++ {
		again, err := state.encode()
		require.NoError(t, err)
		require.Equal(t, string(first), string(again))
	}
}

func TestRequestStateLiveness(t *testing.T) {
	ctx := context.Background()
	kv, state := newTestState(t)
	seedPending(t, state)

	t.Run("When a request still has a caller it should report alive", func(t *testing.T) {
		alive, err := state.alive(ctx, testRequestID)
		require.NoError(t, err)
		assert.True(t, alive)
	})

	t.Run("When the caller state is released it should report not alive", func(t *testing.T) {
		require.NoError(t, state.release(ctx, testRequestID))
		alive, err := state.alive(ctx, testRequestID)
		require.NoError(t, err)
		assert.False(t, alive)
	})

	t.Run("When the state key expires it should report not alive", func(t *testing.T) {
		seedPending(t, state)
		kv.expire(stateKey(testRequestID))
		alive, err := state.alive(ctx, testRequestID)
		require.NoError(t, err)
		assert.False(t, alive)
	})
}

func TestDispatchKeysAreOrganizationScoped(t *testing.T) {
	// Every key the dispatch layer writes for a device is namespaced by
	// organization, which is what stops a request in one organization from
	// addressing a link registered in another.
	other := uuid.MustParse("3fa85f64-5717-4562-b3fc-2c963f66afa6")
	require.NotEqual(t, testOrg, other)

	assert.NotEqual(t, dispatchKey(testOrg, testDevice), dispatchKey(other, testDevice))
	assert.NotEqual(t,
		responseKey(testOrg, testDevice, testRequestID),
		responseKey(other, testDevice, testRequestID))
	assert.Contains(t, dispatchKey(testOrg, testDevice), testOrg.String())
	assert.Contains(t, responseKey(testOrg, testDevice, testRequestID), testOrg.String())
}
