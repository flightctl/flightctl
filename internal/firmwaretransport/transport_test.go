package firmwaretransport_test

import (
	"testing"

	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/stretchr/testify/require"
)

func TestSourceIdentity(t *testing.T) {
	newBinding := func() firmwaretransport.Binding {
		return firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{
			{Repository: "payload", URL: "https://repository.example/approved", Auth: &firmwaretransport.Auth{Token: "first-token"}},
			{Repository: "sidecar", URL: "https://signatures.example/"},
		}}
	}
	want, err := firmwaretransport.IdentityDigest(newBinding())
	require.NoError(t, err)
	for _, test := range []struct {
		name string
		edit func(*firmwaretransport.Binding)
		same bool
	}{
		{"When credentials rotate it should preserve the source identity", func(b *firmwaretransport.Binding) { b.Sources[0].Auth.Token = "rotated-token" }, true},
		{"When equivalent URLs and source order change it should preserve the source identity", func(b *firmwaretransport.Binding) {
			b.Sources[0].URL = "https://Repository.Example:443/approved/"
			b.Sources[0], b.Sources[1] = b.Sources[1], b.Sources[0]
		}, true},
		{"When the base path changes it should change the source identity", func(b *firmwaretransport.Binding) { b.Sources[0].URL += "-new" }, false},
		{"When the port changes it should change the source identity", func(b *firmwaretransport.Binding) { b.Sources[0].URL = "https://repository.example:8443/approved" }, false},
		{"When the auth mechanism changes it should change the source identity", func(b *firmwaretransport.Binding) { b.Sources[0].Auth = nil }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			binding := newBinding()
			test.edit(&binding)
			got, err := firmwaretransport.IdentityDigest(binding)
			require.NoError(t, err)
			require.Equal(t, test.same, got == want)
		})
	}
}

func TestCanonicalBindingRejectsInsecureSources(t *testing.T) {
	for _, url := range []string{
		"http://repository.example/approved", "https://reader:canary@repository.example/approved",
		"https://repository.example/approved?token=canary", "https://repository.example/approved#canary",
		"https://repository.example/approved/../another", "https://repository.example/approved/%2e%2e/another",
		"https://repository.example/approved%2fanother", "https://repository.example/approved//another",
		"https://repository.example:99999/approved",
	} {
		binding := firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{
			{Repository: "payload", URL: url},
		}}
		_, err := firmwaretransport.Canonicalize(binding)
		require.Error(t, err, "expected URL policy violation for %q", url)
		require.NotContains(t, err.Error(), "canary")
	}
}

func TestDecodeBindingIsClosed(t *testing.T) {
	for _, raw := range []string{
		`{"apiVersion":"firmware-transport/v1","sources":[{"repository":"r","url":"https://example.test","unknown":true}]}`,
		`{"apiVersion":"firmware-transport/v1","sources":[{"repository":"r","repository":"s","url":"https://example.test"}]}`,
		`{"apiVersion":"firmware-transport/v1","sources":[{"repository":"r","url":"https://example.test"},{"repository":"r","url":"https://example.test"}]}`,
	} {
		_, err := firmwaretransport.Decode([]byte(raw))
		require.Error(t, err)
	}
}
