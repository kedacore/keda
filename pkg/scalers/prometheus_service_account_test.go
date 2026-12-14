package scalers

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

func TestPrometheusWorkloadServiceAccountEndpointPolicy(t *testing.T) {
	const gmpServerAddress = "https://monitoring.googleapis.com/v1/projects/tenant-project/location/global/prometheus"
	for _, tc := range []struct {
		name          string
		serverAddress string
		unsafeSsl     bool
		wantError     bool
	}{
		{name: "managed prometheus", serverAddress: gmpServerAddress},
		{name: "explicit default port", serverAddress: "https://monitoring.googleapis.com:443/v1"},
		{name: "self-hosted server", serverAddress: "https://metrics.example.com", wantError: true},
		{name: "plaintext", serverAddress: "http://monitoring.googleapis.com/v1", wantError: true},
		{name: "lookalike host", serverAddress: "https://monitoring.googleapis.com.evil.example/v1", wantError: true},
		{name: "non-default port", serverAddress: "https://monitoring.googleapis.com:8443/v1", wantError: true},
		{name: "unsafe TLS", serverAddress: gmpServerAddress, unsafeSsl: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata := map[string]string{"serverAddress": tc.serverAddress, "query": "up", "threshold": "1"}
			if tc.unsafeSsl {
				metadata["unsafeSsl"] = "true"
			}
			scaler, err := NewPrometheusScaler(&scalersconfig.ScalerConfig{
				PodIdentity: kedav1alpha1.AuthPodIdentity{
					Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount, ServiceAccountName: new("reader"),
				},
				ServiceAccountTokenProvider: &scalersconfig.ServiceAccountTokenProvider{
					Audience: "//iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/kubernetes/providers/cluster",
					GetToken: func(context.Context) (string, error) { return "", errors.New("unavailable in this test") },
				},
				TriggerMetadata:   metadata,
				GlobalHTTPTimeout: time.Second,
			})
			if tc.wantError {
				require.ErrorContains(t, err, "requires serverAddress to use https://monitoring.googleapis.com")
				return
			}
			require.NoError(t, err)
			checkRedirect := scaler.(*prometheusScaler).httpClient.CheckRedirect
			require.NotNil(t, checkRedirect)
			require.ErrorIs(t, checkRedirect(nil, nil), http.ErrUseLastResponse, "redirects must not carry the access token")
			require.NoError(t, scaler.Close(t.Context()))
		})
	}
}

func TestPrometheusWorkloadServiceAccountIgnoresOtherCloudTransports(t *testing.T) {
	// identityOwner: operator and awsRegion would otherwise install an AWS SigV4
	// transport signed with the operator's credentials over the Google transport.
	scaler, err := NewPrometheusScaler(&scalersconfig.ScalerConfig{
		PodIdentity: kedav1alpha1.AuthPodIdentity{
			Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount, ServiceAccountName: new("reader"),
		},
		ServiceAccountTokenProvider: &scalersconfig.ServiceAccountTokenProvider{
			Audience: "//iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/kubernetes/providers/cluster",
			GetToken: func(context.Context) (string, error) { return "", errors.New("unavailable in this test") },
		},
		TriggerMetadata: map[string]string{
			"serverAddress": "https://monitoring.googleapis.com/v1/projects/tenant-project/location/global/prometheus",
			"query":         "up",
			"threshold":     "1",
			"awsRegion":     "us-east-1",
			"identityOwner": "operator",
		},
		GlobalHTTPTimeout: time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, scaler.Close(t.Context())) })
	require.IsType(t, &oauth2.Transport{}, scaler.(*prometheusScaler).httpClient.Transport)
}
