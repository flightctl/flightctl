package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVMIDs(t *testing.T) {
	tests := []struct {
		name  string
		procs int
		extra int
		want  []int
	}{
		{name: "When there are no extra VMs it should list one VM for each worker", procs: 2, want: []int{1, 2}},
		{name: "When a worker needs extra VMs it should list them after its own", procs: 1, extra: 2, want: []int{1, 101, 102}},
		{name: "When several workers need extra VMs it should keep the IDs apart", procs: 2, extra: 1, want: []int{1, 101, 2, 201}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, vmIDs(tt.procs, tt.extra))
		})
	}
}

func TestEnvInt(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  int
	}{
		{name: "When the variable is empty it should return the fallback", value: "", want: 7},
		{name: "When the variable is not a number it should return the fallback", value: "x", want: 7},
		{name: "When the variable is not positive it should return the fallback", value: "0", want: 7},
		{name: "When the variable is a positive number it should return it", value: "3", want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PREWARM_TEST_VALUE", tt.value)
			require.Equal(t, tt.want, envInt("PREWARM_TEST_VALUE", 7))
		})
	}
}
