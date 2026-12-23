package oci

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/oracle/oci-go-sdk/v65/common"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
)

// CredentialsMetadata holds the typed-config fields for OCI API key authentication.
// The values are read from authParams only (i.e. from a TriggerAuthentication),
// credentials must never be provided via trigger metadata.
type CredentialsMetadata struct {
	TenancyOCID          string `keda:"name=tenancyOcid,          order=authParams, optional"`
	UserOCID             string `keda:"name=userOcid,             order=authParams, optional"`
	Fingerprint          string `keda:"name=fingerprint,          order=authParams, optional"`
	PrivateKey           string `keda:"name=privateKey,           order=authParams, optional"`
	PrivateKeyPassphrase string `keda:"name=privateKeyPassphrase, order=authParams, optional"`
}

// GetConfigurationProvider returns an OCI configuration provider for the given region.
// Only API key authentication (credentials from a TriggerAuthentication) is supported for now.
func GetConfigurationProvider(region string, podIdentity kedav1alpha1.AuthPodIdentity, creds CredentialsMetadata) (common.ConfigurationProvider, error) {
	if podIdentity.Provider != "" && podIdentity.Provider != kedav1alpha1.PodIdentityProviderNone {
		return nil, fmt.Errorf("pod identity provider %q is not supported for OCI", podIdentity.Provider)
	}

	if region == "" {
		return nil, errors.New("region is required")
	}

	var missing []string
	if creds.TenancyOCID == "" {
		missing = append(missing, "tenancyOcid")
	}
	if creds.UserOCID == "" {
		missing = append(missing, "userOcid")
	}
	if creds.Fingerprint == "" {
		missing = append(missing, "fingerprint")
	}
	if creds.PrivateKey == "" {
		missing = append(missing, "privateKey")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing OCI API key credentials in authParams: %s", strings.Join(missing, ", "))
	}

	var passphrase *string
	if creds.PrivateKeyPassphrase != "" {
		passphrase = common.String(creds.PrivateKeyPassphrase)
	}

	provider := common.NewRawConfigurationProvider(creds.TenancyOCID, creds.UserOCID, region, creds.Fingerprint, creds.PrivateKey, passphrase)

	// Validate early (e.g. parse the private key) so that misconfiguration is reported when the scaler is created
	if ok, err := common.IsConfigurationProviderValid(provider); !ok {
		return nil, fmt.Errorf("invalid OCI API key credentials: %w", err)
	}

	return provider, nil
}

// ConfigureClient applies KEDA defaults to an OCI SDK client: it uses the given HTTP client
// (so KEDA's global HTTP timeout applies) and disables the SDK retries, as the default
// policy can block for minutes while KEDA polls the scaler periodically anyway.
func ConfigureClient(client *common.BaseClient, httpClient *http.Client) {
	client.HTTPClient = httpClient
	noRetry := common.NoRetryPolicy()
	client.Configuration.RetryPolicy = &noRetry
}
