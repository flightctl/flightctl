package systeminfo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agent/config"
)

const firmwareHostFactLimit = 16 * 1024

// FirmwareHostInfo holds read-only platform observations from a single boot.
type FirmwareHostInfo struct {
	BootID          string
	BoardCompatible []string
	Carrier         string
	SKU             string
	OSID            string
	OSVersion       string
	KernelRelease   string
	FirmwareBuild   string
}

// ReadFirmwareHostInfo collects host identity independently of configured inventory.
func (m *manager) ReadFirmwareHostInfo(ctx context.Context) (FirmwareHostInfo, error) {
	m.mu.Lock()
	timeout := m.collectionTimeout
	m.mu.Unlock()
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultSystemInfoTimeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	read := func(path string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		data, err := m.readWriter.ReadFileLimited(path, firmwareHostFactLimit)
		if errors.Is(err, fs.ErrNotExist) {
			return "", ctx.Err()
		}
		if err != nil {
			return "", fmt.Errorf("read host identity %s: %w", path, err)
		}
		return string(data), ctx.Err()
	}

	info := FirmwareHostInfo{}
	var err error
	info.BootID, err = read(bootIDPath)
	if err != nil {
		return info, err
	}
	info.BootID = strings.TrimSpace(info.BootID)
	if info.BootID == "" {
		return info, errors.New("boot identity unavailable")
	}

	compat, err := read("/sys/firmware/devicetree/base/compatible")
	if err != nil {
		return info, err
	}
	if compat != "" {
		list, terminated := strings.CutSuffix(compat, "\x00")
		if !terminated {
			return info, errors.New("invalid device-tree compatible list")
		}
		info.BoardCompatible = strings.Split(list, "\x00")
		for _, value := range info.BoardCompatible {
			if value == "" || strings.TrimSpace(value) != value {
				info.BoardCompatible = nil
				return info, errors.New("invalid device-tree compatible list")
			}
		}
	}

	for _, fact := range []struct {
		path  string
		value *string
	}{
		{filepath.Join(dmiClassPath, "board_name"), &info.Carrier},
		{filepath.Join(dmiClassPath, "product_sku"), &info.SKU},
		{filepath.Join(dmiClassPath, "bios_version"), &info.FirmwareBuild},
		{"/proc/sys/kernel/osrelease", &info.KernelRelease},
	} {
		raw, err := read(fact.path)
		if err != nil {
			return info, err
		}
		*fact.value = strings.TrimSpace(raw)
	}

	release, err := read(osReleasePath)
	if err != nil {
		return info, err
	}
	info.OSID, info.OSVersion, err = firmwareOSIdentity(release)
	if err != nil {
		return info, err
	}
	bootID, err := read(bootIDPath)
	if err != nil {
		return info, err
	}
	if strings.TrimSpace(bootID) != info.BootID {
		return FirmwareHostInfo{}, errors.New("boot changed during firmware observation")
	}
	return info, nil
}

func firmwareOSIdentity(release string) (string, string, error) {
	fields := make(map[string]string, 2)
	for line := range strings.SplitSeq(release, "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found || (key != "ID" && key != "VERSION_ID") {
			continue
		}
		value = strings.Trim(value, "\x22'")
		if previous, exists := fields[key]; exists && previous != value {
			return "", "", errors.New("conflicting OS identity")
		}
		fields[key] = value
	}
	return fields["ID"], fields["VERSION_ID"], nil
}
