package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	grpc_v1 "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/agent/device/spec"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type lockBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *lockBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.Write(p)
}

func (l *lockBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buffer.String()
}

type vars struct {
	ctx              context.Context
	controller       *Manager
	ctrl             *gomock.Controller
	mockGrpcClient   *MockRouterServiceClient
	mockStreamClient *MockRouterService_StreamClient
	mockWatcher      *spec.MockWatcher
	executor         executer.Executer
	logger           *log.PrefixLogger
	recvChan         chan lo.Tuple2[*grpc_v1.StreamResponse, error]
	stdoutBuffer     lockBuffer
	stderrBuffer     lockBuffer
	errBuffer        lockBuffer
	closed           chan struct{}
	once             sync.Once
}

func setupVars(t *testing.T) *vars {
	ctrl := gomock.NewController(t)
	executor := executer.NewCommonExecuter()
	logger := log.NewPrefixLogger("console")
	logger.SetLevel(logrus.DebugLevel)
	mockGrpcClient := NewMockRouterServiceClient(ctrl)
	mockStreamClient := NewMockRouterService_StreamClient(ctrl)
	mockWatcher := spec.NewMockWatcher(ctrl)

	v := &vars{
		ctx:              context.Background(),
		ctrl:             ctrl,
		mockGrpcClient:   mockGrpcClient,
		mockStreamClient: mockStreamClient,
		mockWatcher:      mockWatcher,
		executor:         executor,
		logger:           logger,
		controller: NewManager(
			mockGrpcClient,
			"mydevice",
			lo.Must(user.Current()).Username,
			executor,
			mockWatcher,
			logger),
		recvChan: make(chan lo.Tuple2[*grpc_v1.StreamResponse, error]),
		closed:   make(chan struct{}),
	}

	t.Cleanup(func() { ctrl.Finish() }) // Equivalent to AfterEach
	return v
}

func sessionMetadata(t *testing.T, term string, initialDimensions *v1beta1.TerminalSize, command *v1beta1.DeviceCommand, tty bool) string {
	metadata := v1beta1.DeviceConsoleSessionMetadata{
		Term:              lo.Ternary(term != "", &term, nil),
		InitialDimensions: initialDimensions,
		Command:           command,
		TTY:               tty,
		Protocols: []string{
			StreamProtocolV5Name,
		},
	}
	b, err := json.Marshal(&metadata)
	require.Nil(t, err)
	return string(b)
}

func deviceConsole(id string, sessionMetadata string) v1beta1.DeviceConsole {
	return v1beta1.DeviceConsole{
		SessionID:       id,
		SessionMetadata: sessionMetadata,
	}
}

func desiredSpec(consoles ...v1beta1.DeviceConsole) *v1beta1.DeviceSpec {
	return &v1beta1.DeviceSpec{
		Consoles: &consoles,
	}
}

func mockStream(v *vars) {
	v.mockGrpcClient.EXPECT().Stream(gomock.Any()).Return(v.mockStreamClient, nil)
}

func mockSend(v *vars, times int) {
	m := v.mockStreamClient.EXPECT().Send(gomock.Any()).DoAndReturn(
		func(req *grpc_v1.StreamRequest) error {
			if req == nil || len(req.Payload) == 0 {
				return errors.New("unexpected nil request")
			}
			switch req.Payload[0] {
			case StdoutID:
				_, _ = v.stdoutBuffer.Write(req.Payload[1:])
			case StderrID:
				_, _ = v.stderrBuffer.Write(req.Payload[1:])
			case ErrID:
				_, _ = v.errBuffer.Write(req.Payload[1:])
			default:
				return errors.New("unexpected payload prefix")
			}
			return nil
		})
	if times > 0 {
		m.Times(times)
	} else {
		m.AnyTimes()
	}
}

func mockRecv(v *vars) {
	v.mockStreamClient.EXPECT().Recv().DoAndReturn(func() (*grpc_v1.StreamResponse, error) {
		select {
		case val := <-v.recvChan:
			return val.A, val.B
		case <-v.closed:
			return nil, io.EOF
		}
	}).AnyTimes()
}

func mockCloseSend(v *vars) {
	v.mockStreamClient.EXPECT().CloseSend().DoAndReturn(func() error {
		v.once.Do(func() {
			close(v.closed)
		})
		return nil
	}).AnyTimes()
}

func sendInput(t *testing.T, v *vars, id byte, b []byte) {
	t.Helper()
	select {
	case v.recvChan <- lo.Tuple2[*grpc_v1.StreamResponse, error]{
		A: &grpc_v1.StreamResponse{
			Payload: append([]byte{id}, b...),
		},
	}:
	case <-v.closed:
		t.Fatal("console stream closed before input")
	case <-time.After(2 * time.Second):
		t.Fatal("console did not receive input")
	}
}

func TestConsole(t *testing.T) {
	t.Run("no process created", func(t *testing.T) {
		v := setupVars(t)
		v.controller.sync(v.ctx, desiredSpec())
	})

	t.Run("create process and close without tty", func(t *testing.T) {
		v := setupVars(t)
		sessionID := uuid.New().String()
		consoleDef := deviceConsole(sessionID, sessionMetadata(t, "xterm", nil,
			&v1beta1.DeviceCommand{
				Command: "echo",
				Args: []string{
					"hello world",
				}},
			false))

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 2)
		mockRecv(v)

		v.controller.sync(v.ctx, desiredSpec(consoleDef))

		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.stdoutBuffer.String()), []byte("hello world"))
		}, 2*time.Second, 50*time.Millisecond, "Expected stdout to contain 'hello world'")
		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.errBuffer.String()), []byte(`Success`))
		}, 2*time.Second, 50*time.Millisecond, "Expected error to contain 'Success'")
	})

	t.Run("support exit code without tty", func(t *testing.T) {
		v := setupVars(t)
		sessionID := uuid.New().String()
		consoleDef := deviceConsole(sessionID, sessionMetadata(t, "xterm", nil,
			&v1beta1.DeviceCommand{
				Command: "/bin/bash",
				Args: []string{
					"-c",
					`exit 11`,
				}},
			false))

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 1)
		mockRecv(v)

		v.controller.sync(v.ctx, desiredSpec(consoleDef))

		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.errBuffer.String()), []byte(`"code":11`))
		}, 2*time.Second, 50*time.Millisecond, "Expected error buffer to contain exit code 11")
	})

	t.Run("pipe from stdin with sed replace without tty", func(t *testing.T) {
		v := setupVars(t)
		sessionID := uuid.New().String()
		consoleDef := deviceConsole(sessionID, sessionMetadata(t, "xterm", nil,
			&v1beta1.DeviceCommand{
				Command: "sed",
				Args: []string{
					"s/before/after/"},
			},
			false))

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 2)
		mockRecv(v)

		v.controller.sync(v.ctx, desiredSpec(consoleDef))

		sendInput(t, v, StdinID, []byte("before\n"))
		sendInput(t, v, CloseID, []byte{StdinID})

		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.stdoutBuffer.String()), []byte("after"))
		}, 2*time.Second, 50*time.Millisecond, "Expected stdout to contain 'after'")
		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.errBuffer.String()), []byte(`Success`))
		}, 2*time.Second, 50*time.Millisecond, "Expected error to contain 'Success'")
	})

	t.Run("separate stdout and stderr without tty", func(t *testing.T) {
		v := setupVars(t)
		sessionID := uuid.New().String()
		consoleDef := deviceConsole(sessionID, sessionMetadata(t, "xterm", nil, &v1beta1.DeviceCommand{
			Command: "/bin/bash",
			Args: []string{
				"-c",
				`echo stdout; echo stderr >&2`,
			},
		}, false))

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 3)
		mockRecv(v)

		v.controller.sync(v.ctx, desiredSpec(consoleDef))

		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.stdoutBuffer.String()), []byte("stdout"))
		}, 2*time.Second, 50*time.Millisecond, "Expected stdout to contain 'stdout'")
		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.stderrBuffer.String()), []byte("stderr"))
		}, 2*time.Second, 50*time.Millisecond, "Expected stderr to contain 'stderr'")
		require.Eventually(t, func() bool {
			return bytes.Contains([]byte(v.errBuffer.String()), []byte(`Success`))
		}, 2*time.Second, 50*time.Millisecond, "Expected error to contain 'Success'")
	})

	t.Run("echo stdin with tty", func(t *testing.T) {
		v := setupVars(t)
		sessionID := uuid.New().String()
		consoleDef := deviceConsole(sessionID, sessionMetadata(t, "xterm", &v1beta1.TerminalSize{
			Width:  256,
			Height: 50,
		}, nil, true))

		// Keep the real PTY and console streams. Only replace the login shell,
		// whose prompt and startup files depend on the runner.
		checkpoint, release, err := os.Pipe()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = checkpoint.Close()
			_ = release.Close()
		})
		executor := executer.NewMockExecuter(v.ctrl)
		v.controller.executor = executor
		executor.EXPECT().CommandContext(gomock.Any(), "sudo", "-u", v.controller.user, "--login").
			DoAndReturn(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `set -eu
test -t 0 && test -t 1 || exit 1
echo starting
IFS= read -r _ <&3
echo READY
IFS= read -r line
printf 'received <%s>\n' "$line"
IFS= read -r line
test "$line" = EXIT
echo draining
IFS= read -r _ <&3
echo drained`)
				cmd.ExtraFiles = []*os.File{checkpoint}
				return cmd
			})

		mockStream(v)
		mockCloseSend(v)
		mockRecv(v)
		mockSend(v, 0)

		ctx, cancel := context.WithCancel(v.ctx)
		v.controller.sync(ctx, desiredSpec(consoleDef))
		done := make(chan struct{})
		go func() {
			v.controller.sessionWg.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("console session did not drain")
			}
		})

		// Hold startup and the final write independently of PTY stdin so both
		// orderings are exercised even when the child runs immediately.
		releaseAt := func(stage string, timeout time.Duration) {
			t.Helper()
			require.Eventually(t, func() bool {
				return strings.Contains(v.stdoutBuffer.String(), stage)
			}, timeout, 50*time.Millisecond, "child did not reach %s", stage)
			require.Empty(t, v.errBuffer.String(), "process status before %s completed", stage)
			_, err := release.WriteString("\n")
			require.NoError(t, err)
		}
		releaseAt("starting", 3*time.Second)
		require.Eventually(t, func() bool {
			return strings.Contains(v.stdoutBuffer.String(), "READY")
		}, 3*time.Second, 50*time.Millisecond, "PTY child did not signal readiness")
		sendInput(t, v, StdinID, []byte("hello world\n"))
		require.Eventually(t, func() bool {
			return strings.Contains(v.stdoutBuffer.String(), "received <hello world>")
		}, 2*time.Second, 50*time.Millisecond, "PTY child did not process stdin")
		require.Empty(t, v.errBuffer.String())

		sendInput(t, v, StdinID, []byte("EXIT\n"))
		releaseAt("draining", 2*time.Second)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("console session did not finish after EXIT")
		}
		require.Contains(t, v.stdoutBuffer.String(), "drained")
		var status metav1.Status
		require.NoError(t, json.Unmarshal([]byte(v.errBuffer.String()), &status))
		require.Equal(t, metav1.StatusSuccess, status.Status)
		require.Zero(t, status.Code)
	})
}
