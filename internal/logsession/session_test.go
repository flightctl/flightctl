package logsession

import (
	"fmt"
	"testing"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func journalRequest() *pb.DeviceLogRequest {
	return &pb.DeviceLogRequest{Source: &pb.DeviceLogRequest_Journal{Journal: &pb.JournalLogParams{}}}
}

func TestRegistryCreateRegistersBeforeAnyoneCanClaim(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry()
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	require.NotEmpty(session.ID)
	require.Equal(org, session.OrgID)
	require.Equal("dev", session.DeviceName)
	require.Equal(1, registry.Len())

	claimed, err := registry.Claim(session.ID, org, "dev")
	require.NoError(err)
	require.Same(session, claimed)
}

func TestRegistryCreateRefusesARequestlessSession(t *testing.T) {
	_, err := NewRegistry().Create(uuid.New(), "dev", nil)
	require.Error(t, err)
}

func TestRegistryClaimIsSingleUse(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry()
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	_, err = registry.Claim(session.ID, org, "dev")
	require.NoError(err)

	_, err = registry.Claim(session.ID, org, "dev")
	require.ErrorIs(err, ErrSessionNotFound, "a replayed identifier must not be honoured")
}

func TestRegistryClaimBindsToTheAuthenticatedDeviceAndOrg(t *testing.T) {
	orgA := uuid.New()
	orgB := uuid.New()

	testCases := []struct {
		name       string
		claimOrg   uuid.UUID
		claimAs    string
		wantErr    error
		stillThere bool
	}{
		{name: "When the right device claims it should succeed", claimOrg: orgA, claimAs: "dev-a"},
		{
			name:       "When another device claims it should be refused",
			claimOrg:   orgA,
			claimAs:    "dev-b",
			wantErr:    ErrSessionNotOwned,
			stillThere: true,
		},
		{
			name:       "When the same device in another organization claims it should be refused",
			claimOrg:   orgB,
			claimAs:    "dev-a",
			wantErr:    ErrSessionNotOwned,
			stillThere: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			registry := NewRegistry()
			session, err := registry.Create(orgA, "dev-a", journalRequest())
			require.NoError(err)

			_, err = registry.Claim(session.ID, tc.claimOrg, tc.claimAs)
			if tc.wantErr != nil {
				require.ErrorIs(err, tc.wantErr)
			} else {
				require.NoError(err)
			}
			if tc.stillThere {
				// A wrong claimant must not consume a session it does not own.
				_, err = registry.Claim(session.ID, orgA, "dev-a")
				require.NoError(err, "the rightful device should still be able to claim")
			}
		})
	}
}

func TestRegistryClaimRefusesAnUnknownIdentifier(t *testing.T) {
	_, err := NewRegistry().Claim("never-issued", uuid.New(), "dev")
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func TestRegistryClaimRefusesAnExpiredIdentifier(t *testing.T) {
	require := require.New(t)
	now := time.Now()
	clock := now
	registry := NewRegistry(WithSessionTTL(time.Minute), WithClock(func() time.Time { return clock }))
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	require.True(session.ExpiresAt.Equal(now.Add(time.Minute)))

	clock = now.Add(time.Minute + time.Second)
	_, err = registry.Claim(session.ID, org, "dev")
	require.ErrorIs(err, ErrSessionNotFound)
	require.Equal(0, registry.Len(), "an expired session should not hold the device's allowance")

	select {
	case <-session.Done():
	default:
		require.Fail("an expired session should release anything waiting on it")
	}
}

func TestRegistryBoundsSessionsPerDevice(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry(WithMaxSessionsPerDevice(2))
	org := uuid.New()

	first, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	_, err = registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	_, err = registry.Create(org, "dev", journalRequest())
	require.ErrorIs(err, ErrTooManySessions)

	_, err = registry.Create(org, "other", journalRequest())
	require.NoError(err, "the bound is per device, not per instance")

	registry.Close(first)
	_, err = registry.Create(org, "dev", journalRequest())
	require.NoError(err, "closing a session should return its allowance")
}

func TestRegistryBoundsSessionsPerInstance(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry(WithMaxSessions(2), WithMaxSessionsPerDevice(5))
	org := uuid.New()

	for i := 0; i < 2; i++ {
		_, err := registry.Create(org, fmt.Sprintf("dev-%d", i), journalRequest())
		require.NoError(err)
	}
	_, err := registry.Create(org, "dev-2", journalRequest())
	require.ErrorIs(err, ErrTooManySessions)
}

func TestRegistryCloseIsIdempotentAndReleasesTheSession(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry()
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	registry.Close(session)
	registry.Close(session)
	registry.Close(nil)

	require.Equal(0, registry.Len())
	select {
	case <-session.Done():
	default:
		require.Fail("a closed session should release anything waiting on it")
	}

	_, err = registry.Claim(session.ID, org, "dev")
	require.ErrorIs(err, ErrSessionNotFound)
}

func TestRegistryCloseLeavesOtherSessionsAlone(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry(WithMaxSessionsPerDevice(3))
	org := uuid.New()

	first, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	second, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)

	registry.Close(first)

	claimed, err := registry.Claim(second.ID, org, "dev")
	require.NoError(err)
	require.Same(second, claimed)
}

func TestRegistryCreateExpiresStaleSessionsFirst(t *testing.T) {
	require := require.New(t)
	now := time.Now()
	clock := now
	registry := NewRegistry(WithMaxSessionsPerDevice(1), WithSessionTTL(time.Minute),
		WithClock(func() time.Time { return clock }))
	org := uuid.New()

	_, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	_, err = registry.Create(org, "dev", journalRequest())
	require.ErrorIs(err, ErrTooManySessions)

	clock = now.Add(2 * time.Minute)
	_, err = registry.Create(org, "dev", journalRequest())
	require.NoError(err, "an abandoned session should not hold the allowance past its expiry")
}

func TestRegistryOptionGuards(t *testing.T) {
	require := require.New(t)
	registry := NewRegistry(
		WithMaxSessionsPerDevice(0),
		WithMaxSessions(-1),
		WithSessionTTL(0),
		WithClock(nil),
		WithIDSource(nil),
	)
	require.Equal(defaultMaxSessionsPerDevice, registry.maxPerDevice)
	require.Equal(defaultMaxSessions, registry.maxTotal)
	require.Equal(DefaultSessionTTL, registry.TTL())
	require.NotNil(registry.now)
	require.NotNil(registry.newID)
}

func TestRecordTerminal(t *testing.T) {
	require := require.New(t)
	require.False(Record{}.Terminal())
	require.True(Record{Result: &Result{Code: devicelogs.ResultOK}}.Terminal())
}

func TestRegistryDoesNotExpireAClaimedSession(t *testing.T) {
	require := require.New(t)
	now := time.Now()
	clock := now
	registry := NewRegistry(WithMaxSessionsPerDevice(1), WithSessionTTL(time.Minute),
		WithClock(func() time.Time { return clock }))
	org := uuid.New()

	session, err := registry.Create(org, "dev", journalRequest())
	require.NoError(err)
	_, err = registry.Claim(session.ID, org, "dev")
	require.NoError(err)

	// A followed log has no duration ceiling, so the identifier's expiry must
	// not end a retrieval that is already bound to its device.
	clock = now.Add(time.Hour)
	require.Equal(1, registry.Len(), "a claimed session should survive its identifier's expiry")
	select {
	case <-session.Done():
		require.Fail("a claimed session must not be released by the expiry sweep")
	default:
	}

	_, err = registry.Create(org, "dev", journalRequest())
	require.ErrorIs(err, ErrTooManySessions, "a live retrieval should still hold the device's allowance")

	registry.Close(session)
	_, err = registry.Create(org, "dev", journalRequest())
	require.NoError(err, "the allowance returns when the retrieval ends")
}
