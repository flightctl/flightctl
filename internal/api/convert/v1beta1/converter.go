package v1beta1

// Converter aggregates all resource-specific converters for v1beta1 API.
type Converter interface {
	Device() DeviceConverter
	Fleet() FleetConverter
	Repository() RepositoryConverter
	EnrollmentRequest() EnrollmentRequestConverter
	EnrollmentApprovalPolicy() EnrollmentApprovalPolicyConverter
	EnrollmentHookPolicy() EnrollmentHookPolicyConverter
	LabelSyncMapping() LabelSyncMappingConverter
	CertificateSigningRequest() CertificateSigningRequestConverter
	AuthProvider() AuthProviderConverter
	ResourceSync() ResourceSyncConverter
	TemplateVersion() TemplateVersionConverter
	Event() EventConverter
	Organization() OrganizationConverter
	Instance() InstanceConverter
	Common() CommonConverter
	Auth() AuthConverter
}

type converterImpl struct {
	device                    DeviceConverter
	fleet                     FleetConverter
	repository                RepositoryConverter
	enrollmentRequest         EnrollmentRequestConverter
	enrollmentApprovalPolicy  EnrollmentApprovalPolicyConverter
	enrollmentHookPolicy      EnrollmentHookPolicyConverter
	labelSyncMapping          LabelSyncMappingConverter
	certificateSigningRequest CertificateSigningRequestConverter
	authProvider              AuthProviderConverter
	resourceSync              ResourceSyncConverter
	templateVersion           TemplateVersionConverter
	event                     EventConverter
	organization              OrganizationConverter
	instance                  InstanceConverter
	common                    CommonConverter
	auth                      AuthConverter
}

// NewConverter creates a new Converter instance with all resource converters.
func NewConverter() Converter {
	return &converterImpl{
		device:                    NewDeviceConverter(),
		fleet:                     NewFleetConverter(),
		repository:                NewRepositoryConverter(),
		enrollmentRequest:         NewEnrollmentRequestConverter(),
		enrollmentApprovalPolicy:  NewEnrollmentApprovalPolicyConverter(),
		enrollmentHookPolicy:      NewEnrollmentHookPolicyConverter(),
		labelSyncMapping:          NewLabelSyncMappingConverter(),
		certificateSigningRequest: NewCertificateSigningRequestConverter(),
		authProvider:              NewAuthProviderConverter(),
		resourceSync:              NewResourceSyncConverter(),
		templateVersion:           NewTemplateVersionConverter(),
		event:                     NewEventConverter(),
		organization:              NewOrganizationConverter(),
		instance:                  NewInstanceConverter(),
		common:                    NewCommonConverter(),
		auth:                      NewAuthConverter(),
	}
}

func (c *converterImpl) Device() DeviceConverter {
	return c.device
}

func (c *converterImpl) Fleet() FleetConverter {
	return c.fleet
}

func (c *converterImpl) Repository() RepositoryConverter {
	return c.repository
}

func (c *converterImpl) EnrollmentRequest() EnrollmentRequestConverter {
	return c.enrollmentRequest
}

func (c *converterImpl) EnrollmentApprovalPolicy() EnrollmentApprovalPolicyConverter {
	return c.enrollmentApprovalPolicy
}

func (c *converterImpl) EnrollmentHookPolicy() EnrollmentHookPolicyConverter {
	return c.enrollmentHookPolicy
}

func (c *converterImpl) LabelSyncMapping() LabelSyncMappingConverter {
	return c.labelSyncMapping
}

func (c *converterImpl) CertificateSigningRequest() CertificateSigningRequestConverter {
	return c.certificateSigningRequest
}

func (c *converterImpl) AuthProvider() AuthProviderConverter {
	return c.authProvider
}

func (c *converterImpl) ResourceSync() ResourceSyncConverter {
	return c.resourceSync
}

func (c *converterImpl) TemplateVersion() TemplateVersionConverter {
	return c.templateVersion
}

func (c *converterImpl) Event() EventConverter {
	return c.event
}

func (c *converterImpl) Organization() OrganizationConverter {
	return c.organization
}

func (c *converterImpl) Instance() InstanceConverter {
	return c.instance
}

func (c *converterImpl) Common() CommonConverter {
	return c.common
}

func (c *converterImpl) Auth() AuthConverter {
	return c.auth
}
