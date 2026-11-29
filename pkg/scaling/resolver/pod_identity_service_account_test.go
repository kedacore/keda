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

package resolver

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
)

const (
	testGCPAudience      = "https://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/kubernetes/providers/cluster"
	testGKEAudience      = "identitynamespace:tenant-project.svc.id.goog:https://container.googleapis.com/v1/projects/tenant-project/locations/us-central1/clusters/prod"
	testGKETokenAudience = "tenant-project.svc.id.goog"
)

var testSelectedReader = kedav1alpha1.AuthPodIdentity{
	Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount, ServiceAccountName: new("reader"),
}

func newTestTokenClient(t *testing.T, token *string, tokenErr *error, wantAudience string) *kubernetesfake.Clientset {
	t.Helper()
	tokenClient := kubernetesfake.NewClientset()
	tokenClient.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		request := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenRequest)
		assert.Equal(t, "token", action.GetSubresource())
		assert.Equal(t, []string{wantAudience}, request.Spec.Audiences)
		assert.Equal(t, cloudWorkloadIdentityTokenExpirySeconds, *request.Spec.ExpirationSeconds)
		var err error
		if tokenErr != nil {
			err = *tokenErr
		}
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: *token}}, err
	})
	return tokenClient
}

func TestCloudWorkloadIdentityAudienceConfiguration(t *testing.T) {
	for _, value := range []string{
		`[{"namespace":"tenant","serviceAccountName":"reader","audience":"` + testGCPAudience + `"}]`,
		"- namespace: tenant\n  serviceAccountName: reader\n  audience: " + testGKEAudience + "\n",
	} {
		cfg := Config{}
		require.NoError(t, cfg.LoadCloudWorkloadIdentityAudiences(value))
		require.NoError(t, cfg.Validate())
		assert.Empty(t, cfg.serviceAccountTokenAllowedAudiences(), "cloud audiences must not widen Vault file-token audiences")
	}
	for _, value := range []string{
		"null", "[]\n---\n[]",
		`[{"namespace":"tenant","audience":"` + testGCPAudience + `"}]`,
		`[{"namespace":"tenant","serviceAccountName":"reader","audience":"https://kubernetes.default.svc"}]`,
		`[{"namespace":"*","serviceAccountName":"reader","audience":"` + testGCPAudience + `"}]`,
		`[{"namespace":"tenant","serviceAccountName":"reader","audience":"` + testGCPAudience + `"},{"namespace":"tenant","serviceAccountName":"reader","audience":"` + testGKEAudience + `"}]`,
	} {
		t.Run(value, func(t *testing.T) {
			cfg := Config{}
			assert.Error(t, cfg.LoadCloudWorkloadIdentityAudiences(value))
		})
	}
	assert.Error(t, (&Config{
		ServiceAccountTokenMode:        "legacy",
		CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGCPAudience}},
	}).Validate())
}

func TestCloudWorkloadIdentityAudiencesIsolatedFromBSAT(t *testing.T) {
	previous := globalConfig
	t.Cleanup(func() { SetConfig(&previous) })
	tokenClient := kubernetesfake.NewClientset()
	acs := &authentication.AuthClientSet{CoreV1Interface: tokenClient.CoreV1()}

	// Cloud workload identity approvals must not authorize generic BSAT minting.
	SetConfig(&Config{CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{
		{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGCPAudience},
	}})
	_, err := GenerateBoundServiceAccountToken(t.Context(), "reader", "tenant", acs)
	require.ErrorContains(t, err, "no configured token audience")
	assert.Empty(t, tokenClient.Actions())

	// Conversely, KEDA_SERVICE_ACCOUNT_TOKEN_AUDIENCES must not authorize cloud workload identity.
	SetConfig(&Config{ServiceAccountTokenAudiences: []ServiceAccountTokenAudience{
		{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGCPAudience},
	}})
	_, err = ResolveServiceAccountTokenProvider(testSelectedReader, "tenant", acs)
	require.ErrorContains(t, err, CloudWorkloadIdentityAudiencesEnvVar)
}

func TestPodIdentityServiceAccountApproval(t *testing.T) {
	previous := globalConfig
	t.Cleanup(func() { SetConfig(&previous) })
	SetConfig(&Config{CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{
		{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGCPAudience},
	}})
	for _, tt := range []struct {
		namespace string
		wantError string
	}{
		{namespace: "tenant"},
		{namespace: "other", wantError: "no configured cloud workload identity token audience"},
	} {
		t.Run(tt.namespace, func(t *testing.T) {
			tokenClient := kubernetesfake.NewClientset()
			provider, err := ResolveServiceAccountTokenProvider(testSelectedReader, tt.namespace,
				&authentication.AuthClientSet{CoreV1Interface: tokenClient.CoreV1()})
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				assert.Nil(t, provider)
			} else {
				require.NoError(t, err)
				assert.Equal(t, testGCPAudience, provider.Audience)
			}
			assert.Empty(t, tokenClient.Actions(), "resolution must not mint an assertion")
		})
	}
}

func TestPodIdentityServiceAccountGetToken(t *testing.T) {
	previous := globalConfig
	t.Cleanup(func() { SetConfig(&previous) })
	t.Run("workload identity pool", func(t *testing.T) {
		SetConfig(&Config{CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{
			{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGCPAudience},
		}})
		token := testServiceAccountJWT(t, testGCPAudience)
		var tokenErr error
		tokenClient := newTestTokenClient(t, &token, &tokenErr, testGCPAudience)
		provider, err := ResolveServiceAccountTokenProvider(testSelectedReader, "tenant",
			&authentication.AuthClientSet{CoreV1Interface: tokenClient.CoreV1()})
		require.NoError(t, err)

		got, err := provider.GetToken(t.Context())
		require.NoError(t, err)
		assert.Equal(t, token, got)

		tokenErr = errors.New("token creation forbidden")
		_, err = provider.GetToken(t.Context())
		require.ErrorIs(t, err, tokenErr)

		tokenErr = nil
		token = testServiceAccountJWT(t, testGCPAudience, "https://kubernetes.default.svc")
		_, err = provider.GetToken(t.Context())
		require.Error(t, err, "tokens valid for other audiences must not reach Google STS")
	})

	t.Run("GKE identity namespace", func(t *testing.T) {
		SetConfig(&Config{CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{
			{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGKEAudience},
		}})
		// GKE assertions use the workload pool as audience, like the GKE metadata server.
		token := testServiceAccountJWT(t, testGKETokenAudience)
		tokenClient := newTestTokenClient(t, &token, nil, testGKETokenAudience)
		provider, err := ResolveServiceAccountTokenProvider(testSelectedReader, "tenant",
			&authentication.AuthClientSet{CoreV1Interface: tokenClient.CoreV1()})
		require.NoError(t, err)
		assert.Equal(t, testGKEAudience, provider.Audience, "the approved audience is passed to STS")
		got, err := provider.GetToken(t.Context())
		require.NoError(t, err)
		assert.Equal(t, token, got)
	})
}
