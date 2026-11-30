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

package resolver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"

	startime "go.starlark.net/lib/time"
	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// StarlarkResolver implements the FamilyResolver interface.
var _ FamilyResolver = &StarlarkResolver{}

// starlarkFileOptions enables global reassignment, set, top level control flow and while loops in scripts.
var starlarkFileOptions = &syntax.FileOptions{
	GlobalReassign:  true,
	Set:             true,
	TopLevelControl: true,
	While:           true,
}

// starlarkPredeclared is the fixed set of builtins every script sees, obj is added per object.
var starlarkPredeclared = starlark.StringDict{
	"quantity_to_float": starlark.NewBuiltin("quantity_to_float", quantityToFloat),
	"metric":            starlark.NewBuiltin("metric", metricBuiltin),
	"family":            starlark.NewBuiltin("family", familyBuiltin),
	"label_prefix":      starlark.NewBuiltin("label_prefix", labelPrefixBuiltin),
	"time":              startime.Module,
}

// Compile parses and compiles the script once, so a bad script surfaces at config load.
func (sr *StarlarkResolver) Compile(script string) (Script, error) {
	compiled, err := sr.compile(script)
	if err != nil {
		// Return a nil interface, not a nil *starlarkScript inside a non-nil one.
		return nil, err
	}

	return compiled, nil
}

// Traits declares the obj binding, label key sanitization in label_prefix, a timeout and a step limit.
func (sr *StarlarkResolver) Traits() Traits {
	return Traits{
		ObjectBinding: "obj",
		Sanitization:  SanitizationSpec{LabelKeys: true},
		Bounds:        BoundsSpec{Timeout: true, StepLimit: true},
	}
}

// compile returns the concrete script so Resolve can reuse it.
func (sr *StarlarkResolver) compile(script string) (*starlarkScript, error) {
	isPredeclared := func(name string) bool {
		return name == "obj" || starlarkPredeclared.Has(name)
	}

	file, program, err := starlark.SourceProgramOptions(starlarkFileOptions, "script.star", script, isPredeclared)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidExpression, err)
	}

	if !definesGlobal(file, "families") {
		return nil, fmt.Errorf("%w: starlark script must define a 'families' variable", ErrInvalidExpression)
	}

	return &starlarkScript{resolver: sr, program: program}, nil
}

// definesGlobal reports whether the resolved file binds name at the top level, so a script that never
// assigns families fails at load and not on every object.
func definesGlobal(file *syntax.File, name string) bool {
	module, ok := file.Module.(*resolve.Module)
	if !ok {
		return false
	}

	for _, binding := range module.Globals {
		if binding.First != nil && binding.First.Name == name {
			return true
		}
	}

	return false
}

// starlarkScript is a compiled Starlark program.
type starlarkScript struct {
	resolver *StarlarkResolver
	program  *starlark.Program
}

// Eval runs the script under the resolver's timeout and returns the families it defines.
// It returns when the context ends, even if the script is inside a long built-in call that does not
// see the cancel until the call finishes. That run carries on in the background, bounded by the call,
// and its result is dropped, as the old Resolve did at its timer.
func (ss *starlarkScript) Eval(ctx context.Context, obj map[string]any) ([]ResolvedFamily, error) {
	var families []ResolvedFamily

	err := bounded(ctx, ss.resolver.timeout, "starlark", func(ctx context.Context) error {
		// A call that is already cancelled never reports success.
		if err := ctx.Err(); err != nil {
			return err
		}

		type result struct {
			families []ResolvedFamily
			err      error
		}

		// Buffered, so the run can always send and exit after Eval has returned.
		done := make(chan result, 1)

		go func() {
			got, err := ss.run(ctx, obj)
			done <- result{families: got, err: err}
		}()

		select {
		case res := <-done:
			if res.err != nil {
				return res.err
			}

			families = res.families

			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	return families, err
}

// run executes the program on one thread, cancelling it when the context ends, and maps a step limit to ErrBudgetExceeded.
func (ss *starlarkScript) run(ctx context.Context, obj map[string]any) ([]ResolvedFamily, error) {
	objValue, err := goToStarlark(obj)
	if err != nil {
		return nil, fmt.Errorf("failed to convert object to Starlark: %w", err)
	}

	thread := &starlark.Thread{
		Name: "resource-state-metrics-starlark",
		Print: func(_ *starlark.Thread, msg string) {
			ss.resolver.logger.V(2).Info("Starlark printer", "message", msg)
		},
	}

	// OnMaxSteps runs on this goroutine, so a plain bool is safe to read after Init returns.
	var stepsExceeded bool

	if ss.resolver.maxSteps > 0 {
		thread.SetMaxExecutionSteps(uint64(ss.resolver.maxSteps))
		thread.OnMaxSteps = func(th *starlark.Thread) {
			stepsExceeded = true

			th.Cancel("too many steps")
		}
	}

	// cancelledByContext records that the watcher, not the script or the step limit, stopped the thread.
	var cancelledByContext atomic.Bool

	done := make(chan struct{})
	defer close(done)

	go func() {
		select {
		case <-ctx.Done():
			cancelledByContext.Store(true)
			thread.Cancel(ctx.Err().Error())
		case <-done:
		}
	}()

	predeclared := maps.Clone(starlarkPredeclared)
	predeclared["obj"] = objValue

	globals, err := ss.program.Init(thread, predeclared)
	if err != nil {
		return nil, ss.classifyError(ctx, err, stepsExceeded, cancelledByContext.Load())
	}

	familiesVar, ok := globals["families"]
	// Compile checked that families is bound, but a script can stop before assigning it.
	if !ok {
		return nil, errors.New("starlark script must define a 'families' variable")
	}

	return extractFamilies(familiesVar)
}

// classifyError maps a failed run to the step limit, the context, or the script's own error.
// The step limit is checked first: its cancel reason is set first and Cancel keeps the earliest reason.
// The context error is only returned when the run actually stopped on the watcher's cancel, so a script
// that fails on its own as the deadline passes keeps its real error.
func (ss *starlarkScript) classifyError(ctx context.Context, err error, stepsExceeded, cancelledByContext bool) error {
	var evalErr *starlark.EvalError

	detail := err.Error()
	if errors.As(err, &evalErr) {
		// The backtrace shows the line the script was on, which the plain message drops.
		detail = evalErr.Backtrace()
	}

	if stepsExceeded {
		return fmt.Errorf("%w: execution error: %s", ErrBudgetExceeded, detail)
	}

	if cancelledByContext && strings.Contains(err.Error(), "Starlark computation cancelled") {
		return ctx.Err()
	}

	return fmt.Errorf("execution error: %s", detail)
}
