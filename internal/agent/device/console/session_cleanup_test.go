package console

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	grpc_v1 "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func readPidFile(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return pid
}

func processGone(pid int) bool {
	if pid == 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	// A zombie is dead for our purposes even if its parent has not reaped it.
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	if idx := strings.LastIndex(string(data), ")"); idx >= 0 && len(data) > idx+2 {
		return data[idx+2] == 'Z'
	}
	return false
}

func TestConsoleSessionCleanup(t *testing.T) {
	t.Run("When a console is removed from the desired spec it should terminate the session process", func(t *testing.T) {
		v := setupVars(t)
		mockExecutor := executer.NewMockExecuter(v.ctrl)
		v.controller.executor = mockExecutor

		pidFile := filepath.Join(t.TempDir(), "direct.pid")
		command := fmt.Sprintf("echo $$ > %s; exec sleep 300", pidFile)
		mockExecutor.EXPECT().
			CommandContext(gomock.Any(), "sudo", "-u", v.controller.user, "--non-interactive", "--", "/bin/bash", "-c", command).
			DoAndReturn(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "/bin/bash", "-c", command)
			})

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 0)
		mockRecv(v)

		var directPid int
		t.Cleanup(func() {
			v.closeRecv()
			if directPid != 0 {
				_ = syscall.Kill(directPid, syscall.SIGKILL)
			}
		})

		v.controller.sync(v.ctx, desiredSpec(deviceConsole("session-1", sessionMetadata(t, "", nil,
			&v1beta1.DeviceCommand{Command: "/bin/bash", Args: []string{"-c", command}}, false))))

		require.Eventually(t, func() bool {
			directPid = readPidFile(pidFile)
			return directPid != 0
		}, 3*time.Second, 10*time.Millisecond, "session process did not start")

		// The server removes the console from the device spec when the UI session ends.
		v.controller.sync(v.ctx, desiredSpec())

		require.Eventually(t, func() bool {
			v.controller.mu.Lock()
			defer v.controller.mu.Unlock()
			return len(v.controller.activeSessions) == 0
		}, time.Second, 50*time.Millisecond, "session remained active after removal from desired spec")

		require.Eventually(t, func() bool {
			return processGone(directPid)
		}, time.Second, 50*time.Millisecond, "console process still running after removal from desired spec")
	})

	t.Run("When a non-TTY session disconnects it should terminate its child processes", func(t *testing.T) {
		v := setupVars(t)
		realExecutor := executer.NewCommonExecuter()
		mockExecutor := executer.NewMockExecuter(v.ctrl)
		v.controller.executor = mockExecutor

		dir := t.TempDir()
		directPidFile := filepath.Join(dir, "direct.pid")
		childPidFile := filepath.Join(dir, "child.pid")
		command := fmt.Sprintf("echo $$ > %s; sleep 300 & echo $! > %s; wait", directPidFile, childPidFile)
		mockExecutor.EXPECT().
			CommandContext(gomock.Any(), "sudo", "-u", v.controller.user, "--non-interactive", "--", "/bin/bash", "-c", command).
			DoAndReturn(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				cmd := realExecutor.CommandContext(ctx, "sudo", "-u", v.controller.user, "--non-interactive", "--", "/bin/bash", "-c", command)
				cmd.Path = "/bin/bash"
				cmd.Args = []string{"/bin/bash", "-c", command}
				return cmd
			})

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 0)
		mockRecv(v)

		var directPid, childPid int
		t.Cleanup(func() {
			v.closeRecv()
			if childPid != 0 {
				_ = syscall.Kill(childPid, syscall.SIGKILL)
			}
			if directPid != 0 {
				_ = syscall.Kill(directPid, syscall.SIGKILL)
			}
		})

		v.controller.sync(v.ctx, desiredSpec(deviceConsole("session-2", sessionMetadata(t, "", nil,
			&v1beta1.DeviceCommand{Command: "/bin/bash", Args: []string{"-c", command}}, false))))

		require.Eventually(t, func() bool {
			directPid = readPidFile(directPidFile)
			childPid = readPidFile(childPidFile)
			return directPid != 0 && childPid != 0
		}, 3*time.Second, 10*time.Millisecond, "session child process did not start")

		v.closeRecv()

		require.Eventually(t, func() bool {
			return processGone(childPid)
		}, 2*time.Second, 50*time.Millisecond, "child process survived console disconnect")
	})

	t.Run("When a TTY session disconnects it should terminate its child processes", func(t *testing.T) {
		v := setupVars(t)
		mockExecutor := executer.NewMockExecuter(v.ctrl)
		v.controller.executor = mockExecutor

		dir := t.TempDir()
		directPidFile := filepath.Join(dir, "direct.pid")
		childPidFile := filepath.Join(dir, "child.pid")
		command := fmt.Sprintf("echo $$ > %s; sleep 300 & echo $! > %s; wait", directPidFile, childPidFile)
		mockExecutor.EXPECT().
			CommandContext(gomock.Any(), "sudo", "-u", v.controller.user, "--login", "--", "/bin/sh", "-c", command).
			DoAndReturn(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				return cmd
			})

		mockStream(v)
		mockCloseSend(v)
		mockSend(v, 0)
		mockRecv(v)

		var directPid, childPid int
		t.Cleanup(func() {
			v.closeRecv()
			if childPid != 0 {
				_ = syscall.Kill(childPid, syscall.SIGKILL)
			}
			if directPid != 0 {
				_ = syscall.Kill(directPid, syscall.SIGKILL)
			}
		})

		v.controller.sync(v.ctx, desiredSpec(deviceConsole("session-3", sessionMetadata(t, "xterm", nil,
			&v1beta1.DeviceCommand{Command: "/bin/sh", Args: []string{"-c", command}}, true))))

		require.Eventually(t, func() bool {
			directPid = readPidFile(directPidFile)
			childPid = readPidFile(childPidFile)
			return directPid != 0 && childPid != 0
		}, 3*time.Second, 10*time.Millisecond, "TTY session child process did not start")

		v.closeRecv()

		require.Eventually(t, func() bool {
			return processGone(childPid)
		}, 2*time.Second, 50*time.Millisecond, "TTY child process survived console disconnect")
	})

	t.Run("When a session is removed before its start goroutine registers it should not start", func(t *testing.T) {
		v := setupVars(t)
		v.mockGrpcClient.EXPECT().Stream(gomock.Any()).Times(0)

		// Record an empty desired state, then run the start path that a
		// previously spawned goroutine would execute.
		v.controller.sync(v.ctx, desiredSpec())
		v.controller.start(v.ctx, deviceConsole("session-1", sessionMetadata(t, "", nil,
			&v1beta1.DeviceCommand{Command: "sleep", Args: []string{"300"}}, false)))

		v.controller.mu.Lock()
		defer v.controller.mu.Unlock()
		require.Empty(t, v.controller.activeSessions, "a session that is no longer desired must not remain active")
	})

	t.Run("When multiple consoles are active it should only stop the removed one", func(t *testing.T) {
		v := setupVars(t)
		mockExecutor := executer.NewMockExecuter(v.ctrl)
		v.controller.executor = mockExecutor

		newStream := func() (*MockRouterService_StreamClient, func()) {
			stream := NewMockRouterService_StreamClient(v.ctrl)
			closed := make(chan struct{})
			var once sync.Once
			closeStream := func() { once.Do(func() { close(closed) }) }
			stream.EXPECT().Send(gomock.Any()).Return(nil).AnyTimes()
			stream.EXPECT().CloseSend().DoAndReturn(func() error {
				closeStream()
				return nil
			}).AnyTimes()
			stream.EXPECT().Recv().DoAndReturn(func() (*grpc_v1.StreamResponse, error) {
				<-closed
				return nil, io.EOF
			}).AnyTimes()
			return stream, closeStream
		}
		streamA, closeA := newStream()
		streamB, closeB := newStream()
		v.mockGrpcClient.EXPECT().Stream(gomock.Any()).Return(streamA, nil).Times(1)
		v.mockGrpcClient.EXPECT().Stream(gomock.Any()).Return(streamB, nil).Times(1)

		dir := t.TempDir()
		pidFileA := filepath.Join(dir, "a.pid")
		pidFileB := filepath.Join(dir, "b.pid")
		commandA := fmt.Sprintf("echo $$ > %s; exec sleep 300", pidFileA)
		commandB := fmt.Sprintf("echo $$ > %s; exec sleep 300", pidFileB)

		mockExecutor.EXPECT().
			CommandContext(gomock.Any(), "sudo", "-u", v.controller.user, "--non-interactive", "--", "/bin/bash", "-c", commandA).
			DoAndReturn(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "/bin/bash", "-c", commandA)
			})
		mockExecutor.EXPECT().
			CommandContext(gomock.Any(), "sudo", "-u", v.controller.user, "--non-interactive", "--", "/bin/bash", "-c", commandB).
			DoAndReturn(func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "/bin/bash", "-c", commandB)
			})

		consoleA := deviceConsole("session-a", sessionMetadata(t, "", nil,
			&v1beta1.DeviceCommand{Command: "/bin/bash", Args: []string{"-c", commandA}}, false))
		consoleB := deviceConsole("session-b", sessionMetadata(t, "", nil,
			&v1beta1.DeviceCommand{Command: "/bin/bash", Args: []string{"-c", commandB}}, false))

		var pidA, pidB int
		t.Cleanup(func() {
			closeA()
			closeB()
			if pidA != 0 {
				_ = syscall.Kill(pidA, syscall.SIGKILL)
			}
			if pidB != 0 {
				_ = syscall.Kill(pidB, syscall.SIGKILL)
			}
		})

		v.controller.sync(v.ctx, desiredSpec(consoleA, consoleB))

		require.Eventually(t, func() bool {
			pidA = readPidFile(pidFileA)
			pidB = readPidFile(pidFileB)
			return pidA != 0 && pidB != 0
		}, 3*time.Second, 10*time.Millisecond, "both session processes did not start")

		require.Eventually(t, func() bool {
			v.controller.mu.Lock()
			defer v.controller.mu.Unlock()
			return len(v.controller.activeSessions) == 2
		}, time.Second, 50*time.Millisecond, "both sessions should be active")

		// Remove only session B; session A must keep running.
		v.controller.sync(v.ctx, desiredSpec(consoleA))

		require.Eventually(t, func() bool {
			v.controller.mu.Lock()
			defer v.controller.mu.Unlock()
			return len(v.controller.activeSessions) == 1 && v.controller.activeSessions[0].id == "session-a"
		}, time.Second, 50*time.Millisecond, "only the removed session should be stopped")

		require.Eventually(t, func() bool {
			return processGone(pidB)
		}, time.Second, 50*time.Millisecond, "removed session's process should be gone")
		require.False(t, processGone(pidA), "remaining session's process must keep running")
	})

	t.Run("When an inactive session ages out it should allow the same console ID to start again", func(t *testing.T) {
		manager := &Manager{}
		stale := &session{id: "stale-console"}
		require.True(t, manager.add(stale))
		manager.inactivate(stale)

		stale.inactiveTimestamp = time.Now().Add(-cleanupDuration - time.Second)

		require.True(t, manager.add(&session{id: "stale-console"}),
			"a console still present in desired spec should be startable after inactive cleanup")
	})
}
