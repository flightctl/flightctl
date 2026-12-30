package e2etestutils

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// CodeLocation is the subset of a Ginkgo CodeLocation we need for discovery.
type CodeLocation struct {
	FileName   string `json:"FileName"`
	LineNumber int    `json:"LineNumber"`
}

// SpecReport is the subset of a Ginkgo SpecReport we care about.
// Exported so test fixtures in consuming packages can construct discovery data.
type SpecReport struct {
	LeafNodeType                string         `json:"LeafNodeType"`
	LeafNodeText                string         `json:"LeafNodeText"`
	LeafNodeLabels              []string       `json:"LeafNodeLabels"`
	ContainerHierarchyLabels    [][]string     `json:"ContainerHierarchyLabels"`
	ContainerHierarchyTexts     []string       `json:"ContainerHierarchyTexts"`
	ContainerHierarchyLocations []CodeLocation `json:"ContainerHierarchyLocations"`
	LeafNodeLocation            CodeLocation   `json:"LeafNodeLocation"`
	IsInOrderedContainer        bool           `json:"IsInOrderedContainer"`
	State                       string         `json:"State"`
}

// SuiteReport is the top-level array element in a Ginkgo JSON report.
// Exported so test fixtures in consuming packages can construct discovery data.
type SuiteReport struct {
	SuiteDescription string       `json:"SuiteDescription"`
	SpecReports      []SpecReport `json:"SpecReports"`
}

// LoadDiscovery parses a Ginkgo dry-run JSON report and returns the list of
// non-skipped It specs, each annotated with its suite name.
// Duplicate spec names are deduplicated; the result is sorted by name.
func LoadDiscovery(path string) ([]SpecInfo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read discovery file: %w", err)
	}
	var suites []SuiteReport
	if err := json.Unmarshal(data, &suites); err != nil {
		return nil, fmt.Errorf("parse discovery file: %w", err)
	}

	seen := make(map[string]struct{})
	var specs []SpecInfo
	sourceCache := make(map[string][]string)
	for _, suite := range suites {
		for _, sr := range suite.SpecReports {
			if sr.LeafNodeType != "It" || sr.State == "skipped" {
				continue
			}
			if sr.LeafNodeText == "" {
				continue
			}
			parts := append(sr.ContainerHierarchyTexts, sr.LeafNodeText)
			fullName := strings.Join(parts, " ")
			if _, exists := seen[fullName]; exists {
				continue
			}
			seen[fullName] = struct{}{}
			labels := append([]string{}, sr.LeafNodeLabels...)
			for _, containerLabels := range sr.ContainerHierarchyLabels {
				labels = append(labels, containerLabels...)
			}
			spec := SpecInfo{
				Name:   fullName,
				Suite:  suite.SuiteDescription,
				Labels: labels,
			}
			if isOrderedSpec(sr, sourceCache) {
				spec.OrderedGroup = suite.SuiteDescription
			}
			spec.OrderedContainer = orderedContainer(sr, sourceCache)
			spec.Serial = isSerialSpec(sr, sourceCache)
			specs = append(specs, spec)
		}
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	return specs, nil
}

func isOrderedSpec(sr SpecReport, sourceCache map[string][]string) bool {
	if sr.IsInOrderedContainer {
		return true
	}
	if len(sr.ContainerHierarchyLocations) != 1 {
		return false
	}
	location := sr.ContainerHierarchyLocations[0]
	return sourceLocationContainsOrdered(location, sourceCache)
}

// orderedContainer identifies the outermost Ordered container around a spec, or
// returns "" when there is none.
func orderedContainer(sr SpecReport, sourceCache map[string][]string) string {
	for _, location := range sr.ContainerHierarchyLocations {
		if declarationContains(location, "Ordered", sourceCache) {
			return fmt.Sprintf("%s:%d", location.FileName, location.LineNumber)
		}
	}
	return ""
}

// isSerialSpec reports whether the spec or one of its containers is decorated
// with Serial. Ginkgo's JSON report leaves the decorator out, so it is read from
// the source.
func isSerialSpec(sr SpecReport, sourceCache map[string][]string) bool {
	if declarationContains(sr.LeafNodeLocation, "Serial", sourceCache) {
		return true
	}
	for _, location := range sr.ContainerHierarchyLocations {
		if declarationContains(location, "Serial", sourceCache) {
			return true
		}
	}
	return false
}

var stringLiteralPattern = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|`[^`]*`")

// stripStringLiterals removes quoted text so decorator matching does not see
// spec titles such as "Serial console access" or "Ordered backup restore".
func stripStringLiterals(line string) string {
	return stringLiteralPattern.ReplaceAllString(line, "")
}

// declarationContains reports whether the node declared at location carries the
// decorator. It reads up to the start of the node's body.
func declarationContains(location CodeLocation, decorator string, sourceCache map[string][]string) bool {
	lines := sourceLines(location, sourceCache)
	pattern := regexp.MustCompile(`\b` + regexp.QuoteMeta(decorator) + `\b`)
	for _, line := range lines[:min(10, len(lines))] {
		declaration, _, body := strings.Cut(stripStringLiterals(line), "func(")
		if pattern.MatchString(declaration) {
			return true
		}
		if body {
			return false
		}
	}
	return false
}

func sourceLocationContainsOrdered(location CodeLocation, sourceCache map[string][]string) bool {
	lines := sourceLines(location, sourceCache)
	for _, line := range lines[:min(5, len(lines))] {
		if strings.Contains(stripStringLiterals(line), "Ordered") {
			return true
		}
	}
	return false
}

// sourceLines returns the lines of the file from location onwards, or nil when
// the source is not available.
func sourceLines(location CodeLocation, sourceCache map[string][]string) []string {
	if location.FileName == "" || location.LineNumber < 1 {
		return nil
	}
	lines, ok := sourceCache[location.FileName]
	if !ok {
		if data, err := os.ReadFile(location.FileName); err == nil {
			lines = strings.Split(string(data), "\n")
		}
		sourceCache[location.FileName] = lines
	}
	if location.LineNumber > len(lines) {
		return nil
	}
	return lines[location.LineNumber-1:]
}
