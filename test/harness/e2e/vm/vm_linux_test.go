package vm

import "testing"

func TestMemAvailableBytes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		meminfo string
		want    uint64
		wantOK  bool
	}{
		{"When MemAvailable is present it should convert KiB to bytes", "MemTotal: 16000 kB\nMemFree: 10 kB\nMemAvailable:    2048 kB\n", 2048 << 10, true},
		{"When MemAvailable is missing it should report no value", "MemTotal: 16000 kB\n", 0, false},
		{"When MemAvailable is malformed it should report no value", "MemAvailable: lots kB\n", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := memAvailableBytes(tc.meminfo)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("memAvailableBytes() = %d, %v; want %d, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
