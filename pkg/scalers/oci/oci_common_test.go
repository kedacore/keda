package oci

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const testPrivateKey = `-----BEGIN PRIVATE KEY-----
MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7
-----END PRIVATE KEY-----`

// testMetadata embeds CredentialsMetadata the same way scaler metadata structs do
type testMetadata struct {
	CredentialsMetadata `keda:"optional"`

	TriggerIndex int
}

func TestCredentialsMetadataParsing(t *testing.T) {
	testCases := []struct {
		name            string
		triggerMetadata map[string]string
		authParams      map[string]string
		expected        CredentialsMetadata
	}{
		{
			name: "all credentials from authParams",
			authParams: map[string]string{
				"tenancyOcid":          "ocid1.tenancy.oc1..example",
				"userOcid":             "ocid1.user.oc1..example",
				"fingerprint":          "aa:bb:cc",
				"privateKey":           testPrivateKey,
				"privateKeyPassphrase": "passphrase",
			},
			expected: CredentialsMetadata{
				TenancyOCID:          "ocid1.tenancy.oc1..example",
				UserOCID:             "ocid1.user.oc1..example",
				Fingerprint:          "aa:bb:cc",
				PrivateKey:           testPrivateKey,
				PrivateKeyPassphrase: "passphrase",
			},
		},
		{
			name: "passphrase is optional",
			authParams: map[string]string{
				"tenancyOcid": "ocid1.tenancy.oc1..example",
				"userOcid":    "ocid1.user.oc1..example",
				"fingerprint": "aa:bb:cc",
				"privateKey":  testPrivateKey,
			},
			expected: CredentialsMetadata{
				TenancyOCID: "ocid1.tenancy.oc1..example",
				UserOCID:    "ocid1.user.oc1..example",
				Fingerprint: "aa:bb:cc",
				PrivateKey:  testPrivateKey,
			},
		},
		{
			name:     "no credentials",
			expected: CredentialsMetadata{},
		},
		{
			name: "credentials in trigger metadata are ignored",
			triggerMetadata: map[string]string{
				"tenancyOcid":          "ocid1.tenancy.oc1..example",
				"userOcid":             "ocid1.user.oc1..example",
				"fingerprint":          "aa:bb:cc",
				"privateKey":           testPrivateKey,
				"privateKeyPassphrase": "passphrase",
			},
			expected: CredentialsMetadata{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := &scalersconfig.ScalerConfig{
				TriggerMetadata: tc.triggerMetadata,
				AuthParams:      tc.authParams,
			}
			meta := testMetadata{}
			err := config.TypedConfig(&meta)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, meta.CredentialsMetadata)
		})
	}
}
