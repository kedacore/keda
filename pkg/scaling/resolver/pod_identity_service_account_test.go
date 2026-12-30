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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
)

func newTestSAClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

const (
	testGCPAudience      = "https://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/kubernetes/providers/cluster"
	testGKEAudience      = "identitynamespace:tenant-project.svc.id.goog:https://container.googleapis.com/v1/projects/tenant-project/locations/us-central1/clusters/prod"
	testGKETokenAudience = "tenant-project.svc.id.goog"
)

var testSelectedReader = kedav1alpha1.AuthPodIdentity{
	Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount, ServiceAccountName: new("reader"),
}

func newTestTokenClient(t *testing.T, token *string, wantAudience string) *kubernetesfake.Clientset {
	t.Helper()
	tokenClient := kubernetesfake.NewClientset()
	tokenClient.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		request := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenRequest)
		assert.Equal(t, "token", action.GetSubresource())
		assert.Equal(t, []string{wantAudience}, request.Spec.Audiences)
		assert.Equal(t, cloudWorkloadIdentityTokenExpirySeconds, *request.Spec.ExpirationSeconds)
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: *token}}, nil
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
		`[{"audience":"` + testGCPAudience + `"}]`,
		`[{"namespace":"tenant","audience":"` + testGCPAudience + `"}]`,
		`[{"serviceAccountName":"reader","audience":"` + testGCPAudience + `"}]`,
		`[{"namespace":"tenant","serviceAccountName":"reader","audience":"https://kubernetes.default.svc"}]`,
		`[{"namespace":"*","serviceAccountName":"reader","audience":"` + testGCPAudience + `"}]`,
		`[{"namespace":"tenant","serviceAccountName":"*","audience":"` + testGCPAudience + `"}]`,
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
	kubeClient := newTestSAClient(t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "tenant"}})
	_, _, err = ResolveServiceAccountTokenProvider(t.Context(), kubeClient, testSelectedReader, nil, "tenant", acs)
	require.ErrorContains(t, err, CloudWorkloadIdentityAudiencesEnvVar)
}

func TestPodIdentityServiceAccountGetToken(t *testing.T) {
	previous := globalConfig
	t.Cleanup(func() { SetConfig(&previous) })
	kubeClient := newTestSAClient(t, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "reader", Namespace: "tenant"}})
	t.Run("workload identity pool", func(t *testing.T) {
		SetConfig(&Config{CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{
			{Namespace: "tenant", ServiceAccountName: "reader", Audience: testGCPAudience},
		}})
		token := testServiceAccountJWT(t, testGCPAudience)
		tokenClient := newTestTokenClient(t, &token, testGCPAudience)
		_, provider, err := ResolveServiceAccountTokenProvider(t.Context(), kubeClient, testSelectedReader, nil, "tenant",
			&authentication.AuthClientSet{CoreV1Interface: tokenClient.CoreV1()})
		require.NoError(t, err)

		got, err := provider.GetToken(t.Context())
		require.NoError(t, err)
		assert.Equal(t, token, got)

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
		tokenClient := newTestTokenClient(t, &token, testGKETokenAudience)
		_, provider, err := ResolveServiceAccountTokenProvider(t.Context(), kubeClient, testSelectedReader, nil, "tenant",
			&authentication.AuthClientSet{CoreV1Interface: tokenClient.CoreV1()})
		require.NoError(t, err)
		assert.Equal(t, testGKEAudience, provider.Audience, "the approved audience is passed to STS")
		got, err := provider.GetToken(t.Context())
		require.NoError(t, err)
		assert.Equal(t, token, got)
	})
}

func TestPodIdentityServiceAccountAutoDiscovery(t *testing.T) {
	previous := globalConfig
	t.Cleanup(func() { SetConfig(&previous) })
	SetConfig(&Config{CloudWorkloadIdentityAudiences: []CloudWorkloadIdentityAudience{
		{Namespace: "tenant", ServiceAccountName: "workload-sa", Audience: testGKEAudience},
		{Namespace: "tenant", ServiceAccountName: "direct-sa", Audience: testGCPAudience},
		{Namespace: "tenant", ServiceAccountName: "override-sa", Audience: testGCPAudience},
		{Namespace: "tenant", ServiceAccountName: "default", Audience: testGCPAudience},
		{Namespace: "tenant", ServiceAccountName: "missing-sa", Audience: testGCPAudience},
		{Namespace: "tenant", ServiceAccountName: "bad-annotation-sa", Audience: testGCPAudience},
	}})

	kubeClient := newTestSAClient(t,
		&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "workload-sa",
				Namespace: "tenant",
				Annotations: map[string]string{
					kedav1alpha1.PodIdentityAnnotationGKE: "workload@tenant-project.iam.gserviceaccount.com",
				},
			},
		},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "direct-sa", Namespace: "tenant"}},
		&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "override-sa",
				Namespace: "tenant",
				Annotations: map[string]string{
					kedav1alpha1.PodIdentityAnnotationGKE: "override-annotated@tenant-project.iam.gserviceaccount.com",
				},
			},
		},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant"}},
		&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bad-annotation-sa",
				Namespace: "tenant",
				Annotations: map[string]string{
					kedav1alpha1.PodIdentityAnnotationGKE: "invalid@example.com/path",
				},
			},
		},
	)
	acs := &authentication.AuthClientSet{CoreV1Interface: kubernetesfake.NewClientset().CoreV1()}

	tests := []struct {
		name           string
		podIdentity    kedav1alpha1.AuthPodIdentity
		podTemplate    *corev1.PodTemplateSpec
		namespace      string
		wantSA         string
		wantIdentityID string
		wantError      string
	}{
		{
			name:           "auto-discovers serviceAccountName from pod template and identityId from GKE annotation",
			podIdentity:    kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount},
			podTemplate:    &corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "workload-sa"}},
			namespace:      "tenant",
			wantSA:         "workload-sa",
			wantIdentityID: "workload@tenant-project.iam.gserviceaccount.com",
		},
		{
			name:           "auto-discovers serviceAccountName without GKE annotation for direct federation",
			podIdentity:    kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount},
			podTemplate:    &corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "direct-sa"}},
			namespace:      "tenant",
			wantSA:         "direct-sa",
			wantIdentityID: "",
		},
		{
			name:        "defaults empty pod template serviceAccountName to default",
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount},
			podTemplate: &corev1.PodTemplateSpec{},
			namespace:   "tenant",
			wantSA:      "default",
		},
		{
			name: "explicit serviceAccountName overrides pod template and reads its own GKE annotation",
			podIdentity: kedav1alpha1.AuthPodIdentity{
				Provider:           kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount,
				ServiceAccountName: new("override-sa"),
			},
			podTemplate:    &corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "workload-sa"}},
			namespace:      "tenant",
			wantSA:         "override-sa",
			wantIdentityID: "override-annotated@tenant-project.iam.gserviceaccount.com",
		},
		{
			name: "explicit identityId overrides GKE annotation on ServiceAccount",
			podIdentity: kedav1alpha1.AuthPodIdentity{
				Provider:   kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount,
				IdentityID: new("explicit@tenant-project.iam.gserviceaccount.com"),
			},
			podTemplate:    &corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "workload-sa"}},
			namespace:      "tenant",
			wantSA:         "workload-sa",
			wantIdentityID: "explicit@tenant-project.iam.gserviceaccount.com",
		},
		{
			name:        "fails closed when serviceAccountName omitted and scale target has no pod template",
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount},
			podTemplate: nil,
			namespace:   "tenant",
			wantError:   "requires podIdentity.serviceAccountName when the scale target does not define a pod template",
		},
		{
			name:        "fails closed when auto-discovered service account is unapproved",
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount},
			podTemplate: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "unapproved-sa"}},
			namespace:   "tenant",
			wantError:   "no configured cloud workload identity token audience",
		},
		{
			name: "fails closed when approved service account does not exist",
			podIdentity: kedav1alpha1.AuthPodIdentity{
				Provider:           kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount,
				ServiceAccountName: new("missing-sa"),
			},
			namespace: "tenant",
			wantError: "failed to get workload service account tenant/missing-sa",
		},
		{
			name:        "fails closed when GKE annotation is not a valid GSA email",
			podIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount},
			podTemplate: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "bad-annotation-sa"}},
			namespace:   "tenant",
			wantError:   "annotation iam.gke.io/gcp-service-account must be a valid Google service account email",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolved, provider, err := ResolveServiceAccountTokenProvider(t.Context(), kubeClient, tc.podIdentity, tc.podTemplate, tc.namespace, acs)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Nil(t, provider)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, provider)
			require.NotNil(t, resolved.ServiceAccountName)
			assert.Equal(t, tc.wantSA, *resolved.ServiceAccountName)
			assert.Equal(t, tc.wantIdentityID, resolved.GetIdentityID())
		})
	}
}
