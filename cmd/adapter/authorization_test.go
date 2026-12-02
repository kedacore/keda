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

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapiserver "k8s.io/apiserver/pkg/server"
)

func TestConfigureMetricsAuthorization(t *testing.T) {
	requirements, err := labels.ParseToRequirements("scaledobject.keda.sh/name=so-1")
	require.NoError(t, err)
	for _, ignoreSelectors := range []bool{false, true} {
		name := "selectors preserved by default"
		if ignoreSelectors {
			name = "selectors omitted when enabled"
		}
		t.Run(name, func(t *testing.T) {
			called := false
			denied := errors.New("access denied")
			config := &genericapiserver.Config{}
			config.Authorization.Authorizer = authorizer.AuthorizerFunc(func(_ context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
				called = true
				got, err := attrs.GetLabelSelector()
				require.NoError(t, err)
				if ignoreSelectors {
					assert.Empty(t, got)
				} else {
					assert.Equal(t, labels.Requirements(requirements), got)
				}
				return authorizer.DecisionDeny, "forbidden", denied
			})
			configureMetricsAuthorization(config, ignoreSelectors)
			decision, reason, err := config.Authorization.Authorizer.Authorize(context.Background(), authorizer.AttributesRecord{
				Verb: "list", APIGroup: "external.metrics.k8s.io", ResourceRequest: true,
				LabelSelectorRequirements: requirements,
			})
			assert.True(t, called)
			assert.Equal(t, authorizer.DecisionDeny, decision)
			assert.Equal(t, "forbidden", reason)
			assert.ErrorIs(t, err, denied)
		})
	}
}

func TestConfigureMetricsAuthorizationWithoutAuthorizer(t *testing.T) {
	config := &genericapiserver.Config{}
	configureMetricsAuthorization(config, true)
	assert.Nil(t, config.Authorization.Authorizer)
}
