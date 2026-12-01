/*
Copyright 2026 OpenResearch GmbH.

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

package controller

import (
	"context"
	"fmt"

	"github.com/google/cel-go/cel"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	upgradev1alpha1 "github.com/openresearch/talos-lifecycle/api/v1alpha1"
)

// a gate expression is a short predicate; this only stops a runaway one
const gateCostLimit = 1_000_000

// resourceGates checks every gate and reports an invalid one first, then the
// first that blocks: a gate that is only waiting must not hide one that never
// clears. Everything an operator can fix (unknown kind, missing RBAC, bad
// expression) is a gate, not an error: the plan waits and says why.
func resourceGates(ctx context.Context, c client.Reader, gates []upgradev1alpha1.ResourceGate) (gateResult, error) {
	var first gateResult

	for i := range gates {
		result, err := resourceGate(ctx, c, &gates[i])
		if err != nil {
			return gateResult{}, err
		}

		if !result.passed() {
			result.gate = gates[i].Name
		}

		if result.invalid {
			return result, nil
		}

		if first.passed() {
			first = result
		}
	}

	return first, nil
}

func resourceGate(ctx context.Context, c client.Reader, gate *upgradev1alpha1.ResourceGate) (gateResult, error) {
	prg, err := compileGate(gate.Expression)
	if err != nil {
		return invalidGate("gate %s: %v", gate.Name, err), nil
	}

	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(gate.APIVersion)
	list.SetKind(gate.Kind + "List")

	var opts []client.ListOption
	if gate.Namespace != "" {
		opts = append(opts, client.InNamespace(gate.Namespace))
	}

	if err := c.List(ctx, list, opts...); err != nil {
		switch {
		case meta.IsNoMatchError(err):
			return invalidGate("gate %s: %s %s is not served by the cluster", gate.Name, gate.APIVersion, gate.Kind), nil
		case apierrors.IsForbidden(err):
			return invalidGate("gate %s: the controller may not list %s %s; grant it get and list", gate.Name, gate.APIVersion, gate.Kind), nil
		}

		return gateResult{}, fmt.Errorf("gate %s: list %s %s: %w", gate.Name, gate.APIVersion, gate.Kind, err)
	}

	return evaluateGate(gate, prg, list.Items), nil
}

func compileGate(expression string) (cel.Program, error) {
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType))
	if err != nil {
		return nil, fmt.Errorf("cel environment: %w", err)
	}

	ast, issues := env.Compile(expression)
	if issues != nil && issues.Err() != nil {
		return nil, fmt.Errorf("invalid expression: %w", issues.Err())
	}

	if t := ast.OutputType(); !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("expression returns %s, want bool", t)
	}

	prg, err := env.Program(ast, cel.CostLimit(gateCostLimit))
	if err != nil {
		return nil, fmt.Errorf("invalid expression: %w", err)
	}

	return prg, nil
}

// evaluateGate names the first failing object and how many fail. An object the
// expression cannot evaluate (a missing field, say) fails: unknown is not safe.
func evaluateGate(gate *upgradev1alpha1.ResourceGate, prg cel.Program, objects []unstructured.Unstructured) gateResult {
	failing := 0
	first := ""

	for i := range objects {
		obj := &objects[i]
		why := ""

		out, _, err := prg.Eval(map[string]any{"object": obj.Object})

		switch {
		case err != nil:
			why = err.Error()
		default:
			if ok, isBool := out.Value().(bool); !isBool {
				why = fmt.Sprintf("expression returned %v, want bool", out.Type())
			} else if !ok {
				why = "expression is false"
			}
		}

		if why == "" {
			continue
		}

		failing++

		if first == "" {
			first = fmt.Sprintf("%s %s (%s)", gate.Kind, objectRef(obj), why)
		}
	}

	if failing == 0 {
		return gateResult{}
	}

	return blocked("gate %s: %d of %d %s fail, first %s", gate.Name, failing, len(objects), gate.Kind, first)
}

func invalidGate(format string, args ...any) gateResult {
	g := blocked(format, args...)
	g.invalid = true

	return g
}

func objectRef(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return ns + "/" + obj.GetName()
	}

	return obj.GetName()
}
