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
	"errors"
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	cardinalityWarningRatioFlagName    = "cardinality-warning-ratio"
	celCostLimitFlagName               = "cel-cost-limit"
	celTimeoutFlagName                 = "cel-timeout-seconds"
	globalCardinalityLimitFlagName     = "global-cardinality-limit"
	kubeconfigFlagName                 = "kubeconfig"
	mainHostFlagName                   = "main-host"
	mainPortFlagName                   = "main-port"
	masterURLFlagName                  = "master"
	ratioGOMEMLIMITFlagName            = "ratio-gomemlimit"
	resourceCardinalityDefaultFlagName = "resource-cardinality-default"
	selfHostFlagName                   = "self-host"
	selfPortFlagName                   = "self-port"
	starlarkMaxStepsFlagName           = "starlark-max-steps"
	starlarkTimeoutFlagName            = "starlark-timeout-seconds"
	versionFlagName                    = "version"
	workersFlagName                    = "workers"

	CELDefaultCostLimit               = 1e5
	CELDefaultTimeout                 = 5
	DefaultGlobalCardinalityLimit     = 0      // unlimited
	DefaultListenHost                 = "::"   // any IPv4/6 host address
	DefaultResourceCardinalityDefault = 100000 // total allowed samples per RMM
	DefaultCardinalityWarningRatio    = 0.8
	StarlarkDefaultMaxSteps           = 100000
	StarlarkDefaultTimeout            = 5
	defaultMainPort                   = 9999
	defaultSelfPort                   = 9998

	minStarlarkMaxSteps = 100
)

// EnvLookup looks up one environment variable.
type EnvLookup func(string) (string, bool)

// FlagSetConfigurer registers additional CLI flags on the parser's fresh flag set.
// It allows the application to add its own flags without using flag.CommandLine.
type FlagSetConfigurer func(*flag.FlagSet)

// Options represents the command-line options.
type Options struct {
	CardinalityWarningRatio    *float64
	CELCostLimit               *uint64
	CELTimeout                 *int
	GlobalCardinalityLimit     *int64
	Kubeconfig                 *string
	MainHost                   *string
	MainPort                   *int
	MasterURL                  *string
	RatioGOMEMLIMIT            *float64
	ResourceCardinalityDefault *int64
	SelfHost                   *string
	SelfPort                   *int
	StarlarkMaxSteps           *int
	StarlarkTimeout            *int
	Version                    *bool
	Workers                    *int
}

// Parse parses args and applies environment overrides to a new Options value.
// Explicit CLI flags take precedence over RSM_* variables, which take precedence
// over defaults. The lookup function is also used for KUBECONFIG and
// KUBERNETES_MASTER, which provide the defaults for their corresponding flags.
//
// Optional configurers can register application-specific flags on the fresh
// FlagSet before parsing. A configurer may still bind flags to external state;
// for example, klog.InitFlags binds process-global logging settings, so it
// should only be used for the production parse and does not isolate those
// settings across Parse calls. Parse does not read process arguments or
// environment variables unless the caller explicitly supplies those inputs.
func Parse(args []string, lookupEnv EnvLookup, configurers ...FlagSetConfigurer) (*Options, error) {
	if lookupEnv == nil {
		lookupEnv = func(string) (string, bool) { return "", false }
	}

	flagSet := flag.NewFlagSet("resource-state-metrics", flag.ContinueOnError)

	for _, configure := range configurers {
		if configure != nil {
			configure(flagSet)
		}
	}

	parsedOptions := newOptions(lookupEnv)
	registerOptionFlags(flagSet, parsedOptions)
	failedConversions := trackValidationConversions(flagSet, parsedOptions)

	var parseErrors []error
	if err := flagSet.Parse(args); err != nil {
		parseErrors = append(parseErrors, fmt.Errorf("command-line arguments: %w", err))
	}

	cliSet, sources := visitedFlags(flagSet)
	parseErrors = append(parseErrors, applyEnvironmentOverrides(flagSet, lookupEnv, cliSet, sources)...)
	parseErrors = append(parseErrors, validateOptions(parsedOptions, sources, failedConversions)...)

	return parsedOptions, errors.Join(parseErrors...)
}

func newOptions(lookupEnv EnvLookup) *Options {
	kubeconfig, _ := lookupEnv("KUBECONFIG")
	masterURL, _ := lookupEnv("KUBERNETES_MASTER")

	return &Options{
		CardinalityWarningRatio:    float64Pointer(DefaultCardinalityWarningRatio),
		CELCostLimit:               uint64Pointer(CELDefaultCostLimit),
		CELTimeout:                 intPointer(CELDefaultTimeout),
		GlobalCardinalityLimit:     int64Pointer(DefaultGlobalCardinalityLimit),
		Kubeconfig:                 stringPointer(kubeconfig),
		MainHost:                   stringPointer(DefaultListenHost),
		MainPort:                   intPointer(defaultMainPort),
		MasterURL:                  stringPointer(masterURL),
		RatioGOMEMLIMIT:            float64Pointer(0.9),
		ResourceCardinalityDefault: int64Pointer(DefaultResourceCardinalityDefault),
		SelfHost:                   stringPointer(DefaultListenHost),
		SelfPort:                   intPointer(defaultSelfPort),
		StarlarkMaxSteps:           intPointer(StarlarkDefaultMaxSteps),
		StarlarkTimeout:            intPointer(StarlarkDefaultTimeout),
		Version:                    boolPointer(false),
		Workers:                    intPointer(2),
	}
}

func registerOptionFlags(flagSet *flag.FlagSet, options *Options) {
	//nolint:lll
	flagSet.Float64Var(options.CardinalityWarningRatio, cardinalityWarningRatioFlagName, *options.CardinalityWarningRatio, "Ratio of cardinality threshold at which to emit warning conditions (0.0-1.0). Default 0.8 means warnings start at 80% of threshold.")
	//nolint:lll
	flagSet.Uint64Var(options.CELCostLimit, celCostLimitFlagName, *options.CELCostLimit, "Maximum cost budget for CEL expression evaluation. CEL cost represents computational complexity: traversing an object field costs 1, invoking a function varies by complexity. This limit prevents runaway expressions from consuming excessive resources. Typical queries cost 100-10000; increase if legitimate queries hit the limit.")
	//nolint:lll
	flagSet.IntVar(options.CELTimeout, celTimeoutFlagName, *options.CELTimeout, "Maximum time in seconds for CEL expression evaluation. This timeout enforces a wall-clock limit on query execution to prevent slow expressions from blocking metric generation. Increase if complex legitimate queries timeout.")
	//nolint:lll
	flagSet.Int64Var(options.GlobalCardinalityLimit, globalCardinalityLimitFlagName, *options.GlobalCardinalityLimit, "Maximum total cardinality across all RMM resources. 0 means unlimited. When exceeded, all metric generation is cut off.")
	flagSet.StringVar(options.Kubeconfig, kubeconfigFlagName, *options.Kubeconfig, "Path to a kubeconfig. Only required if out-of-cluster.")
	flagSet.StringVar(options.MainHost, mainHostFlagName, *options.MainHost, "Host to expose main metrics on.")
	flagSet.IntVar(options.MainPort, mainPortFlagName, *options.MainPort, "Port to expose main metrics on.")
	flagSet.StringVar(options.MasterURL, masterURLFlagName, *options.MasterURL, "The address of the Kubernetes API server. Overrides any value in kubeconfig. Only required if out-of-cluster.")
	flagSet.Float64Var(options.RatioGOMEMLIMIT, ratioGOMEMLIMITFlagName, *options.RatioGOMEMLIMIT, "GOMEMLIMIT to memory quota ratio.")
	//nolint:lll
	flagSet.Int64Var(options.ResourceCardinalityDefault, resourceCardinalityDefaultFlagName, *options.ResourceCardinalityDefault, "Default cardinality limit per RMM resource. Can be overridden per-RMM via configuration YAML. 0 means unlimited.")
	flagSet.StringVar(options.SelfHost, selfHostFlagName, *options.SelfHost, "Host to expose self (telemetry) metrics on.")
	flagSet.IntVar(options.SelfPort, selfPortFlagName, *options.SelfPort, "Port to expose self (telemetry) metrics on.")
	//nolint:lll
	flagSet.IntVar(options.StarlarkMaxSteps, starlarkMaxStepsFlagName, *options.StarlarkMaxSteps, "Maximum number of Starlark execution steps. This limits computation to prevent infinite loops and runaway scripts. Increase if legitimate scripts hit the limit.")
	//nolint:lll
	flagSet.IntVar(options.StarlarkTimeout, starlarkTimeoutFlagName, *options.StarlarkTimeout, "Maximum time in seconds for Starlark script execution. This timeout enforces a wall-clock limit to prevent slow scripts from blocking metric generation.")
	flagSet.BoolVar(options.Version, versionFlagName, *options.Version, "Print version information and quit")
	flagSet.IntVar(options.Workers, workersFlagName, *options.Workers, "Number of workers processing managed resources in the workqueue.")
}

func trackValidationConversions(flagSet *flag.FlagSet, options *Options) map[string]bool {
	failedConversions := make(map[string]bool)

	for _, option := range options.validatableOptions() {
		flagDefinition := flagSet.Lookup(option.name)
		name := option.name
		flagDefinition.Value = conversionTrackingValue{
			Value: flagDefinition.Value,
			onSet: func(err error) {
				if err != nil {
					failedConversions[name] = true

					return
				}

				delete(failedConversions, name)
			},
		}
	}

	return failedConversions
}

func visitedFlags(flagSet *flag.FlagSet) (map[string]bool, map[string]string) {
	cliSet := make(map[string]bool)
	sources := make(map[string]string)

	flagSet.Visit(func(f *flag.Flag) {
		cliSet[f.Name] = true
		sources[f.Name] = "command-line flag --" + f.Name
	})

	return cliSet, sources
}

func applyEnvironmentOverrides(flagSet *flag.FlagSet, lookupEnv EnvLookup, cliSet map[string]bool, sources map[string]string) []error {
	var parseErrors []error

	flagSet.VisitAll(func(f *flag.Flag) {
		if cliSet[f.Name] {
			return
		}

		envName := "RSM_" + strings.ReplaceAll(strings.ToUpper(f.Name), "-", "_")

		value, ok := lookupEnv(envName)
		if !ok {
			return
		}

		if err := flagSet.Set(f.Name, value); err != nil {
			parseErrors = append(parseErrors, fmt.Errorf("environment variable %s: %w", envName, err))

			return
		}

		sources[f.Name] = "environment variable " + envName
	})

	return parseErrors
}

func validateOptions(options *Options, sources map[string]string, failedConversions map[string]bool) []error {
	var validationErrors []error

	for _, option := range options.validatableOptions() {
		if failedConversions[option.name] {
			continue
		}

		if err := validateFlag(option.name, option.value); err != nil {
			source := sources[option.name]
			if source == "" {
				source = "default value for --" + option.name
			}

			validationErrors = append(validationErrors, fmt.Errorf("%s: %w", source, err))
		}
	}

	return validationErrors
}

type validatableOption struct {
	name  string
	value string
}

type conversionTrackingValue struct {
	flag.Value
	onSet func(error)
}

func (v conversionTrackingValue) Set(value string) error {
	err := v.Value.Set(value)
	v.onSet(err)

	return err
}

func (v conversionTrackingValue) String() string {
	if v.Value == nil {
		return ""
	}

	return v.Value.String()
}

func (o *Options) validatableOptions() []validatableOption {
	return []validatableOption{
		{name: celTimeoutFlagName, value: strconv.Itoa(*o.CELTimeout)},
		{name: cardinalityWarningRatioFlagName, value: strconv.FormatFloat(*o.CardinalityWarningRatio, 'g', -1, 64)},
		{name: ratioGOMEMLIMITFlagName, value: strconv.FormatFloat(*o.RatioGOMEMLIMIT, 'g', -1, 64)},
		{name: starlarkTimeoutFlagName, value: strconv.Itoa(*o.StarlarkTimeout)},
		{name: starlarkMaxStepsFlagName, value: strconv.Itoa(*o.StarlarkMaxSteps)},
	}
}

func validateFlag(name, value string) error {
	switch name {
	case celTimeoutFlagName:
		return validateInt(name, value, func(value int) bool { return value > 0 && value <= 300 }, "must be between 1 and 300 seconds")
	case cardinalityWarningRatioFlagName:
		return validateFloat(name, value, func(value float64) bool { return value >= 0 && value <= 1.0 }, "must be between 0.0 and 1.0")
	case ratioGOMEMLIMITFlagName:
		// A ratio outside (0, 1], NaN included, would make automemlimit skip setting GOMEMLIMIT.
		return validateFloat(name, value, func(value float64) bool { return value > 0 && value <= 1.0 }, "must be greater than 0.0 and at most 1.0")
	case starlarkTimeoutFlagName:
		return validateInt(name, value, func(value int) bool { return value > 0 && value <= 60 }, "must be between 1 and 60 seconds")
	case starlarkMaxStepsFlagName:
		return validateInt(name, value, func(value int) bool { return value >= minStarlarkMaxSteps }, fmt.Sprintf("must be at least %d", minStarlarkMaxSteps))
	}

	return nil
}

func validateInt(name, value string, valid func(int) bool, rule string) error {
	valueInt, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("invalid value for %s: %w", name, err)
	}

	if !valid(valueInt) {
		return fmt.Errorf("%s %s", name, rule)
	}

	return nil
}

func validateFloat(name, value string, valid func(float64) bool, rule string) error {
	valueFloat, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return fmt.Errorf("invalid value for %s: %w", name, err)
	}

	if math.IsNaN(valueFloat) || !valid(valueFloat) {
		return fmt.Errorf("%s %s", name, rule)
	}

	return nil
}

func float64Pointer(value float64) *float64 { return &value }
func intPointer(value int) *int             { return &value }
func int64Pointer(value int64) *int64       { return &value }
func stringPointer(value string) *string    { return &value }
func uint64Pointer(value uint64) *uint64    { return &value }
func boolPointer(value bool) *bool          { return &value }
