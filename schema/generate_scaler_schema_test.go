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
	"testing"

	"github.com/kedacore/keda/v2/pkg/scalers/scalersconfig"
)

func TestGetBuildScalerCallsResolvesSharedTypes(t *testing.T) {
	callers, err := getBuildScalerCalls("../pkg/scaling/scalers_builder.go")
	if err != nil {
		t.Fatal(err)
	}
	for scalerType, want := range map[string]string{
		scalersconfig.ExternalScalerType:     "NewExternalScaler",
		scalersconfig.ExternalPushScalerType: "NewExternalPushScaler",
		"cron":                               "NewCronScaler",
	} {
		if got := callers[scalerType]; got != want {
			t.Errorf("constructor for %s = %q, want %q", scalerType, got, want)
		}
	}
}
