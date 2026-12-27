package model

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestEventInvolvedObject(t *testing.T) {
	uid := uuid.New()
	tests := []struct {
		name    string
		uid     *string
		want    *uuid.UUID
		wantErr bool
	}{
		{name: "When the object has a UID it should keep it", uid: lo.ToPtr(uid.String()), want: &uid},
		{name: "When the object has no UID it should store none"},
		{name: "When the UID is invalid it should fail", uid: lo.ToPtr("edge"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			object := domain.ObjectReference{Kind: domain.DeviceKind, Name: "edge", Uid: tt.uid}
			event, err := NewEventFromApiResource(&domain.Event{Metadata: domain.ObjectMeta{Name: lo.ToPtr("event")}, InvolvedObject: object})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, event.InvolvedObjectUID)
			read, err := event.ToApiResource()
			require.NoError(t, err)
			require.Equal(t, object, read.InvolvedObject)
		})
	}
}
