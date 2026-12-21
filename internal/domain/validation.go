package domain

import (
	"fmt"
	"slices"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
)

// ValidateFleetTemplateOsImage validates an OS image reference as a fleet
// template, enforcing the same length, grammar, and conditional constraints
// as the full fleet replacement API.
func ValidateFleetTemplateOsImage(imageRef *string, path string) []error {
	return api.ValidateFleetTemplateOsImage(imageRef, path)
}

// ValidateUniqueConditionTypes validates that each condition type appears at
// most once. Condition lists follow the Kubernetes convention of being keyed by
// type, so writers replace an existing condition of the same type.
func ValidateUniqueConditionTypes(conditions []Condition) []error {
	duplicates := duplicateConditionOccurrences(conditions)
	allErrs := make([]error, 0, len(duplicates))
	for i, duplicate := range duplicates {
		if duplicate {
			allErrs = append(allErrs, fmt.Errorf("duplicate condition type %q", conditions[i].Type))
		}
	}
	return allErrs
}

// ValidateNoNewDuplicateConditionTypes validates that an update does not
// increase the number of conditions of any type beyond the greater of its
// previous count and one. Existing duplicates therefore do not block unrelated
// writes, but adding another occurrence of an already duplicated type does.
func ValidateNoNewDuplicateConditionTypes(before, after []Condition) []error {
	beforeCounts := make(map[ConditionType]int, len(before))
	for _, c := range before {
		beforeCounts[c.Type]++
	}

	allErrs := []error{}
	afterCounts := make(map[ConditionType]int, len(after))
	for _, c := range after {
		afterCounts[c.Type]++
		if afterCounts[c.Type] > 1 && afterCounts[c.Type] > beforeCounts[c.Type] {
			allErrs = append(allErrs, fmt.Errorf("duplicate condition type %q", c.Type))
		}
	}
	return allErrs
}

// duplicateConditionOccurrences marks every occurrence after the first for each
// condition type.
func duplicateConditionOccurrences(conditions []Condition) []bool {
	seen := make(map[ConditionType]bool, len(conditions))
	duplicates := make([]bool, len(conditions))
	for i, c := range conditions {
		duplicates[i] = seen[c.Type]
		seen[c.Type] = true
	}
	return duplicates
}

// ValidateConditions validates condition lists against business rules.
// It checks that:
// - All conditions are in the allowedConditions list
// - Conditions in trueConditions list are only set to 'true'
// - No duplicate condition types exist
// - Only one of the exclusiveConditions is set at a time
func ValidateConditions(conditions []Condition, allowedConditions, trueConditions, exclusiveConditions []ConditionType) []error {
	allErrs := []error{}
	duplicates := duplicateConditionOccurrences(conditions)
	seenExclusives := make(map[ConditionType]bool)
	for i, c := range conditions {
		if !slices.Contains(allowedConditions, c.Type) {
			allErrs = append(allErrs, fmt.Errorf("not allowed condition type %q", c.Type))
		}
		if slices.Contains(trueConditions, c.Type) && c.Status != ConditionStatusTrue {
			allErrs = append(allErrs, fmt.Errorf("condition %q may only be set to 'true'", c.Type))
		}
		if duplicates[i] {
			allErrs = append(allErrs, fmt.Errorf("duplicate condition type %q", c.Type))
		}
		if slices.Contains(exclusiveConditions, c.Type) {
			seenExclusives[c.Type] = true
		}
	}
	if len(seenExclusives) > 1 {
		allErrs = append(allErrs, fmt.Errorf("only one of %v may be set", exclusiveConditions))
	}
	return allErrs
}
