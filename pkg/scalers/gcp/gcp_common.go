package gcp

import (
	"context"
	"errors"
	"net/http"
	"os"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"

	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	"github.com/kedacore/keda/v2/pkg/metricscollector"
	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

var (
	GcpScopeMonitoringRead = "https://www.googleapis.com/auth/monitoring.read"

	ErrGoogleApplicationCrendentialsNotFound = errors.New("google application credentials not found")
)

// AuthMetadata holds the typed-config fields for GCP credential parameters.
// It is embedded in every GCP scaler metadata struct so that TypedConfig
// registers "credentials" and "credentialsFromEnvFile" as known parameters,
// preventing spurious "unmatched input property" warnings when
// KEDA_CHECK_UNEXPECTED_SCALERS_PARAMS is enabled.
type AuthMetadata struct {
	Credentials            string `keda:"name=credentials,            order=triggerMetadata;resolvedEnv, optional"`
	CredentialsFromEnvFile string `keda:"name=credentialsFromEnvFile, order=triggerMetadata;resolvedEnv, optional"`
}

type AuthorizationMetadata struct {
	GoogleApplicationCredentials     string
	GoogleApplicationCredentialsFile string
	PodIdentityProviderEnabled       bool
	ServiceAccountTokenProvider      *scalersconfig.ServiceAccountTokenProvider
	IdentityID                       string
}

// TokenSource returns credentials for the configured authentication method.
func (a *AuthorizationMetadata) TokenSource(ctx context.Context, scopes ...string) (oauth2.TokenSource, error) {
	if a.ServiceAccountTokenProvider != nil {
		return a.workloadIdentityTokenSource(ctx, scopes...)
	}
	if a.PodIdentityProviderEnabled {
		return google.DefaultTokenSource(ctx, scopes...)
	}

	if a.GoogleApplicationCredentials != "" {
		creds, err := google.CredentialsFromJSONWithType(ctx, []byte(a.GoogleApplicationCredentials), google.ServiceAccount, scopes...)
		if err != nil {
			return nil, err
		}

		return creds.TokenSource, nil
	}

	if a.GoogleApplicationCredentialsFile != "" {
		data, err := os.ReadFile(a.GoogleApplicationCredentialsFile)
		if err != nil {
			return nil, err
		}

		creds, err := google.CredentialsFromJSONWithType(ctx, data, google.ServiceAccount, scopes...)
		if err != nil {
			return nil, err
		}

		return creds.TokenSource, nil
	}

	return nil, ErrGoogleApplicationCrendentialsNotFound
}

func GetGCPAuthorization(config *scalersconfig.ScalerConfig) (*AuthorizationMetadata, error) {
	if err := config.PodIdentity.ValidateServiceAccountName(); err != nil {
		return nil, err
	}
	if config.PodIdentity.Provider == kedav1alpha1.PodIdentityProviderGCPWorkloadServiceAccount {
		if config.ServiceAccountTokenProvider == nil || config.ServiceAccountTokenProvider.GetToken == nil {
			return nil, errors.New("gcp-workload-service-account requires a resolved service account token provider")
		}
		auth := &AuthorizationMetadata{
			PodIdentityProviderEnabled:  true,
			ServiceAccountTokenProvider: config.ServiceAccountTokenProvider,
			IdentityID:                  config.PodIdentity.GetIdentityID(),
		}
		if _, err := auth.workloadIdentityConfig(); err != nil {
			return nil, err
		}
		return auth, nil
	}
	if config.PodIdentity.Provider == kedav1alpha1.PodIdentityProviderGCP {
		auth := &AuthorizationMetadata{PodIdentityProviderEnabled: true}
		return auth, nil
	}

	if creds := config.AuthParams["GoogleApplicationCredentials"]; creds != "" {
		return &AuthorizationMetadata{GoogleApplicationCredentials: creds}, nil
	}

	if creds := config.TriggerMetadata["credentialsFromEnv"]; creds != "" {
		return &AuthorizationMetadata{GoogleApplicationCredentials: config.ResolvedEnv[creds]}, nil
	}

	if credsFile := config.TriggerMetadata["credentialsFromEnvFile"]; credsFile != "" {
		return &AuthorizationMetadata{GoogleApplicationCredentialsFile: config.ResolvedEnv[credsFile]}, nil
	}

	return nil, ErrGoogleApplicationCrendentialsNotFound
}

// GRPCClientOptions returns the client options that instrument a Google Cloud
// gRPC client with KEDA's gRPC client metrics. Pass them to any Google SDK
// client constructor that dials over gRPC.
func GRPCClientOptions() []option.ClientOption {
	// Google's transport otherwise adds its own otelgrpc handler on the global
	// meter provider, double-counting RPCs alongside KEDA's handler.
	opts := []option.ClientOption{option.WithTelemetryDisabled()}
	for _, dialOption := range metricscollector.GRPCClientDialOptions() {
		opts = append(opts, option.WithGRPCDialOption(dialOption))
	}
	return opts
}

func GetGCPOAuth2HTTPTransport(config *scalersconfig.ScalerConfig, base http.RoundTripper, scopes ...string) (http.RoundTripper, error) {
	a, err := GetGCPAuthorization(config)
	if err != nil {
		return nil, err
	}

	ts, err := a.TokenSource(context.Background(), scopes...)
	if err != nil {
		return nil, err
	}

	return &oauth2.Transport{Source: ts, Base: base}, nil
}
