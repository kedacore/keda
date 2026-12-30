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

package scalerfilter

import (
	"slices"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	tests := []struct {
		name        string
		enabled     []string
		disabled    []string
		errContains string
		active      bool
	}{
		{name: "no lists allows everything"},
		{name: "empty entries are ignored", enabled: []string{"", " "}, disabled: []string{""}},
		{name: "allow-list", enabled: []string{"cpu", "memory"}, active: true},
		{name: "deny-list", disabled: []string{"kafka"}, active: true},
		{name: "entries are trimmed and deduplicated", disabled: []string{" kafka ", "kafka"}, active: true},
		{name: "both lists", enabled: []string{"cpu"}, disabled: []string{"kafka"}, errContains: "mutually exclusive"},
		{name: "unknown type in allow-list", enabled: []string{"cpu", "kafak"}, errContains: "--enabled-scalers contains unknown scaler type(s): kafak"},
		{name: "unknown type in deny-list", disabled: []string{"kafak", "nope"}, errContains: "--disabled-scalers contains unknown scaler type(s): kafak, nope"},
		{name: "type names are case-sensitive", disabled: []string{"Kafka"}, errContains: "unknown scaler type(s): Kafka"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := New(tt.enabled, tt.disabled)
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
				require.Nil(t, f)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.active, f.Active())
		})
	}
}

func TestFilterCheck(t *testing.T) {
	t.Run("nil filter allows everything", func(t *testing.T) {
		var f *Filter
		require.False(t, f.Active())
		require.NoError(t, f.Check("kafka"))
	})

	t.Run("allow-list rejects everything else", func(t *testing.T) {
		f, err := New([]string{"cpu", "prometheus"}, nil)
		require.NoError(t, err)
		require.NoError(t, f.Check("cpu"))
		require.NoError(t, f.Check("prometheus"))
		require.ErrorContains(t, f.Check("kafka"), `scaler type "kafka" is disabled on this KEDA instance: it is not listed in --enabled-scalers`)
		require.Error(t, f.Check("not-a-scaler"))
	})

	t.Run("deny-list rejects only listed types", func(t *testing.T) {
		f, err := New(nil, []string{"kafka", "external"})
		require.NoError(t, err)
		require.NoError(t, f.Check("cpu"))
		require.ErrorContains(t, f.Check("kafka"), `scaler type "kafka" is disabled on this KEDA instance: it is listed in --disabled-scalers`)
		require.Error(t, f.Check("external"))
		require.NoError(t, f.Check("external-push"))
	})
}

func TestConfigure(t *testing.T) {
	t.Cleanup(Reset)

	require.NoError(t, Check("kafka"))

	_, err := Configure(nil, []string{"kafka"})
	require.NoError(t, err)
	require.Error(t, Check("kafka"))
	require.NoError(t, Check("cpu"))

	// An invalid configuration must leave the installed filter untouched.
	_, err = Configure(nil, []string{"kafak"})
	require.Error(t, err)
	require.Error(t, Check("kafka"))

	Reset()
	require.NoError(t, Check("kafka"))
}

func TestKnownTriggerTypesSortedAndUnique(t *testing.T) {
	require.True(t, slices.IsSorted(KnownTriggerTypes), "KnownTriggerTypes must be sorted")
	require.Len(t, slices.Compact(slices.Clone(KnownTriggerTypes)), len(KnownTriggerTypes), "KnownTriggerTypes must not contain duplicates")
}

func TestConfigureFromFlags(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		errContains string
		disabled    string
	}{
		{name: "no flags"},
		{name: "deny-list", args: []string{"--disabled-scalers=kafka,external"}, disabled: "kafka"},
		{name: "repeated flag", args: []string{"--disabled-scalers=external", "--disabled-scalers=kafka"}, disabled: "kafka"},
		{name: "empty allow-list", args: []string{"--enabled-scalers="}, errContains: "--enabled-scalers is set but contains no scaler type"},
		{name: "allow-list with only separators", args: []string{"--enabled-scalers=,"}, errContains: "--enabled-scalers is set but contains no scaler type"},
		{name: "empty deny-list", args: []string{"--disabled-scalers="}, errContains: "--disabled-scalers is set but contains no scaler type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(Reset)
			var enabled, disabled []string
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			flags.StringSliceVar(&enabled, EnabledScalersFlag, nil, "")
			flags.StringSliceVar(&disabled, DisabledScalersFlag, nil, "")
			require.NoError(t, flags.Parse(tt.args))

			_, err := ConfigureFromFlags(flags, enabled, disabled)
			if tt.errContains != "" {
				require.ErrorContains(t, err, tt.errContains)
				return
			}
			require.NoError(t, err)
			if tt.disabled != "" {
				require.Error(t, Check(tt.disabled))
			}
		})
	}
}
