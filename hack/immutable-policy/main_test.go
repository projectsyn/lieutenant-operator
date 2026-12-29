package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testCRD() apiextensionsv1.CustomResourceDefinition {
	str := apiextensionsv1.JSONSchemaProps{Type: "string"}
	return apiextensionsv1.CustomResourceDefinition{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"},
		ObjectMeta: metav1.ObjectMeta{Name: "widgets.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "example.com", Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"spec": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
							"settings": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
								"mutable": str, "fixed": str, "non-standard-name": str,
							}},
							"other": str,
						}},
						"status": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"phase": str}},
					},
				}},
			}},
		},
	}
}

func TestPolicyBehavior(t *testing.T) {
	objects, err := generate(testCRD(), []string{"spec.settings.mutable", "metadata.labels", "metadata.resourceVersion"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	policy := objects[0].(admissionv1.ValidatingAdmissionPolicy)
	rule := policy.Spec.MatchConstraints.ResourceRules[0]
	if strings.Join(rule.Resources, ",") != "widgets,widgets/status" || *policy.Spec.MatchConstraints.MatchPolicy != admissionv1.Exact {
		t.Fatalf("unexpected resource matching: %+v", rule)
	}
	if objects[1].(admissionv1.ValidatingAdmissionPolicyBinding).Spec.PolicyName != policy.Name {
		t.Fatal("binding does not reference policy")
	}
	const expectedExpression = "object.?spec.?settings.?fixed == oldObject.?spec.?settings.?fixed"
	const expectedEscapedExpression = `object.?spec.?settings[?"non-standard-name"] == oldObject.?spec.?settings[?"non-standard-name"]`
	foundExpression := false
	foundEscapedExpression := false
	for _, validation := range policy.Spec.Validations {
		if validation.Expression == expectedExpression {
			foundExpression = true
		}
		if validation.Expression == expectedEscapedExpression {
			foundEscapedExpression = true
		}
	}
	if !foundExpression {
		t.Fatalf("missing optional-field equality %q", expectedExpression)
	}
	if !foundEscapedExpression {
		t.Fatalf("missing optional-index equality %q", expectedEscapedExpression)
	}

	old := map[string]any{
		"apiVersion": "example.com/v1", "kind": "Widget",
		"metadata": map[string]any{"name": "a", "namespace": "default", "labels": map[string]any{"a": "b"}, "resourceVersion": "1"},
		"spec":     map[string]any{"settings": map[string]any{"mutable": "a", "fixed": "b", "non-standard-name": "d"}, "other": "c"},
		"status":   map[string]any{"phase": "ready"},
	}
	tests := []struct {
		name   string
		change func(map[string]any)
		allow  bool
	}{
		{"unchanged", func(map[string]any) {}, true},
		{"mutable nested field", func(o map[string]any) { o["spec"].(map[string]any)["settings"].(map[string]any)["mutable"] = "new" }, true},
		{"mutable metadata", func(o map[string]any) { o["metadata"].(map[string]any)["labels"] = map[string]any{"x": "y"} }, true},
		{"immutable sibling", func(o map[string]any) { o["spec"].(map[string]any)["settings"].(map[string]any)["fixed"] = "new" }, false},
		{"non-standard field name", func(o map[string]any) {
			o["spec"].(map[string]any)["settings"].(map[string]any)["non-standard-name"] = "new"
		}, false},
		{"delete immutable sibling", func(o map[string]any) { delete(o["spec"].(map[string]any)["settings"].(map[string]any), "fixed") }, false},
		{"remove parent", func(o map[string]any) { delete(o["spec"].(map[string]any), "settings") }, false},
		{"null parent", func(o map[string]any) { o["spec"].(map[string]any)["settings"] = nil }, false},
		{"status", func(o map[string]any) { o["status"].(map[string]any)["phase"] = "failed" }, false},
		{"metadata", func(o map[string]any) { o["metadata"].(map[string]any)["name"] = "new" }, false},
		{"reserved metadata field", func(o map[string]any) { o["metadata"].(map[string]any)["namespace"] = "other" }, false},
	}
	env, err := cel.NewEnv(cel.OptionalTypes(), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	var programs []cel.Program
	for _, v := range policy.Spec.Validations {
		ast, issues := env.Compile(v.Expression)
		if issues.Err() != nil {
			t.Fatalf("compile %s: %v", v.Expression, issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		programs = append(programs, program)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			object := deepCopyMap(old)
			tc.change(object)
			allowed := true
			for _, program := range programs {
				value, _, err := program.Eval(map[string]any{"object": object, "oldObject": old})
				if err != nil {
					t.Fatal(err)
				}
				if value != types.True {
					allowed = false
				}
			}
			if allowed != tc.allow {
				t.Fatalf("allowed = %t, want %t", allowed, tc.allow)
			}
		})
	}
}

func TestMatchCondition(t *testing.T) {
	const expression = "object.metadata.name.startsWith('c-')"
	objects, err := generate(testCRD(), nil, expression, "")
	if err != nil {
		t.Fatal(err)
	}
	policy := objects[0].(admissionv1.ValidatingAdmissionPolicy)
	if len(policy.Spec.MatchConditions) != 1 || policy.Spec.MatchConditions[0].Expression != expression {
		t.Fatalf("unexpected match conditions: %+v", policy.Spec.MatchConditions)
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	ast, issues := env.Compile(policy.Spec.MatchConditions[0].Expression)
	if issues.Err() != nil {
		t.Fatal(issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		want types.Bool
	}{
		{"c-cluster", types.True},
		{"tenant", types.False},
	} {
		value, _, err := program.Eval(map[string]any{"object": map[string]any{
			"metadata": map[string]any{"name": tc.name},
		}})
		if err != nil || value != tc.want {
			t.Errorf("match condition for %q = %v, %v; want %v", tc.name, value, err, tc.want)
		}
	}
}

func TestPolicyNames(t *testing.T) {
	multipleVersions := testCRD()
	multipleVersions.Spec.Versions = append(multipleVersions.Spec.Versions, *multipleVersions.Spec.Versions[0].DeepCopy())
	multipleVersions.Spec.Versions[1].Name = "v2"
	tests := []struct {
		name       string
		crd        apiextensionsv1.CustomResourceDefinition
		policyName string
		want       []string
		wantError  bool
	}{
		{"default", testCRD(), "", []string{"immutable.v1.widgets.example.com"}, false},
		{"custom", testCRD(), "custom.example.com", []string{"custom.example.com"}, false},
		{"multiple versions", multipleVersions, "custom.example.com", []string{"custom.example.com.v1", "custom.example.com.v2"}, false},
		{"invalid name", testCRD(), "Invalid_Name", nil, true},
		{"suffix exceeds length limit", multipleVersions, strings.Repeat("a", 252), nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects, err := generate(tc.crd, nil, "", tc.policyName)
			if tc.wantError {
				if err == nil {
					t.Fatal("expected invalid name to fail")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 2*len(tc.want) {
				t.Fatalf("got %d objects, want %d", len(objects), 2*len(tc.want))
			}
			for i, want := range tc.want {
				policy := objects[2*i].(admissionv1.ValidatingAdmissionPolicy)
				binding := objects[2*i+1].(admissionv1.ValidatingAdmissionPolicyBinding)
				if policy.Name != want || binding.Name != want || binding.Spec.PolicyName != want {
					t.Errorf("policy %q, binding %q, reference %q; want %q", policy.Name, binding.Name, binding.Spec.PolicyName, want)
				}
			}
		})
	}
}

func TestAbsentParentsAndVersions(t *testing.T) {
	crd := testCRD()
	crd.Spec.Versions = append(crd.Spec.Versions, *crd.Spec.Versions[0].DeepCopy())
	crd.Spec.Versions[1].Name = "v2"
	objects, err := generate(crd, []string{"spec.settings.mutable"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 4 || objects[2].(admissionv1.ValidatingAdmissionPolicy).Spec.MatchConstraints.ResourceRules[0].APIVersions[0] != "v2" {
		t.Fatalf("expected separate policies for both versions: %+v", objects)
	}
	policy := objects[0].(admissionv1.ValidatingAdmissionPolicy)
	env, err := cel.NewEnv(cel.OptionalTypes(), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	old := map[string]any{"metadata": map[string]any{"name": "a"}}
	updated := map[string]any{
		"metadata": map[string]any{"name": "a"},
		"spec":     map[string]any{"settings": map[string]any{"mutable": "new"}},
	}
	for _, v := range policy.Spec.Validations {
		ast, issues := env.Compile(v.Expression)
		if issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		result, _, err := program.Eval(map[string]any{"object": updated, "oldObject": old})
		if err != nil || result != types.True {
			t.Fatalf("mutable-only parent creation rejected by %s: %v, %v", v.Expression, result, err)
		}
	}
}

func deepCopyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		if nested, ok := value.(map[string]any); ok {
			out[key] = deepCopyMap(nested)
		} else {
			out[key] = value
		}
	}
	return out
}

func TestInvalidPathsAndSchemas(t *testing.T) {
	for _, paths := range [][]string{
		{"spec.missing"}, {"spec.settings.mutable.child"}, {"spec", "spec.other"}, {"metadata.labels.key"}, {"spec..other"},
	} {
		if _, err := generate(testCRD(), paths, "", ""); err == nil {
			t.Errorf("expected error for %v", paths)
		}
	}
	crd := testCRD()
	crd.Spec.Versions[0].Subresources.Scale = &apiextensionsv1.CustomResourceSubresourceScale{}
	if _, err := generate(crd, nil, "", ""); err == nil {
		t.Error("expected error for scale subresource")
	}
	crd = testCRD()
	crd.Spec.Versions = append(crd.Spec.Versions, *crd.Spec.Versions[0].DeepCopy())
	crd.Spec.Versions[1].Name = "v2"
	delete(crd.Spec.Versions[1].Schema.OpenAPIV3Schema.Properties, "spec")
	if _, err := generate(crd, []string{"spec.other"}, "", ""); err == nil {
		t.Error("expected missing path in served version to fail")
	}
}

func TestRunRepositoryCRD(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"-name", "custom.example.com", "-mutable", "spec.displayName", "-match-condition", "object.metadata.name.startsWith('c-')", "../../config/crd/bases/syn.tools_clusters.yaml"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "kind: ValidatingAdmissionPolicyBinding") ||
		!strings.Contains(out.String(), "expression: object.metadata.name.startsWith('c-')") ||
		!strings.Contains(out.String(), "policyName: custom.example.com") {
		t.Fatal("missing binding, match condition or custom policy name")
	}
	out.Reset()
	if err := run([]string{"-name", "", "../../config/crd/bases/syn.tools_clusters.yaml"}, &out); err == nil || out.Len() != 0 {
		t.Fatalf("empty name: error = %v, output = %q", err, out.String())
	}
	file := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(file, []byte("kind: NotACRD\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run([]string{file}, &out); err == nil || out.Len() != 0 {
		t.Fatalf("invalid input: error = %v, output = %q", err, out.String())
	}
}
