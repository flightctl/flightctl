package nvidia

import (
	"cmp"
	"fmt"
	"slices"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
)

type SelectedArtifact struct {
	Kind         string    `json:"kind"`
	Name         string    `json:"name"`
	Version      string    `json:"version"`
	Digest       string    `json:"digest"`
	ResourceGUID string    `json:"resourceGUID,omitempty"`
	Artifact     *Artifact `json:"artifact,omitempty"`
	Signature    *Artifact `json:"signature,omitempty"`
}

type Selection struct {
	Artifacts []SelectedArtifact `json:"artifacts"`
	Changed   bool               `json:"changed"`
}

type bounds struct {
	minimum Version
	maximum Version
}

func versionBounds(exact, minimum, maximum *string) (bounds, error) {
	result := bounds{maximum: Version{^uint32(0), ^uint32(0), ^uint32(0)}}
	for _, pair := range []struct {
		raw   *string
		value *Version
	}{{minimum, &result.minimum}, {maximum, &result.maximum}} {
		if pair.raw != nil {
			value, err := ParseVersion(*pair.raw)
			if err != nil {
				return bounds{}, err
			}
			*pair.value = value
		}
	}
	if result.minimum.Compare(result.maximum) > 0 {
		return bounds{}, &SelectionError{Reason: "InvalidVersionConstraints"}
	}
	if exact != nil {
		value, err := ParseVersion(*exact)
		if err != nil || !result.contains(value) {
			return bounds{}, &SelectionError{Reason: "InvalidVersionConstraints"}
		}
		result = bounds{value, value}
	}
	return result, nil
}

func (b bounds) contains(v Version) bool {
	return b.minimum.Compare(v) <= 0 && v.Compare(b.maximum) <= 0
}

func Select(intent SelectionIntent, config Config, platform Platform) (Selection, error) {
	if err := config.Validate(); err != nil {
		return Selection{}, err
	}
	if platform.Profile == "" || intent.Profile != platform.Profile || len(intent.Components) == 0 {
		return Selection{}, &SelectionError{Reason: "FirmwareNotSupported"}
	}
	mappings, err := config.resourceMappings()
	if err != nil {
		return Selection{}, err
	}
	components, err := mappedComponents(intent.Components, mappings)
	if err != nil {
		return Selection{}, err
	}
	overlays := make(map[string]Overlay, len(config.Overlays))
	for _, overlay := range config.Overlays {
		overlays[overlay.Name] = overlay
	}
	compatibility := make(map[string][]bounds)
	capsuleOverlays := make(map[string][]string)
	seen := make(map[string]bool)
	var completeTree *Overlay
	for _, desired := range intent.Overlays {
		overlay, found := overlays[desired.Name]
		if seen[desired.Name] || !found || components[desired.Name] || len(desired.CompatibleFirmware) == 0 {
			return Selection{}, &SelectionError{Reason: "NoCompatibleArtifact", Component: desired.Name}
		}
		seen[desired.Name] = true
		if overlay.ArtifactFormat == "dtb" {
			if completeTree != nil && (*completeTree.Artifact != *overlay.Artifact || *completeTree.Signature != *overlay.Signature) {
				return Selection{}, &SelectionError{Reason: "NoCompatibleArtifact", Component: desired.Name}
			}
			completeTree = &overlay
		}
		if overlay.CapsuleRef != "" {
			if !components[overlay.CapsuleRef] {
				return Selection{}, &SelectionError{Reason: "NoCompatibleArtifact", Component: desired.Name}
			}
			capsuleOverlays[overlay.CapsuleRef] = append(capsuleOverlays[overlay.CapsuleRef], desired.Name)
		}
		for _, entry := range desired.CompatibleFirmware {
			if !components[entry.Component] {
				return Selection{}, &SelectionError{Reason: "NoCompatibleArtifact", Component: desired.Name}
			}
			limit, err := versionBounds(entry.Exact, entry.Minimum, entry.Maximum)
			if err != nil {
				return Selection{}, &SelectionError{Reason: "InvalidVersionConstraints", Component: desired.Name}
			}
			compatibility[entry.Component] = append(compatibility[entry.Component], limit)
		}
	}
	releases := make(map[string][]Release)
	for _, release := range config.Releases {
		releases[release.Component] = append(releases[release.Component], release)
	}
	var result Selection
	selected := make(map[string]Release)
	for _, intent := range intent.Components {
		guid := mappings[intent.Name]
		resource, found := platform.Resources[guid]
		if !found {
			return Selection{}, &SelectionError{Reason: "NoCompatibleArtifact", Component: intent.Name}
		}
		member, release, err := selectComponent(intent, guid, resource, platform, releases[intent.Name], compatibility[intent.Name], capsuleOverlays[intent.Name])
		if err != nil {
			return Selection{}, err
		}
		selected[intent.Name] = release
		result.Changed = result.Changed || member.Artifact != nil
		result.Artifacts = append(result.Artifacts, member)
	}
	for _, desired := range intent.Overlays {
		member := selectOverlay(overlays[desired.Name], selected, mappings, platform.ActiveOverlays)
		result.Changed = result.Changed || member.Digest != platform.ActiveOverlays[desired.Name]
		result.Artifacts = append(result.Artifacts, member)
	}
	slices.SortFunc(result.Artifacts, func(a, b SelectedArtifact) int {
		if order := cmp.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return result, nil
}

func mappedComponents(desired []api.FirmwareComponentSpec, mappings map[string]string) (map[string]bool, error) {
	components := make(map[string]bool, len(desired))
	for _, component := range desired {
		if components[component.Name] || mappings[component.Name] == "" {
			return nil, &SelectionError{Reason: "FirmwareNotSupported"}
		}
		components[component.Name] = true
	}
	return components, nil
}

func selectOverlay(overlay Overlay, selected map[string]Release, mappings, active map[string]string) SelectedArtifact {
	member := SelectedArtifact{Kind: "overlay", Name: overlay.Name, Artifact: overlay.Artifact, Signature: overlay.Signature}
	if overlay.Artifact != nil {
		member.Digest = overlay.Artifact.Digest
		return member
	}
	member.Digest = includedDigest(selected[overlay.CapsuleRef], overlay.Name)
	if member.Digest == "" {
		member.Digest = active[overlay.Name]
	}
	member.ResourceGUID = mappings[overlay.CapsuleRef]
	return member
}

func componentBounds(intent api.FirmwareComponentSpec) (bounds, bool, error) {
	limits := intent.Version
	latest := limits.Latest != nil && *limits.Latest
	if limits.Exact == nil && limits.Minimum == nil && limits.Maximum == nil && !latest ||
		(intent.ArtifactDigest != nil && !digestPattern.MatchString(*intent.ArtifactDigest)) {
		return bounds{}, false, &SelectionError{Reason: "InvalidVersionConstraints"}
	}
	primary, err := versionBounds(limits.Exact, limits.Minimum, limits.Maximum)
	return primary, latest, err
}

func selectComponent(intent api.FirmwareComponentSpec, guid string, resource Resource, platform Platform,
	releases []Release, compatibility []bounds, capsuleOverlays []string) (SelectedArtifact, Release, error) {
	failure := func(reason string) (SelectedArtifact, Release, error) {
		return SelectedArtifact{}, Release{}, &SelectionError{Reason: reason, Component: intent.Name}
	}
	primary, latest, err := componentBounds(intent)
	if err != nil {
		return failure("InvalidVersionConstraints")
	}
	if primary.maximum.Compare(resource.Installed) < 0 {
		return SelectedArtifact{}, Release{}, &SelectionError{
			Reason: "NoCompatibleArtifact", Component: intent.Name,
			Message: fmt.Sprintf("in-band downgrade is unsupported: installed %s, maximum allowed %s", resource.Installed, primary.maximum),
		}
	}
	allBounds := append([]bounds{primary}, compatibility...)
	eligible := func(version Version) bool {
		return version.Compare(resource.Installed) >= 0 && version.Compare(resource.Floor) >= 0 && !resource.Denied[version] &&
			!slices.ContainsFunc(allBounds, func(item bounds) bool { return !item.contains(version) })
	}
	pinned := func(digest string) bool { return intent.ArtifactDigest == nil || *intent.ArtifactDigest == digest }
	installedRelease := releaseMatchingInstalledOverlays(resource, platform, releases, eligible, pinned, capsuleOverlays)
	if !latest && (len(capsuleOverlays) == 0 || installedRelease.Component != "") &&
		digestPattern.MatchString(resource.VerifiedDigest) && pinned(resource.VerifiedDigest) {
		return SelectedArtifact{Kind: "component", Name: intent.Name, Version: resource.Installed.String(), Digest: resource.VerifiedDigest, ResourceGUID: guid}, installedRelease, nil
	}
	var best Release
	var highest Version
	var ambiguous bool
	for _, release := range releases {
		version, _ := ParseVersion(release.Version) // Config.Validate checked every release.
		if !slices.Contains(release.Profiles, platform.Profile) || !pinned(release.Artifact.Digest) || !eligible(version) ||
			slices.ContainsFunc(capsuleOverlays, func(name string) bool { return includedDigest(release, name) == "" }) {
			continue
		}
		if best.Component == "" || version.Compare(highest) > 0 {
			best, highest, ambiguous = release, version, false
		} else if version == highest {
			ambiguous = true
		}
	}
	if best.Component == "" {
		return failure("NoCompatibleArtifact")
	}
	if ambiguous {
		return failure("AmbiguousArtifact")
	}
	member := SelectedArtifact{Kind: "component", Name: intent.Name, Version: highest.String(), Digest: best.Artifact.Digest, ResourceGUID: guid}
	alreadyActive := resource.Installed == highest && pinned(resource.VerifiedDigest) && resource.VerifiedDigest == best.Artifact.Digest &&
		!slices.ContainsFunc(capsuleOverlays, func(name string) bool { return platform.ActiveOverlays[name] != includedDigest(best, name) })
	if !alreadyActive {
		member.Artifact = &best.Artifact
	}
	return member, best, nil
}

func releaseMatchingInstalledOverlays(resource Resource, platform Platform, releases []Release,
	eligible func(Version) bool, pinned func(string) bool, capsuleOverlays []string) Release {
	for _, release := range releases {
		version, _ := ParseVersion(release.Version) // Config.Validate checked every release.
		if version != resource.Installed || !slices.Contains(release.Profiles, platform.Profile) ||
			!pinned(release.Artifact.Digest) || !eligible(version) || release.Artifact.Digest != resource.VerifiedDigest ||
			!overlaysMatchRelease(release, capsuleOverlays, platform.ActiveOverlays) {
			continue
		}
		return release
	}
	return Release{}
}

func overlaysMatchRelease(release Release, capsuleOverlays []string, activeOverlays map[string]string) bool {
	return !slices.ContainsFunc(capsuleOverlays, func(name string) bool {
		active, found := activeOverlays[name]
		return !found || active == "" || includedDigest(release, name) != active
	})
}

func includedDigest(release Release, overlay string) string {
	for _, included := range release.IncludedOverlays {
		if included.Name == overlay {
			return included.Digest
		}
	}
	return ""
}
