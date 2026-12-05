package oci

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/stretchr/testify/assert"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

// testInvalidPrivateKeyBody is not a valid key. The PEM block is built at runtime so that
// no private key marker is committed to the repository.
const testInvalidPrivateKeyBody = "not-a-valid-private-key"

// TypedConfig trims surrounding whitespace, so the trailing newline is dropped here as well.
var testPrivateKey = strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte(testInvalidPrivateKeyBody)})))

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

func generateTestPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestGetConfigurationProvider(t *testing.T) {
	validKey := generateTestPrivateKey(t)
	validCreds := CredentialsMetadata{
		TenancyOCID: "ocid1.tenancy.oc1..example",
		UserOCID:    "ocid1.user.oc1..example",
		Fingerprint: "aa:bb:cc",
		PrivateKey:  validKey,
	}

	testCases := []struct {
		name        string
		region      string
		podIdentity kedav1alpha1.AuthPodIdentity
		creds       CredentialsMetadata
		errContains string
	}{
		{
			name:   "valid API key credentials",
			region: "us-ashburn-1",
			creds:  validCreds,
		},
		{
			name:        "valid API key credentials with pod identity none",
			region:      "us-ashburn-1",
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
			creds:       validCreds,
		},
		{
			name:        "unsupported pod identity provider",
			region:      "us-ashburn-1",
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAws},
			creds:       validCreds,
			errContains: "not supported",
		},
		{
			name:        "missing region",
			creds:       validCreds,
			errContains: "region is required",
		},
		{
			name:        "missing all credentials",
			region:      "us-ashburn-1",
			errContains: "tenancyOcid, userOcid, fingerprint, privateKey",
		},
		{
			name:   "missing private key",
			region: "us-ashburn-1",
			creds: CredentialsMetadata{
				TenancyOCID: "ocid1.tenancy.oc1..example",
				UserOCID:    "ocid1.user.oc1..example",
				Fingerprint: "aa:bb:cc",
			},
			errContains: "privateKey",
		},
		{
			name:   "invalid private key",
			region: "us-ashburn-1",
			creds: CredentialsMetadata{
				TenancyOCID: "ocid1.tenancy.oc1..example",
				UserOCID:    "ocid1.user.oc1..example",
				Fingerprint: "aa:bb:cc",
				PrivateKey:  testPrivateKey,
			},
			errContains: "invalid OCI API key credentials",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := GetConfigurationProvider(tc.region, tc.podIdentity, tc.creds)
			if tc.errContains != "" {
				assert.ErrorContains(t, err, tc.errContains)
				assert.Nil(t, provider)
				return
			}
			assert.NoError(t, err)

			region, err := provider.Region()
			assert.NoError(t, err)
			assert.Equal(t, tc.region, region)
			keyID, err := provider.KeyID()
			assert.NoError(t, err)
			assert.Equal(t, "ocid1.tenancy.oc1..example/ocid1.user.oc1..example/aa:bb:cc", keyID)
		})
	}
}

func TestGetConfigurationProviderErrorDoesNotLeakPrivateKey(t *testing.T) {
	creds := CredentialsMetadata{
		TenancyOCID: "ocid1.tenancy.oc1..example",
		UserOCID:    "ocid1.user.oc1..example",
		Fingerprint: "aa:bb:cc",
		PrivateKey:  testPrivateKey,
	}
	_, err := GetConfigurationProvider("us-ashburn-1", kedav1alpha1.AuthPodIdentity{}, creds)
	assert.Error(t, err)
	assert.NotContains(t, err.Error(), testPrivateKey)
	assert.NotContains(t, err.Error(), base64.StdEncoding.EncodeToString([]byte(testInvalidPrivateKeyBody)))
}

func TestConfigureClient(t *testing.T) {
	httpClient := &http.Client{}
	client := common.BaseClient{}

	ConfigureClient(&client, httpClient)

	assert.Same(t, httpClient, client.HTTPClient)
	if assert.NotNil(t, client.Configuration.RetryPolicy) {
		assert.Equal(t, uint(1), client.Configuration.RetryPolicy.MaximumNumberAttempts)
	}
}
