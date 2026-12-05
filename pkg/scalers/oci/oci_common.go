package oci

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
