package firmware

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func validExpectation() *AuthExpectation {
	hw := uint64(0)
	return &AuthExpectation{
		Version:         authExpectationVersion,
		Format:          "nvidia-orin-selection/v1",
		Rev2Digest:      "sha256:aabb",
		SelectionDigest: "sha256:ccdd",
		AttemptBinding:  "attempt-1",
		CallID:          "call-3",
		AuthInputDigest: "sha256:eeff",
		ExpectedDigests: map[string]ExpectedPayloadSet{
			"sha256:capsule1": {Payloads: []ExpectedPayload{
				{Component: "system", TargetGUID: "00000000-0000-4000-8000-000000000001",
					UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
			}},
		},
	}
}

func validOverlayBinding() ExpectedOverlayBinding {
	return ExpectedOverlayBinding{
		Name: "bpmp-dtb", Component: "system", CapsuleDigest: "sha256:capsule1",
		TargetGUID: "00000000-0000-4000-8000-000000000001", UpdateImageIndex: 1,
		PayloadRevision: 7, MemberPath: "overlay/bpmp.dtbo", Format: "nvidia-overlay-v1",
		ExpectedDigest: "sha256:1234",
	}
}

func TestValidateAuthExpectation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*AuthExpectation)
		wantErr string
	}{
		{name: "When all fields valid it should pass", mutate: func(e *AuthExpectation) {}},
		{name: "When nil it should fail", mutate: nil, wantErr: "nil"},
		{name: "When version wrong it should fail",
			mutate: func(e *AuthExpectation) { e.Version = 99 }, wantErr: "version"},
		{name: "When format empty it should fail",
			mutate: func(e *AuthExpectation) { e.Format = "" }, wantErr: "format"},
		{name: "When rev2 digest empty it should fail",
			mutate: func(e *AuthExpectation) { e.Rev2Digest = "" }, wantErr: "rev2"},
		{name: "When selection digest empty it should fail",
			mutate: func(e *AuthExpectation) { e.SelectionDigest = "" }, wantErr: "selection"},
		{name: "When attempt binding empty it should fail",
			mutate: func(e *AuthExpectation) { e.AttemptBinding = "" }, wantErr: "attempt"},
		{name: "When call ID empty it should fail",
			mutate: func(e *AuthExpectation) { e.CallID = "" }, wantErr: "call ID"},
		{name: "When auth input digest empty it should fail",
			mutate: func(e *AuthExpectation) { e.AuthInputDigest = "" }, wantErr: "auth input"},
		{name: "When no expected digests it should fail",
			mutate: func(e *AuthExpectation) { e.ExpectedDigests = nil }, wantErr: "no expected"},
		{name: "When empty digest key it should fail",
			mutate: func(e *AuthExpectation) {
				e.ExpectedDigests[""] = ExpectedPayloadSet{Payloads: []ExpectedPayload{{Component: "x", TargetGUID: "g", BSPVersion: "v"}}}
			},
			wantErr: "empty digest key"},
		{name: "When payload has no component it should fail",
			mutate: func(e *AuthExpectation) {
				e.ExpectedDigests["sha256:capsule1"] = ExpectedPayloadSet{Payloads: []ExpectedPayload{{TargetGUID: "g", BSPVersion: "v"}}}
			}, wantErr: "component"},
		{name: "When payload has no target GUID it should fail",
			mutate: func(e *AuthExpectation) {
				e.ExpectedDigests["sha256:capsule1"] = ExpectedPayloadSet{Payloads: []ExpectedPayload{{Component: "c", BSPVersion: "v"}}}
			}, wantErr: "target GUID"},
		{name: "When payload has no BSP version it should fail",
			mutate: func(e *AuthExpectation) {
				e.ExpectedDigests["sha256:capsule1"] = ExpectedPayloadSet{Payloads: []ExpectedPayload{{Component: "c", TargetGUID: "g"}}}
			}, wantErr: "BSP version"},
		{name: "When a payload identity is duplicated it should fail",
			mutate: func(e *AuthExpectation) {
				e.ExpectedDigests["sha256:capsule1"] = ExpectedPayloadSet{Payloads: []ExpectedPayload{
					{Component: "c", TargetGUID: "g", BSPVersion: "v"},
					{Component: "c", TargetGUID: "g", BSPVersion: "v"},
				}}
			}, wantErr: "duplicate payload identity"},
		{name: "When overlay binding is complete it should pass",
			mutate: func(e *AuthExpectation) {
				e.ExpectedOverlays = []ExpectedOverlayBinding{validOverlayBinding()}
			}},
		{name: "When overlay binding is incomplete it should fail",
			mutate: func(e *AuthExpectation) {
				ov := validOverlayBinding()
				ov.MemberPath = ""
				e.ExpectedOverlays = []ExpectedOverlayBinding{ov}
			}, wantErr: "incomplete binding"},
		{name: "When overlay name is duplicated it should fail",
			mutate: func(e *AuthExpectation) {
				e.ExpectedOverlays = []ExpectedOverlayBinding{validOverlayBinding(), validOverlayBinding()}
			}, wantErr: "duplicate overlay"},
		{name: "When overlay references an unselected capsule it should fail",
			mutate: func(e *AuthExpectation) {
				ov := validOverlayBinding()
				ov.CapsuleDigest = "sha256:unselected"
				e.ExpectedOverlays = []ExpectedOverlayBinding{ov}
			}, wantErr: "unselected capsule"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var exp *AuthExpectation
			if tt.mutate != nil {
				exp = validExpectation()
				tt.mutate(exp)
			}
			err := ValidateAuthExpectation(exp)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMarshalAuthExpectation(t *testing.T) {
	t.Run("When valid it should marshal with deterministic digest", func(t *testing.T) {
		exp := validExpectation()
		data, digest, err := MarshalAuthExpectation(exp)
		require.NoError(t, err)
		require.NotEmpty(t, data)
		require.NotEmpty(t, digest)

		// Same input produces same digest.
		_, digest2, err := MarshalAuthExpectation(exp)
		require.NoError(t, err)
		require.Equal(t, digest, digest2)
	})

	t.Run("When invalid it should return error", func(t *testing.T) {
		exp := validExpectation()
		exp.Version = 0
		_, _, err := MarshalAuthExpectation(exp)
		require.Error(t, err)
	})
}

func TestValidateAuthReceipt(t *testing.T) {
	exp := validExpectation()
	hw := uint64(0)
	goodReceipt := &AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{
		"sha256:capsule1": {Payloads: []ReceiptPayload{
			{Component: "system", TargetGUID: "00000000-0000-4000-8000-000000000001",
				UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
		}},
	}}

	t.Run("When receipt matches expectation it should pass", func(t *testing.T) {
		require.NoError(t, ValidateAuthReceipt(goodReceipt, exp))
	})
	t.Run("When nil expectation it should fail", func(t *testing.T) {
		require.Error(t, ValidateAuthReceipt(goodReceipt, nil))
	})
	t.Run("When nil receipt it should fail", func(t *testing.T) {
		require.Error(t, ValidateAuthReceipt(nil, exp))
	})
	t.Run("When digest count differs it should fail", func(t *testing.T) {
		require.Error(t, ValidateAuthReceipt(&AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{}}, exp))
	})
	t.Run("When digest key missing it should fail", func(t *testing.T) {
		wrong := &AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{
			"sha256:other": {Payloads: []ReceiptPayload{{Component: "system", TargetGUID: "00000000-0000-4000-8000-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"}}},
		}}
		require.Error(t, ValidateAuthReceipt(wrong, exp))
	})
	t.Run("When payload tuple differs it should fail", func(t *testing.T) {
		wrong := &AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{
			"sha256:capsule1": {Payloads: []ReceiptPayload{
				{Component: "system", TargetGUID: "guid-wrong", UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
			}},
		}}
		require.Error(t, ValidateAuthReceipt(wrong, exp))
	})
	t.Run("When receipt duplicates one payload and omits another it should fail", func(t *testing.T) {
		exp := validExpectation()
		exp.ExpectedDigests["sha256:capsule1"] = ExpectedPayloadSet{Payloads: []ExpectedPayload{
			{Component: "system", TargetGUID: "guid-a", UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
			{Component: "system", TargetGUID: "guid-b", UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
		}}
		dup := &AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{
			"sha256:capsule1": {Payloads: []ReceiptPayload{
				{Component: "system", TargetGUID: "guid-a", UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
				{Component: "system", TargetGUID: "guid-a", UpdateImageIndex: 1, UpdateHardwareInstance: &hw, BSPVersion: "36.4.4"},
			}},
		}}
		require.Error(t, ValidateAuthReceipt(dup, exp))
	})
}
