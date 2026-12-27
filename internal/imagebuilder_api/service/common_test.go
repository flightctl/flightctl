package service

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestNilOutManagedObjectMetaProperties(t *testing.T) {
	t.Run("When om is nil it should not panic", func(t *testing.T) {
		require.NotPanics(t, func() { NilOutManagedObjectMetaProperties(nil) })
	})

	t.Run("When om has UIDs it should clear them", func(t *testing.T) {
		om := &domain.ObjectMeta{Name: lo.ToPtr("build"), Uid: lo.ToPtr("uid"), OwnerUid: lo.ToPtr("owner-uid")}
		NilOutManagedObjectMetaProperties(om)
		require.Equal(t, &domain.ObjectMeta{Name: lo.ToPtr("build")}, om)
	})
}
