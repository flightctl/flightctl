package certificatesigningrequest

import (
	"fmt"
	"strconv"

	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/pkg/k8s/selector/selection"
	"gorm.io/gorm"
)

// enrollmentCredentialFilter extracts the derived enrollmentCredential selector
// and returns the remaining field selector plus a query modifier that compares
// the CSR signer to the configured enrollment signer. The signer is bound as a
// query argument, never interpolated into SQL.
func enrollmentCredentialFilter(fieldSelector *selector.FieldSelector, enrollmentSignerName string) (*selector.FieldSelector, store.ListQueryModifier, error) {
	if fieldSelector == nil {
		return nil, nil, nil
	}

	remaining, requirements, found := fieldSelector.Partition("enrollmentCredential")
	if !found {
		return fieldSelector, nil, nil
	}
	if len(requirements) != 1 {
		return nil, nil, invalidEnrollmentCredentialSelector("must be specified exactly once")
	}

	requirement := &requirements[0]
	switch requirement.Operator() {
	case selection.Equals, selection.DoubleEquals, selection.NotEquals:
	default:
		return nil, nil, invalidEnrollmentCredentialSelector(fmt.Sprintf("operator %q is unsupported", requirement.Operator()))
	}

	values := requirement.Values()
	if len(values) != 1 {
		return nil, nil, invalidEnrollmentCredentialSelector("must have exactly one value")
	}
	value, err := strconv.ParseBool(values[0].String())
	if err != nil {
		return nil, nil, invalidEnrollmentCredentialSelector(fmt.Sprintf("value %q is not a boolean", values[0].String()))
	}
	if requirement.Operator() == selection.NotEquals {
		value = !value
	}

	if enrollmentSignerName == "" {
		if value {
			return remaining, func(query *gorm.DB) *gorm.DB { return query.Where("1 = 0") }, nil
		}
		return remaining, nil, nil
	}
	if value {
		return remaining, func(query *gorm.DB) *gorm.DB {
			return query.Where("spec ->> 'signerName' = ?", enrollmentSignerName)
		}, nil
	}
	return remaining, func(query *gorm.DB) *gorm.DB {
		return query.Where("spec ->> 'signerName' <> ?", enrollmentSignerName)
	}, nil
}

func invalidEnrollmentCredentialSelector(message string) error {
	return selector.NewSelectorError(flterrors.ErrFieldSelectorParseFailed, fmt.Errorf("invalid enrollmentCredential selector: %s", message))
}
