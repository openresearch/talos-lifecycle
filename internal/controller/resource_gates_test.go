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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	upgradev1alpha1 "github.com/openresearch/talos-lifecycle/api/v1alpha1"
)

const longhornHealthy = `object.status.state != "attached" || object.status.robustness == "healthy"`

func volume(name, state, robustness string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "longhorn.io/v1beta2",
		"kind":       "Volume",
		"metadata":   map[string]any{"name": name, "namespace": "longhorn-system"},
		"status":     map[string]any{"state": state, "robustness": robustness},
	}}
}

func TestEvaluateGate(t *testing.T) {
	gate := &upgradev1alpha1.ResourceGate{Name: "volumes", Kind: "Volume", Expression: longhornHealthy}

	prg, err := compileGate(gate.Expression)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	noStatus := unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "new", "namespace": "longhorn-system"},
	}}

	for _, tc := range []struct {
		name    string
		objects []unstructured.Unstructured
		want    string // substring of the reason; empty: passes
	}{
		{"no objects", nil, ""},
		{"all healthy", []unstructured.Unstructured{volume("a", "attached", "healthy"), volume("b", "attached", "healthy")}, ""},
		{"detached is skipped", []unstructured.Unstructured{volume("a", "detached", "unknown")}, ""},
		{"degraded blocks", []unstructured.Unstructured{
			volume("a", "attached", "healthy"),
			volume("b", "attached", "degraded"),
			volume("c", "attached", "faulted"),
		}, "gate volumes: 2 of 3 Volume fail, first Volume longhorn-system/b (expression is false)"},
		{"missing field fails", []unstructured.Unstructured{noStatus}, "Volume longhorn-system/new (no such key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateGate(gate, prg, tc.objects)
			if tc.want == "" {
				if !got.passed() {
					t.Fatalf("blocked: %s", got.reason)
				}

				return
			}

			if got.passed() || !strings.Contains(got.reason, tc.want) {
				t.Errorf("reason = %q, want it to contain %q", got.reason, tc.want)
			}

			if got.invalid {
				t.Error("a false expression is not an invalid gate")
			}
		})
	}
}

func TestCompileGate(t *testing.T) {
	for _, tc := range []struct {
		expression string
		wantErr    string
	}{
		{`object.status.ready == true`, ""},
		{`object.status.ready`, ""}, // dyn, checked at evaluation
		{`object.status.ready ==`, "invalid expression"},
		{`size(object.metadata.name)`, "want bool"},
		{`other.status`, "undeclared reference"},
	} {
		_, err := compileGate(tc.expression)

		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%q: %v", tc.expression, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%q: err = %v, want %q", tc.expression, err, tc.wantErr)
		}
	}
}

func TestEvaluateGateNonBool(t *testing.T) {
	gate := &upgradev1alpha1.ResourceGate{Name: "g", Kind: "Volume", Expression: `object.status.state`}

	prg, err := compileGate(gate.Expression)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	got := evaluateGate(gate, prg, []unstructured.Unstructured{volume("a", "attached", "healthy")})
	if got.passed() || !strings.Contains(got.reason, "want bool") {
		t.Errorf("reason = %q", got.reason)
	}
}

// Against a real API server: list by apiVersion/kind, namespace scoping,
// and an unknown kind as an invalid gate.
func TestResourceGatesEnvtest(t *testing.T) {
	requireEnvtest(t)

	ctx := context.Background()

	for _, name := range []string{"gate-a", "gate-b"} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := k8sClient.Create(ctx, ns); err != nil {
			t.Fatalf("create namespace: %v", err)
		}

		t.Cleanup(func() { _ = k8sClient.Delete(ctx, ns) })
	}

	ready := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "state", Namespace: "gate-a"},
		Data:       map[string]string{"ready": "true"},
	}
	notReady := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "state", Namespace: "gate-b"},
		Data:       map[string]string{"ready": "false"},
	}

	for _, cm := range []*corev1.ConfigMap{ready, notReady} {
		if err := k8sClient.Create(ctx, cm); err != nil {
			t.Fatalf("create configmap: %v", err)
		}
	}

	gate := func(name, apiVersion, kind, ns string) upgradev1alpha1.ResourceGate {
		return upgradev1alpha1.ResourceGate{
			Name: name, APIVersion: apiVersion, Kind: kind, Namespace: ns,
			Expression: `!has(object.data) || !has(object.data.ready) || object.data.ready == "true"`,
		}
	}

	for _, tc := range []struct {
		name        string
		gates       []upgradev1alpha1.ResourceGate
		want        string
		wantInvalid bool
	}{
		{"scoped to a ready namespace", []upgradev1alpha1.ResourceGate{gate("a", "v1", "ConfigMap", "gate-a")}, "", false},
		{"other namespace blocks", []upgradev1alpha1.ResourceGate{
			gate("a", "v1", "ConfigMap", "gate-a"),
			gate("b", "v1", "ConfigMap", "gate-b"),
		}, "gate b: 1 of 1 ConfigMap fail, first ConfigMap gate-b/state", false},
		{"all namespaces block", []upgradev1alpha1.ResourceGate{gate("all", "v1", "ConfigMap", "")}, "ConfigMap gate-b/state", false},
		{"unknown kind", []upgradev1alpha1.ResourceGate{gate("lh", "longhorn.io/v1beta2", "Volume", "")}, "is not served", true},
		{"unknown version of a known group", []upgradev1alpha1.ResourceGate{gate("v", "apps/v9", "Deployment", "")}, "is not served", true},
		{"invalid is not hidden by a waiting gate", []upgradev1alpha1.ResourceGate{
			gate("b", "v1", "ConfigMap", "gate-b"),
			gate("lh", "longhorn.io/v1beta2", "Volume", ""),
		}, "gate lh:", true},
		{"bad expression", []upgradev1alpha1.ResourceGate{{Name: "x", APIVersion: "v1", Kind: "ConfigMap", Expression: "=="}}, "invalid expression", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resourceGates(ctx, k8sClient, tc.gates)
			if err != nil {
				t.Fatalf("error: %v", err)
			}

			if tc.want == "" {
				if !got.passed() {
					t.Fatalf("blocked: %s", got.reason)
				}

				return
			}

			if got.passed() || !strings.Contains(got.reason, tc.want) {
				t.Errorf("reason = %q, want it to contain %q", got.reason, tc.want)
			}

			if got.invalid != tc.wantInvalid {
				t.Errorf("invalid = %v, want %v", got.invalid, tc.wantInvalid)
			}
		})
	}
}
