package model

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/stretchr/testify/require"
)

type selectorTest struct {
	APISchemaName string
	APISchema     any
	Selectors     selectorToTypeMap
}

func TestModelSchemaSelectors(t *testing.T) {
	testSelectors := []selectorTest{
		{"status", &domain.DeviceStatus{}, deviceStatusSelectors},
		{"status", &domain.EnrollmentRequestStatus{}, enrollmentRequestStatusSelectors},
		{"status", &domain.CertificateSigningRequestStatus{}, certificateSigningRequestStatusSelectors},
		{"spec", &domain.FleetSpec{}, fleetSpecSelectors},
		{"spec", &domain.ResourceSyncSpec{}, resourceSyncSpecSelectors},
		{"spec", &domain.GitRepoSpec{}, repositorySpecSelectors},
		// OCI repos support common selectors plus OCI-specific ones
		{"spec", &domain.OciRepoSpec{}, ociRepositorySpecSelectors},
	}

	for _, test := range testSelectors {
		if err := verifySchema(test.APISchemaName, test.APISchema, test.Selectors); err != nil {
			t.Errorf("%v: error %v (%#v)\n", test, err, err)
		}
	}
}

func TestEnrollmentApprovalPolicyCertificateNameSelector(t *testing.T) {
	resolver, err := selector.SelectorFieldResolver(&EnrollmentApprovalPolicy{})
	require.NoError(t, err)

	fields, err := resolver.ResolveFields(selector.NewSelectorName("spec.certificateName"))
	require.NoError(t, err)
	require.Len(t, fields, 1)
	require.Equal(t, "certificate_name", fields[0].FieldName)
}

func TestDeviceOsModeSelector(t *testing.T) {
	tests := []struct {
		name          string
		selectorName  string
		wantFieldName string
	}{
		{
			name:          "When the deprecated capabilities selector is resolved it should map to the capabilities JSONB path",
			selectorName:  "status.capabilities.osMode",
			wantFieldName: "status -> 'capabilities' ->> 'osMode'",
		},
		{
			name:          "When the systemInfo selector is resolved it should map to the systemInfo JSONB path",
			selectorName:  "status.systemInfo.osMode",
			wantFieldName: "status -> 'systemInfo' ->> 'osMode'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := selector.NewSelectorName(tt.selectorName)
			var device Device

			field, err := device.ResolveSelector(name)
			if err != nil {
				t.Fatalf("ResolveSelector(%q) returned error: %v", name, err)
			}
			if field.Type != selector.String {
				t.Errorf("Type = %v, want String", field.Type)
			}
			if field.FieldType != "jsonb" {
				t.Errorf("FieldType = %q, want jsonb", field.FieldType)
			}
			if field.FieldName != tt.wantFieldName {
				t.Errorf("FieldName = %q, want %q", field.FieldName, tt.wantFieldName)
			}

			if !device.ListSelectors().Contains(name) {
				t.Errorf("ListSelectors() missing %q", name)
			}
		})
	}
}

func TestDeviceEnrollmentCredentialSelectors(t *testing.T) {
	tests := []struct {
		name          string
		selectorName  string
		wantType      selector.SelectorType
		wantFieldName string
	}{
		{
			name:          "When the revoked selector is resolved it should account for the override",
			selectorName:  "status.enrollmentCredential.revoked",
			wantType:      selector.Bool,
			wantFieldName: "(CASE WHEN devices.service_conditions #>> '{enrollmentCredential,override}' IS NOT NULL THEN 'false' ELSE devices.service_conditions #>> '{enrollmentCredential,revoked}' END)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := selector.NewSelectorName(tt.selectorName)
			var device Device

			field, err := device.ResolveSelector(name)
			if err != nil {
				t.Fatalf("ResolveSelector(%q) returned error: %v", name, err)
			}
			if field.Type != tt.wantType {
				t.Errorf("Type = %v, want %v", field.Type, tt.wantType)
			}
			if field.FieldType != "jsonb" {
				t.Errorf("FieldType = %q, want jsonb", field.FieldType)
			}
			if field.FieldName != tt.wantFieldName {
				t.Errorf("FieldName = %q, want %q", field.FieldName, tt.wantFieldName)
			}
			if !device.ListSelectors().Contains(name) {
				t.Errorf("ListSelectors() missing %q", name)
			}
		})
	}
}

func TestDeviceEnrollmentCertificateNameSelector(t *testing.T) {
	name := selector.NewSelectorName("enrollmentCertificateName")
	var device Device

	field, err := device.ResolveSelector(name)
	if err != nil {
		t.Fatalf("ResolveSelector(%q) returned error: %v", name, err)
	}
	if field.Type != selector.String {
		t.Errorf("Type = %v, want String", field.Type)
	}
	if field.FieldType != "" {
		t.Errorf("FieldType = %q, want empty for derived selector", field.FieldType)
	}
	if !strings.Contains(field.FieldName, "enrollment_requests") {
		t.Errorf("FieldName = %q, want a subquery over enrollment_requests", field.FieldName)
	}
	if !device.ListSelectors().Contains(name) {
		t.Errorf("ListSelectors() missing %q", name)
	}
}

func TestCertificateUIDSelectors(t *testing.T) {
	uid := "11111111-1111-1111-1111-111111111111"
	tests := []struct {
		name, column string
		model        any
	}{
		{"enrollmentCertificateUid", "er.enrollment_certificate_uid", &Device{}},
		{"status.enrollmentCertificateUid", "enrollment_certificate_uid", &EnrollmentRequest{}},
		{"status.certificateUid", "certificate_uid", &EnrollmentApprovalPolicy{}},
	}
	for _, tt := range tests {
		t.Run("When filtering by "+tt.name+" it should accept only a UID", func(t *testing.T) {
			resolver, err := selector.NewCompositeSelectorResolver(tt.model)
			require.NoError(t, err)
			query, args, err := selector.NewFieldSelectorOrDie(tt.name+"="+uid).Parse(context.Background(), resolver)
			require.NoError(t, err)
			require.Contains(t, query, tt.column)
			require.Len(t, args, 1)

			_, _, err = selector.NewFieldSelectorOrDie(tt.name+"=invalid").Parse(context.Background(), resolver)
			var selectorErr *selector.SelectorError
			require.ErrorAs(t, err, &selectorErr)
		})
	}
}

func TestDeviceUpdateStageSelectorOutsideList(t *testing.T) {
	var device Device
	field, err := device.ResolveSelector(selector.NewSelectorName("status.updateStage"))
	require.Nil(t, field)
	var selectorErr *selector.SelectorError
	require.ErrorAs(t, err, &selectorErr)
	require.Contains(t, err.Error(), "status.updateStage is supported only by the device list query")

	resolver, err := selector.NewCompositeSelectorResolver(&device)
	require.NoError(t, err)
	fieldSelector, err := selector.NewFieldSelector("status.updateStage=Applying")
	require.NoError(t, err)
	_, _, err = fieldSelector.Parse(context.Background(), resolver)
	require.ErrorAs(t, err, &selectorErr)
	require.Contains(t, err.Error(), "status.updateStage is supported only by the device list query")
	require.NotContains(t, err.Error(), "Supported selectors are")
}

func verifySchema(schemaName string, apischema any, selectors selectorToTypeMap) error {
	schema := scanAPISchema(schemaName, apischema)
	for s, typ := range selectors {

		// Normalize the selector name to ensure compatibility with schema definitions.
		// This is especially important for hidden selectors, which might be annotated differently.
		s = selector.NewSelectorName(s.String())

		schemaTyp, exists := schema[s]
		if !exists {
			return fmt.Errorf("%v: does not exist in API schema", s)
		}

		if schemaTyp != typ {
			return fmt.Errorf("%v: defined types and schema types do not match", s)
		}
	}
	return nil
}

// scanAPISchema scans an API type definition and returns a map of field paths to their types.
func scanAPISchema(schemaName string, apischema any) selectorToTypeMap {
	result := make(selectorToTypeMap)
	typ := reflect.TypeOf(apischema)
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	rootName := selector.NewSelectorName(schemaName)
	dfsType(typ, rootName, result)
	return result
}

func dfsType(typ reflect.Type, path selector.SelectorName, result selectorToTypeMap) {
	if typ.Kind() != reflect.Struct {
		return
	}

	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		fieldType := field.Type

		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}

		name, _, _ := strings.Cut(tag, ",")
		fieldPath := selector.NewSelectorName(path.String() + "." + name)
		for fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}

		// Handle special case for time.Time to assign it to Timestamp
		if fieldType == reflect.TypeOf(time.Time{}) {
			result[fieldPath] = selector.Timestamp
			continue
		}

		// Handle each kind explicitly with corresponding constant types
		switch fieldType.Kind() {
		case reflect.Bool:
			result[fieldPath] = selector.Bool
		case reflect.Int, reflect.Int32:
			result[fieldPath] = selector.Int
		case reflect.Int8, reflect.Int16:
			result[fieldPath] = selector.SmallInt
		case reflect.Int64:
			result[fieldPath] = selector.BigInt
		case reflect.Uint, reflect.Uint32:
			result[fieldPath] = selector.Int
		case reflect.Uint8, reflect.Uint16:
			result[fieldPath] = selector.SmallInt
		case reflect.Uint64, reflect.Uintptr:
			result[fieldPath] = selector.BigInt
		case reflect.Float32, reflect.Float64:
			result[fieldPath] = selector.Float
		case reflect.String:
			result[fieldPath] = selector.String
		case reflect.Slice, reflect.Array:
			// Assign slice and array types and recurse if the element is a struct
			elemType := fieldType.Elem()
			for elemType.Kind() == reflect.Pointer {
				elemType = elemType.Elem()
			}
			result[fieldPath] = getArrayTypeConstant(elemType)
			if elemType.Kind() == reflect.Struct {
				dfsType(elemType, selector.NewSelectorName(fieldPath.String()+"[]"), result)
			}
		case reflect.Struct:
			// Recurse into nested struct fields
			dfsType(fieldType, fieldPath, result)
		default:
			// For any other unknown types, use Jsonb as the default
			result[fieldPath] = selector.Jsonb
		}
	}
}

// getArrayTypeConstant returns the corresponding array constant based on the element type
func getArrayTypeConstant(t reflect.Type) selector.SelectorType {
	switch t.Kind() {
	case reflect.Bool:
		return selector.BoolArray
	case reflect.Int, reflect.Int32:
		return selector.IntArray
	case reflect.Int8, reflect.Int16:
		return selector.SmallIntArray
	case reflect.Int64:
		return selector.BigIntArray
	case reflect.Float32, reflect.Float64:
		return selector.FloatArray
	case reflect.String:
		return selector.TextArray
	case reflect.Struct:
		if t == reflect.TypeOf(time.Time{}) {
			return selector.TimestampArray
		}
		return selector.Jsonb
	case reflect.Uint8:
		// Treat []byte as a string
		return selector.String
	default:
		return selector.Unknown
	}
}
