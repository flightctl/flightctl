package spec

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/log"
)

const (
	policyAdmissionFileName = "policy-admission.json"
	policyAdmissionSchema   = 1
)

// policyAdmission records which policy checks have already admitted a
// particular rendered spec. It is intentionally kept separate from
// desired.json: desired.json is the desired state, while this file records
// historical authorization state that must survive an agent restart.
type policyAdmission struct {
	downloadPolicySatisfied bool
	updatePolicySatisfied   bool
}

type policyAdmissionRecord struct {
	SchemaVersion           int    `json:"schemaVersion"`
	RenderedVersion         string `json:"renderedVersion"`
	SpecHash                string `json:"specHash"`
	DownloadPolicySatisfied bool   `json:"downloadPolicySatisfied"`
	UpdatePolicySatisfied   bool   `json:"updatePolicySatisfied"`
}

type policyAdmissionStore interface {
	Load(renderedVersion, specHash string) (policyAdmission, bool)
	Save(renderedVersion, specHash string, admission policyAdmission) error
	Clear() error
}

type filePolicyAdmissionStore struct {
	readWriter fileio.ReadWriter
	path       string
	log        *log.PrefixLogger
}

func newFilePolicyAdmissionStore(readWriter fileio.ReadWriter, dataDir string, log *log.PrefixLogger) *filePolicyAdmissionStore {
	return &filePolicyAdmissionStore{
		readWriter: readWriter,
		path:       filepath.Join(dataDir, policyAdmissionFileName),
		log:        log,
	}
}

func (s *filePolicyAdmissionStore) Load(renderedVersion, specHash string) (policyAdmission, bool) {
	data, err := s.readWriter.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return policyAdmission{}, false
		}
		s.warnf("Failed to read policy admission state: %v", err)
		return policyAdmission{}, false
	}

	var record policyAdmissionRecord
	if err := json.Unmarshal(data, &record); err != nil {
		s.warnf("Ignoring invalid policy admission state: %v", err)
		return policyAdmission{}, false
	}
	if record.SchemaVersion != policyAdmissionSchema {
		s.warnf("Ignoring unsupported policy admission schema version: %d", record.SchemaVersion)
		return policyAdmission{}, false
	}
	if record.RenderedVersion != renderedVersion || record.SpecHash != specHash {
		return policyAdmission{}, false
	}

	return policyAdmission{
		downloadPolicySatisfied: record.DownloadPolicySatisfied,
		updatePolicySatisfied:   record.UpdatePolicySatisfied,
	}, true
}

func (s *filePolicyAdmissionStore) Save(renderedVersion, specHash string, admission policyAdmission) error {
	record := policyAdmissionRecord{
		SchemaVersion:           policyAdmissionSchema,
		RenderedVersion:         renderedVersion,
		SpecHash:                specHash,
		DownloadPolicySatisfied: admission.downloadPolicySatisfied,
		UpdatePolicySatisfied:   admission.updatePolicySatisfied,
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal policy admission state: %w", err)
	}
	if err := s.readWriter.WriteFileDurable(s.path, data, 0o700, 0o600); err != nil {
		return fmt.Errorf("persist policy admission state: %w", err)
	}
	return nil
}

func (s *filePolicyAdmissionStore) Clear() error {
	if err := s.readWriter.RemoveFile(s.path); err != nil {
		return fmt.Errorf("clear policy admission state: %w", err)
	}
	return nil
}

func (s *filePolicyAdmissionStore) warnf(format string, args ...any) {
	if s.log != nil {
		s.log.Warnf(format, args...)
	}
}
