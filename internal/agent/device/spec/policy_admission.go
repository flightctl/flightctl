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
	policyAdmissionSchema   = 2
)

// policyAdmission records which policy checks have already admitted a
// particular rendered spec. It is intentionally kept separate from
// desired.json: desired.json is the desired state, while this file records
// historical authorization state that must survive an agent restart.
type policyAdmission struct {
	downloadPolicySatisfied bool
	updatePolicySatisfied   bool
}

type policyAdmissionEntry struct {
	RenderedVersion         string `json:"renderedVersion"`
	SpecHash                string `json:"specHash"`
	DownloadPolicySatisfied bool   `json:"downloadPolicySatisfied"`
	UpdatePolicySatisfied   bool   `json:"updatePolicySatisfied"`
}

type policyAdmissionRecord struct {
	SchemaVersion int                    `json:"schemaVersion"`
	Admissions    []policyAdmissionEntry `json:"admissions"`

	// These fields allow a schema-1 record to be read and migrated when the
	// agent first writes the new multi-entry format.
	RenderedVersion         string `json:"renderedVersion"`
	SpecHash                string `json:"specHash"`
	DownloadPolicySatisfied bool   `json:"downloadPolicySatisfied"`
	UpdatePolicySatisfied   bool   `json:"updatePolicySatisfied"`
}

type policyAdmissionStore interface {
	Load(renderedVersion, specHash string) (policyAdmission, bool)
	Save(renderedVersion, specHash string, admission policyAdmission) error
	Prune(renderedVersion, specHash string) error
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
	record, ok := s.readRecord()
	if !ok {
		return policyAdmission{}, false
	}

	for _, entry := range record.Admissions {
		if entry.RenderedVersion == renderedVersion && entry.SpecHash == specHash {
			return policyAdmission{
				downloadPolicySatisfied: entry.DownloadPolicySatisfied,
				updatePolicySatisfied:   entry.UpdatePolicySatisfied,
			}, true
		}
	}

	return policyAdmission{}, false
}

func (s *filePolicyAdmissionStore) Save(renderedVersion, specHash string, admission policyAdmission) error {
	record, ok := s.readRecord()
	if !ok {
		record = policyAdmissionRecord{SchemaVersion: policyAdmissionSchema}
	}
	record.SchemaVersion = policyAdmissionSchema
	entry := policyAdmissionEntry{
		RenderedVersion:         renderedVersion,
		SpecHash:                specHash,
		DownloadPolicySatisfied: admission.downloadPolicySatisfied,
		UpdatePolicySatisfied:   admission.updatePolicySatisfied,
	}
	updated := false
	for i := range record.Admissions {
		if record.Admissions[i].RenderedVersion == renderedVersion && record.Admissions[i].SpecHash == specHash {
			record.Admissions[i] = entry
			updated = true
			break
		}
	}
	if !updated {
		record.Admissions = append(record.Admissions, entry)
	}
	// Clear the legacy fields once the record is migrated to schema 2.
	record.RenderedVersion = ""
	record.SpecHash = ""
	record.DownloadPolicySatisfied = false
	record.UpdatePolicySatisfied = false
	return s.writeRecord(record)
}

func (s *filePolicyAdmissionStore) Prune(renderedVersion, specHash string) error {
	record, ok := s.readRecord()
	if !ok {
		return nil
	}
	kept := make([]policyAdmissionEntry, 0, 1)
	for _, entry := range record.Admissions {
		if entry.RenderedVersion == renderedVersion && entry.SpecHash == specHash {
			kept = append(kept, entry)
		}
	}
	record.SchemaVersion = policyAdmissionSchema
	record.Admissions = kept
	record.RenderedVersion = ""
	record.SpecHash = ""
	record.DownloadPolicySatisfied = false
	record.UpdatePolicySatisfied = false
	return s.writeRecord(record)
}

func (s *filePolicyAdmissionStore) readRecord() (policyAdmissionRecord, bool) {
	data, err := s.readWriter.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return policyAdmissionRecord{}, false
		}
		s.warnf("Failed to read policy admission state: %v", err)
		return policyAdmissionRecord{}, false
	}

	var record policyAdmissionRecord
	if err := json.Unmarshal(data, &record); err != nil {
		s.warnf("Ignoring invalid policy admission state: %v", err)
		return policyAdmissionRecord{}, false
	}
	if record.SchemaVersion == 1 {
		record.Admissions = []policyAdmissionEntry{{
			RenderedVersion:         record.RenderedVersion,
			SpecHash:                record.SpecHash,
			DownloadPolicySatisfied: record.DownloadPolicySatisfied,
			UpdatePolicySatisfied:   record.UpdatePolicySatisfied,
		}}
		return record, true
	}
	if record.SchemaVersion != policyAdmissionSchema {
		s.warnf("Ignoring unsupported policy admission schema version: %d", record.SchemaVersion)
		return policyAdmissionRecord{}, false
	}
	return record, true
}

func (s *filePolicyAdmissionStore) writeRecord(record policyAdmissionRecord) error {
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
