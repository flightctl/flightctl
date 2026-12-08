package spec

import (
	"context"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	deviceos "github.com/flightctl/flightctl/internal/agent/device/os"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type memoryPolicyAdmissionStore struct {
	renderedVersion string
	specHash        string
	admission       policyAdmission
	loaded          bool
	saveErr         error
	saveCalls       int
}

func (s *memoryPolicyAdmissionStore) Load(renderedVersion, specHash string) (policyAdmission, bool) {
	if s.loaded && s.renderedVersion == renderedVersion && s.specHash == specHash {
		return s.admission, true
	}
	return policyAdmission{}, false
}

func (s *memoryPolicyAdmissionStore) Save(renderedVersion, specHash string, admission policyAdmission) error {
	s.saveCalls++
	if s.saveErr != nil {
		return s.saveErr
	}
	s.renderedVersion = renderedVersion
	s.specHash = specHash
	s.admission = admission
	s.loaded = true
	return nil
}

func (s *memoryPolicyAdmissionStore) Prune(renderedVersion, specHash string) error {
	if s.loaded && (s.renderedVersion != renderedVersion || s.specHash != specHash) {
		s.loaded = false
	}
	return nil
}

func (s *memoryPolicyAdmissionStore) Clear() error {
	s.loaded = false
	return nil
}

func TestFilePolicyAdmissionStore(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	readWriter := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(dataDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(dataDir)),
	)
	store := newFilePolicyAdmissionStore(readWriter, ".", log.NewPrefixLogger("test"))

	_, ok := store.Load("7", "hash-7")
	require.False(t, ok, "a missing admission file must fail closed")
	require.NoError(t, store.Save("7", "hash-7", policyAdmission{
		downloadPolicySatisfied: true,
		updatePolicySatisfied:   false,
	}))
	data, err := readWriter.ReadFile(policyAdmissionFileName)
	require.NoError(t, err)
	require.JSONEq(t, `{"schemaVersion":1,"admissions":[{"renderedVersion":"7","specHash":"hash-7","downloadPolicySatisfied":true,"updatePolicySatisfied":false}]}`, string(data))

	admission, ok := store.Load("7", "hash-7")
	require.True(t, ok)
	require.True(t, admission.downloadPolicySatisfied)
	require.False(t, admission.updatePolicySatisfied)

	_, ok = store.Load("8", "hash-7")
	require.False(t, ok, "admission for a different rendered version must be ignored")
	require.NoError(t, store.Save("8", "hash-8", policyAdmission{
		downloadPolicySatisfied: true,
		updatePolicySatisfied:   true,
	}))
	_, ok = store.Load("7", "hash-7")
	require.True(t, ok, "saving another revision must preserve the existing admission")
	require.NoError(t, store.Prune("8", "hash-8"))
	_, ok = store.Load("7", "hash-7")
	require.False(t, ok, "pruning the current revision must discard superseded admissions")
	_, ok = store.Load("8", "hash-8")
	require.True(t, ok, "pruning must retain the current revision admission")

	require.NoError(t, readWriter.WriteFile(policyAdmissionFileName, []byte("not-json"), 0o600))
	_, ok = store.Load("7", "hash-7")
	require.False(t, ok, "corrupt admission state must fail closed")

	require.NoError(t, store.Clear())
	_, ok = store.Load("7", "hash-7")
	require.False(t, ok)
}

func newAdmissionQueue(t *testing.T, manager policy.Manager, store policyAdmissionStore) *queueManager {
	t.Helper()
	logger := log.NewPrefixLogger("test")
	return newQueueManager(
		1,
		0,
		poll.Config{},
		manager,
		newCache(logger),
		logger,
		store,
	).(*queueManager)
}

func TestPolicyAdmissionSurvivesRestart(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	dataDir := t.TempDir()
	readWriter := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(dataDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(dataDir)),
	)
	store := newFilePolicyAdmissionStore(readWriter, ".", log.NewPrefixLogger("test"))
	firstManager := policy.NewMockManager(ctrl)
	firstManager.EXPECT().IsReady(gomock.Any(), policy.Download).Return(true)
	firstManager.EXPECT().IsReady(gomock.Any(), policy.Update).Return(true)
	firstQueue := newAdmissionQueue(t, firstManager, store)
	firstQueue.Add(context.Background(), newVersionedDeviceWithHash("7", "hash-7"))
	_, admitted := store.Load("7", "hash-7")
	require.True(t, admitted)

	secondManager := policy.NewMockManager(ctrl)
	secondQueue := newAdmissionQueue(t, secondManager, store)
	secondQueue.Add(context.Background(), newVersionedDeviceWithHash("7", "hash-7"))

	got, ok := secondQueue.Next(context.Background())
	require.True(t, ok, "an admitted revision must remain available after restart")
	require.Equal(t, "7", got.Version())
}

func TestQueuedSpecDoesNotLoseDesiredAdmissionOnRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dataDir := t.TempDir()
	readWriter := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(dataDir)),
		fileio.NewWriter(fileio.WithWriterRootDir(dataDir)),
	)
	logger := log.NewPrefixLogger("test")

	current := newVersionedDeviceWithHash("9", "hash-current")
	desiredA := newVersionedDeviceWithHash("10", "hash-a")
	desiredA.Spec.UpdatePolicy = &v1beta1.DeviceUpdatePolicySpec{
		UpdateSchedule: &v1beta1.UpdateSchedule{
			TimeZone: lo.ToPtr(v1beta1.TimeZone("UTC")),
			OneTimeWindows: lo.ToPtr([]v1beta1.OneTimeWindow{{
				Date:               "2000-01-01",
				StartTime:          "00:00",
				StartGraceDuration: "1h",
			}}),
		},
	}
	for specType, device := range map[Type]*v1beta1.Device{
		Current:  current,
		Desired:  desiredA,
		Rollback: current,
	} {
		require.NoError(t, writeDeviceToFile(readWriter, device, string(specType)+".json", specType == Rollback))
	}

	// Seed A's durable admission as if its one-time window was open when A was
	// first admitted. Its fixed window is expired by the time the restarted
	// manager evaluates it.
	store := newFilePolicyAdmissionStore(readWriter, ".", logger)
	require.NoError(t, store.Save(desiredA.Version(), desiredA.SpecHash(), policyAdmission{
		downloadPolicySatisfied: true,
		updatePolicySatisfied:   true,
	}))

	firstManager := NewManager(
		"test-device",
		".",
		policy.NewManager(logger),
		readWriter,
		nil,
		deviceos.Capabilities{},
		poll.Config{},
		poll.Config{},
		nil,
		nil,
		logger,
	)
	require.NoError(t, firstManager.Ensure(context.Background()))

	// Mirror consumeLatest's Sync + queue.Add handoff, stopping before
	// getDeviceFromQueue can replace A in desired.json with B.
	desiredB := newVersionedDeviceWithHash("11", "hash-b")
	require.NoError(t, firstManager.policyManager.Sync(ctx, desiredB.Spec))
	firstManager.queue.Add(ctx, desiredB)

	persistedDesired, err := firstManager.Read(Desired)
	require.NoError(t, err)
	require.Equal(t, desiredA.Version(), persistedDesired.Version(), "B must not replace A before the simulated restart")
	_, admitted := firstManager.admissionStore.Load(desiredB.Version(), desiredB.SpecHash())
	require.True(t, admitted, "queueing B should persist B's ready policy state")

	// A's one-time window is now expired. The new manager has no in-memory
	// queue state and does not fetch or re-add B; it must recover A's admission
	// from the same files that survived the restart.
	restartedManager := NewManager(
		"test-device",
		".",
		policy.NewManager(logger),
		readWriter,
		nil,
		deviceos.Capabilities{},
		poll.Config{},
		poll.Config{},
		nil,
		nil,
		logger,
	)
	require.NoError(t, restartedManager.Ensure(context.Background()))

	desired, _, err := restartedManager.GetDesired(ctx)
	require.NoError(t, err)
	require.Equal(t, desiredA.Version(), desired.Version())
	require.NoError(t, restartedManager.CheckPolicy(ctx, policy.Update, desiredA.Version()), "A's previously satisfied update policy must survive until A is replaced")
}

func TestPolicyAdmissionKeepsUpdateBlockedAfterRestart(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	store := &memoryPolicyAdmissionStore{}
	firstManager := policy.NewMockManager(ctrl)
	firstManager.EXPECT().IsReady(gomock.Any(), policy.Download).Return(true)
	firstManager.EXPECT().IsReady(gomock.Any(), policy.Update).Return(false)
	firstQueue := newAdmissionQueue(t, firstManager, store)
	firstQueue.Add(context.Background(), newVersionedDeviceWithHash("7", "hash-7"))
	require.Equal(t, 1, store.saveCalls)

	secondManager := policy.NewMockManager(ctrl)
	secondManager.EXPECT().IsReady(gomock.Any(), policy.Update).Return(false).AnyTimes()
	secondQueue := newAdmissionQueue(t, secondManager, store)
	secondQueue.Add(context.Background(), newVersionedDeviceWithHash("7", "hash-7"))

	got, ok := secondQueue.Next(context.Background())
	require.True(t, ok, "download admission should remain available while update is blocked")
	require.Equal(t, "7", got.Version())
	require.ErrorIs(t, secondQueue.CheckPolicy(context.Background(), policy.Update, "7"), deviceerrors.ErrUpdatePolicyNotReady)
}

func TestPolicyAdmissionSaveFailureFailsClosed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	store := &memoryPolicyAdmissionStore{saveErr: errors.New("disk full")}
	manager := policy.NewMockManager(ctrl)
	manager.EXPECT().IsReady(gomock.Any(), policy.Download).Return(true).AnyTimes()
	manager.EXPECT().IsReady(gomock.Any(), policy.Update).Return(true).AnyTimes()
	queue := newAdmissionQueue(t, manager, store)
	queue.Add(context.Background(), newVersionedDeviceWithHash("7", "hash-7"))

	got, ok := queue.Next(context.Background())
	require.False(t, ok, "a revision must not be admitted when its durable state cannot be saved")
	require.NotNil(t, got)
	require.Equal(t, "7", got.Version())
	state := queue.requeueLookup[7]
	require.False(t, state.downloadPolicySatisfied)
	require.False(t, state.updatePolicySatisfied)
	require.GreaterOrEqual(t, store.saveCalls, 2)
}
