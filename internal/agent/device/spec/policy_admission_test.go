package spec

import (
	"context"
	"errors"
	"testing"

	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/policy"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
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

	admission, ok := store.Load("7", "hash-7")
	require.True(t, ok)
	require.True(t, admission.downloadPolicySatisfied)
	require.False(t, admission.updatePolicySatisfied)

	_, ok = store.Load("8", "hash-7")
	require.False(t, ok, "admission for a different rendered version must be ignored")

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
