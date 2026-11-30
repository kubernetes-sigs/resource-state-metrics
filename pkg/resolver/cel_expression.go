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
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/interpreter"
	"k8s.io/klog/v2"
)

// CELResolver implements the ExpressionResolver interface.
var _ ExpressionResolver = &CELResolver{}

// errMissingField marks an evaluation that reached a field the object does not have.
var errMissingField = errors.New("missing field")

// Compile parses and plans the expression once, so a bad expression surfaces at config load.
func (cr *CELResolver) Compile(expr string) (Expression, error) {
	compiled, err := cr.compile(expr)
	if err != nil {
		// Return a nil interface, not a nil *celExpression inside a non-nil one.
		return nil, err
	}

	return compiled, nil
}

// Traits declares the o binding, label key sanitization in labelPrefix, a timeout and a cost limit, and list and map results.
func (cr *CELResolver) Traits() ExpressionTraits {
	return ExpressionTraits{
		Traits: Traits{
			ObjectBinding: "o",
			Sanitization:  SanitizationSpec{LabelKeys: true},
			Bounds:        BoundsSpec{Timeout: true, CostLimit: true},
		},
		Lists: true,
		Maps:  true,
	}
}

// compile returns the concrete expression so Resolve can use the cel-go value directly.
// Errors carry the same "cel:" prefix that bounded gives evaluation errors.
func (cr *CELResolver) compile(expr string) (*celExpression, error) {
	env, err := getCELEnv()
	if err != nil {
		return nil, fmt.Errorf("cel: %w", err)
	}

	ast, iss := env.Parse(expr)
	if iss.Err() != nil {
		return nil, fmt.Errorf("cel: %w: %w", ErrInvalidExpression, iss.Err())
	}

	program, err := cr.compileProgram(env, ast)
	if err != nil {
		return nil, fmt.Errorf("cel: %w: %w", ErrInvalidExpression, err)
	}

	return &celExpression{
		resolver: cr,
		program:  program,
		logger:   cr.logger.WithValues("query", expr),
	}, nil
}

// celExpression is a compiled CEL program.
type celExpression struct {
	resolver *CELResolver
	program  cel.Program
	// logger carries the query, built once here and not on every evaluation.
	logger klog.Logger
}

// Eval runs the program under the resolver's timeout and returns the result as a Value.
func (ce *celExpression) Eval(ctx context.Context, obj map[string]any) (Value, bool, error) {
	out, err := ce.eval(ctx, obj)
	if errors.Is(err, errMissingField) {
		return Value{}, false, nil
	}

	if err != nil {
		return Value{}, false, err
	}

	value, err := ce.celValue(out)
	if err != nil {
		return Value{}, false, fmt.Errorf("cel: %w", err)
	}

	return value, true, nil
}

// eval runs the program under bounded and keeps the raw cel-go value for Resolve.
func (ce *celExpression) eval(ctx context.Context, obj map[string]any) (ref.Val, error) {
	var out ref.Val

	err := bounded(ctx, ce.resolver.timeout, "cel", func(ctx context.Context) error {
		result, details, err := ce.resolver.evaluateProgram(ctx, ce.program, obj)
		ce.resolver.addCostLogging(ce.logger, details)

		if err != nil {
			return classifyCELError(err)
		}

		out = result

		return nil
	})

	return out, err
}

// classifyCELError maps a blown cost limit to ErrBudgetExceeded and a missing field to errMissingField.
func classifyCELError(err error) error {
	var cancelled interpreter.EvalCancelledError
	if errors.As(err, &cancelled) && cancelled.Cause == interpreter.CostLimitExceeded {
		return fmt.Errorf("%w: %w", ErrBudgetExceeded, err)
	}

	// cel-go has no exported missing key error, so we match the start of its own *types.Err message.
	// Only a prefix match counts: the custom functions quote user input in their errors, so that
	// input could contain the text anywhere else. Selecting a field on a string, number or null
	// gives the same message in cel-go, so it is also reported as a missing field.
	// See https://github.com/cel-expr/cel-go/issues/1689.
	var celErr *types.Err
	if errors.As(err, &celErr) && strings.HasPrefix(celErr.Error(), "no such key: ") {
		return fmt.Errorf("%w: %w", errMissingField, err)
	}

	return err
}

// celValue converts a cel-go result into a Value, with the same scalar formatting as processResult.
func (ce *celExpression) celValue(out ref.Val) (Value, error) {
	switch out.Type() {
	case types.BoolType, types.DoubleType, types.IntType, types.StringType, types.UintType:
		return Value{Kind: KindScalar, Scalar: fmt.Sprintf("%v", out.Value())}, nil
	case types.NullType:
		return Value{Kind: KindScalar, Scalar: "<nil>"}, nil
	case types.ListType, types.MapType:
		value, ok := ce.topLevelValue(out.Value())
		if !ok {
			return Value{}, fmt.Errorf("unsupported %s value type %T", out.Type(), out.Value())
		}

		return value, nil
	default:
		return Value{}, fmt.Errorf("unsupported output type %q", out.Type())
	}
}

// topLevelValue converts the Go value behind a top-level list or map result.
// A CEL-built list ([]ref.Val, from map() or filter()) and a labelPrefix map (map[string]string) are
// only accepted here, as resolveList and resolveMap accept them. Their entries go through nativeValue.
func (ce *celExpression) topLevelValue(native any) (Value, bool) {
	switch native := native.(type) {
	case []ref.Val:
		items := make([]any, len(native))
		for i, item := range native {
			items[i] = item.Value()
		}

		return ce.nativeValue(items)
	case map[string]string:
		m := make(map[string]Value, len(native))
		for k, item := range native {
			m[k] = Value{Kind: KindScalar, Scalar: item}
		}

		return Value{Kind: KindMap, Map: m}, true
	default:
		return ce.nativeValue(native)
	}
}

// nativeValue converts a list, map or scalar from the object. A list item that resolveListInner skips
// becomes a KindInvalid placeholder, and a map entry that resolveMapInner skips is left out.
func (ce *celExpression) nativeValue(native any) (Value, bool) {
	switch native := native.(type) {
	case string, int, int64, uint, uint64, float64, bool:
		return Value{Kind: KindScalar, Scalar: fmt.Sprintf("%v", native)}, true
	case []any:
		list := make([]Value, 0, len(native))

		for i, item := range native {
			value, ok := ce.nativeValue(item)
			if !ok {
				ce.logger.V(1).Info("ignoring entry for query", "reason", fmt.Sprintf("encountered composite value %v at index %d, skipping", item, i))

				// Keep the position with a KindInvalid placeholder, so later items keep their index.
				// The old flattening left a gap at #i, and the reader stopped there.
				list = append(list, Value{})

				continue
			}

			list = append(list, value)
		}

		return Value{Kind: KindList, List: list}, true
	case map[string]any:
		m := make(map[string]Value, len(native))

		for k, item := range native {
			value, ok := ce.nativeValue(item)
			if !ok {
				ce.logger.V(1).Info("ignoring entry for query", "reason", fmt.Sprintf("encountered composite value %v at key %q, skipping", item, k))

				continue
			}

			m[k] = value
		}

		return Value{Kind: KindMap, Map: m}, true
	default:
		return Value{}, false
	}
}
