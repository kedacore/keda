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

package util

import (
	"context"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apiserver/pkg/authorization/authorizer"
)

// NewSelectorlessAuthorizer omits label and field selectors when authorizing
// external-metric list requests, allowing HPAs to share cached access reviews.
// Only use this with authorization policies that do not depend on selectors.
// Request selectors still reach the metrics provider for filtering.
func NewSelectorlessAuthorizer(inner authorizer.Authorizer) authorizer.Authorizer {
	return selectorlessAuthorizer{inner}
}

type selectorlessAuthorizer struct {
	authorizer.Authorizer
}

func (a selectorlessAuthorizer) Authorize(ctx context.Context, attrs authorizer.Attributes) (authorizer.Decision, string, error) {
	if !attrs.IsResourceRequest() || attrs.GetAPIGroup() != "external.metrics.k8s.io" || attrs.GetVerb() != "list" {
		return a.Authorizer.Authorize(ctx, attrs)
	}
	return a.Authorizer.Authorize(ctx, selectorlessAttributes{attrs})
}

type selectorlessAttributes struct {
	authorizer.Attributes
}

func (selectorlessAttributes) GetFieldSelector() (fields.Requirements, error) { return nil, nil }

func (selectorlessAttributes) GetLabelSelector() (labels.Requirements, error) { return nil, nil }
