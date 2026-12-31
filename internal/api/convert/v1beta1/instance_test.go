package v1beta1

import (
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestParentConnectionFromDomain(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	converter := NewInstanceConverter()

	require.Nil(t, converter.ParentConnectionFromDomain(nil))

	result := converter.ParentConnectionFromDomain(&domain.ParentConnection{
		State:                     domain.ParentConnectionStateConnected,
		InstanceID:                "instance-1",
		DisplayName:               "child",
		ParentURL:                 "https://parent:7445",
		LastReportTime:            &now,
		CertificateExpirationTime: &now,
		Organizations: []domain.ParentConnectionOrganization{
			{ID: "org-a", DisplayName: "Org A", Status: "Reported"},
		},
		LastError: &domain.ParentConnectionError{
			Time:    now,
			Reason:  "Unavailable",
			Message: "parent unavailable",
		},
		RefusedItemCount: 1,
		RefusedItems: []domain.ParentConnectionRefusedItem{
			{Fingerprint: "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", Name: "edge-1", Organization: "org-a", Reason: "NotGranted", NextTryTime: &now},
		},
	})

	require.Equal(t, "instance-1", *result.InstanceId)
	require.Equal(t, "child", *result.DisplayName)
	require.Equal(t, "https://parent:7445", *result.ParentUrl)
	require.Equal(t, now, *result.LastReportTime)
	require.Equal(t, now, *result.CertificateExpirationTime)
	require.Equal(t, "Unavailable", result.LastError.Reason)
	require.Equal(t, int32(1), result.RefusedItemCount)
	require.Len(t, result.Organizations, 1)
	require.Equal(t, "Org A", result.Organizations[0].DisplayName)
	require.Len(t, result.RefusedItems, 1)
	require.Equal(t, "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f", result.RefusedItems[0].Fingerprint)
	require.Equal(t, "edge-1", result.RefusedItems[0].Name)
	require.Equal(t, "org-a", result.RefusedItems[0].Organization)
	require.Equal(t, "NotGranted", result.RefusedItems[0].Reason)
	require.Equal(t, now, *result.RefusedItems[0].NextTryTime)
}

func TestParentConnectionFromDomainUsesEmptySlices(t *testing.T) {
	result := NewInstanceConverter().ParentConnectionFromDomain(&domain.ParentConnection{
		State: domain.ParentConnectionStateNotConfigured,
	})

	require.NotNil(t, result.Organizations)
	require.Empty(t, result.Organizations)
	require.NotNil(t, result.RefusedItems)
	require.Empty(t, result.RefusedItems)
}
