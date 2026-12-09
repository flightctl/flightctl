package certificatesigningrequest

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/stretchr/testify/require"
)

func TestEnrollmentCredentialFilter(t *testing.T) {
	tests := []struct {
		name          string
		selector      string
		signerName    string
		wantRemaining bool
		wantSame      bool
		wantModify    bool
		wantErr       bool
	}{
		{
			name:       "When true is selected it should filter the configured signer",
			selector:   "enrollmentCredential=true",
			signerName: "flightctl.io/enrollment",
			wantModify: true,
		},
		{
			name:       "When false is selected it should exclude the configured signer",
			selector:   "enrollmentCredential=false",
			signerName: "flightctl.io/enrollment",
			wantModify: true,
		},
		{
			name:       "When not-equals true is selected it should exclude the configured signer",
			selector:   "enrollmentCredential!=true",
			signerName: "flightctl.io/enrollment",
			wantModify: true,
		},
		{
			name:       "When the configured signer is empty and true is selected it should match nothing",
			selector:   "enrollmentCredential=true",
			signerName: "",
			wantModify: true,
		},
		{
			name:       "When the configured signer is empty and false is selected it should not filter",
			selector:   "enrollmentCredential=false",
			signerName: "",
		},
		{
			name:          "When combined with another selector it should keep the other selector",
			selector:      "enrollmentCredential=true,metadata.name=csr",
			signerName:    "flightctl.io/enrollment",
			wantRemaining: true,
			wantModify:    true,
		},
		{
			name:          "When no enrollment credential selector exists it should leave the selector unchanged",
			selector:      "metadata.name=csr",
			signerName:    "flightctl.io/enrollment",
			wantRemaining: true,
			wantSame:      true,
		},
		{
			name:       "When the value is not boolean it should fail",
			selector:   "enrollmentCredential=maybe",
			signerName: "flightctl.io/enrollment",
			wantErr:    true,
		},
		{
			name:       "When the operator is unsupported it should fail",
			selector:   "enrollmentCredential in (true)",
			signerName: "flightctl.io/enrollment",
			wantErr:    true,
		},
		{
			name:       "When the selector is repeated it should fail",
			selector:   "enrollmentCredential=true,enrollmentCredential=false",
			signerName: "flightctl.io/enrollment",
			wantErr:    true,
		},
	}

	resolver, err := selector.SelectorFieldResolver(&model.CertificateSigningRequest{})
	require.NoError(t, err)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fieldSelector, err := selector.NewFieldSelector(test.selector)
			require.NoError(t, err)

			remaining, modify, err := enrollmentCredentialFilter(fieldSelector, test.signerName)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.wantModify, modify != nil)

			if !test.wantRemaining {
				require.Nil(t, remaining)
				return
			}
			require.NotNil(t, remaining)
			require.Equal(t, test.wantSame, fieldSelector == remaining)
			query, _, err := remaining.Parse(context.Background(), resolver)
			require.NoError(t, err)
			require.NotEmpty(t, query)
		})
	}
}
