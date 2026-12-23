package v1beta1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
)

type DeviceCompletionCount struct {
	Count               int64
	SameRenderedVersion bool
	SameTemplateVersion bool
	UpdatingReason      UpdateState
	UpdateTimedOut      bool
}

type HookActionType string

const (
	HookActionTypeRun HookActionType = "run"
)

type HookConditionType string

const (
	HookConditionTypePathOp     HookConditionType = "path"
	HookConditionTypeExpression HookConditionType = "expression"
)

type ConfigProviderType string

const (
	GitConfigProviderType        ConfigProviderType = "gitRef"
	HttpConfigProviderType       ConfigProviderType = "httpRef"
	InlineConfigProviderType     ConfigProviderType = "inline"
	KubernetesSecretProviderType ConfigProviderType = "secretRef"
)

type ApplicationProviderType string

const (
	UnknownApplicationProviderType        ApplicationProviderType = ""
	ImageApplicationProviderType          ApplicationProviderType = "image"
	CatalogItemRefApplicationProviderType ApplicationProviderType = "catalogItemRef"
	InlineApplicationProviderType         ApplicationProviderType = "inline"
)

type ApplicationVolumeProviderType string

const (
	ImageApplicationVolumeProviderType      ApplicationVolumeProviderType = "image"
	MountApplicationVolumeProviderType      ApplicationVolumeProviderType = "mount"
	ImageMountApplicationVolumeProviderType ApplicationVolumeProviderType = "image_mount"
)

// HasData reports whether the EventDetails union contains actual data
// (i.e. it is not nil and not the JSON literal "null").
func (t EventDetails) HasData() bool {
	return len(t.union) > 0 && !bytes.Equal(t.union, []byte("null"))
}

// Type returns the type of the action.
func (t HookAction) Type() (HookActionType, error) {
	var data map[HookActionType]interface{}
	if err := json.Unmarshal(t.union, &data); err != nil {
		return "", err
	}

	types := []HookActionType{
		HookActionTypeRun,
	}
	for _, t := range types {
		if _, exists := data[t]; exists {
			return t, nil
		}
	}

	return "", fmt.Errorf("unable to determine hook action type: %+v", data)
}

// Type returns the type of the condition.
func (t HookCondition) Type() (HookConditionType, error) {
	var data map[string]interface{}
	if err := json.Unmarshal(t.union, &data); err != nil {
		var data HookConditionExpression
		if err := json.Unmarshal(t.union, &data); err != nil {
			return "", err
		}
		return HookConditionTypeExpression, nil
	}

	types := []HookConditionType{
		HookConditionTypePathOp,
	}
	for _, t := range types {
		if _, exists := data[string(t)]; exists {
			return t, nil
		}
	}

	return "", fmt.Errorf("unable to determine hook condition type: %+v", data)
}

// Type returns the type of the config provider.
func (c ConfigProviderSpec) Type() (ConfigProviderType, error) {
	var data map[ConfigProviderType]interface{}
	if err := json.Unmarshal(c.union, &data); err != nil {
		return "", err
	}

	types := []ConfigProviderType{
		GitConfigProviderType,
		HttpConfigProviderType,
		InlineConfigProviderType,
		KubernetesSecretProviderType,
	}
	for _, t := range types {
		if _, exists := data[t]; exists {
			return t, nil
		}
	}

	return "", fmt.Errorf("unable to determine config provider type: %+v", data)
}

// Type returns the provider type (image or inline) for compose applications.
func (c ComposeApplication) Type() ApplicationProviderType {
	return getApplicationProviderType(c.union)
}

// Type returns the provider type (image or inline) for quadlet applications.
func (q QuadletApplication) Type() ApplicationProviderType {
	return getApplicationProviderType(q.union)
}

func (h HelmApplication) Type() ApplicationProviderType {
	return getApplicationProviderType(h.union)
}

func (c ContainerApplication) Type() ApplicationProviderType {
	return getApplicationProviderType(c.union)
}

// Type returns the provider type (image or inline) for vm applications.
func (v VmApplication) Type() ApplicationProviderType {
	return getApplicationProviderType(v.union)
}

func getApplicationProviderType(union json.RawMessage) ApplicationProviderType {
	var data map[ApplicationProviderType]any
	if err := json.Unmarshal(union, &data); err != nil {
		return UnknownApplicationProviderType
	}

	if _, exists := data[ImageApplicationProviderType]; exists {
		return ImageApplicationProviderType
	}

	if _, exists := data[CatalogItemRefApplicationProviderType]; exists {
		return CatalogItemRefApplicationProviderType
	}

	if _, exists := data[InlineApplicationProviderType]; exists {
		return InlineApplicationProviderType
	}

	return UnknownApplicationProviderType
}

// getLifecycleFields returns the desiredState/restartGeneration pointers declared on the
// application's concrete underlying type (ContainerApplication, ComposeApplication, etc.).
// These fields are readOnly in the API: never settable by apply, and only ever non-nil once
// the device render task has overlaid the device-controller/applicationLifecycle annotation
// onto the application (see domain.OverlayApplicationLifecycle).
func (a ApplicationProviderSpec) getLifecycleFields() (*ApplicationDesiredState, *int) {
	appType, err := a.GetAppType()
	if err != nil {
		return nil, nil
	}
	switch appType {
	case AppTypeContainer:
		app, err := a.AsContainerApplication()
		if err != nil {
			return nil, nil
		}
		return app.DesiredState, app.RestartGeneration
	case AppTypeHelm:
		app, err := a.AsHelmApplication()
		if err != nil {
			return nil, nil
		}
		return app.DesiredState, app.RestartGeneration
	case AppTypeCompose:
		app, err := a.AsComposeApplication()
		if err != nil {
			return nil, nil
		}
		return app.DesiredState, app.RestartGeneration
	case AppTypeQuadlet:
		app, err := a.AsQuadletApplication()
		if err != nil {
			return nil, nil
		}
		return app.DesiredState, app.RestartGeneration
	case AppTypeVm:
		app, err := a.AsVmApplication()
		if err != nil {
			return nil, nil
		}
		return app.DesiredState, app.RestartGeneration
	default:
		return nil, nil
	}
}

// GetDesiredState returns the desired lifecycle state for the application.
// Returns ApplicationDesiredStateRunning if the field is absent or nil.
func (a ApplicationProviderSpec) GetDesiredState() ApplicationDesiredState {
	desiredState, _ := a.getLifecycleFields()
	if desiredState == nil {
		return ApplicationDesiredStateRunning
	}
	return *desiredState
}

// GetRestartGeneration returns the restartGeneration counter for the application.
// Returns 0 if the field is absent or nil.
func (a ApplicationProviderSpec) GetRestartGeneration() int {
	_, restartGeneration := a.getLifecycleFields()
	if restartGeneration == nil {
		return 0
	}
	return *restartGeneration
}

// GetAppType returns the application type from the discriminator.
func (a ApplicationProviderSpec) GetAppType() (AppType, error) {
	discriminator, err := a.Discriminator()
	if err != nil {
		return "", err
	}
	return AppType(discriminator), nil
}

// GetName returns the application name from the underlying type.
func (a ApplicationProviderSpec) GetName() (*string, error) {
	appType, err := a.GetAppType()
	if err != nil {
		return nil, err
	}
	switch appType {
	case AppTypeContainer:
		app, err := a.AsContainerApplication()
		if err != nil {
			return nil, err
		}
		return app.Name, nil
	case AppTypeHelm:
		app, err := a.AsHelmApplication()
		if err != nil {
			return nil, err
		}
		return app.Name, nil
	case AppTypeCompose:
		app, err := a.AsComposeApplication()
		if err != nil {
			return nil, err
		}
		return app.Name, nil
	case AppTypeQuadlet:
		app, err := a.AsQuadletApplication()
		if err != nil {
			return nil, err
		}
		return app.Name, nil
	case AppTypeVm:
		app, err := a.AsVmApplication()
		if err != nil {
			return nil, err
		}
		return app.Name, nil
	default:
		return nil, fmt.Errorf("unknown app type: %s", appType)
	}
}

func (c ApplicationVolume) Type() (ApplicationVolumeProviderType, error) {
	var data map[ApplicationVolumeProviderType]interface{}
	if err := json.Unmarshal(c.union, &data); err != nil {
		return "", err
	}

	_, image := data[ImageApplicationVolumeProviderType]
	_, mount := data[MountApplicationVolumeProviderType]

	if image && mount {
		return ImageMountApplicationVolumeProviderType, nil
	}

	if image {
		return ImageApplicationVolumeProviderType, nil
	}

	if mount {
		return MountApplicationVolumeProviderType, nil
	}

	return "", fmt.Errorf("unable to determine application volume type: %+v", data)
}

func (c ApplicationVolume) GetReclaimPolicy() ApplicationVolumeReclaimPolicy {
	if c.ReclaimPolicy == nil || *c.ReclaimPolicy == "" {
		return Retain
	}
	return *c.ReclaimPolicy
}

// Some functions that we provide to users.  In case of a missing label,
// we may get an interface{} rather than string because
// ExecuteGoTemplateOnDevice() converts the Device struct to a map.
// Therefore our functions here need to ensure we get a string, and if
// not then they return an empty string.  Note that this will only
// happen if the "missingkey=zero" option is used in the template.  If
// "missingkey=error" is used, the template execution will fail and we
// won't get to this point.
func GetGoTemplateFuncMap() template.FuncMap {
	stringOrDefault := func(s any) string {
		str, ok := s.(string)
		if ok {
			return str
		}
		strPtr, ok := s.(*string)
		if ok && strPtr != nil {
			return *strPtr
		}
		return ""
	}

	toUpper := func(s any) string {
		return strings.ToUpper(stringOrDefault(s))
	}

	toLower := func(s any) string {
		return strings.ToLower(stringOrDefault(s))
	}

	replace := func(old, new string, input any) string {
		return strings.Replace(stringOrDefault(input), old, new, -1)
	}

	getOrDefault := func(m *map[string]string, key string, defaultValue string) string {
		if m == nil {
			return defaultValue
		}
		if val, ok := (*m)[key]; ok {
			return val
		}
		return defaultValue
	}

	return template.FuncMap{
		"upper":        toUpper,
		"lower":        toLower,
		"replace":      replace,
		"getOrDefault": getOrDefault,
		// Placeholder so that a template naming this function can be parsed and
		// validated before a device is in hand. ExecuteGoTemplateOnDevice()
		// rebinds it to the device being rendered.
		DeviceHasImageModeFunc: func() bool { return true },
	}
}

// DeviceHasImageModeFunc is the template function name that reports whether a
// device can apply an OS image target. It is exported so that a caller which
// emits the function into a template uses the same name the function map
// registers, instead of a copy that can drift from it.
const DeviceHasImageModeFunc = "deviceHasImageMode"

// deviceHasImageMode reports whether dev can apply an OS image target. Only an
// explicit package OS mode makes it false, so a device that reports no mode
// keeps applying OS images as it did before the label existed.
func deviceHasImageMode(dev *Device) bool {
	if dev.Metadata.Labels == nil {
		return true
	}
	mode, ok := (*dev.Metadata.Labels)[DeviceLabelOsMode]
	if !ok {
		return true
	}
	return mode != string(OsModePackage)
}

// This function wraps template.Execute.  Instead of passing the device directly,
// it converts it into a map first.  This has two purposes:
// 1. The user-provided template uses the yaml/json API format (e.g., lower case)
// 2. The map contains only the device fields we allow access to
func ExecuteGoTemplateOnDevice(t *template.Template, dev *Device) (string, error) {
	var name string
	if dev.Metadata.Name != nil {
		name = *dev.Metadata.Name
	}
	devMap := map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":   name,
			"labels": dev.Metadata.Labels,
		},
	}

	// Bind the device-aware functions on a copy, so that a template rendered for
	// several devices keeps the parse-time placeholders and no render observes
	// another device's binding.
	bound, err := t.Clone()
	if err != nil {
		return "", err
	}
	bound.Funcs(template.FuncMap{
		DeviceHasImageModeFunc: func() bool { return deviceHasImageMode(dev) },
	})

	buf := new(bytes.Buffer)
	if err := bound.Execute(buf, devMap); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// String converts a MatchExpression into its string representation.
// Example formats:
// - Exists: "key"
// - DoesNotExist: "!key"
// - In: "key in (val1, val2)"
// - NotIn: "key notin (val1, val2)"
func (e MatchExpression) String() string {
	var sb strings.Builder

	switch e.Operator {
	case Exists:
		sb.WriteString(e.Key) // Exists: Just the key
	case DoesNotExist:
		sb.WriteString("!") // Prepend the "not exists" operator
		sb.WriteString(e.Key)
	case In:
		if e.Values != nil {
			sb.WriteString(e.Key)
			sb.WriteString(" in ")
			sb.WriteString("(" + strings.Join(*e.Values, ", ") + ")")
		}
	case NotIn:
		if e.Values != nil {
			sb.WriteString(e.Key)
			sb.WriteString(" notin ")
			sb.WriteString("(" + strings.Join(*e.Values, ", ") + ")")
		}
	default:
		// Return empty string for unsupported operators
		return ""
	}
	return sb.String()
}

// GetConsoles returns the list of DeviceConsole objects, or an empty list if the field is nil.
func (rd DeviceSpecInternal) GetConsoles() []DeviceConsole {
	if rd.Consoles == nil {
		return []DeviceConsole{}
	} else {
		return *rd.Consoles
	}
}

// GetLogSessions returns the list of DeviceLogSession objects, or an empty list if the field is nil.
func (rd DeviceSpecInternal) GetLogSessions() []DeviceLogSession {
	if rd.LogSessions == nil {
		return []DeviceLogSession{}
	}
	return *rd.LogSessions
}

type SensitiveDataHider interface {
	HideSensitiveData() error
}

// SensitiveDataPreserver is implemented by types that can preserve sensitive data from an existing object
// when the new object contains the masked placeholder value ("*****").
type SensitiveDataPreserver interface {
	PreserveSensitiveData(existing SensitiveDataPreserver) error
}

const MaskedValuePlaceholder = "*****"

func hideValue(value *string) {
	if value != nil {
		*value = MaskedValuePlaceholder
	}
}

// preserveValue preserves the old value if the new value is the masked placeholder
func preserveValue(newValue, oldValue *string) {
	if newValue != nil && *newValue == MaskedValuePlaceholder && oldValue != nil {
		*newValue = *oldValue
	}
}

func hideHttpConfig(config *HttpConfig) {
	if config == nil {
		return
	}
	hideValue(config.Password)
	hideValue(config.Token)
	hideValue(config.TlsKey)
	hideValue(config.TlsCrt)
}

func hideSshConfig(config *SshConfig) {
	if config == nil {
		return
	}
	hideValue(config.SshPrivateKey)
	hideValue(config.PrivateKeyPassphrase)
}

func preserveHttpConfig(newConfig, existingConfig *HttpConfig) {
	if newConfig == nil || existingConfig == nil {
		return
	}
	preserveValue(newConfig.Password, existingConfig.Password)
	preserveValue(newConfig.Token, existingConfig.Token)
	preserveValue(newConfig.TlsKey, existingConfig.TlsKey)
	preserveValue(newConfig.TlsCrt, existingConfig.TlsCrt)
}

func preserveSshConfig(newConfig, existingConfig *SshConfig) {
	if newConfig == nil || existingConfig == nil {
		return
	}
	preserveValue(newConfig.SshPrivateKey, existingConfig.SshPrivateKey)
	preserveValue(newConfig.PrivateKeyPassphrase, existingConfig.PrivateKeyPassphrase)
}

func (r *Repository) HideSensitiveData() error {
	if r == nil {
		return nil
	}
	spec := r.Spec
	specType, err := spec.Discriminator()
	if err != nil {
		return err
	}
	switch specType {
	case string(RepoSpecTypeOci):
		oci, err := spec.AsOciRepoSpec()
		if err != nil {
			return err
		}
		if oci.OciAuth != nil {
			dockerAuth, err := oci.OciAuth.AsDockerAuth()
			if err == nil {
				hideValue(&dockerAuth.Password)
				if err := oci.OciAuth.FromDockerAuth(dockerAuth); err != nil {
					return err
				}
			}
		}
		if err := spec.FromOciRepoSpec(oci); err != nil {
			return err
		}
		r.Spec = spec
		return nil
	case string(RepoSpecTypeHttp):
		http, err := spec.AsHttpRepoSpec()
		if err != nil {
			return err
		}
		hideHttpConfig(http.HttpConfig)
		if err := spec.FromHttpRepoSpec(http); err != nil {
			return err
		}
		r.Spec = spec
		return nil
	case string(RepoSpecTypeGit):
		git, err := spec.AsGitRepoSpec()
		if err != nil {
			return err
		}
		hideSshConfig(git.SshConfig)
		hideHttpConfig(git.HttpConfig)
		if err := spec.FromGitRepoSpec(git); err != nil {
			return err
		}
		r.Spec = spec
		return nil
	default:
		return fmt.Errorf("unknown repository type: %s", specType)
	}
}

func (r *RepositoryList) HideSensitiveData() error {
	if r == nil {
		return nil
	}
	for i := range r.Items {
		if err := r.Items[i].HideSensitiveData(); err != nil {
			return err
		}
	}
	return nil
}

// PreserveSensitiveData preserves sensitive data from the existing repository when the new repository
// contains the masked placeholder value ("*****"). This allows users to update a repository without
// needing to re-provide credentials if they haven't changed.
func (r *Repository) PreserveSensitiveData(existing SensitiveDataPreserver) error {
	if r == nil || existing == nil {
		return nil
	}

	existingRepo, ok := existing.(*Repository)
	if !ok {
		return fmt.Errorf("existing object is not a Repository")
	}

	spec := r.Spec
	specType, err := spec.Discriminator()
	if err != nil {
		return err
	}

	existingSpecType, err := existingRepo.Spec.Discriminator()
	if err != nil {
		return err
	}

	// If the repository types don't match, nothing to preserve
	if specType != existingSpecType {
		return nil
	}

	switch specType {
	case string(RepoSpecTypeOci):
		oci, err := spec.AsOciRepoSpec()
		if err != nil {
			return err
		}
		existingOci, err := existingRepo.Spec.AsOciRepoSpec()
		if err != nil {
			return err
		}
		if oci.OciAuth != nil && existingOci.OciAuth != nil {
			dockerAuth, err := oci.OciAuth.AsDockerAuth()
			if err == nil {
				existingDockerAuth, existingErr := existingOci.OciAuth.AsDockerAuth()
				if existingErr == nil {
					preserveValue(&dockerAuth.Password, &existingDockerAuth.Password)
					if err := oci.OciAuth.FromDockerAuth(dockerAuth); err != nil {
						return err
					}
				}
			}
		}
		if err := spec.FromOciRepoSpec(oci); err != nil {
			return err
		}
		r.Spec = spec
		return nil

	case string(RepoSpecTypeHttp):
		http, err := spec.AsHttpRepoSpec()
		if err != nil {
			return err
		}
		existingHttp, err := existingRepo.Spec.AsHttpRepoSpec()
		if err != nil {
			return err
		}
		preserveHttpConfig(http.HttpConfig, existingHttp.HttpConfig)
		if err := spec.FromHttpRepoSpec(http); err != nil {
			return err
		}
		r.Spec = spec
		return nil

	case string(RepoSpecTypeGit):
		git, err := spec.AsGitRepoSpec()
		if err != nil {
			return err
		}
		existingGit, err := existingRepo.Spec.AsGitRepoSpec()
		if err != nil {
			return err
		}
		preserveSshConfig(git.SshConfig, existingGit.SshConfig)
		preserveHttpConfig(git.HttpConfig, existingGit.HttpConfig)
		if err := spec.FromGitRepoSpec(git); err != nil {
			return err
		}
		r.Spec = spec
		return nil

	default:
		return nil // Unknown type, nothing to preserve
	}
}

func (a *AuthProvider) HideSensitiveData() error {
	if a == nil {
		return nil
	}

	// Check the discriminator to determine the provider type
	discriminator, err := a.Spec.Discriminator()
	if err != nil {
		return err
	}

	switch discriminator {
	case string(Oidc):
		oidcSpec, err := a.Spec.AsOIDCProviderSpec()
		if err != nil {
			return err
		}
		hideValue(&oidcSpec.ClientSecret)
		if err := a.Spec.FromOIDCProviderSpec(oidcSpec); err != nil {
			return err
		}

	case string(Oauth2):
		oauth2Spec, err := a.Spec.AsOAuth2ProviderSpec()
		if err != nil {
			return err
		}
		hideValue(&oauth2Spec.ClientSecret)
		if err := a.Spec.FromOAuth2ProviderSpec(oauth2Spec); err != nil {
			return err
		}
	case string(Openshift):
		openshiftSpec, err := a.Spec.AsOpenShiftProviderSpec()
		if err != nil {
			return err
		}
		hideValue(openshiftSpec.ClientSecret)
		if err := a.Spec.FromOpenShiftProviderSpec(openshiftSpec); err != nil {
			return err
		}
	case string(Aap):
		aapSpec, err := a.Spec.AsAapProviderSpec()
		if err != nil {
			return err
		}
		hideValue(&aapSpec.ClientSecret)
		if err := a.Spec.FromAapProviderSpec(aapSpec); err != nil {
			return err
		}
	}
	return nil
}

func (a *AuthProviderList) HideSensitiveData() error {
	if a == nil {
		return nil
	}
	for i := range a.Items {
		if err := a.Items[i].HideSensitiveData(); err != nil {
			return err
		}
	}
	return nil
}

func (a *AuthConfig) HideSensitiveData() error {
	if a == nil {
		return nil
	}
	if a.Providers != nil {
		for i := range *a.Providers {
			if err := (*a.Providers)[i].HideSensitiveData(); err != nil {
				return err
			}
		}
	}
	return nil
}

// PreserveSensitiveData preserves sensitive data from the existing auth provider when the new provider
// contains the masked placeholder value ("*****"). This allows users to update an auth provider without
// needing to re-provide credentials if they haven't changed.
func (a *AuthProvider) PreserveSensitiveData(existing SensitiveDataPreserver) error {
	if a == nil || existing == nil {
		return nil
	}

	existingAP, ok := existing.(*AuthProvider)
	if !ok {
		return fmt.Errorf("existing object is not an AuthProvider")
	}

	discriminator, err := a.Spec.Discriminator()
	if err != nil {
		return err
	}

	existingDiscriminator, err := existingAP.Spec.Discriminator()
	if err != nil {
		return err
	}

	// If the provider types don't match, nothing to preserve
	if discriminator != existingDiscriminator {
		return nil
	}

	switch discriminator {
	case string(Oidc):
		oidcSpec, err := a.Spec.AsOIDCProviderSpec()
		if err != nil {
			return err
		}
		existingOidcSpec, err := existingAP.Spec.AsOIDCProviderSpec()
		if err != nil {
			return err
		}
		preserveValue(&oidcSpec.ClientSecret, &existingOidcSpec.ClientSecret)
		if err := a.Spec.FromOIDCProviderSpec(oidcSpec); err != nil {
			return err
		}

	case string(Oauth2):
		oauth2Spec, err := a.Spec.AsOAuth2ProviderSpec()
		if err != nil {
			return err
		}
		existingOauth2Spec, err := existingAP.Spec.AsOAuth2ProviderSpec()
		if err != nil {
			return err
		}
		preserveValue(&oauth2Spec.ClientSecret, &existingOauth2Spec.ClientSecret)
		if err := a.Spec.FromOAuth2ProviderSpec(oauth2Spec); err != nil {
			return err
		}

	case string(Openshift):
		openshiftSpec, err := a.Spec.AsOpenShiftProviderSpec()
		if err != nil {
			return err
		}
		existingOpenshiftSpec, err := existingAP.Spec.AsOpenShiftProviderSpec()
		if err != nil {
			return err
		}
		preserveValue(openshiftSpec.ClientSecret, existingOpenshiftSpec.ClientSecret)
		if err := a.Spec.FromOpenShiftProviderSpec(openshiftSpec); err != nil {
			return err
		}

	case string(Aap):
		aapSpec, err := a.Spec.AsAapProviderSpec()
		if err != nil {
			return err
		}
		existingAapSpec, err := existingAP.Spec.AsAapProviderSpec()
		if err != nil {
			return err
		}
		preserveValue(&aapSpec.ClientSecret, &existingAapSpec.ClientSecret)
		if err := a.Spec.FromAapProviderSpec(aapSpec); err != nil {
			return err
		}
	}
	return nil
}

func (p *EnrollmentHookPolicy) HideSensitiveData() error {
	if p == nil {
		return nil
	}
	actions := p.Spec.AfterEnrolling.ControlPlaneActions
	if actions == nil {
		return nil
	}
	for i := range *actions {
		if (*actions)[i].Auth != nil {
			hideValue((*actions)[i].Auth.BearerToken)
		}
	}
	return nil
}

func (l *EnrollmentHookPolicyList) HideSensitiveData() error {
	if l == nil {
		return nil
	}
	for i := range l.Items {
		if err := l.Items[i].HideSensitiveData(); err != nil {
			return err
		}
	}
	return nil
}

func (p *EnrollmentHookPolicy) PreserveSensitiveData(existing SensitiveDataPreserver) error {
	if p == nil || existing == nil {
		return nil
	}
	existingPolicy, ok := existing.(*EnrollmentHookPolicy)
	if !ok {
		return fmt.Errorf("existing object is not an EnrollmentHookPolicy")
	}
	if existingPolicy == nil {
		return nil
	}
	newActions := p.Spec.AfterEnrolling.ControlPlaneActions
	existingActions := existingPolicy.Spec.AfterEnrolling.ControlPlaneActions
	if newActions == nil || existingActions == nil {
		return nil
	}

	existingTokensByURL := make(map[string]*string, len(*existingActions))
	for _, action := range *existingActions {
		if action.Auth == nil || action.Auth.BearerToken == nil {
			continue
		}
		existingTokensByURL[action.Url] = action.Auth.BearerToken
	}

	for i := range *newActions {
		newAuth := (*newActions)[i].Auth
		if newAuth == nil || newAuth.BearerToken == nil {
			continue
		}
		existingToken, found := existingTokensByURL[(*newActions)[i].Url]
		if found {
			preserveValue(newAuth.BearerToken, existingToken)
		}
	}
	return nil
}
