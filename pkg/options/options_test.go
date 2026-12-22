/*
Copyright 2026 The Kubernetes resource-state-metrics Authors.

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

package options

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"
)

func TestParse_IndependentInputs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		mainPort   int
		selfPort   int
		kubeconfig string
		masterURL  string
	}{
		{
			name:     "defaults",
			mainPort: 9999,
			selfPort: 9998,
		},
		{
			name:     "environment overrides defaults",
			env:      map[string]string{"RSM_MAIN_PORT": "1234", "RSM_SELF_PORT": "5678"},
			mainPort: 1234,
			selfPort: 5678,
		},
		{
			name:       "command line overrides environment",
			args:       []string{"--main-port=4242"},
			env:        map[string]string{"RSM_MAIN_PORT": "1234"},
			mainPort:   4242,
			selfPort:   9998,
			kubeconfig: "",
		},
		{
			name:       "direct environment defaults",
			env:        map[string]string{"KUBECONFIG": "/tmp/kubeconfig", "KUBERNETES_MASTER": "https://k8s.example"},
			mainPort:   9999,
			selfPort:   9998,
			kubeconfig: "/tmp/kubeconfig",
			masterURL:  "https://k8s.example",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := Parse(testCase.args, mapEnv(testCase.env))
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}

			if *got.MainPort != testCase.mainPort {
				t.Errorf("MainPort = %d, want %d", *got.MainPort, testCase.mainPort)
			}

			if *got.SelfPort != testCase.selfPort {
				t.Errorf("SelfPort = %d, want %d", *got.SelfPort, testCase.selfPort)
			}

			if *got.Kubeconfig != testCase.kubeconfig {
				t.Errorf("Kubeconfig = %q, want %q", *got.Kubeconfig, testCase.kubeconfig)
			}

			if *got.MasterURL != testCase.masterURL {
				t.Errorf("MasterURL = %q, want %q", *got.MasterURL, testCase.masterURL)
			}
		})
	}
}

func TestParse_ExplicitDefaultFlagOverridesEnvironment(t *testing.T) {
	t.Parallel()

	got, err := Parse([]string{"--main-port=9999"}, mapEnv(map[string]string{"RSM_MAIN_PORT": "1234"}))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	if *got.MainPort != 9999 {
		t.Fatalf("MainPort = %d, want explicitly supplied default 9999", *got.MainPort)
	}
}

func TestParse_ValidationErrorsIdentifySourceAndAggregate(t *testing.T) {
	t.Parallel()

	_, err := Parse(
		[]string{"--cel-timeout-seconds=0"},
		mapEnv(map[string]string{
			"RSM_STARLARK_MAX_STEPS":       "99",
			"RSM_STARLARK_TIMEOUT_SECONDS": "61",
			"RSM_RATIO_GOMEMLIMIT":         "NaN",
		}),
	)
	if err == nil {
		t.Fatal("Parse() error = nil, want validation errors")
	}

	for _, want := range []string{
		"command-line flag --cel-timeout-seconds",
		"environment variable RSM_STARLARK_MAX_STEPS",
		"environment variable RSM_STARLARK_TIMEOUT_SECONDS",
		"environment variable RSM_RATIO_GOMEMLIMIT",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Parse() error %q does not contain %q", err, want)
		}
	}
}

func TestParse_EnvironmentParseErrorsIdentifySourceAndAggregate(t *testing.T) {
	t.Parallel()

	_, err := Parse(nil, mapEnv(map[string]string{
		"RSM_MAIN_PORT": "not-a-port",
		"RSM_SELF_PORT": "also-not-a-port",
	}))
	if err == nil {
		t.Fatal("Parse() error = nil, want environment parsing errors")
	}

	for _, want := range []string{"environment variable RSM_MAIN_PORT", "environment variable RSM_SELF_PORT"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Parse() error %q does not contain %q", err, want)
		}
	}
}

func TestParse_EnvironmentOverridesConfiguredFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		want int
	}{
		{name: "environment value", want: 4},
		{name: "explicit command line wins", args: []string{"--v=5"}, want: 5},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var verbosity int

			_, err := Parse(testCase.args, mapEnv(map[string]string{"RSM_V": "4"}), func(fs *flag.FlagSet) {
				fs.IntVar(&verbosity, "v", 0, "verbosity")
			})
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}

			if verbosity != testCase.want {
				t.Errorf("verbosity = %d, want %d", verbosity, testCase.want)
			}
		})
	}
}

func TestParse_FailedConversionsDoNotCauseRangeValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantSource string
	}{
		{
			name:       "command-line conversion",
			args:       []string{"--cel-timeout-seconds=not-an-int"},
			wantSource: "command-line arguments",
		},
		{
			name:       "environment conversion",
			env:        map[string]string{"RSM_CEL_TIMEOUT_SECONDS": "not-an-int"},
			wantSource: "environment variable RSM_CEL_TIMEOUT_SECONDS",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse(testCase.args, mapEnv(testCase.env))
			if err == nil {
				t.Fatal("Parse() error = nil, want conversion error")
			}

			if !strings.Contains(err.Error(), testCase.wantSource) {
				t.Errorf("Parse() error %q does not contain %q", err, testCase.wantSource)
			}

			if strings.Contains(err.Error(), "default value") || strings.Contains(err.Error(), "must be between") {
				t.Errorf("Parse() error contains a misleading range validation: %v", err)
			}
		})
	}
}

func TestParse_HelpShowsDefaultsForValidatedFlags(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer

	_, err := Parse([]string{"--help"}, mapEnv(nil), func(flagSet *flag.FlagSet) {
		flagSet.SetOutput(&output)
	})
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("Parse() error = %v, want flag.ErrHelp", err)
	}

	help := output.String()
	for _, testCase := range []struct {
		name         string
		defaultValue string
	}{
		{name: cardinalityWarningRatioFlagName, defaultValue: "0.8"},
		{name: celTimeoutFlagName, defaultValue: "5"},
		{name: ratioGOMEMLIMITFlagName, defaultValue: "0.9"},
		{name: starlarkTimeoutFlagName, defaultValue: "5"},
		{name: starlarkMaxStepsFlagName, defaultValue: "100000"},
	} {
		flagPosition := strings.Index(help, "-"+testCase.name)
		if flagPosition < 0 {
			t.Errorf("help output does not contain --%s", testCase.name)

			continue
		}

		flagBlock := help[flagPosition:]
		if nextFlag := strings.Index(flagBlock, "\n  -"); nextFlag >= 0 {
			flagBlock = flagBlock[:nextFlag]
		}

		if !strings.Contains(flagBlock, "(default "+testCase.defaultValue+")") {
			t.Errorf("help output for --%s omits its default %q: %s", testCase.name, testCase.defaultValue, flagBlock)
		}
	}

	if strings.Contains(help, "panic calling String method") {
		t.Errorf("help output contains a String-method panic: %s", help)
	}
}

func TestParse_FlagSetConfigurerAndParseErrors(t *testing.T) {
	t.Parallel()

	var configured string

	got, err := Parse(
		[]string{"--application-flag=value"},
		mapEnv(nil),
		func(fs *flag.FlagSet) { fs.StringVar(&configured, "application-flag", "", "application test flag") },
	)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	if configured != "value" {
		t.Errorf("configured flag = %q, want %q", configured, "value")
	}

	if got == nil {
		t.Fatal("Parse() returned nil Options")
	}

	_, err = Parse([]string{"--not-a-real-flag"}, mapEnv(nil))
	if err == nil || !strings.Contains(err.Error(), "command-line arguments") {
		t.Fatalf("Parse() error = %v, want command-line parse error", err)
	}

	if errors.Is(err, flag.ErrHelp) {
		t.Fatalf("unknown flag error unexpectedly matches flag.ErrHelp: %v", err)
	}
}

func mapEnv(values map[string]string) EnvLookup {
	return func(key string) (string, bool) {
		value, ok := values[key]

		return value, ok
	}
}

func TestValidateFlag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		flag    string
		value   string
		wantErr string
	}{
		// cel-timeout-seconds
		{name: "cel timeout valid", flag: celTimeoutFlagName, value: "10", wantErr: ""},
		{name: "cel timeout lower bound", flag: celTimeoutFlagName, value: "1", wantErr: ""},
		{name: "cel timeout upper bound", flag: celTimeoutFlagName, value: "300", wantErr: ""},
		{name: "cel timeout zero", flag: celTimeoutFlagName, value: "0", wantErr: "must be between 1 and 300"},
		{name: "cel timeout negative", flag: celTimeoutFlagName, value: "-1", wantErr: "must be between 1 and 300"},
		{name: "cel timeout too large", flag: celTimeoutFlagName, value: "301", wantErr: "must be between 1 and 300"},
		{name: "cel timeout not a number", flag: celTimeoutFlagName, value: "abc", wantErr: "invalid value"},

		// cardinality-warning-ratio
		{name: "ratio valid", flag: cardinalityWarningRatioFlagName, value: "0.8", wantErr: ""},
		{name: "ratio zero", flag: cardinalityWarningRatioFlagName, value: "0", wantErr: ""},
		{name: "ratio one", flag: cardinalityWarningRatioFlagName, value: "1.0", wantErr: ""},
		{name: "ratio negative", flag: cardinalityWarningRatioFlagName, value: "-0.1", wantErr: "must be between 0.0 and 1.0"},
		{name: "ratio too large", flag: cardinalityWarningRatioFlagName, value: "1.1", wantErr: "must be between 0.0 and 1.0"},
		{name: "ratio not a number", flag: cardinalityWarningRatioFlagName, value: "abc", wantErr: "invalid value"},
		{name: "ratio NaN", flag: cardinalityWarningRatioFlagName, value: "NaN", wantErr: "must be between 0.0 and 1.0"},

		// ratio-gomemlimit
		{name: "gomemlimit ratio valid", flag: ratioGOMEMLIMITFlagName, value: "0.9", wantErr: ""},
		{name: "gomemlimit ratio one", flag: ratioGOMEMLIMITFlagName, value: "1", wantErr: ""},
		{name: "gomemlimit ratio zero", flag: ratioGOMEMLIMITFlagName, value: "0", wantErr: "must be greater than 0.0"},
		{name: "gomemlimit ratio too large", flag: ratioGOMEMLIMITFlagName, value: "1.5", wantErr: "must be greater than 0.0"},
		{name: "gomemlimit ratio NaN", flag: ratioGOMEMLIMITFlagName, value: "NaN", wantErr: "must be greater than 0.0"},
		{name: "gomemlimit ratio not a number", flag: ratioGOMEMLIMITFlagName, value: "abc", wantErr: "invalid value"},

		// starlark-timeout-seconds
		{name: "starlark timeout valid", flag: starlarkTimeoutFlagName, value: "5", wantErr: ""},
		{name: "starlark timeout lower bound", flag: starlarkTimeoutFlagName, value: "1", wantErr: ""},
		{name: "starlark timeout upper bound", flag: starlarkTimeoutFlagName, value: "60", wantErr: ""},
		{name: "starlark timeout zero", flag: starlarkTimeoutFlagName, value: "0", wantErr: "must be between 1 and 60"},
		{name: "starlark timeout too large", flag: starlarkTimeoutFlagName, value: "61", wantErr: "must be between 1 and 60"},
		{name: "starlark timeout not a number", flag: starlarkTimeoutFlagName, value: "abc", wantErr: "invalid value"},

		// starlark-max-steps
		{name: "starlark steps valid", flag: starlarkMaxStepsFlagName, value: "1000", wantErr: ""},
		{name: "starlark steps at minimum", flag: starlarkMaxStepsFlagName, value: "100", wantErr: ""},
		{name: "starlark steps below minimum", flag: starlarkMaxStepsFlagName, value: "99", wantErr: "must be at least"},
		{name: "starlark steps not a number", flag: starlarkMaxStepsFlagName, value: "abc", wantErr: "invalid value"},

		// unknown flag passthrough
		{name: "unknown flag returns nil", flag: "unknown-flag", value: "anything", wantErr: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := validateFlag(testCase.flag, testCase.value)

			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("validateFlag(%q, %q) unexpected error: %v", testCase.flag, testCase.value, err)
				}

				return
			}

			if err == nil {
				t.Fatalf("validateFlag(%q, %q) = nil, want error containing %q", testCase.flag, testCase.value, testCase.wantErr)
			}

			if !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("validateFlag(%q, %q) error = %q, want containing %q", testCase.flag, testCase.value, err, testCase.wantErr)
			}
		})
	}
}
