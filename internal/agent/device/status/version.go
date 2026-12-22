package status

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
)

const (
	agentStatusVersionRange = int64(1 << 32)
	// JSON numbers pass through a float64 decoder.
	maxAgentStatusVersion = v1beta1.MaxAgentStatusVersion
)

var errStatusVersionWiped = errors.New("agent status version state wiped")

// VersionState owns the agent status version and its persisted range boundary.
// It reserves a range above both the stored version and the local boundary,
// persists the pending watermark before use, and hands out values from that
// range. A delayed write from a previous process carries a version below the
// new range, so the server rejects it.
type VersionState struct {
	mu         sync.Mutex
	rw         fileio.ReadWriter
	path       string
	legacyPath string
	loaded     bool
	boundary   int64
	observed   int64
	reserved   bool
	wiped      bool
}

// NewVersionState reads the version boundary from the agent data directory.
// On first start it adopts the legacy firmware report sequence boundary.
func NewVersionState(rw fileio.ReadWriter, dataDir string) *VersionState {
	return &VersionState{
		rw:         rw,
		path:       filepath.Join(dataDir, "status", "agent-status-version"),
		legacyPath: filepath.Join(dataDir, "firmware", "report-sequence"),
	}
}

// Next returns the next status version to send. Before the first value, and
// when the current range is exhausted or pending, it reserves a new range
// above the local boundary and the last version the server reported.
func (s *VersionState) Next() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.wiped {
		return 0, errStatusVersionWiped
	}
	if err := s.load(); err != nil {
		return 0, err
	}
	if !s.reserved || s.boundary <= 0 || s.boundary%agentStatusVersionRange == agentStatusVersionRange-1 {
		if err := s.reserve(); err != nil {
			return 0, err
		}
	}
	next := s.boundary + 1
	if next > maxAgentStatusVersion {
		return 0, fmt.Errorf("agent status version exhausted")
	}
	s.boundary = next
	return next, nil
}

// Persist records the last handed-out version so a clean restart can tell how
// much of the reserved range was used. The pending watermark written during
// reservation is what keeps delayed writes safe.
func (s *VersionState) Persist() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.wiped || s.boundary == 0 {
		return nil
	}
	return s.write(s.boundary)
}

// Wipe removes the persisted boundary and stops the state from writing it
// again, so decommissioning leaves the data directory empty.
func (s *VersionState) Wipe() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.wiped = true
	s.loaded = true
	s.boundary = 0
	s.reserved = false
	if err := s.rw.RemoveAll(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove agent status version: %w", err)
	}
	return nil
}

// ForceReserve makes the next call to Next reserve a new range. It is used
// after the server rejects a write as stale.
func (s *VersionState) ForceReserve() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved = false
}

// ReserveAbove records the last version the server accepted and forces the
// next reservation above it. It is used after a stale-version conflict.
func (s *VersionState) ReserveAbove(stored int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored >= 0 && stored <= maxAgentStatusVersion && stored > s.observed {
		s.observed = stored
	}
	s.reserved = false
}

func (s *VersionState) load() error {
	if s.loaded {
		return nil
	}
	data, err := s.rw.ReadFileLimited(s.path, 19)
	switch {
	case err == nil:
		boundary, parseErr := strconv.ParseInt(string(data), 10, 64)
		if parseErr != nil || boundary < -maxAgentStatusVersion || boundary > maxAgentStatusVersion {
			return fmt.Errorf("invalid agent status version")
		}
		s.boundary = boundary
		s.loaded = true
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("read agent status version: %w", err)
	}

	// Adopt the legacy firmware report sequence on first start.
	data, err = s.rw.ReadFileLimited(s.legacyPath, 19)
	switch {
	case err == nil:
		boundary, parseErr := strconv.ParseInt(string(data), 10, 64)
		if parseErr != nil || boundary < -maxAgentStatusVersion || boundary > maxAgentStatusVersion {
			return fmt.Errorf("invalid legacy firmware report sequence")
		}
		s.boundary = boundary
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("read legacy firmware report sequence: %w", err)
	}
	s.loaded = true
	return nil
}

func (s *VersionState) reserve() error {
	base := s.observed
	local := s.boundary
	if local < 0 {
		local = -local
	}
	if local > base {
		base = local
	}
	watermark := (base/agentStatusVersionRange + 1) * agentStatusVersionRange
	if watermark <= base || watermark >= maxAgentStatusVersion {
		return fmt.Errorf("agent status version exhausted")
	}
	if err := s.write(-watermark); err != nil {
		return err
	}
	s.boundary = watermark
	s.reserved = true
	s.observed = 0
	return nil
}

func (s *VersionState) write(value int64) error {
	if err := s.rw.WriteFileDurable(s.path, strconv.AppendInt(nil, value, 10), 0o700, 0o600); err != nil {
		return fmt.Errorf("persist agent status version: %w", err)
	}
	return nil
}
