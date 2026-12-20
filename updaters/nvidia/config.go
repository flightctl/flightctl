package nvidia

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

type Config struct {
	Intent    json.RawMessage   `json:"intent"`
	Resources []ResourceMapping `json:"resources"`
	Releases  []Release         `json:"releases"`
	Overlays  []Overlay         `json:"overlays"`
}

type ResourceMapping struct {
	Component  string `json:"component"`
	TargetGUID string `json:"targetGuid"`
}

type Release struct {
	Component        string            `json:"component"`
	Version          string            `json:"version"`
	VersionFormat    string            `json:"versionFormat"`
	Profiles         []string          `json:"profiles"`
	Artifact         Artifact          `json:"artifact"`
	IncludedOverlays []IncludedOverlay `json:"includedOverlays,omitempty"`
}

type IncludedOverlay struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

type Artifact struct {
	Source Source `json:"source"`
	Digest string `json:"digest"`
}

type Source struct {
	Type       string `json:"type"`
	Repository string `json:"repository"`
	Suffix     string `json:"suffix"`
}

type Overlay struct {
	Name           string    `json:"name"`
	Artifact       *Artifact `json:"artifact,omitempty"`
	ArtifactFormat string    `json:"artifactFormat,omitempty"`
	Signature      *Artifact `json:"signature,omitempty"`
	CapsuleRef     string    `json:"capsuleRef,omitempty"`
}

type SelectionIntent struct {
	Profile    string            `json:"profile"`
	Components []ComponentIntent `json:"components"`
	Overlays   []OverlayIntent   `json:"overlays"`
}

type ComponentIntent struct {
	Name           string             `json:"name"`
	Version        VersionConstraints `json:"version"`
	ArtifactDigest *string            `json:"artifactDigest,omitempty"`
}

type VersionConstraints struct {
	Exact   *string `json:"exact,omitempty"`
	Minimum *string `json:"minimum,omitempty"`
	Maximum *string `json:"maximum,omitempty"`
	Latest  *bool   `json:"latest,omitempty"`
}

type OverlayIntent struct {
	Name               string                 `json:"name"`
	CompatibleFirmware []OverlayCompatibility `json:"compatibleFirmware"`
}

type OverlayCompatibility struct {
	Component string  `json:"component"`
	Exact     *string `json:"exact,omitempty"`
	Minimum   *string `json:"minimum,omitempty"`
	Maximum   *string `json:"maximum,omitempty"`
}

var (
	digestPattern        = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	resourceNamePattern  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	componentNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

func validArtifact(a Artifact) bool {
	return digestPattern.MatchString(a.Digest) && a.Source.Type == "http" &&
		resourceNamePattern.MatchString(a.Source.Repository) && a.Source.Suffix != "" &&
		!strings.ContainsAny(a.Source.Suffix, "?#@:\\%\r\n") &&
		!slices.Contains(strings.Split(a.Source.Suffix, "/"), "..")
}

func (c Config) resourceMappings() (map[string]string, error) {
	mappings := make(map[string]string, len(c.Resources))
	guids := make(map[string]bool, len(c.Resources))
	for _, mapping := range c.Resources {
		guid, valid := canonicalGUID(mapping.TargetGUID)
		if !valid || mapping.Component == "" || guids[guid] || mappings[mapping.Component] != "" {
			return nil, &SelectionError{Reason: "FirmwareNotSupported"}
		}
		mappings[mapping.Component] = guid
		guids[guid] = true
	}
	return mappings, nil
}

func (c Config) Validate() error {
	mappings, err := c.resourceMappings()
	if err != nil || len(mappings) == 0 || len(c.Releases) == 0 {
		return &SelectionError{Reason: "FirmwareNotSupported"}
	}
	for _, release := range c.Releases {
		_, err := ParseVersion(release.Version)
		if err != nil || release.VersionFormat != VersionFormat || mappings[release.Component] == "" ||
			len(release.Profiles) == 0 || !validArtifact(release.Artifact) {
			return &SelectionError{Reason: "FirmwareNotSupported"}
		}
		seen := make(map[string]bool, len(release.IncludedOverlays))
		for _, included := range release.IncludedOverlays {
			if included.Name == "" || seen[included.Name] || !digestPattern.MatchString(included.Digest) {
				return &SelectionError{Reason: "FirmwareNotSupported"}
			}
			seen[included.Name] = true
		}
	}
	seen := make(map[string]bool, len(c.Overlays))
	for _, overlay := range c.Overlays {
		if overlay.Name == "" || seen[overlay.Name] || !validOverlay(overlay, mappings) {
			return &SelectionError{Reason: "FirmwareNotSupported"}
		}
		seen[overlay.Name] = true
	}
	return nil
}

func validOverlay(overlay Overlay, mappings map[string]string) bool {
	if overlay.CapsuleRef != "" {
		return mappings[overlay.CapsuleRef] != "" && overlay.Artifact == nil &&
			overlay.Signature == nil && overlay.ArtifactFormat == ""
	}
	return overlay.Artifact != nil && overlay.Signature != nil &&
		(overlay.ArtifactFormat == "dtbo" || overlay.ArtifactFormat == "dtb") &&
		validArtifact(*overlay.Artifact) && validArtifact(*overlay.Signature)
}
