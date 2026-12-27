/*
Copyright 2024 The KEDA Authors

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

package scalersconfig

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
)

// TestBasicTypedConfig tests the basic types for typed config
func TestBasicTypedConfig(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"stringVal":       "value1",
			"intVal":          "1",
			"boolValFromEnv":  "boolVal",
			"floatValFromEnv": "floatVal",
		},
		ResolvedEnv: map[string]string{
			"boolVal":  "true",
			"floatVal": "1.1",
		},
		AuthParams: map[string]string{
			"auth": "authValue",
		},
	}

	type testStruct struct {
		TriggerIndex int
		StringVal    string  `keda:"name=stringVal, order=triggerMetadata"`
		IntVal       int     `keda:"name=intVal,    order=triggerMetadata"`
		BoolVal      bool    `keda:"name=boolVal,   order=resolvedEnv"`
		FloatVal     float64 `keda:"name=floatVal,  order=resolvedEnv"`
		AuthVal      string  `keda:"name=auth,      order=authParams"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	Expect(ts.StringVal).To(Equal("value1"))
	Expect(ts.IntVal).To(Equal(1))
	Expect(ts.BoolVal).To(BeTrue())
	Expect(ts.FloatVal).To(Equal(1.1))
	Expect(ts.AuthVal).To(Equal("authValue"))
}

// TestParsingOrder tests the parsing order
func TestParsingOrder(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"stringVal":       "value1",
			"intVal":          "1",
			"intValFromEnv":   "intVal",
			"floatVal":        "1.1",
			"floatValFromEnv": "floatVal",
		},
		ResolvedEnv: map[string]string{
			"stringVal": "value2",
			"intVal":    "2",
			"floatVal":  "2.2",
		},
	}

	type testStruct struct {
		TriggerIndex int
		StringVal    string  `keda:"name=stringVal, order=resolvedEnv;triggerMetadata"`
		IntVal       int     `keda:"name=intVal,    order=triggerMetadata;resolvedEnv"`
		FloatVal     float64 `keda:"name=floatVal,  order=resolvedEnv;triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	Expect(ts.StringVal).To(Equal("value1"))
	Expect(ts.IntVal).To(Equal(1))
	Expect(ts.FloatVal).To(Equal(2.2))
}

// TestOptional tests the optional tag
func TestOptional(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"stringVal": "value1",
		},
	}

	type testStruct struct {
		TriggerIndex       int
		StringVal          string `keda:"name=stringVal, order=triggerMetadata"`
		IntValOptional     int    `keda:"name=intVal,    order=triggerMetadata, optional"`
		IntValAlsoOptional int    `keda:"name=intVal,    order=triggerMetadata, optional=true"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	Expect(ts.StringVal).To(Equal("value1"))
	Expect(ts.IntValOptional).To(Equal(0))
	Expect(ts.IntValAlsoOptional).To(Equal(0))
}

// TestMissing tests the missing parameter for compulsory tag
func TestMissing(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{}

	type testStruct struct {
		TriggerIndex int
		StringVal    string `keda:"name=stringVal,  order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(MatchError(`missing required parameter "stringVal" in [triggerMetadata]`))
}

// TestDeprecatedAnnounce tests the deprecatedAnnounce tag
func TestDeprecatedAnnounce(t *testing.T) {
	RegisterTestingT(t)

	// Create a mock recorder to capture the event
	mockRecorder := &MockEventRecorder{}

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"oldParam": "value1",
		},
		Recorder:    mockRecorder,
		TriggerType: "testScaler",
	}

	type testStruct struct {
		TriggerIndex int
		OldParam     string `keda:"name=oldParam, order=triggerMetadata, deprecatedAnnounce=This parameter is deprecated and will be removed in - Use newParam instead"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.OldParam).To(Equal("value1"))

	// Verify that the deprecation event was recorded
	Expect(mockRecorder.EventCalled).To(BeTrue())
	Expect(mockRecorder.Message).To(Equal("scaler testScaler info: This parameter is deprecated and will be removed in - Use newParam instead"))
}

// TestDeprecated tests the deprecated tag
func TestDeprecated(t *testing.T) {
	RegisterTestingT(t)

	mockRecorder := &MockEventRecorder{}

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"oldParam": "value1",
		},
		Recorder:    mockRecorder,
		TriggerType: "testScaler",
	}

	type testStruct struct {
		TriggerIndex int
		OldParam     string `keda:"name=oldParam, order=triggerMetadata, deprecated=This parameter is deprecated and is removed - Use newParam instead"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(MatchError("scaler testScaler info: This parameter is deprecated and is removed - Use newParam instead"))
}

// TestDefaultValue tests the default tag
func TestDefaultValue(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"stringVal": "value1",
		},
	}

	type testStruct struct {
		TriggerIndex int
		BoolVal      bool   `keda:"name=boolVal,    order=triggerMetadata, optional, default=true"`
		StringVal    string `keda:"name=stringVal,  order=triggerMetadata, optional, default=d"`
		StringVal2   string `keda:"name=stringVal2, order=triggerMetadata, optional, default=d"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	Expect(ts.BoolVal).To(Equal(true))
	Expect(ts.StringVal).To(Equal("value1"))
	Expect(ts.StringVal2).To(Equal("d"))
}

// TestMap tests the map type
func TestMap(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"mapVal": "key1=1,key2=2",
		},
	}

	type testStruct struct {
		TriggerIndex int
		MapVal       map[string]int `keda:"name=mapVal, order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.MapVal).To(HaveLen(2))
	Expect(ts.MapVal["key1"]).To(Equal(1))
	Expect(ts.MapVal["key2"]).To(Equal(2))
}

// TestMapValueWithKeyValSeparator tests that map values may contain the key/value separator
func TestMapValueWithKeyValSeparator(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"mapVal": "X-Api-Key=abc=def==,Cookie=session=abc,plain=value",
		},
	}

	type testStruct struct {
		TriggerIndex int
		MapVal       map[string]string `keda:"name=mapVal, order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.MapVal).To(HaveLen(3))
	Expect(ts.MapVal["X-Api-Key"]).To(Equal("abc=def=="))
	Expect(ts.MapVal["Cookie"]).To(Equal("session=abc"))
	Expect(ts.MapVal["plain"]).To(Equal("value"))
}

// TestMapWithoutKeyValSeparator tests that a map entry missing the key/value separator is still rejected
func TestMapWithoutKeyValSeparator(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"mapVal": "key1=value1,key2",
		},
	}

	type testStruct struct {
		TriggerIndex int
		MapVal       map[string]string `keda:"name=mapVal, order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(MatchError(ContainSubstring(`expected format key=value, got "key2"`)))
}

// TestSlice tests the slice type
func TestSlice(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"sliceVal":                   "1,2,3",
			"sliceValWithSpaces":         "1, 2, 3",
			"sliceValWithOtherSeparator": "1;2;3",
		},
	}

	type testStruct struct {
		TriggerIndex               int
		SliceVal                   []int `keda:"name=sliceVal, order=triggerMetadata"`
		SliceValWithSpaces         []int `keda:"name=sliceValWithSpaces, order=triggerMetadata"`
		SliceValWithOtherSeparator []int `keda:"name=sliceValWithOtherSeparator, order=triggerMetadata, separator=;"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.SliceVal).To(HaveLen(3))
	Expect(ts.SliceVal[0]).To(Equal(1))
	Expect(ts.SliceVal[1]).To(Equal(2))
	Expect(ts.SliceVal[2]).To(Equal(3))
	Expect(ts.SliceValWithSpaces).To(HaveLen(3))
	Expect(ts.SliceValWithSpaces[0]).To(Equal(1))
	Expect(ts.SliceValWithSpaces[1]).To(Equal(2))
	Expect(ts.SliceValWithSpaces[2]).To(Equal(3))
	Expect(ts.SliceValWithOtherSeparator).To(HaveLen(3))
	Expect(ts.SliceValWithOtherSeparator[0]).To(Equal(1))
	Expect(ts.SliceValWithOtherSeparator[1]).To(Equal(2))
	Expect(ts.SliceValWithOtherSeparator[2]).To(Equal(3))
}

// TestEnum tests the enum type
func TestEnum(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"enumVal":   "value1",
			"enumSlice": "value1, value2",
		},
	}

	type testStruct struct {
		TriggerIndex int
		EnumVal      string   `keda:"name=enumVal,   order=triggerMetadata, enum=value1;value2"`
		EnumSlice    []string `keda:"name=enumSlice, order=triggerMetadata, enum=value1;value2, optional"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.EnumVal).To(Equal("value1"))
	Expect(ts.EnumSlice).To(HaveLen(2))
	Expect(ts.EnumSlice).To(ConsistOf("value1", "value2"))

	sc2 := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"enumVal": "value3",
		},
	}

	ts2 := testStruct{}
	err = sc2.TypedConfig(&ts2)
	Expect(err).To(MatchError(`parameter "enumVal" value "value3" must be one of [value1 value2]`))
}

// TestExclusive tests the exclusiveSet type
func TestExclusive(t *testing.T) {
	RegisterTestingT(t)

	type testStruct struct {
		TriggerIndex int
		IntVal       []int `keda:"name=intVal, order=triggerMetadata, exclusiveSet=1;4;5"`
	}

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"intVal": "1,2,3",
		},
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	sc2 := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"intVal": "1,4",
		},
	}

	ts2 := testStruct{}
	err = sc2.TypedConfig(&ts2)
	Expect(err).To(MatchError(`parameter "intVal" value "1,4" must contain only one of [1 4 5]`))
}

// TestURLValues tests the url.Values type
func TestURLValues(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"endpointParams": "key1=value1&key2=value2&key1=value3",
		},
	}

	type testStruct struct {
		TriggerIndex   int
		EndpointParams url.Values `keda:"name=endpointParams, order=authParams"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.EndpointParams).To(HaveLen(2))
	Expect(ts.EndpointParams).To(HaveKey("key1"))
	Expect(ts.EndpointParams).To(HaveKey("key2"))
	Expect(ts.EndpointParams["key1"]).To(ConsistOf("value1", "value3"))
	Expect(ts.EndpointParams["key2"]).To(ConsistOf("value2"))
}

// TestGenericMap tests the generic map type that is structurally similar to url.Values
func TestGenericMap(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"endpointParams": "key1=value1,key2=value2,key3=value3",
		},
	}

	// structurally similar to url.Values but should behave as generic map
	type testStruct struct {
		TriggerIndex   int
		EndpointParams map[string][]string `keda:"name=endpointParams, order=authParams"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.EndpointParams).To(HaveLen(3))
	Expect(ts.EndpointParams).To(HaveKey("key1"))
	Expect(ts.EndpointParams).To(HaveKey("key2"))
	Expect(ts.EndpointParams).To(HaveKey("key3"))
	Expect(ts.EndpointParams["key1"]).To(ConsistOf("value1"))
	Expect(ts.EndpointParams["key2"]).To(ConsistOf("value2"))
	Expect(ts.EndpointParams["key3"]).To(ConsistOf("value3"))
}

// TestNestedStruct tests the nested struct type
func TestNestedStruct(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"username": "user",
			"password": "pass",
		},
	}

	type basicAuth struct {
		Username string `keda:"name=username, order=authParams"`
		Password string `keda:"name=password, order=authParams"`
	}

	type testStruct struct {
		TriggerIndex int
		BA           basicAuth `keda:""`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.BA.Username).To(Equal("user"))
	Expect(ts.BA.Password).To(Equal("pass"))
}

// TestEmbeddedStruct tests the embedded struct type
func TestEmbeddedStruct(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"username": "user",
			"password": "pass",
		},
	}

	type testStruct struct {
		TriggerIndex int
		BasicAuth    struct {
			Username string `keda:"name=username, order=authParams"`
			Password string `keda:"name=password, order=authParams"`
		} `keda:""`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.BasicAuth.Username).To(Equal("user"))
	Expect(ts.BasicAuth.Password).To(Equal("pass"))
}

// TestWrongNestedStruct tests the wrong nested type
func TestWrongNestedStruct(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"username": "user",
			"password": "pass",
		},
	}

	type testStruct struct {
		TriggerIndex int
		WrongNesting int `keda:""`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(MatchError(`nested parameter "WrongNesting" must be a struct, has kind "int"`))
}

// TestNestedOptional tests the nested optional type
func TestNestedOptional(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"username": "user",
		},
	}

	type basicAuth struct {
		Username                   string `keda:"name=username, order=authParams"`
		Password                   string `keda:"name=password, order=authParams, optional"`
		AlsoOptionalThanksToParent string `keda:"name=optional, order=authParams"`
	}

	type testStruct struct {
		TriggerIndex int
		BA           basicAuth `keda:"optional"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.BA.Username).To(Equal("user"))
	Expect(ts.BA.Password).To(Equal(""))
	Expect(ts.BA.AlsoOptionalThanksToParent).To(Equal(""))
}

// TestNestedPointer tests the nested pointer type
func TestNestedPointer(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		AuthParams: map[string]string{
			"username": "user",
			"password": "pass",
		},
	}

	type basicAuth struct {
		Username string `keda:"name=username, order=authParams"`
		Password string `keda:"name=password, order=authParams"`
	}

	type testStruct struct {
		TriggerIndex int
		BA           *basicAuth `keda:""`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.BA).ToNot(BeNil())
	Expect(ts.BA.Username).To(Equal("user"))
	Expect(ts.BA.Password).To(Equal("pass"))
}

// TestNoParsingOrder tests when no parsing order is provided
func TestNoParsingOrder(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"strVal":     "value1",
			"defaultVal": "value2",
		},
	}

	type testStructMissing struct {
		TriggerIndex int
		StrVal       string `keda:"name=strVal, enum=value1;value2"`
	}
	tsm := testStructMissing{}
	err := sc.TypedConfig(&tsm)
	Expect(err).To(MatchError(ContainSubstring(`missing required parameter "strVal", no 'order' tag, provide any from [authParams resolvedEnv triggerMetadata]`)))

	type testStructDefault struct {
		TriggerIndex int
		DefaultVal   string `keda:"name=defaultVal, default=dv"`
	}
	tsd := testStructDefault{}
	err = sc.TypedConfig(&tsd)
	Expect(err).To(BeNil())
	Expect(tsd.DefaultVal).To(Equal("dv"))

	type testStructDefaultMissing struct {
		TriggerIndex int
		DefaultVal2  string `keda:"name=defaultVal2, default=dv"`
	}
	tsdm := testStructDefaultMissing{}
	err = sc.TypedConfig(&tsdm)
	Expect(err).To(BeNil())
	Expect(tsdm.DefaultVal2).To(Equal("dv"))
}

// TestRange tests the range param
func TestRange(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"range":       "5-10",
			"multiRange":  "5-10, 15-20",
			"dottedRange": "2..7",
			"wrongRange":  "5..3",
		},
	}

	type testStruct struct {
		TriggerIndex int
		Range        []int `keda:"name=range,       order=triggerMetadata, range=-"`
		MultiRange   []int `keda:"name=multiRange,  order=triggerMetadata, range"`
		DottedRange  []int `keda:"name=dottedRange, order=triggerMetadata, range=.."`
		WrongRange   []int `keda:"name=wrongRange,  order=triggerMetadata, range=.."`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.Range).To(HaveLen(6))
	Expect(ts.Range).To(ConsistOf(5, 6, 7, 8, 9, 10))
	Expect(ts.MultiRange).To(HaveLen(12))
	Expect(ts.MultiRange).To(ConsistOf(5, 6, 7, 8, 9, 10, 15, 16, 17, 18, 19, 20))
	Expect(ts.DottedRange).To(HaveLen(6))
	Expect(ts.DottedRange).To(ConsistOf(2, 3, 4, 5, 6, 7))
	Expect(ts.WrongRange).To(HaveLen(0))
}

// TestMultiName tests the multi name param
func TestMultiName(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"property1": "aaa",
		},
	}

	sc2 := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"property2": "bbb",
		},
	}

	type testStruct struct {
		TriggerIndex int
		Property     string `keda:"name=property1;property2, order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.Property).To(Equal("aaa"))

	err = sc2.TypedConfig(&ts)
	Expect(err).To(BeNil())
	Expect(ts.Property).To(Equal("bbb"))
}

// TestDurationParsing tests the time.Duration parsing for both string and numeric values
func TestDurationParsing(t *testing.T) {
	RegisterTestingT(t)

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"timeoutNumeric":  "1000", // milliseconds as number
			"timeoutDuration": "30s",  // duration string
			"timeoutZero":     "0",    // edge case
		},
	}

	type testStruct struct {
		TriggerIndex    int
		TimeoutNumeric  time.Duration `keda:"name=timeoutNumeric,  order=triggerMetadata"`
		TimeoutDuration time.Duration `keda:"name=timeoutDuration, order=triggerMetadata"`
		TimeoutZero     time.Duration `keda:"name=timeoutZero,     order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	Expect(ts.TimeoutNumeric).To(Equal(1000 * time.Millisecond))
	Expect(ts.TimeoutDuration).To(Equal(30 * time.Second))
	Expect(ts.TimeoutZero).To(Equal(0 * time.Millisecond))
}

// TestUnexpectedOptional tests the unexpected optional input
func TestUnexpectedOptional(t *testing.T) {
	RegisterTestingT(t)
	checkUnexpectedParamEnabled = true

	// Create a mock recorder to capture the event
	mockRecorder := &MockEventRecorder{Messages: make([]string, 0)}

	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"stringVal":     "value1",
			"nestVal":       "nestVal",
			"notexistVal":   "aaa",
			"notValFromEnv": "bbb",
		},
		ResolvedEnv: map[string]string{
			"bbb": "1.1",
		},
		Recorder:    mockRecorder,
		TriggerType: "testScaler",
	}
	type nestStruct struct {
		Nest string `keda:"name=nestVal, order=triggerMetadata"`
	}

	type testStruct struct {
		TriggerIndex int
		BA           nestStruct `keda:""`
		StringVal    string     `keda:"name=stringVal, order=triggerMetadata"`
	}

	ts := testStruct{}
	err := sc.TypedConfig(&ts)
	Expect(err).To(BeNil())

	// Verify that the event was recorded
	Expect(mockRecorder.EventCalled).To(BeTrue())
	Expect(mockRecorder.Messages).To(HaveLen(2))
	// Check that both expected messages are present (order doesn't matter)
	Expect(mockRecorder.Messages).To(ContainElement("Unmatched input property notexistVal in scaler testScaler"))
	Expect(mockRecorder.Messages).To(ContainElement("Unmatched input property notValFromEnv in scaler testScaler"))
}

// TestNestedOptionalParamNamesPropagate verifies that when a scaler embeds an optional nested struct (e.g. *authentication.Config), the field names declared inside that nested struct count as parsed for the parent.
func TestNestedOptionalParamNamesPropagate(t *testing.T) {
	RegisterTestingT(t)
	prev := checkUnexpectedParamEnabled
	checkUnexpectedParamEnabled = true
	defer func() { checkUnexpectedParamEnabled = prev }()

	type nestedAuth struct {
		Modes []string `keda:"name=authModes;authMode, order=triggerMetadata, optional"`
		Token string   `keda:"name=token,              order=authParams,      optional"`
	}
	type scalerStruct struct {
		TriggerIndex int
		Auth         *nestedAuth `keda:"optional"`
		Other        string      `keda:"name=other, order=triggerMetadata"`
	}

	mockRec := &MockEventRecorder{Messages: make([]string, 0)}
	sc := &ScalerConfig{
		TriggerMetadata: map[string]string{
			"authModes": "bearer",
			"other":     "x",
		},
		AuthParams:  map[string]string{"token": "abc"},
		Recorder:    mockRec,
		TriggerType: "fakeScaler",
	}

	s := scalerStruct{}
	err := sc.TypedConfig(&s)
	Expect(err).To(BeNil())
	Expect(mockRec.Messages).To(BeEmpty(), "authModes was matched via the nested struct, no warnings expected")
}

// MockEventRecorder is a mock implementation of record.EventRecorder
type MockEventRecorder struct {
	EventCalled bool
	Message     string
	Messages    []string
}

func (m *MockEventRecorder) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any) {
	m.EventCalled = true
	m.Message = fmt.Sprintf(note, args...)
	m.Messages = append(m.Messages, m.Message)
}

func (m *MockEventRecorder) WithLogger(logger klog.Logger) events.EventRecorderLogger {
	return m
}
