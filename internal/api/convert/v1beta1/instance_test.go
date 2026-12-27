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
			{Kind: "Device", Name: "edge-1", Organization: "org-a", InstanceID: "instance-2", Reason: "NotGranted", NextTryTime: &now},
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
	require.Equal(t, "instance-2", *result.RefusedItems[0].InstanceId)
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
