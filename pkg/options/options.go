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
	"os"
	"strconv"
	"strings"
	"sync"

	"k8s.io/klog/v2"
)

// flagRegistration holds the registered flag values (shared across all Options instances).
var (
	flagOnce sync.Once
	// errReadOptions is what the one Read that parsed the flags found wrong with them; later Reads return it too.
	errReadOptions error
	// Registered flag values.
	registeredCardinalityWarningRatio    *float64
	registeredCELCostLimit               *uint64
	registeredCELTimeout                 *int
	registeredGlobalCardinalityLimit     *int64
	registeredKubeconfig                 *string
	registeredMainHost                   *string
	registeredMainPort                   *int
	registeredMasterURL                  *string
	registeredRatioGOMEMLIMIT            *float64
	registeredResourceCardinalityDefault *int64
	registeredSelfHost                   *string
	registeredSelfPort                   *int
	registeredStarlarkMaxSteps           *int
	registeredStarlarkTimeout            *int
	registeredVersion                    *bool
	registeredWorkers                    *int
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

	minStarlarkMaxSteps = 100
)

// Options represents the command-line Options.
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

	logger klog.Logger
}

// NewOptions returns a new Options.
func NewOptions(logger klog.Logger) *Options {
	return &Options{
		logger: logger,
	}
}

// Read reads the command-line flags and applies overrides, if any. It returns an error if any option, from the command
// line, an environment variable or its default, is invalid.
// This method is safe to call multiple times; flags are only registered once.
func (o *Options) Read() error {
	// Register flags only once to avoid "flag redefined" panics when multiple
	// Options instances call Read() (e.g., in parallel tests).
	flagOnce.Do(func() {
		//nolint:lll
		registeredCardinalityWarningRatio = flag.Float64(cardinalityWarningRatioFlagName, DefaultCardinalityWarningRatio, "Ratio of cardinality threshold at which to emit warning conditions (0.0-1.0). Default 0.8 means warnings start at 80% of threshold.")
		//nolint:lll
		registeredCELCostLimit = flag.Uint64(celCostLimitFlagName, CELDefaultCostLimit, "Maximum cost budget for CEL expression evaluation. CEL cost represents computational complexity: traversing an object field costs 1, invoking a function varies by complexity. This limit prevents runaway expressions from consuming excessive resources. Typical queries cost 100-10000; increase if legitimate queries hit the limit.")
		//nolint:lll
		registeredCELTimeout = flag.Int(celTimeoutFlagName, CELDefaultTimeout, "Maximum time in seconds for CEL expression evaluation. This timeout enforces a wall-clock limit on query execution to prevent slow expressions from blocking metric generation. Increase if complex legitimate queries timeout.")
		//nolint:lll
		registeredGlobalCardinalityLimit = flag.Int64(globalCardinalityLimitFlagName, DefaultGlobalCardinalityLimit, "Maximum total cardinality across all RMM resources. 0 means unlimited. When exceeded, all metric generation is cut off.")
		registeredKubeconfig = flag.String(kubeconfigFlagName, os.Getenv("KUBECONFIG"), "Path to a kubeconfig. Only required if out-of-cluster.")
		registeredMainHost = flag.String(mainHostFlagName, DefaultListenHost, "Host to expose main metrics on.")
		registeredMainPort = flag.Int(mainPortFlagName, 9999, "Port to expose main metrics on.")
		registeredMasterURL = flag.String(masterURLFlagName, os.Getenv("KUBERNETES_MASTER"), "The address of the Kubernetes API server. Overrides any value in kubeconfig. Only required if out-of-cluster.")
		registeredRatioGOMEMLIMIT = flag.Float64(ratioGOMEMLIMITFlagName, 0.9, "GOMEMLIMIT to memory quota ratio.")
		//nolint:lll
		registeredResourceCardinalityDefault = flag.Int64(resourceCardinalityDefaultFlagName, DefaultResourceCardinalityDefault, "Default cardinality limit per RMM resource. Can be overridden per-RMM via configuration YAML. 0 means unlimited.")
		registeredSelfHost = flag.String(selfHostFlagName, DefaultListenHost, "Host to expose self (telemetry) metrics on.")
		registeredSelfPort = flag.Int(selfPortFlagName, 9998, "Port to expose self (telemetry) metrics on.")
		//nolint:lll
		registeredStarlarkMaxSteps = flag.Int(starlarkMaxStepsFlagName, StarlarkDefaultMaxSteps, "Maximum number of Starlark execution steps. This limits computation to prevent infinite loops and runaway scripts. Increase if legitimate scripts hit the limit.")
		//nolint:lll
		registeredStarlarkTimeout = flag.Int(starlarkTimeoutFlagName, StarlarkDefaultTimeout, "Maximum time in seconds for Starlark script execution. This timeout enforces a wall-clock limit to prevent slow scripts from blocking metric generation.")
		registeredVersion = flag.Bool(versionFlagName, false, "Print version information and quit")
		registeredWorkers = flag.Int(workersFlagName, 2, "Number of workers processing managed resources in the workqueue.")

		flag.Parse()

		errReadOptions = applyOverrides(flag.CommandLine, os.LookupEnv)
	})

	// Copy registered values to this Options instance
	o.CardinalityWarningRatio = registeredCardinalityWarningRatio
	o.CELCostLimit = registeredCELCostLimit
	o.CELTimeout = registeredCELTimeout
	o.GlobalCardinalityLimit = registeredGlobalCardinalityLimit
	o.Kubeconfig = registeredKubeconfig
	o.MainHost = registeredMainHost
	o.MainPort = registeredMainPort
	o.MasterURL = registeredMasterURL
	o.RatioGOMEMLIMIT = registeredRatioGOMEMLIMIT
	o.ResourceCardinalityDefault = registeredResourceCardinalityDefault
	o.SelfHost = registeredSelfHost
	o.SelfPort = registeredSelfPort
	o.StarlarkMaxSteps = registeredStarlarkMaxSteps
	o.StarlarkTimeout = registeredStarlarkTimeout
	o.Version = registeredVersion
	o.Workers = registeredWorkers

	return errReadOptions
}

// applyOverrides sets each flag that was not given on the command line from its RSM_<FLAG_NAME> environment variable,
// if that is set, and then validates the final value of every flag. Command-line flags take precedence over
// environment variables, even when set to their default value. All problems are returned together.
func applyOverrides(flagSet *flag.FlagSet, lookupEnv func(string) (string, bool)) error {
	setOnCommandLine := map[string]bool{}

	flagSet.Visit(func(f *flag.Flag) {
		setOnCommandLine[f.Name] = true
	})

	var errs []error

	flagSet.VisitAll(func(f *flag.Flag) {
		source := "--" + f.Name

		if !setOnCommandLine[f.Name] {
			overrider := `RSM_` + strings.ReplaceAll(strings.ToUpper(f.Name), "-", "_")

			if value, ok := lookupEnv(overrider); ok {
				klog.V(1).Info(fmt.Sprintf("Overriding flag %s with %s=%s", f.Name, overrider, value))

				source = overrider

				if err := flagSet.Set(f.Name, value); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", source, err))

					return
				}
			}
		}

		if err := validateFlag(f.Name, f.Value.String()); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", source, err))
		}
	})

	return errors.Join(errs...)
}

func validateFlag(name, value string) error {
	switch name {
	case celTimeoutFlagName:
		return validateInt(name, value, func(v int) bool { return v > 0 && v <= 300 }, "must be between 1 and 300 seconds")
	case cardinalityWarningRatioFlagName:
		return validateFloat(name, value, func(v float64) bool { return v >= 0 && v <= 1.0 }, "must be between 0.0 and 1.0")
	case ratioGOMEMLIMITFlagName:
		// A ratio outside (0, 1], NaN included, would make automemlimit skip setting GOMEMLIMIT.
		return validateFloat(name, value, func(v float64) bool { return v > 0 && v <= 1.0 }, "must be greater than 0.0 and at most 1.0")
	case starlarkTimeoutFlagName:
		return validateInt(name, value, func(v int) bool { return v > 0 && v <= 60 }, "must be between 1 and 60 seconds")
	case starlarkMaxStepsFlagName:
		return validateInt(name, value, func(v int) bool { return v >= minStarlarkMaxSteps }, fmt.Sprintf("must be at least %d", minStarlarkMaxSteps))
	}

	return nil
}

// validateInt checks that value is an integer for which valid holds; rule describes the valid values.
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

// validateFloat checks that value is a number other than NaN for which valid holds; rule describes the valid values.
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
