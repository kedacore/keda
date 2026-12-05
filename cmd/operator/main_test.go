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
	"time"
)

func TestResolveScaleLoopJitterMax(t *testing.T) {
	tests := []struct {
		name       string
		envValue   string
		flagValue  time.Duration
		flagWasSet bool
		want       time.Duration
		wantErr    bool
	}{
		{name: "defaults to disabled", envValue: "", want: 0},
		{name: "reads duration from environment", envValue: "15s", want: 15 * time.Second},
		{name: "explicit flag takes precedence over environment", envValue: "20s", flagValue: 3 * time.Second, flagWasSet: true, want: 3 * time.Second},
		{name: "explicit zero flag disables environment jitter", envValue: "20s", flagWasSet: true, want: 0},
		{name: "valid flag takes precedence over invalid environment", envValue: "not-a-duration", flagValue: 3 * time.Second, flagWasSet: true, want: 3 * time.Second},
		{name: "invalid environment duration is rejected", envValue: "not-a-duration", wantErr: true},
		{name: "negative environment duration is rejected", envValue: "-1s", wantErr: true},
		{name: "negative flag duration is rejected", flagValue: -time.Second, flagWasSet: true, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KEDA_SCALE_LOOP_JITTER_MAX", test.envValue)
			got, err := resolveScaleLoopJitterMax(test.flagValue, test.flagWasSet)
			if test.wantErr {
				if err == nil {
					t.Fatal("expected invalid scale-loop jitter configuration to be rejected")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected configuration error: %v", err)
			}
			if got != test.want {
				t.Fatalf("resolved jitter maximum = %s, want %s", got, test.want)
			}
		})
	}
}
