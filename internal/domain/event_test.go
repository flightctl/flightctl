package domain

import (
	"context"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestReferenceTo(t *testing.T) {
	t.Run("When the resource is stored it should have its name and UID", func(t *testing.T) {
		require.Equal(t, ObjectReference{Kind: DeviceKind, Name: "edge", Uid: lo.ToPtr("uid")},
			ReferenceTo(DeviceKind, &ObjectMeta{Name: lo.ToPtr("edge"), Uid: lo.ToPtr("uid")}))
	})
	t.Run("When the resource is not stored it should have no UID", func(t *testing.T) {
		require.Equal(t, ObjectReference{Kind: DeviceKind, Name: "edge"}, ReferenceTo(DeviceKind, &ObjectMeta{Name: lo.ToPtr("edge")}))
	})
}

func TestGetBaseEvent(t *testing.T) {
	t.Run("When an event is created it should involve the given object", func(t *testing.T) {
		object := ObjectReference{Kind: DeviceKind, Name: "edge", Uid: lo.ToPtr("uid")}
		require.Equal(t, object, GetBaseEvent(context.Background(), object, EventReasonResourceUpdated, "updated", nil).InvolvedObject)
	})
}
