package nvidia

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

type PlatformIdentity struct {
	Module    string `json:"module"`
	Carrier   string `json:"carrier"`
	SKU       string `json:"sku"`
	OS        string `json:"os"`
	BSP       string `json:"bsp"`
	BootChain string `json:"bootChain"`
}

type PlatformEvidence struct {
	VerifiedOverlays []IncludedOverlay `json:"verifiedOverlays,omitempty"`
	Identity         PlatformIdentity  `json:"identity"`
	DMI              string            `json:"dmi"`
	ESRT             []ESRTResource    `json:"esrt"`
}

type ESRTResource struct {
	VerifiedDigest string `json:"verifiedDigest,omitempty"`
	GUID           string `json:"guid"`
	Current        uint32 `json:"current"`
	Floor          uint32 `json:"floor"`
}

type ResourceProfile struct {
	Versions       map[uint32]string `json:"versions"`
	DeniedVersions []string          `json:"deniedVersions,omitempty"`
}

type Profile struct {
	DMIResourceGUID string                     `json:"dmiResourceGuid"`
	Name            string                     `json:"name"`
	Identity        PlatformIdentity           `json:"identity"`
	DMIVersions     map[string]string          `json:"dmiVersions"`
	Resources       map[string]ResourceProfile `json:"resources"`
}

type Resource struct {
	Installed      Version
	Floor          Version
	Denied         map[Version]bool
	VerifiedDigest string
}

type Platform struct {
	Profile        string
	Resources      map[string]Resource
	ActiveOverlays map[string]string
}

type SelectionError struct {
	Reason    string `json:"reason"`
	Component string `json:"component,omitempty"`
	Message   string `json:"message,omitempty"`
	Limit     string `json:"limit,omitempty"`
}

func (e *SelectionError) Sanitized() SelectionError {
	out := *e
	if out.Reason != "ResourceLimitExceeded" || !isAllowedBudgetLimit(out.Limit) {
		out.Limit = ""
	}
	if !componentNamePattern.MatchString(out.Component) {
		out.Component = ""
	}
	return out
}

// isAllowedBudgetLimit checks whether a limit name is in the closed set
// declared by the result schema's exceededBudget enum.
func isAllowedBudgetLimit(limit string) bool {
	switch limit {
	case "maxScratchBytes", "maxArtifactBytes", "maxFmpItems", "maxItemBytes",
		"maxSignatureBytes", "maxCertificates", "maxAsn1Depth", "maxAsn1Nodes",
		"opensslTimeoutSeconds", "maxQualificationRecordBytes":
		return true
	}
	return false
}

func (e *SelectionError) Error() string {
	reason := e.Reason
	if e.Message != "" {
		reason += ": " + e.Message
	}
	if e.Component != "" {
		return fmt.Sprintf("%s: %s", e.Component, reason)
	}
	return reason
}

func canonicalGUID(raw string) (string, bool) {
	if len(raw) != 36 {
		return "", false
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil || !strings.EqualFold(id.String(), raw) {
		return "", false
	}
	return id.String(), true
}

func ResolvePlatform(profile Profile, evidence PlatformEvidence) (Platform, error) {
	identity := profile.Identity
	if profile.Name == "" || identity.Module == "" || identity.Carrier == "" || identity.SKU == "" ||
		identity.OS == "" || identity.BSP == "" || identity.BootChain == "" || evidence.Identity != identity {
		return Platform{}, &SelectionError{Reason: "FirmwareNotSupported"}
	}
	dmiGUID, valid := canonicalGUID(profile.DMIResourceGUID)
	if !valid || profile.Resources[dmiGUID].Versions == nil {
		return Platform{}, &SelectionError{Reason: "FirmwareNotSupported"}
	}
	dmi, err := ParseVersion(profile.DMIVersions[evidence.DMI])
	if err != nil || len(evidence.ESRT) == 0 || len(profile.Resources) == 0 {
		return Platform{}, &SelectionError{Reason: "EvidenceUnavailable"}
	}
	resources := make(map[string]Resource, len(profile.Resources))
	seen := make(map[string]bool, len(evidence.ESRT))
	for _, observed := range evidence.ESRT {
		guid, valid := canonicalGUID(observed.GUID)
		if !valid || seen[guid] {
			return Platform{}, &SelectionError{Reason: "EvidenceUnavailable"}
		}
		seen[guid] = true
		mapping, ok := profile.Resources[guid]
		if !ok {
			continue
		}
		current, currentErr := ParseVersion(mapping.Versions[observed.Current])
		floor, floorErr := ParseVersion(mapping.Versions[observed.Floor])
		if currentErr != nil || floorErr != nil || (guid == dmiGUID && current != dmi) || floor.Compare(current) > 0 {
			return Platform{}, &SelectionError{Reason: "EvidenceUnavailable"}
		}
		if observed.VerifiedDigest != "" && !digestPattern.MatchString(observed.VerifiedDigest) {
			return Platform{}, &SelectionError{Reason: "EvidenceUnavailable"}
		}
		resource := Resource{Installed: current, Floor: floor, Denied: make(map[Version]bool), VerifiedDigest: observed.VerifiedDigest}
		for _, raw := range mapping.DeniedVersions {
			version, err := ParseVersion(raw)
			if err != nil {
				return Platform{}, &SelectionError{Reason: "FirmwareNotSupported"}
			}
			resource.Denied[version] = true
		}
		resources[guid] = resource
	}
	if len(resources) != len(profile.Resources) {
		return Platform{}, &SelectionError{Reason: "EvidenceUnavailable"}
	}
	overlays, err := verifiedOverlayIdentities(evidence.VerifiedOverlays)
	if err != nil {
		return Platform{}, err
	}
	return Platform{Profile: profile.Name, Resources: resources, ActiveOverlays: overlays}, nil
}

func verifiedOverlayIdentities(evidence []IncludedOverlay) (map[string]string, error) {
	overlays := make(map[string]string, len(evidence))
	for _, overlay := range evidence {
		if overlay.Name == "" || overlays[overlay.Name] != "" || !digestPattern.MatchString(overlay.Digest) {
			return nil, &SelectionError{Reason: "EvidenceUnavailable"}
		}
		overlays[overlay.Name] = overlay.Digest
	}
	return overlays, nil
}
