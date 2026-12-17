package firmwarepolicy

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func validQualRecord() ApprovalRecordRaw {
	idx := uint8(0)
	rv := uint32(1)
	hw := uint64(0)
	v := 1
	return ApprovalRecordRaw{
		Version: &v, Profile: "prod", FmpRole: "edk2-fmp-pkcs7-v1",
		InstalledBuild: "36.4.4", BoardCompatible: []string{"board-a", "board-b"},
		Carrier: "carrier-x", SKU: "sku-1", VerifierIdentity: "verifier-id",
		AnchorFingerprints: []string{"aabbccddaabbccddaabbccddaabbccddaabbccddaabbccddaabbccddaabbccdd"},
		TargetMappings: []TargetMappingRaw{{
			TargetGUID: "guid-1", UpdateImageIndex: &idx,
			UpdateHardwareInstance: &hw, RawVersion: &rv, BSPVersion: "36.4.4",
		}},
	}
}

func validContext() ApprovalContext {
	return ApprovalContext{
		Profile: "prod", ExpectedRole: "edk2-fmp-pkcs7-v1",
		InstalledBuild: "36.4.4", BoardCompatible: []string{"board-a", "board-b"},
		Carrier: "carrier-x", SKU: "sku-1", VerifierIdentity: "verifier-id",
		AnchorFPs:       []string{"aabbccddaabbccddaabbccddaabbccddaabbccddaabbccddaabbccddaabbccdd"},
		SelectedTargets: []SelectedTarget{{TargetGUID: "guid-1", UpdateImageIndex: 0, UpdateHardwareInstance: ptrU64(0)}},
		PolicyGUIDs:     []string{"guid-1"},
	}
}

func ptrU64(v uint64) *uint64 { return &v }

func wrapQualification(t *testing.T, bootID string, record ApprovalRecordRaw) []byte {
	t.Helper()
	inner, err := json.Marshal(record)
	require.NoError(t, err)
	wrapper := struct {
		APIVersion    string          `json:"apiVersion"`
		BootID        string          `json:"bootID"`
		Qualification json.RawMessage `json:"qualification"`
	}{
		APIVersion:    QualificationAPIVersion,
		BootID:        bootID,
		Qualification: inner,
	}
	data, err := json.Marshal(wrapper)
	require.NoError(t, err)
	return data
}

func TestDecodeAndMatchQualification(t *testing.T) {
	ctx := validContext()

	t.Run("When record matches context it should succeed", func(t *testing.T) {
		data := wrapQualification(t, "test-boot", validQualRecord())
		rec, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.NoError(t, err)
		require.Equal(t, "prod", rec.Profile)
	})

	t.Run("When boot ID mismatches it should reject", func(t *testing.T) {
		data := wrapQualification(t, "wrong-boot", validQualRecord())
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
		require.Contains(t, err.Error(), "bootID")
	})

	t.Run("When profile mismatches it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.Profile = "other"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When fmpRole mismatches it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.FmpRole = "wrong-role"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When installedBuild mismatches it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.InstalledBuild = "99.0.0"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When boardCompatible differs it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.BoardCompatible = []string{"board-a", "board-c"}
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When carrier mismatches it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.Carrier = "wrong-carrier"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When SKU mismatches it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.SKU = "wrong-sku"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When verifierIdentity mismatches it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.VerifierIdentity = "wrong-verifier"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When anchor fingerprints mismatch it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.AnchorFingerprints = []string{"0000000000000000000000000000000000000000000000000000000000000000"}
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When target count differs it should reject", func(t *testing.T) {
		rec := validQualRecord()
		idx2 := uint8(1)
		rv2 := uint32(2)
		rec.TargetMappings = append(rec.TargetMappings, TargetMappingRaw{
			TargetGUID: "guid-2", UpdateImageIndex: &idx2, RawVersion: &rv2, BSPVersion: "36.4.4",
		})
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When target GUID differs at same count it should reject", func(t *testing.T) {
		rec := validQualRecord()
		rec.TargetMappings[0].TargetGUID = "guid-wrong"
		// Also need to add this GUID to the context's PolicyGUIDs for it not to fail on GUID check first.
		wrongCtx := validContext()
		wrongCtx.PolicyGUIDs = append(wrongCtx.PolicyGUIDs, "guid-wrong")
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, wrongCtx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When qualification targets have duplicates it should reject", func(t *testing.T) {
		rec := validQualRecord()
		// Add a duplicate target.
		rec.TargetMappings = append(rec.TargetMappings, rec.TargetMappings[0])
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate")
	})

	t.Run("When empty data is provided it should reject", func(t *testing.T) {
		_, err := DecodeAndMatchQualification(nil, ctx, "test-boot")
		require.Error(t, err)
	})

	t.Run("When apiVersion is wrong it should reject", func(t *testing.T) {
		data := wrapQualification(t, "test-boot", validQualRecord())
		// Patch the apiVersion.
		var patched map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &patched))
		patched["apiVersion"], _ = json.Marshal("wrong/v2")
		data, _ = json.Marshal(patched)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
		require.Contains(t, err.Error(), "apiVersion")
	})

	t.Run("When one record matches among valid nonmatches it should select the match", func(t *testing.T) {
		matching := validQualRecord()
		nonmatching := validQualRecord()
		nonmatching.Profile = "other-profile"
		// Use envelope format with both records.
		matchInner, _ := json.Marshal(matching)
		nonmatchInner, _ := json.Marshal(nonmatching)
		envelope := struct {
			Version    int               `json:"version"`
			Candidates []json.RawMessage `json:"candidates"`
		}{Version: 1, Candidates: []json.RawMessage{nonmatchInner, matchInner}}
		envelopeBytes, _ := json.Marshal(envelope)
		wrapper := struct {
			APIVersion    string          `json:"apiVersion"`
			BootID        string          `json:"bootID"`
			Qualification json.RawMessage `json:"qualification"`
		}{APIVersion: QualificationAPIVersion, BootID: "test-boot", Qualification: envelopeBytes}
		data, _ := json.Marshal(wrapper)
		rec, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.NoError(t, err)
		require.Equal(t, "prod", rec.Profile)
	})

	t.Run("When two distinct records both match context it should reject as ambiguous", func(t *testing.T) {
		rec1 := validQualRecord()
		rec2 := validQualRecord() // identical context, different object
		inner1, _ := json.Marshal(rec1)
		inner2, _ := json.Marshal(rec2)
		envelope := struct {
			Version    int               `json:"version"`
			Candidates []json.RawMessage `json:"candidates"`
		}{Version: 1, Candidates: []json.RawMessage{inner1, inner2}}
		envelopeBytes, _ := json.Marshal(envelope)
		wrapper := struct {
			APIVersion    string          `json:"apiVersion"`
			BootID        string          `json:"bootID"`
			Qualification json.RawMessage `json:"qualification"`
		}{APIVersion: QualificationAPIVersion, BootID: "test-boot", Qualification: envelopeBytes}
		data, _ := json.Marshal(wrapper)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
		require.Contains(t, err.Error(), "2 candidates")
	})

	t.Run("When two byte-identical records both match it should reject", func(t *testing.T) {
		rec := validQualRecord()
		inner, _ := json.Marshal(rec)
		envelope := struct {
			Version    int               `json:"version"`
			Candidates []json.RawMessage `json:"candidates"`
		}{Version: 1, Candidates: []json.RawMessage{inner, inner}}
		envelopeBytes, _ := json.Marshal(envelope)
		wrapper := struct {
			APIVersion    string          `json:"apiVersion"`
			BootID        string          `json:"bootID"`
			Qualification json.RawMessage `json:"qualification"`
		}{APIVersion: QualificationAPIVersion, BootID: "test-boot", Qualification: envelopeBytes}
		data, _ := json.Marshal(wrapper)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
		require.Contains(t, err.Error(), "2 candidates")
	})

	t.Run("When zero records match it should reject with specific mismatch", func(t *testing.T) {
		rec := validQualRecord()
		rec.Profile = "no-match"
		data := wrapQualification(t, "test-boot", rec)
		_, err := DecodeAndMatchQualification(data, ctx, "test-boot")
		require.Error(t, err)
	})
}
