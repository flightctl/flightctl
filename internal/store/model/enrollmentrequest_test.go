package model

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestEnrollmentRequestKeepsUIDOfPolicy(t *testing.T) {
	uid := "11111111-1111-1111-1111-111111111111"
	tests := []struct {
		name    string
		uid     *string
		want    *uuid.UUID
		wantErr bool
	}{
		{"When a policy approved the request it should store its UID in the column", &uid, lo.ToPtr(uuid.MustParse(uid)), false},
		{"When the policy no longer exists it should keep only the name", nil, nil, false},
		{"When the UID is invalid it should return an error", lo.ToPtr("invalid"), nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := &domain.EnrollmentRequest{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")},
				Status:   &domain.EnrollmentRequestStatus{EnrollmentPolicyName: lo.ToPtr("policy"), EnrollmentPolicyUid: tt.uid},
			}
			stored, err := NewEnrollmentRequestFromApiResource(request)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, stored.EnrollmentPolicyUID)
			require.Nil(t, stored.Status.Data.EnrollmentPolicyUid)
			require.Equal(t, tt.uid, request.Status.EnrollmentPolicyUid, "the argument must not change")

			returned, err := stored.ToApiResource()
			require.NoError(t, err)
			require.Equal(t, request.Status.EnrollmentPolicyName, returned.Status.EnrollmentPolicyName)
			require.Equal(t, tt.uid, returned.Status.EnrollmentPolicyUid)
		})
	}
}
