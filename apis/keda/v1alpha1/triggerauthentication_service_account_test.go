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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTriggerAuthenticationServiceAccountSelection(t *testing.T) {
	selected := func(identityID *string) *AuthPodIdentity {
		return &AuthPodIdentity{
			Provider:           PodIdentityProviderGCPWorkloadServiceAccount,
			ServiceAccountName: new("scaling-account"),
			IdentityID:         identityID,
		}
	}
	tests := []struct {
		name      string
		spec      TriggerAuthenticationSpec
		wantError string
	}{
		{name: "no pod identity"},
		{name: "operator GCP identity", spec: TriggerAuthenticationSpec{PodIdentity: &AuthPodIdentity{Provider: PodIdentityProviderGCP}}},
		{name: "selected service account", spec: TriggerAuthenticationSpec{PodIdentity: selected(nil)}},
		{
			name: "selected service account with impersonation",
			spec: TriggerAuthenticationSpec{PodIdentity: selected(new("reader@tenant-project.iam.gserviceaccount.com"))},
		},
		{
			name:      "invalid impersonation email",
			spec:      TriggerAuthenticationSpec{PodIdentity: selected(new("reader@example.com/x"))},
			wantError: "must be a valid Google service account email",
		},
		{
			name:      "missing service account name",
			spec:      TriggerAuthenticationSpec{PodIdentity: &AuthPodIdentity{Provider: PodIdentityProviderGCPWorkloadServiceAccount}},
			wantError: "requires podIdentity.serviceAccountName",
		},
		{
			name: "invalid service account name",
			spec: TriggerAuthenticationSpec{PodIdentity: &AuthPodIdentity{
				Provider: PodIdentityProviderGCPWorkloadServiceAccount, ServiceAccountName: new("other-namespace/account"),
			}},
			wantError: "must be a valid Kubernetes service account name",
		},
		{
			name:      "service account name with another provider",
			spec:      TriggerAuthenticationSpec{PodIdentity: &AuthPodIdentity{Provider: PodIdentityProviderGCP, ServiceAccountName: new("scaling-account")}},
			wantError: "requires provider gcp-workload-service-account",
		},
		{
			name:      "nested secret provider selection",
			spec:      TriggerAuthenticationSpec{GCPSecretManager: &GCPSecretManager{PodIdentity: selected(nil)}},
			wantError: "gcpSecretManager.podIdentity does not support workload service account selection",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := validateSpec(&test.spec)
			if test.wantError == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, test.wantError)
			}
		})
	}
}
