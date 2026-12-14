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
	"context"
	"errors"
	"fmt"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/scalers/authentication"
	"github.com/kedacore/keda/v2/pkg/scalers/gcp"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

const (
	// CloudWorkloadIdentityAudiencesEnvVar configures administrator-approved
	// cloud federation audiences for exact namespace/serviceAccountName pairs.
	// It is strictly isolated from KEDA_SERVICE_ACCOUNT_TOKEN_AUDIENCES (Vault
	// and boundServiceAccountToken).
	CloudWorkloadIdentityAudiencesEnvVar = "KEDA_CLOUD_WORKLOAD_IDENTITY_AUDIENCES"

	// cloudWorkloadIdentityTokenExpirySeconds requests the Kubernetes TokenRequest
	// minimum (10 minutes) because cloud federation assertions are exchanged
	// immediately and never reused across refreshes.
	cloudWorkloadIdentityTokenExpirySeconds int64 = 600
)

// CloudWorkloadIdentityAudience configures a cloud federation audience for an
// exact Kubernetes namespace and service account pair.
type CloudWorkloadIdentityAudience struct {
	Audience           string `json:"audience"`
	Namespace          string `json:"namespace"`
	ServiceAccountName string `json:"serviceAccountName"`
}

// LoadCloudWorkloadIdentityAudiences reads cloud workload identity audience mappings from YAML or JSON.
func (cfg *Config) LoadCloudWorkloadIdentityAudiences(value string) error {
	audiences, err := unmarshalSingleYAMLArray[CloudWorkloadIdentityAudience](value, CloudWorkloadIdentityAudiencesEnvVar)
	if err != nil {
		return err
	}
	cfg.CloudWorkloadIdentityAudiences = audiences
	return cfg.validateCloudWorkloadIdentityPolicy()
}

func (cfg *Config) validateCloudWorkloadIdentityPolicy() error {
	if cfg.IsLegacyServiceAccountTokenMode() {
		if len(cfg.CloudWorkloadIdentityAudiences) != 0 {
			return fmt.Errorf("legacy token mode cannot be combined with %s; use enforce-audience or remove the cloud workload identity audience settings", CloudWorkloadIdentityAudiencesEnvVar)
		}
		return nil
	}
	seen := make(map[types.NamespacedName]bool)
	for _, entry := range cfg.CloudWorkloadIdentityAudiences {
		if _, _, err := gcp.WorkloadIdentityAudiences(entry.Audience); err != nil {
			return fmt.Errorf("unsupported cloud workload identity audience %q in %s: %w", entry.Audience, CloudWorkloadIdentityAudiencesEnvVar, err)
		}
		if len(validation.IsDNS1123Label(entry.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(entry.ServiceAccountName)) != 0 {
			return fmt.Errorf("%s entries require valid, exact Kubernetes namespace and service account names; wildcards are not supported", CloudWorkloadIdentityAudiencesEnvVar)
		}
		key := types.NamespacedName{Namespace: entry.Namespace, Name: entry.ServiceAccountName}
		if seen[key] {
			return fmt.Errorf("duplicate cloud workload identity audience mapping for %s", key)
		}
		seen[key] = true
	}
	return nil
}

// ResolveServiceAccountTokenProvider resolves a workload service account pod identity
// in the scalable object's namespace, including when a CTA is referenced. When
// serviceAccountName is omitted, it falls back to the scale target's pod template
// serviceAccountName (defaulting to "default"). When identityId is omitted, it uses
// the resolved ServiceAccount's iam.gke.io/gcp-service-account annotation if present,
// or direct Workload Identity Federation otherwise. The operator's exact
// (namespace, serviceAccountName) audience mapping and Kubernetes RBAC govern
// delegation; neither the audience nor the namespace comes from the TA/CTA.
func ResolveServiceAccountTokenProvider(
	ctx context.Context,
	kubeClient client.Client,
	podIdentity kedav1alpha1.AuthPodIdentity,
	podTemplateSpec *corev1.PodTemplateSpec,
	namespace string,
	acs *authentication.AuthClientSet,
) (kedav1alpha1.AuthPodIdentity, *scalersconfig.ServiceAccountTokenProvider, error) {
	if podIdentity.Provider != kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount {
		return podIdentity, nil, nil
	}

	// serviceAccountName and identityId from the TA/CTA are validated by
	// TriggerAuthenticationSpec.ValidateServiceAccountSelection in resolveAuthRef.
	var name string
	if podIdentity.ServiceAccountName != nil {
		name = *podIdentity.ServiceAccountName
	} else {
		if podTemplateSpec == nil {
			return podIdentity, nil, fmt.Errorf("podIdentity.provider %s requires podIdentity.serviceAccountName when the scale target does not define a pod template", podIdentity.Provider)
		}
		name = podTemplateSpec.Spec.ServiceAccountName
		if name == "" {
			name = defaultServiceAccount
		}
	}

	audience, err := workloadServiceAccountAudience(namespace, name)
	if err != nil {
		return podIdentity, nil, err
	}
	tokenAudience, _, err := gcp.WorkloadIdentityAudiences(audience)
	if err != nil {
		return podIdentity, nil, err
	}

	if kubeClient == nil {
		return podIdentity, nil, errors.New("kubernetes client is required to resolve workload service account")
	}
	serviceAccount := &corev1.ServiceAccount{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, serviceAccount); err != nil {
		return podIdentity, nil, fmt.Errorf("failed to get workload service account %s/%s: %w", namespace, name, err)
	}
	if annotatedIdentity, ok := serviceAccount.Annotations[kedav1alpha1.PodIdentityAnnotationGKE]; ok && podIdentity.IdentityID == nil {
		if !kedav1alpha1.IsValidGCPServiceAccountEmail(annotatedIdentity) {
			return podIdentity, nil, fmt.Errorf("service account %s/%s annotation %s must be a valid Google service account email", namespace, name, kedav1alpha1.PodIdentityAnnotationGKE)
		}
		podIdentity.IdentityID = &annotatedIdentity
	}
	podIdentity.ServiceAccountName = &name

	return podIdentity, &scalersconfig.ServiceAccountTokenProvider{
		Audience: audience,
		GetToken: func(ctx context.Context) (string, error) {
			return generateCloudWorkloadIdentityToken(ctx, name, namespace, tokenAudience, acs)
		},
	}, nil
}

// generateCloudWorkloadIdentityToken mints a Kubernetes assertion with tokenAudience,
// which is derived from the approved cloud federation audience.
func generateCloudWorkloadIdentityToken(ctx context.Context, serviceAccountName, namespace, tokenAudience string, acs *authentication.AuthClientSet) (string, error) {
	audiences := []string{tokenAudience}
	token, err := acs.CoreV1Interface.ServiceAccounts(namespace).CreateToken(ctx, serviceAccountName,
		&authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: new(cloudWorkloadIdentityTokenExpirySeconds),
			Audiences:         audiences,
		}}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to create cloud workload identity token for %s/%s: %w", namespace, serviceAccountName, err)
	}
	if token == nil || token.Status.Token == "" {
		return "", fmt.Errorf("token request for %s/%s returned an empty token", namespace, serviceAccountName)
	}
	if err := validateK8sSATokenAudiences([]byte(token.Status.Token), audiences); err != nil {
		return "", fmt.Errorf("invalid token returned for service account %s/%s: %w", namespace, serviceAccountName, err)
	}
	log.V(1).Info("Cloud workload identity token created successfully", "ServiceAccount.Namespace", namespace, "ServiceAccount.Name", serviceAccountName, "Token.Audiences", audiences)
	return token.Status.Token, nil
}

func workloadServiceAccountAudience(namespace, name string) (string, error) {
	for _, mapping := range globalConfig.CloudWorkloadIdentityAudiences {
		if mapping.Namespace == namespace && mapping.ServiceAccountName == name {
			return mapping.Audience, nil
		}
	}
	return "", fmt.Errorf("no configured cloud workload identity token audience for service account %s/%s in %s", namespace, name, CloudWorkloadIdentityAudiencesEnvVar)
}
