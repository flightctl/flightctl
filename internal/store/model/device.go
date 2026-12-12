package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

type Device struct {
	Resource

	// The alias for the device.
	Alias *string `selector:"metadata.alias"`

	// The desired state, stored as opaque JSON object.
	Spec *JSONField[domain.DeviceSpec] `gorm:"type:jsonb"`

	// The last reported state, stored as opaque JSON object.
	Status *JSONField[domain.DeviceStatus] `gorm:"type:jsonb"`

	// Conditions set by the service, as opposed to the agent.
	ServiceConditions *JSONField[ServiceConditions] `gorm:"type:jsonb"`

	// Encrypted at rest as a whole blob. The existing DB column is jsonb;
	// keeping the tag prevents GORM from attempting a column type migration.
	RenderedConfig *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	RenderedConfigResources *JSONField[json.RawMessage] `gorm:"type:jsonb"`
	RenderedFirmware        *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// Timestamp when the device was rendered
	RenderTimestamp time.Time

	// Encrypted at rest as a whole blob (see RenderedConfig).
	RenderedApplications *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// The rendered OS image resolved from a catalog item ref.
	RenderedOs *JSONField[domain.DeviceOsSpec] `gorm:"type:jsonb"`

	// The update policy that was admitted with the rendered state. Keeping this
	// separately from Spec prevents a console-only response from exposing a
	// staged policy while a render is held.
	RenderedUpdatePolicy *JSONField[*domain.DeviceUpdatePolicySpec] `gorm:"type:jsonb"`

	// Join table with the relationship of devices to repositories (only maintained for standalone devices)
	Repositories []Repository `gorm:"many2many:device_repos;constraint:OnDelete:CASCADE;"`

	DeviceTimestamp DeviceTimestamp `gorm:"foreignKey:OrgID,Name;references:OrgID,Name;constraint:OnDelete:CASCADE"`
}

type DeviceTimestamp struct {
	OrgID uuid.UUID `gorm:"type:uuid;primaryKey;index:,composite:org_name,priority:1"`
	// Uniquely identifies the resource within an organization and schema.
	// Depending on the schema (kind), assigned by the device management system or the crypto identity of the device (public key). Immutable.
	// This may become a URN later, so it's important API users treat this as an opaque handle.
	Name string `gorm:"primaryKey;index:,composite:org_name,priority:2" selector:"metadata.name"`

	// The last time the device was seen (reported status).  Since this is updated frequently,
	// we store it in a separate table to avoid bloating the main device table.  In addition we don't index this field
	// because the effort of maintaining the index outweighs the benefit of querying by last seen.
	LastSeen *time.Time
}

type DeviceWithTimestamp struct {
	Device
	LastSeen *time.Time
}

type DeviceType interface {
	Device | DeviceWithTimestamp
}

type DeviceTypePtr interface {
	ToApiResource(opts ...APIResourceOption) (*domain.Device, error)
}

type DeviceLabel struct {
	OrgID              uuid.UUID  `gorm:"primaryKey;type:uuid;index:,composite:device_label_org_device" selector:"metadata.orgid,hidden,private"`
	DeviceName         string     `gorm:"primaryKey;index:,composite:device_label_org_device" selector:"metadata.name"`
	LabelKey           string     `gorm:"primaryKey;index:,composite:device_label_key" selector:"metadata.labels.key"`
	LabelValue         string     `gorm:"index" selector:"metadata.labels.value"`
	LabelSyncMappingID *uuid.UUID `gorm:"type:uuid"`

	// Foreign Key Constraint with CASCADE DELETE
	Device Device `gorm:"foreignKey:OrgID,DeviceName;references:OrgID,Name;constraint:OnDelete:CASCADE"`
}

type ServiceConditions struct {
	Conditions           *[]domain.Condition                      `json:"conditions,omitempty"`
	EnrollmentCredential *domain.DeviceEnrollmentCredentialStatus `json:"enrollmentCredential,omitempty"`
	DependencySync       *domain.DependencySyncStatus             `json:"dependencySync,omitempty"`
	DeltaGeneration      *domain.DeltaGenerationStatus            `json:"deltaGeneration,omitempty"`
	DeltaEstimates       *DeviceDeltaEstimates                    `json:"deltaEstimates,omitempty"`
}

// DeviceDeltaEstimates stores control-plane size estimates separately from
// agent-reported device status.
type DeviceDeltaEstimates struct {
	OS           *DeviceDeltaEstimate           `json:"os,omitempty"`
	Applications map[string]DeviceDeltaEstimate `json:"applications,omitempty"`
}

// DeviceDeltaEstimate is the control-plane generated delta-size estimate for
// one update target.
type DeviceDeltaEstimate struct {
	DeltaSize *string `json:"deltaSize,omitempty"`
}

func extractDeviceDeltaEstimates(status *domain.DeviceStatus) *DeviceDeltaEstimates {
	if status == nil {
		return nil
	}

	estimates := &DeviceDeltaEstimates{}
	if status.Os.DeltaSize != nil {
		estimates.OS = &DeviceDeltaEstimate{DeltaSize: clonePtr(status.Os.DeltaSize)}
		status.Os.DeltaSize = nil
	}
	if status.Os.LastDelta != nil {
		status.Os.LastDelta = agentDeltaApplyResult(status.Os.LastDelta)
	}

	if len(status.Applications) > 0 {
		status.Applications = append([]domain.DeviceApplicationStatus(nil), status.Applications...)
	}
	applicationEstimates := make(map[string]DeviceDeltaEstimate)
	for i := range status.Applications {
		application := &status.Applications[i]
		deltaSize := application.DeltaSize
		if deltaSize != nil && application.Name != "" {
			applicationEstimates[application.Name] = DeviceDeltaEstimate{DeltaSize: clonePtr(deltaSize)}
		}
		application.DeltaSize = nil
		application.LastDelta = agentDeltaApplyResult(application.LastDelta)
	}
	if len(applicationEstimates) > 0 {
		estimates.Applications = applicationEstimates
	}
	if estimates.OS == nil && len(estimates.Applications) == 0 {
		return nil
	}
	return estimates
}

func agentDeltaApplyResult(lastDelta *domain.DeviceDeltaApplyStatus) *domain.DeviceDeltaApplyStatus {
	if lastDelta == nil {
		return nil
	}
	result := *lastDelta
	if result.Outcome == "" {
		if result.FallbackReason == nil || *result.FallbackReason == "" {
			return nil
		}
		result.Outcome = "Fallback"
	}
	return &result
}

func mergeDeviceDeltaEstimates(status *domain.DeviceStatus, estimates *DeviceDeltaEstimates) {
	if status == nil || estimates == nil {
		return
	}
	if estimates.OS != nil && estimates.OS.DeltaSize != nil {
		status.Os.DeltaSize = clonePtr(estimates.OS.DeltaSize)
	}
	for i := range status.Applications {
		application := &status.Applications[i]
		estimate, exists := estimates.Applications[application.Name]
		if !exists || estimate.DeltaSize == nil {
			continue
		}
		application.DeltaSize = clonePtr(estimate.DeltaSize)
	}
}

func (d *Device) mergeServiceConditions(status *domain.DeviceStatus) {
	legacyDeltaEstimates := extractDeviceDeltaEstimates(status)
	status.Conditions = lo.Filter(status.Conditions, func(c domain.Condition, _ int) bool {
		return !c.Type.IsServiceConditionType()
	})
	status.DeltaGeneration = nil

	var deltaEstimates *DeviceDeltaEstimates
	if d.ServiceConditions != nil {
		if d.ServiceConditions.Data.Conditions != nil {
			if status.Conditions == nil {
				status.Conditions = []domain.Condition{}
			}
			status.Conditions = append(status.Conditions, *d.ServiceConditions.Data.Conditions...)
		}
		if d.ServiceConditions.Data.DependencySync != nil {
			status.DependencySync = d.ServiceConditions.Data.DependencySync
		}
		status.EnrollmentCredential = d.ServiceConditions.Data.EnrollmentCredential
		status.DeltaGeneration = d.ServiceConditions.Data.DeltaGeneration
		deltaEstimates = d.ServiceConditions.Data.DeltaEstimates
	}
	if deltaEstimates == nil {
		deltaEstimates = legacyDeltaEstimates
	}
	mergeDeviceDeltaEstimates(status, deltaEstimates)
}

func (d Device) String() string {
	val, _ := json.Marshal(d)
	return string(val)
}

func NewDeviceFromApiResource(resource *domain.Device) (*Device, error) {
	if resource == nil || resource.Metadata.Name == nil {
		return &Device{}, nil
	}

	spec := domain.DeviceSpec{}
	if resource.Spec != nil {
		spec = *resource.Spec
	}

	status := domain.NewDeviceStatus()
	if resource.Status != nil {
		status = *resource.Status
	}
	serviceConditions := ServiceConditions{}
	serviceConditions.DeltaEstimates = extractDeviceDeltaEstimates(&status)
	if status.Conditions == nil {
		status.Conditions = []domain.Condition{}
	}
	serviceConditions.Conditions = lo.ToPtr(lo.Filter(status.Conditions, func(c domain.Condition, _ int) bool {
		return c.Type.IsServiceConditionType()
	}))

	status.Conditions = lo.Filter(status.Conditions, func(c domain.Condition, _ int) bool {
		return !c.Type.IsServiceConditionType()
	})

	if status.DependencySync != nil {
		serviceConditions.DependencySync = status.DependencySync
		status.DependencySync = nil
	}
	if status.DeltaGeneration != nil {
		serviceConditions.DeltaGeneration = status.DeltaGeneration
		status.DeltaGeneration = nil
	}
	if status.EnrollmentCredential != nil {
		serviceConditions.EnrollmentCredential = status.EnrollmentCredential
		status.EnrollmentCredential = nil
	}

	var resourceVersion *int64
	if resource.Metadata.ResourceVersion != nil {
		i, err := strconv.ParseInt(lo.FromPtr(resource.Metadata.ResourceVersion), 10, 64)
		if err != nil {
			return nil, flterrors.ErrIllegalResourceVersionFormat
		}
		resourceVersion = &i
	}
	var alias *string
	if labels := resource.Metadata.Labels; labels != nil {
		if l, ok := (*labels)["alias"]; ok {
			alias = &l
		}
	}

	return &Device{
		Resource: Resource{
			Name:            *resource.Metadata.Name,
			Labels:          lo.FromPtrOr(resource.Metadata.Labels, make(map[string]string)),
			Annotations:     lo.FromPtr(resource.Metadata.Annotations),
			Generation:      clonePtr(resource.Metadata.Generation),
			Owner:           clonePtr(resource.Metadata.Owner),
			ResourceVersion: resourceVersion,
		},
		Alias:             alias,
		Spec:              MakeJSONField(spec),
		Status:            MakeJSONField(status),
		ServiceConditions: MakeJSONField(serviceConditions),
	}, nil
}

func DeviceAPIVersion() string {
	return fmt.Sprintf("%s/%s", domain.APIGroup, domain.DeviceAPIVersion)
}

// decryptRenderedField decrypts a rendered config or applications field stored
// as jsonb. The RawMessage holds the raw JSON token: a quoted string for
// encrypted data ("enc:v1:default:...") or a bare array for legacy plaintext.
func decryptRenderedField(ctx context.Context, field *JSONField[json.RawMessage]) ([]byte, error) {
	if field == nil || len(field.Data) == 0 {
		return nil, nil
	}
	raw := []byte(field.Data)
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	// Encrypted: RawMessage is a JSON string "enc:v1:default:...".
	// Unmarshal extracts the inner string for decryption.
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		decrypted, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(str))
		return decrypted, err
	}
	// BC: unencrypted legacy data is a bare JSON array, e.g. [{...}]
	return raw, nil
}

// DecryptRenderedFields returns the persisted rendered arrays without overlaying the live spec.
func (d *Device) DecryptRenderedFields(ctx context.Context) (config, applications, resources []byte, err error) {
	if config, err = decryptRenderedField(ctx, d.RenderedConfig); err != nil {
		return nil, nil, nil, fmt.Errorf("decrypt rendered config: %w", err)
	}
	if resources, err = decryptRenderedField(ctx, d.RenderedConfigResources); err != nil {
		return nil, nil, nil, fmt.Errorf("decrypt rendered config resources: %w", err)
	}
	if applications, err = decryptRenderedField(ctx, d.RenderedApplications); err != nil {
		return nil, nil, nil, fmt.Errorf("decrypt rendered applications: %w", err)
	}
	return config, applications, resources, nil
}

// DecryptRenderedFirmware reads the private binding from this exact database snapshot.
func (d *Device) DecryptRenderedFirmware(ctx context.Context) ([]byte, error) {
	if d.RenderedFirmware == nil || len(d.RenderedFirmware.Data) == 0 || bytes.Equal(bytes.TrimSpace(d.RenderedFirmware.Data), []byte("null")) {
		return nil, nil
	}
	var ciphertext string
	if err := json.Unmarshal(d.RenderedFirmware.Data, &ciphertext); err != nil || !encryption.IsEncrypted([]byte(ciphertext)) {
		return nil, errors.New("rendered firmware binding is not encrypted")
	}
	data, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(ciphertext))
	if err != nil {
		return nil, errors.New("could not decrypt rendered firmware binding")
	}
	return data, nil
}

func (d *Device) withholdUnsupportedLiveSpecFields(spec *domain.DeviceSpec, capabilities []domain.AgentCapabilityDefinition) {
	var info *domain.DeviceSystemInfo
	if d.Status != nil {
		info = &d.Status.Data.SystemInfo
	}
	for _, capability := range capabilities {
		if capability.WithholdFromSpec != nil && !capability.Supported(info) {
			capability.WithholdFromSpec(spec)
		}
	}
}

func (d *Device) ToApiResource(opts ...APIResourceOption) (*domain.Device, error) {
	if d == nil {
		return &domain.Device{}, nil
	}

	var apiOpts = &apiResourceOptions{}
	for _, opt := range opts {
		opt(apiOpts)
	}

	spec := domain.DeviceSpec{}
	if d.Spec != nil {
		spec = d.Spec.Data
	}

	if apiOpts.isRendered {
		ctx := apiOpts.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		if d.RenderedUpdatePolicy != nil {
			spec.UpdatePolicy = d.RenderedUpdatePolicy.Data
		}

		annotations := util.EnsureMap(d.Annotations)
		renderedVersion, ok := annotations[domain.DeviceAnnotationRenderedVersion]
		if !ok {
			return nil, flterrors.ErrNoRenderedVersion
		}
		consoles := []domain.DeviceConsole{}

		if val, ok := d.Annotations[domain.DeviceAnnotationConsole]; ok && val != "" {
			if err := json.Unmarshal([]byte(val), &consoles); err != nil {
				return nil, fmt.Errorf("failed to unmarshal consoles: %w", err)
			}
		}

		// if we have a console request we ignore the rendered version
		// TODO: bump the rendered version instead?
		if len(consoles) == 0 && apiOpts.knownRenderedVersion != nil {
			// Try numeric comparison first, fall back to lexicographic if parsing fails
			renderedVersionInt, err1 := strconv.ParseInt(renderedVersion, 10, 64)
			knownRenderedVersionInt, err2 := strconv.ParseInt(*apiOpts.knownRenderedVersion, 10, 64)

			if err1 == nil && err2 == nil {
				// Both versions are numeric, use numeric comparison
				if renderedVersionInt <= knownRenderedVersionInt {
					return nil, nil
				}
			} else {
				// Fall back to lexicographic comparison for non-numeric versions
				if renderedVersion <= *apiOpts.knownRenderedVersion {
					return nil, nil
				}
			}
		}
		// TODO: handle multiple consoles, for now we just encapsulate our one console in a list
		spec.Consoles = &consoles

		config, applications, resources, err := d.DecryptRenderedFields(ctx)
		if err != nil {
			return nil, err
		}
		if config != nil {
			var items []domain.ConfigProviderSpec
			if err := json.Unmarshal(config, &items); err != nil {
				return nil, fmt.Errorf("unmarshal rendered config: %w", err)
			}
			spec.Config = &items
		}
		if resources != nil {
			var items []domain.ConfigResource
			if err := json.Unmarshal(resources, &items); err != nil {
				return nil, fmt.Errorf("unmarshal rendered config resources: %w", err)
			}
			spec.ConfigResources = &items
		}
		if applications != nil {
			var items []domain.ApplicationProviderSpec
			if err := json.Unmarshal(applications, &items); err != nil {
				return nil, fmt.Errorf("unmarshal rendered applications: %w", err)
			}
			spec.Applications = &items
		}

		if d.RenderedOs != nil && d.RenderedOs.Data.Image != "" {
			spec.Os = &d.RenderedOs.Data
		}
		d.withholdUnsupportedLiveSpecFields(&spec, domain.AgentCapabilities())
	}

	status := domain.NewDeviceStatus()
	if d.Status != nil {
		status = d.Status.Data
	}
	d.mergeServiceConditions(&status)

	var resourceVersion *string
	if d.ResourceVersion != nil {
		resourceVersion = lo.ToPtr(strconv.FormatInt(*d.ResourceVersion, 10))
	}
	return &domain.Device{
		ApiVersion: DeviceAPIVersion(),
		Kind:       domain.DeviceKind,
		Metadata: domain.ObjectMeta{
			Name:              lo.ToPtr(d.Name),
			CreationTimestamp: lo.ToPtr(d.CreatedAt.UTC()),
			Labels:            lo.ToPtr(util.EnsureMap(d.Resource.Labels)),
			Annotations:       lo.ToPtr(util.EnsureMap(d.Resource.Annotations)),
			Generation:        clonePtr(d.Generation),
			Owner:             clonePtr(d.Owner),
			ResourceVersion:   resourceVersion,
		},
		Spec:   &spec,
		Status: &status,
	}, nil
}

func DevicesToApiResource[D DeviceType](devices []D, cont *string, numRemaining *int64) (domain.DeviceList, error) {
	deviceList := make([]domain.Device, len(devices))
	applicationStatuses := make(map[string]int64)
	summaryStatuses := make(map[string]int64)
	updateStatuses := make(map[string]int64)
	osModeStatuses := make(map[string]int64)
	for i, device := range devices {
		dptr, ok := any(&device).(DeviceTypePtr)
		if !ok {
			return domain.DeviceList{}, fmt.Errorf("type assertion to DeviceTypePtr failed")
		}
		apiResource, _ := dptr.ToApiResource()
		deviceList[i] = *apiResource
		applicationStatus := string(deviceList[i].Status.ApplicationsSummary.Status)
		applicationStatuses[applicationStatus] = applicationStatuses[applicationStatus] + 1
		summaryStatus := string(deviceList[i].Status.Summary.Status)
		summaryStatuses[summaryStatus] = summaryStatuses[summaryStatus] + 1
		updateStatus := string(deviceList[i].Status.Updated.Status)
		updateStatuses[updateStatus] = updateStatuses[updateStatus] + 1
		osModeStatuses[deviceOsModeCountKey(deviceList[i].Status)]++
	}
	ret := domain.DeviceList{
		ApiVersion: DeviceAPIVersion(),
		Kind:       domain.DeviceListKind,
		Items:      deviceList,
		Metadata:   domain.ListMeta{},
		Summary: &domain.DevicesSummary{
			ApplicationStatus: applicationStatuses,
			SummaryStatus:     summaryStatuses,
			UpdateStatus:      updateStatuses,
			Capabilities:      NewDevicesSummaryCapabilities(osModeStatuses),
			Total:             int64(len(devices)),
		},
	}
	if cont != nil {
		ret.Metadata.Continue = cont
		ret.Metadata.RemainingItemCount = numRemaining
	}
	return ret, nil
}

func (d *Device) GetKind() string {
	return domain.DeviceKind
}

func (d *Device) HasNilSpec() bool {
	return d.Spec == nil
}

func (d *Device) HasSameSpecAs(otherResource any) bool {
	other, ok := otherResource.(*Device) // Assert that the other resource is a *Device
	if !ok {
		return false // Not the same type, so specs cannot be the same
	}
	if other == nil {
		return false
	}
	if d.Spec == nil && other.Spec == nil {
		return true
	}
	if (d.Spec == nil && other.Spec != nil) || (d.Spec != nil && other.Spec == nil) {
		return false
	}
	return domain.DeviceSpecsAreEqual(d.Spec.Data, other.Spec.Data)
}

func (d *Device) GetStatusAsJson() ([]byte, error) {
	return d.Status.MarshalJSON()
}

func (d *DeviceWithTimestamp) ToApiResource(opts ...APIResourceOption) (*domain.Device, error) {
	if d == nil {
		return &domain.Device{}, nil
	}
	baseDevice, err := d.Device.ToApiResource(opts...)
	if err != nil {
		return nil, err
	}
	if d.LastSeen != nil {
		baseDevice.Status.LastSeen = lo.ToPtr(d.LastSeen.UTC())
	}
	return baseDevice, nil
}
