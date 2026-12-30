/*
Copyright 2021 The KEDA Authors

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
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	mock_v1 "github.com/kedacore/keda/v2/pkg/mock/mock_secretlister"
	mock_serviceaccounts "github.com/kedacore/keda/v2/pkg/mock/mock_serviceaccounts"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scalers/azure"
)

var (
	namespace                 = "test-namespace"
	clusterNamespace          = "keda"
	triggerAuthenticationName = "triggerauth"
	secretName                = "supersecret"
	secretKey                 = "mysecretkey"
	secretData                = "secretDataHere"
	cmName                    = "supercm"
	cmKey                     = "mycmkey"
	cmData                    = "cmDataHere"
	bsatSAName                = "bsat-service-account"
	trueValue                 = true
	falseValue                = false
	envKey                    = "test-env-key"
	envValue                  = "test-env-value"
	dependentEnvKey           = "dependent-env-key"
	dependentEnvValue         = "$(test-env-key)-dependent-env-value"
	dependentEnvKey2          = "dependent-env-key2"
	dependentEnvValue2        = "dependent-env-value2-$(test-env-key)"
	escapedEnvKey             = "escaped-env-key"
	escapedEnvValue           = "$$(test-env-key)-escaped-env-value"
	emptyEnvKey               = "empty-env-key"
	emptyEnvValue             = "$()-empty-env-value"
	incompleteEnvKey          = "incomplete-env-key"
	incompleteValue           = "$(test-env-key-incomplete-env-value"
)

type testMetadata struct {
	isError   bool
	comment   string
	container *corev1.Container
}

var testMetadatas = []testMetadata{
	{
		isError: true,
		comment: "configmap does not exist, and it is not marked as an optional, there should be an error",
		container: &corev1.Container{
			EnvFrom: []corev1.EnvFromSource{{
				ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "do-not-exist-not-optional",
					},
				},
			}},
		},
	},
	{
		isError: true,
		comment: "secret does not exist, and it is not marked as an optional, there should be an error",
		container: &corev1.Container{
			EnvFrom: []corev1.EnvFromSource{{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "do-not-exist-not-optional",
					},
				},
			}},
		},
	},
	{
		isError: false,
		comment: "configmap does not exist, but it is marked as an optional, there should not be an error",
		container: &corev1.Container{
			EnvFrom: []corev1.EnvFromSource{{
				ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "do-not-exist-but-optional",
					},
					Optional: &trueValue,
				},
			}},
		},
	},
	{
		isError: false,
		comment: "secret does not exist, but it is marked as an optional, there should not be an error",
		container: &corev1.Container{
			EnvFrom: []corev1.EnvFromSource{{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "do-not-exist-but-optional",
					},
					Optional: &trueValue,
				},
			}},
		},
	},
	{
		isError: true,
		comment: "configmap does not exist, and it is not marked as an optional, there should be an error",
		container: &corev1.Container{
			EnvFrom: []corev1.EnvFromSource{{
				ConfigMapRef: &corev1.ConfigMapEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "do-not-exist-and-not-optional-explicitly",
					},
					Optional: &falseValue,
				},
			}},
		},
	},
	{
		isError: true,
		comment: "secret does not exist, and it is not marked as an optional, there should be an error",
		container: &corev1.Container{
			EnvFrom: []corev1.EnvFromSource{{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "do-not-exist-and-not-optional-explicitly",
					},
					Optional: &falseValue,
				},
			}},
		},
	},
	{
		isError: false,
		comment: "configmap does not exist, but it is marked as an optional, there should not be an error",
		container: &corev1.Container{
			Env: []corev1.EnvVar{{
				Name: "test",
				ValueFrom: &corev1.EnvVarSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "do-not-exist-and-optional-explicitly",
						},
						Key:      "test",
						Optional: &trueValue,
					},
				},
			}},
		},
	},
	{
		isError: false,
		comment: "secret does not exist, but it is marked as an optional, there should not be an error",
		container: &corev1.Container{
			Env: []corev1.EnvVar{{
				Name: "test",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "do-not-exist-and-optional-explicitly",
						},
						Key:      "test",
						Optional: &trueValue,
					},
				},
			}},
		},
	},
	{
		isError: true,
		comment: "configmap does not exist, and it is not marked as an optional, there should be an error",
		container: &corev1.Container{
			Env: []corev1.EnvVar{{
				Name: "test",
				ValueFrom: &corev1.EnvVarSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "do-not-exist-and-not-optional",
						},
						Key:      "test",
						Optional: &falseValue,
					},
				},
			}},
		},
	},
	{
		isError: true,
		comment: "secret does not exist, and it is not marked as an optional, there should be an error",
		container: &corev1.Container{
			Env: []corev1.EnvVar{{
				Name: "test",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "do-not-exist-and-not-optional",
						},
						Key:      "test",
						Optional: &falseValue,
					},
				},
			}},
		},
	},
}

func TestResolveNonExistingConfigMapsOrSecretsEnv(t *testing.T) {
	var secretsLister corev1listers.SecretLister
	for _, testData := range testMetadatas {
		ctx := context.Background()
		_, err := resolveEnv(ctx, fake.NewClientBuilder().Build(), logf.Log.WithName("test"), testData.container, namespace, secretsLister)

		if err != nil && !testData.isError {
			t.Errorf("Expected success because %s got error, %s", testData.comment, err)
		}

		if testData.isError && err == nil {
			t.Errorf("Expected error because %s but got success, %#v", testData.comment, testData)
		}
	}
}

func TestResolveAuthRef(t *testing.T) {
	previous := globalConfig
	t.Cleanup(func() { SetConfig(&previous) })
	SetConfig(&Config{ServiceAccountTokenAudiences: []ServiceAccountTokenAudience{
		{ServiceAccountName: bsatSAName, Namespace: namespace, Audience: "metrics"},
		{ServiceAccountName: bsatSAName, Namespace: clusterNamespace, Audience: "metrics"},
	}})
	bsatData, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "system:serviceaccount:test:test", "aud": []string{"metrics"},
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte("test-only"))
	require.NoError(t, err)
	if err := corev1.AddToScheme(scheme.Scheme); err != nil {
		t.Errorf("Expected Error because: %v", err)
	}
	if err := kedav1alpha1.AddToScheme(scheme.Scheme); err != nil {
		t.Errorf("Expected Error because: %v", err)
	}
	tests := []struct {
		name                string
		existing            []runtime.Object
		soar                *kedav1alpha1.AuthenticationRef
		podSpec             *corev1.PodSpec
		expected            map[string]string
		expectedPodIdentity kedav1alpha1.AuthPodIdentity
		isError             bool
		comment             string
	}{
		{
			name:                "foo",
			expected:            make(map[string]string),
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name:                "no triggerauth exists",
			soar:                &kedav1alpha1.AuthenticationRef{Name: "notthere"},
			expected:            make(map[string]string),
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name:                "no triggerauth exists",
			soar:                &kedav1alpha1.AuthenticationRef{Name: "notthere"},
			expected:            make(map[string]string),
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "triggerauth exists, podidentity nil",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host",
								Name:      secretName,
								Key:       secretKey,
							},
						},
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
			expected:            map[string]string{"host": ""},
		},
		{
			name: "triggerauth exists and secret",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host",
								Name:      secretName,
								Key:       secretKey,
							},
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      secretName,
					},
					Data: map[string][]byte{secretKey: []byte(secretData)},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expected:            map[string]string{"host": secretData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "triggerauth exists with azure service principal client secret",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						AzureServicePrincipal: &kedav1alpha1.AzureServicePrincipal{
							TenantID:                "tenant-id",
							ClientID:                "client-id",
							Cloud:                   "Private",
							ActiveDirectoryEndpoint: "https://login.private.example",
							ClientSecret: &kedav1alpha1.AzureServicePrincipalCredential{
								ValueFrom: kedav1alpha1.ValueFromSecret{
									SecretKeyRef: kedav1alpha1.SecretKeyRef{
										Name: secretName,
										Key:  secretKey,
									},
								},
							},
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      secretName,
					},
					Data: map[string][]byte{secretKey: []byte(secretData)},
				},
			},
			soar: &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expected: map[string]string{
				azure.ServicePrincipalAuthKey:                    "true",
				azure.ServicePrincipalTenantIDKey:                "tenant-id",
				azure.ServicePrincipalClientIDKey:                "client-id",
				azure.ServicePrincipalCloudKey:                   "Private",
				azure.ServicePrincipalActiveDirectoryEndpointKey: "https://login.private.example",
				azure.ServicePrincipalClientSecretKey:            secretData,
			},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "triggerauth exists but hashicorp vault can't resolve",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						HashiCorpVault: &kedav1alpha1.HashiCorpVault{
							Address:        "invalid-vault-address",
							Authentication: "token",
							Credential: &kedav1alpha1.Credential{
								Token: "my-token",
							},
							Mount: "kubernetes",
							Role:  "my-role",
							Secrets: []kedav1alpha1.VaultSecret{
								{
									Key:       "password",
									Parameter: "password",
									Path:      "secret_v2/data/my-password-path",
								},
								{
									Key:       "username",
									Parameter: "username",
									Path:      "secret_v2/data/my-username-path",
								},
							},
						},
					},
				},
			},
			isError:             true,
			comment:             "\"my-vault-address-doesnt-exist/v1/auth/token/lookup-self\": unsupported protocol scheme \"\"",
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expected:            map[string]string{},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "triggerauth exists and config map",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						ConfigMapTargetRef: []kedav1alpha1.AuthConfigMapTargetRef{
							{
								Parameter: "host",
								Name:      cmName,
								Key:       cmKey,
							},
						},
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      cmName,
					},
					Data: map[string]string{cmKey: cmData},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expected:            map[string]string{"host": cmData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "triggerauth exists secret + config map",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host-secret",
								Name:      secretName,
								Key:       secretKey,
							},
						},
						ConfigMapTargetRef: []kedav1alpha1.AuthConfigMapTargetRef{
							{
								Parameter: "host-configmap",
								Name:      cmName,
								Key:       cmKey,
							},
						},
					},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      cmName,
					},
					Data: map[string]string{cmKey: cmData},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      secretName,
					},
					Data: map[string][]byte{secretKey: []byte(secretData)},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expected:            map[string]string{"host-secret": secretData, "host-configmap": cmData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "triggerauth exists bound service account token",
			existing: []runtime.Object{
				&kedav1alpha1.TriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						BoundServiceAccountToken: []kedav1alpha1.BoundServiceAccountToken{
							{
								Parameter:          "token",
								ServiceAccountName: bsatSAName,
							},
						},
					},
				},
				&corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      bsatSAName,
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName},
			expected:            map[string]string{"token": bsatData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "clustertriggerauth exists, podidentity nil",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host",
								Name:      secretName,
								Key:       secretKey,
							},
						},
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            map[string]string{"host": ""},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "clustertriggerauth exists and secret",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host",
								Name:      secretName,
								Key:       secretKey,
							},
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: clusterNamespace,
						Name:      secretName,
					},
					Data: map[string][]byte{secretKey: []byte(secretData)},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            map[string]string{"host": secretData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "clustertriggerauth exists and secret + config map",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host",
								Name:      secretName,
								Key:       secretKey,
							},
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: clusterNamespace,
						Name:      secretName,
					},
					Data: map[string][]byte{secretKey: []byte(secretData)},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: clusterNamespace,
						Name:      secretName,
					},
					Data: map[string]string{secretKey: secretData},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            map[string]string{"host": secretData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "clustertriggerauth exists and secret in the wrong namespace",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						SecretTargetRef: []kedav1alpha1.AuthSecretTargetRef{
							{
								Parameter: "host",
								Name:      secretName,
								Key:       secretKey,
							},
						},
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      secretName,
					},
					Data: map[string][]byte{secretKey: []byte(secretData)},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            map[string]string{"host": ""},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name: "clustertriggerauth exists and contains podIdentity configuration but no podSpec (target is a CRD)",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderGCP,
						},
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            map[string]string{},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCP},
		},
		{
			name: "clustertriggerauth exists and contains podIdentity configuration as well as dummy podSpec",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderGCP,
						},
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			podSpec:             &corev1.PodSpec{},
			expected:            map[string]string{},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderGCP},
		},
		{
			name: "clustertriggerauth exists bound service account token",
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						BoundServiceAccountToken: []kedav1alpha1.BoundServiceAccountToken{
							{
								Parameter:          "token",
								ServiceAccountName: bsatSAName,
							},
						},
					},
				},
				&corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: clusterNamespace,
						Name:      bsatSAName,
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            map[string]string{"token": bsatData},
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
		{
			name:    "clustertriggerauth exists bound service account token but service account in the wrong namespace",
			isError: true,
			existing: []runtime.Object{
				&kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{
						Name: triggerAuthenticationName,
					},
					Spec: kedav1alpha1.TriggerAuthenticationSpec{
						PodIdentity: &kedav1alpha1.AuthPodIdentity{
							Provider: kedav1alpha1.PodIdentityProviderNone,
						},
						BoundServiceAccountToken: []kedav1alpha1.BoundServiceAccountToken{
							{
								Parameter:          "token",
								ServiceAccountName: bsatSAName,
							},
						},
					},
				},
				&corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: namespace,
						Name:      bsatSAName,
					},
				},
			},
			soar:                &kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: "ClusterTriggerAuthentication"},
			expected:            nil,
			expectedPodIdentity: kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderNone},
		},
	}
	ctrl := gomock.NewController(t)
	var secretsLister corev1listers.SecretLister
	mockCoreV1Interface := mock_serviceaccounts.NewMockCoreV1Interface(ctrl)
	mockServiceAccountInterface := mockCoreV1Interface.GetServiceAccountInterface()
	tokenRequest := &authv1.TokenRequest{
		Status: authv1.TokenRequestStatus{
			Token: bsatData,
		},
	}
	mockServiceAccountInterface.EXPECT().CreateToken(gomock.Any(), gomock.Eq(bsatSAName), gomock.Any(), gomock.Any()).Return(tokenRequest, nil).AnyTimes()

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			os.Setenv("KEDA_CLUSTER_OBJECT_NAMESPACE", clusterNamespace) // Inject test cluster namespace.
			gotMap, gotPodIdentity, err := resolveAuthRef(
				ctx,
				fake.NewClientBuilder().WithScheme(scheme.Scheme).WithRuntimeObjects(test.existing...).Build(),
				logf.Log.WithName("test"),
				test.soar,
				test.podSpec,
				namespace,
				&authentication.AuthClientSet{
					SecretLister:    secretsLister,
					CoreV1Interface: mockCoreV1Interface,
				},
			)

			if err != nil && !test.isError {
				t.Errorf("Expected success because %s got error, %s", test.comment, err)
			}

			if test.isError && err == nil {
				t.Errorf("Expected error because %s but got success, %#v", test.comment, test)
			}

			if diff := cmp.Diff(gotMap, test.expected); diff != "" {
				t.Errorf("Returned authParams are different: %s", diff)
			}
			if gotPodIdentity != test.expectedPodIdentity {
				t.Errorf("Unexpected podidentity, wanted: %q got: %q", test.expectedPodIdentity.Provider, gotPodIdentity.Provider)
			}
		})
	}
}

func TestResolveDependentEnv(t *testing.T) {
	tests := []struct {
		name      string
		expected  map[string]string
		container *corev1.Container
	}{
		{
			name:     "dependent reference env",
			expected: map[string]string{"test-env-key": "test-env-value", "dependent-env-key": "test-env-value-dependent-env-value"},
			container: &corev1.Container{
				Env: []corev1.EnvVar{
					{
						Name:  envKey,
						Value: envValue,
					},
					{
						Name:  dependentEnvKey,
						Value: dependentEnvValue,
					},
				},
			},
		},
		{
			name:     "dependent reference env2",
			expected: map[string]string{"test-env-key": "test-env-value", "dependent-env-key2": "dependent-env-value2-test-env-value"},
			container: &corev1.Container{
				Env: []corev1.EnvVar{
					{
						Name:  envKey,
						Value: envValue,
					},
					{
						Name:  dependentEnvKey2,
						Value: dependentEnvValue2,
					},
				},
			},
		},
		{
			name:     "unchanged reference env",
			expected: map[string]string{"dependent-env-key": "$(test-env-key)-dependent-env-value", "test-env-key": "test-env-value"},
			container: &corev1.Container{
				Env: []corev1.EnvVar{
					{
						Name:  dependentEnvKey,
						Value: dependentEnvValue,
					},
					{
						Name:  envKey,
						Value: envValue,
					},
				},
			},
		},
		{
			name:     "escaped reference env",
			expected: map[string]string{"test-env-key": "test-env-value", "escaped-env-key": "$(test-env-key)-escaped-env-value"},
			container: &corev1.Container{
				Env: []corev1.EnvVar{
					{
						Name:  envKey,
						Value: envValue,
					},
					{
						Name:  escapedEnvKey,
						Value: escapedEnvValue,
					},
				},
			},
		},
		{
			name:     "empty reference env",
			expected: map[string]string{"test-env-key": "test-env-value", "empty-env-key": "$()-empty-env-value"},
			container: &corev1.Container{
				Env: []corev1.EnvVar{
					{
						Name:  envKey,
						Value: envValue,
					},
					{
						Name:  emptyEnvKey,
						Value: emptyEnvValue,
					},
				},
			},
		},
		{
			name:     "incomplete reference env",
			expected: map[string]string{"test-env-key": "test-env-value", "incomplete-env-key": "$(test-env-key-incomplete-env-value"},
			container: &corev1.Container{
				Env: []corev1.EnvVar{
					{
						Name:  envKey,
						Value: envValue,
					},
					{
						Name:  incompleteEnvKey,
						Value: incompleteValue,
					},
				},
			},
		},
	}
	var secretsLister corev1listers.SecretLister
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			envMap, _ := resolveEnv(ctx, fake.NewClientBuilder().Build(), logf.Log.WithName("test"), test.container, namespace, secretsLister)
			if diff := cmp.Diff(envMap, test.expected); diff != "" {
				t.Errorf("Returned authParams are different: %s", diff)
			}
		})
	}
}

func TestEnvWithRestrictSecretAccess(t *testing.T) {
	tests := []struct {
		name      string
		expected  map[string]string
		container *corev1.Container
	}{
		{
			name: "env reference secret key",
			container: &corev1.Container{
				Env: []corev1.EnvVar{{
					Name: envKey,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: secretName,
							},
							Key: secretKey,
						},
					},
				}},
			},
			expected: map[string]string{},
		},
		{
			name: "env reference secret name",
			container: &corev1.Container{
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: secretName,
						},
					},
				}},
			},
			expected: map[string]string{},
		},
	}
	var secretsLister corev1listers.SecretLister
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restrictSecretAccess = "true"
			ctx := context.Background()
			envMap, _ := resolveEnv(ctx, fake.NewClientBuilder().Build(), logf.Log.WithName("test"), test.container, namespace, secretsLister)
			if diff := cmp.Diff(envMap, test.expected); diff != "" {
				t.Errorf("Returned env map is different: %s", diff)
			}
		})
	}
}

func TestEnvWithRestrictedNamespace(t *testing.T) {
	envPrefix := "PREFIX_"
	tests := []struct {
		name      string
		expected  map[string]string
		container *corev1.Container
	}{
		{
			name: "env reference secret key",
			container: &corev1.Container{
				Env: []corev1.EnvVar{{
					Name: envKey,
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: secretName,
							},
							Key: secretKey,
						},
					},
				}},
			},
			expected: map[string]string{envKey: secretData},
		},
		{
			name: "env reference secret name",
			container: &corev1.Container{
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: secretName,
						},
					},
				}},
			},
			expected: map[string]string{secretKey: secretData},
		},
		{
			name: "env reference secret key with prefix",
			container: &corev1.Container{
				EnvFrom: []corev1.EnvFromSource{{
					SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: secretName,
						},
					},
					Prefix: envPrefix,
				}},
			},
			expected: map[string]string{envPrefix + secretKey: secretData},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: clusterNamespace,
			Name:      secretName,
		},
		Data: map[string][]byte{secretKey: []byte(secretData)},
	}
	ctrl := gomock.NewController(t)
	mockSecretNamespaceLister := mock_v1.NewMockSecretNamespaceLister(ctrl)
	mockSecretNamespaceLister.EXPECT().Get(secretName).Return(secret, nil).AnyTimes()
	mockSecretLister := mock_v1.NewMockSecretLister(ctrl)
	mockSecretLister.EXPECT().Secrets(clusterNamespace).Return(mockSecretNamespaceLister).AnyTimes()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restrictSecretAccess = "true"
			kedaNamespace = "keda"
			ctx := context.Background()
			envMap, _ := resolveEnv(ctx, fake.NewClientBuilder().Build(), logf.Log.WithName("test"), test.container, clusterNamespace, mockSecretLister)
			if diff := cmp.Diff(envMap, test.expected); diff != "" {
				t.Errorf("Returned env map is different: %s", diff)
			}
		})
	}
}

func TestResolveAuthRef_FromFile(t *testing.T) {
	if err := corev1.AddToScheme(scheme.Scheme); err != nil {
		t.Errorf("Expected Error because: %v", err)
	}
	if err := kedav1alpha1.AddToScheme(scheme.Scheme); err != nil {
		t.Errorf("Expected Error because: %v", err)
	}

	// Create temp file with auth params
	tempFile, err := os.CreateTemp("/tmp", "auth_test_*.json")
	assert.NoError(t, err)
	defer os.Remove(tempFile.Name())

	SetConfig(&Config{FilePathAuthRootPath: "/tmp"})

	authParams := map[string]string{"username": "testuser", "password": "testpass"}
	data, _ := json.Marshal(authParams)
	_, err = tempFile.Write(data)
	assert.NoError(t, err)
	tempFile.Close()

	os.Setenv("KEDA_CLUSTER_OBJECT_NAMESPACE", clusterNamespace)

	// Test resolveAuthRef with FilePath
	existing := []runtime.Object{
		&kedav1alpha1.ClusterTriggerAuthentication{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test",
			},
			Spec: kedav1alpha1.TriggerAuthenticationSpec{
				FilePath: filepath.Base(tempFile.Name()),
			},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithRuntimeObjects(existing...).Build()
	authRef := &kedav1alpha1.AuthenticationRef{
		Name: "test",
		Kind: "ClusterTriggerAuthentication",
	}

	result, podIdentity, err := resolveAuthRef(context.TODO(), client, logf.Log.WithName("test"), authRef, nil, clusterNamespace, nil)
	assert.NoError(t, err)
	assert.Equal(t, authParams, result)
	assert.Equal(t, kedav1alpha1.PodIdentityProviderNone, podIdentity.Provider)

	// Test that FilePath with wrong Kind fails
	existingWrong := []runtime.Object{
		&kedav1alpha1.TriggerAuthentication{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: clusterNamespace,
			},
			Spec: kedav1alpha1.TriggerAuthenticationSpec{
				FilePath: filepath.Base(tempFile.Name()),
			},
		},
	}
	clientWrong := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithRuntimeObjects(existingWrong...).Build()
	authRefWrongKind := &kedav1alpha1.AuthenticationRef{
		Name: "test",
		Kind: "TriggerAuthentication", // Wrong kind
	}
	_, _, err = resolveAuthRef(context.TODO(), clientWrong, logf.Log.WithName("test"), authRefWrongKind, nil, clusterNamespace, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "filePath is only supported for ClusterTriggerAuthentication")
}

func TestResolveAuthRefAndPodIdentity_AzureWorkload(t *testing.T) {
	if err := corev1.AddToScheme(scheme.Scheme); err != nil {
		t.Errorf("Expected Error because: %v", err)
	}
	if err := kedav1alpha1.AddToScheme(scheme.Scheme); err != nil {
		t.Errorf("Expected Error because: %v", err)
	}
	t.Setenv("KEDA_CLUSTER_OBJECT_NAMESPACE", clusterNamespace)

	clientID := "00000000-0000-0000-0000-000000000001"
	explicitID := "00000000-0000-0000-0000-000000000002"
	kedaOwner := "keda"
	workloadOwner := "workload"
	serviceAccount := func(name string, annotations map[string]string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: annotations},
		}
	}
	annotated := map[string]string{kedav1alpha1.PodIdentityAnnotationAzureWorkload: clientID}

	tests := []struct {
		name               string
		kind               string
		podIdentity        kedav1alpha1.AuthPodIdentity
		serviceAccountName string
		existing           []runtime.Object
		expectedIdentityID *string
		expectedErr        string
	}{
		{
			name:               "workload owner reads the client id from the service account",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityOwner: &workloadOwner},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", annotated)},
			expectedIdentityID: &clientID,
		},
		{
			name:               "workload owner uses the default service account",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityOwner: &workloadOwner},
			existing:           []runtime.Object{serviceAccount("default", annotated)},
			expectedIdentityID: &clientID,
		},
		{
			name:               "cluster trigger auth reads the service account from the scaled object namespace",
			kind:               "ClusterTriggerAuthentication",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityOwner: &workloadOwner},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", annotated)},
			expectedIdentityID: &clientID,
		},
		{
			name:               "workload owner without the annotation",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityOwner: &workloadOwner},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", nil)},
			expectedErr:        "annotation 'azure.workload.identity/client-id' not found",
		},
		{
			name:               "workload owner with an empty annotation",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityOwner: &workloadOwner},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", map[string]string{kedav1alpha1.PodIdentityAnnotationAzureWorkload: ""})},
			expectedErr:        "annotation 'azure.workload.identity/client-id' is empty",
		},
		{
			name:               "workload owner with identityId set",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityID: &explicitID, IdentityOwner: &workloadOwner},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", annotated)},
			expectedErr:        "identityId can't be set if KEDA isn't identity owner",
		},
		{
			name:               "keda owner keeps identityId",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload, IdentityID: &explicitID, IdentityOwner: &kedaOwner},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", annotated)},
			expectedIdentityID: &explicitID,
		},
		{
			name:               "no owner ignores the service account annotation",
			podIdentity:        kedav1alpha1.AuthPodIdentity{Provider: kedav1alpha1.PodIdentityProviderAzureWorkload},
			serviceAccountName: "workload-sa",
			existing:           []runtime.Object{serviceAccount("workload-sa", annotated)},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			podIdentity := test.podIdentity
			spec := kedav1alpha1.TriggerAuthenticationSpec{PodIdentity: &podIdentity}
			var authObj runtime.Object = &kedav1alpha1.TriggerAuthentication{
				ObjectMeta: metav1.ObjectMeta{Name: triggerAuthenticationName, Namespace: namespace},
				Spec:       spec,
			}
			if test.kind == "ClusterTriggerAuthentication" {
				authObj = &kedav1alpha1.ClusterTriggerAuthentication{
					ObjectMeta: metav1.ObjectMeta{Name: triggerAuthenticationName},
					Spec:       spec,
				}
			}
			existing := append([]runtime.Object{authObj}, test.existing...)

			_, gotPodIdentity, err := ResolveAuthRefAndPodIdentity(
				context.Background(),
				fake.NewClientBuilder().WithScheme(scheme.Scheme).WithRuntimeObjects(existing...).Build(),
				logf.Log.WithName("test"),
				&kedav1alpha1.AuthenticationRef{Name: triggerAuthenticationName, Kind: test.kind},
				&corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: test.serviceAccountName}},
				namespace,
				nil,
			)

			if test.expectedErr != "" {
				assert.ErrorContains(t, err, test.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.expectedIdentityID, gotPodIdentity.IdentityID)
		})
	}
}

func TestReadAuthParamsFromFile(t *testing.T) {
	// Save and reset config
	oldConfig := globalConfig
	defer func() { globalConfig = oldConfig }()
	SetConfig(&Config{FilePathAuthRootPath: "/tmp"})
	// Test successful read
	tempFile, err := os.CreateTemp("/tmp", "auth_params_*.json")
	assert.NoError(t, err)
	defer os.Remove(tempFile.Name())

	expected := map[string]string{"key": "value"}
	data, _ := json.Marshal(expected)
	_, _ = tempFile.Write(data)
	_ = tempFile.Close()

	result, err := readAuthParamsFromFile(filepath.Base(tempFile.Name()))
	assert.NoError(t, err)
	assert.Equal(t, expected, result)

	// Test file not found
	_, err = readAuthParamsFromFile("nonexistent.json")
	assert.Error(t, err)

	// Test invalid JSON
	tempFile2, _ := os.CreateTemp("/tmp", "invalid_*.json")
	defer func() {
		_ = os.Remove(tempFile2.Name())
	}()

	_, _ = tempFile2.WriteString("invalid json")
	_ = tempFile2.Close()

	_, err = readAuthParamsFromFile(filepath.Base(tempFile2.Name()))
	assert.Error(t, err)
}

func TestReadAuthParamsFromFile_Errors(t *testing.T) {
	// Save and reset config
	oldConfig := globalConfig
	defer func() { globalConfig = oldConfig }()
	SetConfig(&Config{})

	// Test config not set
	_, err := readAuthParamsFromFile("test.json")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "filepath-auth-root-path not configured")

	// Test absolute path
	SetConfig(&Config{FilePathAuthRootPath: "/tmp"})
	_, err = readAuthParamsFromFile("/absolute/path.json")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "filePath must be relative")

	// Test path with ..
	_, err = readAuthParamsFromFile("../test.json")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "filePath must be relative")
}

// TestGetCurrentReplicas_NilScaleTargetGVKR verifies that GetCurrentReplicas
// does not panic when scaledObject.Status.ScaleTargetGVKR is nil, which can
// happen due to the cache race documented at
// https://github.com/kedacore/keda/issues/4389 (tracking #4955).
func TestGetCurrentReplicas_NilScaleTargetGVKR(t *testing.T) {
	if err := appsv1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatalf("failed to add appsv1 to scheme: %v", err)
	}
	if err := kedav1alpha1.AddToScheme(scheme.Scheme); err != nil {
		t.Fatalf("failed to add kedav1alpha1 to scheme: %v", err)
	}

	const soName = "so-nil-gvkr"
	const soNamespace = "test-ns"
	const deploymentName = "target-dep"
	const stsName = "target-sts"
	const rsName = "target-rs"
	replicas := int32(3)

	populatedGVKR := &kedav1alpha1.GroupVersionKindResource{
		Group:   "apps",
		Version: "v1",
		Kind:    "Deployment",
	}
	populatedGVKRSts := &kedav1alpha1.GroupVersionKindResource{
		Group:   "apps",
		Version: "v1",
		Kind:    "StatefulSet",
	}
	populatedGVKRRs := &kedav1alpha1.GroupVersionKindResource{
		Group:   "apps",
		Version: "v1",
		Kind:    "ReplicaSet",
	}

	tests := []struct {
		name         string
		existing     []runtime.Object
		wantReplicas int32
		wantErr      bool
		wantErrMsg   string
	}{
		{
			name: "nil GVKR on input, refetch returns populated GVKR (Deployment path)",
			existing: []runtime.Object{
				&kedav1alpha1.ScaledObject{
					ObjectMeta: metav1.ObjectMeta{Name: soName, Namespace: soNamespace},
					Spec: kedav1alpha1.ScaledObjectSpec{
						ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: deploymentName},
					},
					Status: kedav1alpha1.ScaledObjectStatus{ScaleTargetGVKR: populatedGVKR},
				},
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: deploymentName, Namespace: soNamespace},
					Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
				},
			},
			wantReplicas: replicas,
		},
		{
			name: "deployment with nil spec.replicas defaults to 1",
			existing: []runtime.Object{
				&kedav1alpha1.ScaledObject{
					ObjectMeta: metav1.ObjectMeta{Name: soName, Namespace: soNamespace},
					Spec: kedav1alpha1.ScaledObjectSpec{
						ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: deploymentName},
					},
					Status: kedav1alpha1.ScaledObjectStatus{ScaleTargetGVKR: populatedGVKR},
				},
				&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{Name: deploymentName, Namespace: soNamespace},
					Spec:       appsv1.DeploymentSpec{Replicas: nil},
				},
			},
			wantReplicas: 1,
		},
		{
			name: "statefulset with nil spec.replicas defaults to 1",
			existing: []runtime.Object{
				&kedav1alpha1.ScaledObject{
					ObjectMeta: metav1.ObjectMeta{Name: soName, Namespace: soNamespace},
					Spec: kedav1alpha1.ScaledObjectSpec{
						ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: stsName},
					},
					Status: kedav1alpha1.ScaledObjectStatus{ScaleTargetGVKR: populatedGVKRSts},
				},
				&appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: stsName, Namespace: soNamespace},
					Spec:       appsv1.StatefulSetSpec{Replicas: nil},
				},
			},
			wantReplicas: 1,
		},
		{
			name: "replicaset with nil spec.replicas defaults to 1",
			existing: []runtime.Object{
				&kedav1alpha1.ScaledObject{
					ObjectMeta: metav1.ObjectMeta{Name: soName, Namespace: soNamespace},
					Spec: kedav1alpha1.ScaledObjectSpec{
						ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: rsName},
					},
					Status: kedav1alpha1.ScaledObjectStatus{ScaleTargetGVKR: populatedGVKRRs},
				},
				&appsv1.ReplicaSet{
					ObjectMeta: metav1.ObjectMeta{Name: rsName, Namespace: soNamespace},
					Spec:       appsv1.ReplicaSetSpec{Replicas: nil},
				},
			},
			wantReplicas: 1,
		},
		{
			name: "nil GVKR on input, refetch also has nil GVKR",
			existing: []runtime.Object{
				&kedav1alpha1.ScaledObject{
					ObjectMeta: metav1.ObjectMeta{Name: soName, Namespace: soNamespace},
					Spec: kedav1alpha1.ScaledObjectSpec{
						ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: deploymentName},
					},
				},
			},
			wantErr:    true,
			wantErrMsg: "probably invalid ScaledObject cache",
		},
		{
			name:     "nil GVKR on input, refetch fails (ScaledObject not in cache)",
			existing: []runtime.Object{},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := fake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithRuntimeObjects(tt.existing...).
				Build()

			input := &kedav1alpha1.ScaledObject{
				ObjectMeta: metav1.ObjectMeta{Name: soName, Namespace: soNamespace},
				Spec: kedav1alpha1.ScaledObjectSpec{
					ScaleTargetRef: &kedav1alpha1.ScaleTarget{Name: deploymentName},
				},
			}

			got, err := GetCurrentReplicas(context.Background(), kubeClient, nil, input)

			if tt.wantErr {
				assert.Error(t, err, "expected error")
				if tt.wantErrMsg != "" && err != nil {
					assert.Contains(t, err.Error(), tt.wantErrMsg)
				}
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantReplicas, got)
		})
	}
}
func TestResolveAuthSecret_RestrictedAccess(t *testing.T) {
	origRestrictSecretAccess := restrictSecretAccess
	origKedaNamespace := kedaNamespace
	defer func() {
		restrictSecretAccess = origRestrictSecretAccess
		kedaNamespace = origKedaNamespace
	}()

	const clusterObjectNamespace = "keda"

	tests := []struct {
		name           string
		secretExists   bool
		inputNamespace string
		expectLookup   bool
		expectedResult string
	}{
		{
			name:           "authentication in the cluster object namespace, secret found",
			secretExists:   true,
			inputNamespace: clusterObjectNamespace,
			expectLookup:   true,
			expectedResult: secretData,
		},
		{
			name:           "authentication in the cluster object namespace, secret not found",
			secretExists:   false,
			inputNamespace: clusterObjectNamespace,
			expectLookup:   true,
			expectedResult: "",
		},
		{
			name:           "authentication in another namespace is refused even if the secret exists",
			secretExists:   true,
			inputNamespace: "my-app",
			expectLookup:   false,
			expectedResult: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			restrictSecretAccess = "true"
			kedaNamespace = clusterObjectNamespace

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockSecretNamespaceLister := mock_v1.NewMockSecretNamespaceLister(ctrl)
			// No expectation is registered when the lookup must not happen, so gomock fails the
			// test if the lister is touched for an authentication outside the namespace.
			mockSecretLister := mock_v1.NewMockSecretLister(ctrl)

			if test.expectLookup {
				mockSecretLister.EXPECT().Secrets(kedaNamespace).Return(mockSecretNamespaceLister).Times(1)
				if test.secretExists {
					secret := &corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Namespace: kedaNamespace,
							Name:      secretName,
						},
						Data: map[string][]byte{secretKey: []byte(secretData)},
					}
					mockSecretNamespaceLister.EXPECT().Get(secretName).Return(secret, nil).Times(1)
				} else {
					mockSecretNamespaceLister.EXPECT().Get(secretName).Return(nil, fmt.Errorf("secret %q not found", secretName)).Times(1)
				}
			}

			result := resolveAuthSecret(
				context.Background(),
				fake.NewClientBuilder().Build(),
				logf.Log.WithName("test"),
				secretName,
				test.inputNamespace,
				secretKey,
				mockSecretLister,
			)

			assert.Equal(t, test.expectedResult, result)
		})
	}
}

func TestResolveAuthSecret_UnrestrictedAccess_UsesOriginalNamespace(t *testing.T) {
	origRestrictSecretAccess := restrictSecretAccess
	defer func() {
		restrictSecretAccess = origRestrictSecretAccess
	}()

	restrictSecretAccess = ""

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      secretName,
		},
		Data: map[string][]byte{secretKey: []byte(secretData)},
	}

	fakeClient := fake.NewClientBuilder().WithObjects(secret).Build()

	ctx := context.Background()
	result := resolveAuthSecret(
		ctx,
		fakeClient,
		logf.Log.WithName("test"),
		secretName,
		namespace,
		secretKey,
		nil,
	)

	assert.Equal(t, secretData, result)
}
