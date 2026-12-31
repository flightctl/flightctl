package client

import (
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
)

func TestSystemdRequestReload(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit int
	}{
		{name: "When a reload can be queued it should return after submitting it"},
		{name: "When submission is rejected it should report the request failure", exit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := executer.NewMockExecuter(gomock.NewController(t))
			mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "--no-block", "reload", "crio.service").Return("", "", tc.exit)
			err := NewSystemd(mockExec, v1beta1.RootUsername).RequestReload(t.Context(), "crio.service")
			if tc.exit != 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSystemdRequestStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		units []string
		exit  int
	}{
		{name: "When a start can be queued it should return after submitting it", units: []string{"network-online.target"}},
		{name: "When submission is rejected it should report the request failure", units: []string{"network-online.target"}, exit: 1},
		{name: "When no units are supplied it should report the missing units"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockExec := executer.NewMockExecuter(gomock.NewController(t))
			if len(tc.units) > 0 {
				mockExec.EXPECT().ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", "--no-block", "start", "network-online.target").Return("", "", tc.exit)
			}
			err := NewSystemd(mockExec, v1beta1.RootUsername).RequestStart(t.Context(), tc.units...)
			if tc.exit != 0 || len(tc.units) == 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSystemdUserClient(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	testcases := []struct {
		expectedArgs []any
		run          func(m executer.Executer) error
	}{
		{
			expectedArgs: []any{"--user", "-M", "flightctl@", "restart", "testunit"},
			run: func(m executer.Executer) error {
				systemd := NewSystemd(m, "flightctl")
				return systemd.Restart(t.Context(), "testunit")
			},
		},
		{
			expectedArgs: []any{"restart", "testunit"},
			run: func(m executer.Executer) error {
				systemd := NewSystemd(m, v1beta1.RootUsername)
				return systemd.Restart(t.Context(), "testunit")
			},
		},
	}

	for _, tt := range testcases {
		mockExec := executer.NewMockExecuter(ctrl)
		mockExec.EXPECT().
			ExecuteWithContext(gomock.Any(), "/usr/bin/systemctl", tt.expectedArgs...).
			Return("", "", 0)

		err := tt.run(mockExec)
		require.NoError(t, err)
	}
}
