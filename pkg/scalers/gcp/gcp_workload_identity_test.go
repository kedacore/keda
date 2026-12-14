/*
Copyright 2026 The KEDA Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const (
	testWorkloadIdentityAudience = "//iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/tenant-pool/providers/cluster"
	testGKEIdentityNamespace     = "identitynamespace:tenant-project.svc.id.goog:https://container.googleapis.com/v1/projects/tenant-project/locations/us-central1/clusters/prod-cluster"
)

type workloadIdentityRoundTripper func(*http.Request) (*http.Response, error)

func (r workloadIdentityRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return r(request)
}

func workloadIdentityResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestWorkloadIdentityAudiences(t *testing.T) {
	for _, tc := range []struct {
		audience          string
		wantTokenAudience string
		wantSTSAudience   string
	}{
		{audience: testWorkloadIdentityAudience, wantTokenAudience: testWorkloadIdentityAudience, wantSTSAudience: testWorkloadIdentityAudience},
		{audience: "https:" + testWorkloadIdentityAudience, wantTokenAudience: "https:" + testWorkloadIdentityAudience, wantSTSAudience: testWorkloadIdentityAudience},
		{audience: testGKEIdentityNamespace, wantTokenAudience: "tenant-project.svc.id.goog", wantSTSAudience: testGKEIdentityNamespace},
	} {
		t.Run(tc.audience, func(t *testing.T) {
			tokenAudience, stsAudience, err := WorkloadIdentityAudiences(tc.audience)
			require.NoError(t, err)
			assert.Equal(t, tc.wantTokenAudience, tokenAudience)
			assert.Equal(t, tc.wantSTSAudience, stsAudience)
		})
	}
	for _, audience := range []string{
		"", "https://kubernetes.default.svc", "http:" + testWorkloadIdentityAudience, testWorkloadIdentityAudience + "/",
		strings.Replace(testWorkloadIdentityAudience, "iam.googleapis.com", "iam.googleapis.com.evil.example", 1),
		// The bare GKE pool name lacks the cluster issuer that STS requires.
		"tenant-project.svc.id.goog",
		strings.Replace(testGKEIdentityNamespace, "container.googleapis.com", "container.googleapis.com.evil.example", 1),
	} {
		t.Run("invalid "+audience, func(t *testing.T) {
			_, _, err := WorkloadIdentityAudiences(audience)
			require.Error(t, err)
		})
	}
}

func TestGCPWorkloadIdentityRefresh(t *testing.T) {
	mints, exchanges := 0, 0
	provider := &scalersconfig.ServiceAccountTokenProvider{
		Audience: "https:" + testWorkloadIdentityAudience,
		GetToken: func(context.Context) (string, error) {
			mints++
			return fmt.Sprintf("tenant-assertion-%d", mints), nil
		},
	}
	client := &http.Client{Transport: workloadIdentityRoundTripper(func(req *http.Request) (*http.Response, error) {
		exchanges++
		assert.Equal(t, "https://sts.googleapis.com/v1/token", req.URL.String())
		require.NoError(t, req.ParseForm())
		assert.Equal(t, testWorkloadIdentityAudience, req.Form.Get("audience"))
		assert.Equal(t, GcpScopeMonitoringRead, req.Form.Get("scope"))
		assert.Equal(t, fmt.Sprintf("tenant-assertion-%d", exchanges), req.Form.Get("subject_token"))
		return workloadIdentityResponse(http.StatusOK, fmt.Sprintf(`{"access_token":"access-%d","token_type":"Bearer","expires_in":3600}`, exchanges)), nil
	})}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), oauth2.HTTPClient, client))
	defer cancel()
	auth := &AuthorizationMetadata{ServiceAccountTokenProvider: provider}
	ts, err := auth.TokenSource(ctx, GcpScopeMonitoringRead)
	require.NoError(t, err)
	cancel() // Cached credentials must outlive the request that built the scaler.

	first, err := ts.Token()
	require.NoError(t, err)
	assert.Equal(t, "access-1", first.AccessToken)
	cached, err := ts.Token()
	require.NoError(t, err)
	assert.Equal(t, first.AccessToken, cached.AccessToken)
	assert.Equal(t, 1, mints)
	assert.Equal(t, 1, exchanges)

	first.Expiry = time.Now().Add(-time.Second)
	second, err := ts.Token()
	require.NoError(t, err)
	assert.Equal(t, "access-2", second.AccessToken)
	assert.Equal(t, 2, mints)
	assert.Equal(t, 2, exchanges)
}

func TestGCPWorkloadIdentityImpersonation(t *testing.T) {
	const identity = "metrics-reader@tenant-project.iam.gserviceaccount.com"
	auth := &AuthorizationMetadata{
		IdentityID: identity,
		ServiceAccountTokenProvider: &scalersconfig.ServiceAccountTokenProvider{
			Audience: testWorkloadIdentityAudience,
			GetToken: func(context.Context) (string, error) { return "tenant-assertion", nil },
		},
	}
	requests := 0
	client := &http.Client{Transport: workloadIdentityRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			assert.Equal(t, "https://sts.googleapis.com/v1/token", req.URL.String())
			require.NoError(t, req.ParseForm())
			assert.Equal(t, "https://www.googleapis.com/auth/cloud-platform", req.Form.Get("scope"))
			return workloadIdentityResponse(http.StatusOK, `{"access_token":"federated","token_type":"Bearer","expires_in":3600}`), nil
		}
		assert.Equal(t, "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/"+identity+":generateAccessToken", req.URL.String())
		assert.Equal(t, "Bearer federated", req.Header.Get("Authorization"))
		var body struct {
			Scope []string `json:"scope"`
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
		assert.Equal(t, []string{GcpScopeMonitoringRead}, body.Scope)
		return workloadIdentityResponse(http.StatusOK, fmt.Sprintf(`{"accessToken":"impersonated","expireTime":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))), nil
	})}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, client)
	ts, err := auth.TokenSource(ctx, GcpScopeMonitoringRead)
	require.NoError(t, err)
	token, err := ts.Token()
	require.NoError(t, err)
	assert.Equal(t, "impersonated", token.AccessToken)
	assert.Equal(t, 2, requests)
}

func TestGCPWorkloadIdentityRejectsRedirects(t *testing.T) {
	requests := 0
	client := &http.Client{Transport: workloadIdentityRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		assert.Equal(t, "sts.googleapis.com", req.URL.Host, "the assertion must not be sent to a redirect target")
		response := workloadIdentityResponse(http.StatusTemporaryRedirect, `{}`)
		response.Header.Set("Location", "https://untrusted.example/token")
		return response, nil
	})}
	auth := &AuthorizationMetadata{ServiceAccountTokenProvider: &scalersconfig.ServiceAccountTokenProvider{
		Audience: testWorkloadIdentityAudience,
		GetToken: func(context.Context) (string, error) { return "assertion", nil },
	}}
	ts, err := auth.TokenSource(context.WithValue(t.Context(), oauth2.HTTPClient, client), GcpScopeMonitoringRead)
	require.NoError(t, err)
	_, err = ts.Token()
	require.Error(t, err)
	assert.Equal(t, 1, requests)
}

func TestGetGCPAuthorizationServiceAccount(t *testing.T) {
	config := &scalersconfig.ScalerConfig{
		PodIdentity: kedav1alpha1.AuthPodIdentity{
			Provider:           kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount,
			ServiceAccountName: new("reader"),
			IdentityID:         new("reader@tenant-project.iam.gserviceaccount.com"),
		},
		ServiceAccountTokenProvider: &scalersconfig.ServiceAccountTokenProvider{
			Audience: testWorkloadIdentityAudience,
			GetToken: func(context.Context) (string, error) { return "assertion", nil },
		},
	}
	auth, err := GetGCPAuthorization(config)
	require.NoError(t, err)
	assert.False(t, auth.PodIdentityProviderEnabled, "workload service account must not set the operator ADC pod identity flag")
	assert.Same(t, config.ServiceAccountTokenProvider, auth.ServiceAccountTokenProvider)
	assert.Equal(t, config.PodIdentity.GetIdentityID(), auth.IdentityID)

	config.ServiceAccountTokenProvider = nil
	_, err = GetGCPAuthorization(config)
	require.ErrorContains(t, err, "requires a resolved service account token provider")
}
