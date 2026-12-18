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

// Package scalerfilter restricts which scaler trigger types a KEDA instance
// accepts. It is shared by the operator, which refuses to build a filtered
// scaler, and the admission webhooks, which reject objects that reference one.
package scalerfilter

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/pflag"
	"go.uber.org/atomic"
)

const (
	// EnabledScalersFlag is the name of the allow-list flag.
	EnabledScalersFlag = "enabled-scalers"
	// DisabledScalersFlag is the name of the deny-list flag.
	DisabledScalersFlag = "disabled-scalers"
)

// Filter decides whether a scaler trigger type may be used. The zero value and
// a nil Filter allow every type.
type Filter struct {
	enabled  map[string]struct{}
	disabled map[string]struct{}
}

// New builds a Filter from an allow-list and a deny-list of trigger types.
// At most one of the lists may be non-empty, and every entry must be a known
// trigger type. Rejecting unknown names keeps a typo from silently leaving a
// scaler enabled.
func New(enabled, disabled []string) (*Filter, error) {
	enabled = normalize(enabled)
	disabled = normalize(disabled)

	if len(enabled) > 0 && len(disabled) > 0 {
		return nil, fmt.Errorf("--%s and --%s are mutually exclusive", EnabledScalersFlag, DisabledScalersFlag)
	}
	if err := validate(EnabledScalersFlag, enabled); err != nil {
		return nil, err
	}
	if err := validate(DisabledScalersFlag, disabled); err != nil {
		return nil, err
	}

	return &Filter{enabled: toSet(enabled), disabled: toSet(disabled)}, nil
}

// Active reports whether the filter restricts any trigger type.
func (f *Filter) Active() bool {
	return f != nil && (len(f.enabled) > 0 || len(f.disabled) > 0)
}

// Check returns an error when triggerType may not be used on this instance.
func (f *Filter) Check(triggerType string) error {
	if f == nil {
		return nil
	}
	if len(f.enabled) > 0 {
		if _, ok := f.enabled[triggerType]; !ok {
			return fmt.Errorf("scaler type %q is disabled on this KEDA instance: it is not listed in --%s", triggerType, EnabledScalersFlag)
		}
	}
	if _, ok := f.disabled[triggerType]; ok {
		return fmt.Errorf("scaler type %q is disabled on this KEDA instance: it is listed in --%s", triggerType, DisabledScalersFlag)
	}
	return nil
}

var current atomic.Pointer[Filter]

// Configure validates the given lists and installs the result as the
// process-wide filter used by Check.
func Configure(enabled, disabled []string) (*Filter, error) {
	f, err := New(enabled, disabled)
	if err != nil {
		return nil, err
	}
	current.Store(f)
	return f, nil
}

// ConfigureFromFlags is Configure for lists that were parsed from flags. It
// also rejects a flag that was passed without any trigger type, because that
// would silently leave every scaler enabled.
func ConfigureFromFlags(flags *pflag.FlagSet, enabled, disabled []string) (*Filter, error) {
	for flagName, types := range map[string][]string{EnabledScalersFlag: enabled, DisabledScalersFlag: disabled} {
		if flags.Changed(flagName) && len(normalize(types)) == 0 {
			return nil, fmt.Errorf("--%s is set but contains no scaler type", flagName)
		}
	}
	return Configure(enabled, disabled)
}

// Reset removes the process-wide filter so every trigger type is allowed.
func Reset() {
	current.Store(nil)
}

// Check returns an error when triggerType may not be used according to the
// process-wide filter.
func Check(triggerType string) error {
	return current.Load().Check(triggerType)
}

func normalize(types []string) []string {
	result := make([]string, 0, len(types))
	for _, t := range types {
		t = strings.TrimSpace(t)
		if t != "" && !slices.Contains(result, t) {
			result = append(result, t)
		}
	}
	return result
}

func validate(flagName string, types []string) error {
	var unknown []string
	for _, t := range types {
		if !slices.Contains(KnownTriggerTypes, t) {
			unknown = append(unknown, t)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("--%s contains unknown scaler type(s): %s", flagName, strings.Join(unknown, ", "))
	}
	return nil
}

func toSet(types []string) map[string]struct{} {
	set := make(map[string]struct{}, len(types))
	for _, t := range types {
		set[t] = struct{}{}
	}
	return set
}
