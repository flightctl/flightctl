// Package projection builds the flattened device projection that is shared by
// the local projection worker and the child reporter. The projection is
// self-contained: it never resolves references against local objects, and it
// carries no rendered device configuration.
package projection

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
)

const (
	// LocalInstance is the reserved source instance used for devices owned by
	// this instance when no parent identity is configured.
	LocalInstance = "local"
)

// Source describes the instance and organization that own a projected device.
type Source struct {
	// Instance is the identity of the instance that owns the device.
	Instance string
	// Organization is the organization of the device on the source instance.
	Organization string
	// IsLocal is true when the device belongs to this instance.
	IsLocal bool
}

// Input is the source-independent part of a flattened device projection. It
// contains identity, status, and labels only. Reference records are added by
// the reference-projection extension.
type Input struct {
	OrgID       uuid.UUID
	Fingerprint string
	Name        string
	Labels      map[string]string
	Status      json.RawMessage
}

// Builder builds the base flattened projection. It is safe for concurrent use.
type Builder struct {
	now func() time.Time
}

// Option configures a Builder.
type Option func(*Builder)

// WithClock overrides the clock used for receive timestamps. It is intended
// for tests.
func WithClock(now func() time.Time) Option {
	return func(b *Builder) {
		if now != nil {
			b.now = now
		}
	}
}

// NewBuilder returns a flattened projection builder.
func NewBuilder(opts ...Option) *Builder {
	b := &Builder{now: func() time.Time { return time.Now().UTC() }}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

// BuildDevice builds the base projection of a local device model. For the
// default agent identity the device name is its fingerprint; callers that
// know a different fingerprint should use Build with an explicit Input.
func (b *Builder) BuildDevice(device *model.Device, source Source) (*model.FederatedDevice, error) {
	if device == nil {
		return nil, errors.New("device must not be nil")
	}

	input := Input{
		OrgID:       device.OrgID,
		Fingerprint: device.Name,
		Name:        device.Name,
		Labels:      device.Labels,
	}
	if device.Status != nil {
		status, err := json.Marshal(device.Status.Data)
		if err != nil {
			return nil, fmt.Errorf("marshal device status: %w", err)
		}
		input.Status = status
	}
	return b.Build(input, source)
}

// Build builds a flattened device projection from identity, status, and
// labels. Reference records are deliberately left empty for the reference
// projection extension.
func (b *Builder) Build(input Input, source Source) (*model.FederatedDevice, error) {
	if input.OrgID == uuid.Nil {
		return nil, errors.New("org_id is required")
	}
	if strings.TrimSpace(source.Instance) == "" {
		return nil, errors.New("source instance is required")
	}
	if strings.TrimSpace(source.Organization) == "" {
		return nil, errors.New("source organization is required")
	}

	name := strings.TrimSpace(input.Name)
	fingerprint := strings.TrimSpace(input.Fingerprint)
	if name == "" {
		name = fingerprint
	}
	if fingerprint == "" {
		fingerprint = name
	}
	if name == "" {
		return nil, errors.New("device name or fingerprint is required")
	}

	now := b.now().UTC()
	labels := make(map[string]string, len(input.Labels))
	for key, value := range input.Labels {
		labels[key] = value
	}

	device := &model.FederatedDevice{
		OrgID:          input.OrgID,
		Fingerprint:    fingerprint,
		Name:           name,
		SourceInstance: source.Instance,
		SourceOrg:      source.Organization,
		IsLocal:        source.IsLocal,
		Labels:         model.MakeJSONMap(labels),
		LastReceivedAt: now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if len(input.Status) > 0 {
		if !json.Valid(input.Status) {
			return nil, errors.New("device status must contain valid JSON")
		}
		status := append(json.RawMessage(nil), input.Status...)
		device.Status = model.MakeJSONField(status)
	}
	if err := device.Validate(); err != nil {
		return nil, err
	}
	return device, nil
}
