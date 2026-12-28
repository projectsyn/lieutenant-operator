// Command immutable-policy generates admission policies from a CRD.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	apiservercel "k8s.io/apiserver/pkg/cel"
	"sigs.k8s.io/yaml"
)

type pathsFlag []string

func (p *pathsFlag) String() string { return strings.Join(*p, ",") }
func (p *pathsFlag) Set(value string) error {
	for _, path := range strings.Split(value, ",") {
		if path == "" {
			return errors.New("mutable paths must not be empty")
		}
		*p = append(*p, path)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("immutable-policy", flag.ContinueOnError)
	var mutable pathsFlag
	var matchCondition string
	var policyName string
	flags.Var(&mutable, "mutable", "mutable field path (repeat or separate with commas)")
	flags.StringVar(&matchCondition, "match-condition", "", "CEL match condition expression")
	flags.StringVar(&policyName, "name", "", "policy name (version suffix added when multiple versions are served)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var nameProvided bool
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "name" {
			nameProvided = true
		}
	})
	if nameProvided && policyName == "" {
		return errors.New("policy name must not be empty")
	}
	if flags.NArg() != 1 {
		return errors.New("usage: immutable-policy [-mutable path[,path...]] [-match-condition expression] [-name name] CRD.yaml")
	}
	f, err := os.Open(flags.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close()

	decoder := yamlutil.NewYAMLOrJSONDecoder(f, 4096)
	var crd apiextensionsv1.CustomResourceDefinition
	if err := decoder.Decode(&crd); err != nil {
		return fmt.Errorf("decode CRD: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return fmt.Errorf("decode extra document: %w", err)
		}
		return errors.New("expected exactly one CRD document")
	}
	objects, err := generate(crd, mutable, matchCondition, policyName)
	if err != nil {
		return err
	}
	// Generate everything before writing, so invalid input never produces partial YAML.
	var docs [][]byte
	for _, object := range objects {
		doc, err := yaml.Marshal(object)
		if err != nil {
			return fmt.Errorf("encode policy: %w", err)
		}
		docs = append(docs, doc)
	}
	_, err = out.Write([]byte(strings.Join(byteStrings(docs), "---\n")))
	return err
}

func byteStrings(docs [][]byte) []string {
	result := make([]string, len(docs))
	for i := range docs {
		result[i] = string(docs[i])
	}
	return result
}

type pathTree struct {
	mutable  bool
	children map[string]*pathTree
}

func generate(crd apiextensionsv1.CustomResourceDefinition, mutable []string, matchCondition, policyName string) ([]any, error) {
	if crd.APIVersion != "apiextensions.k8s.io/v1" || crd.Kind != "CustomResourceDefinition" ||
		crd.Name == "" || crd.Spec.Group == "" || crd.Spec.Names.Plural == "" {
		return nil, errors.New("input must be an apiextensions.k8s.io/v1 CRD with a name, group, and plural")
	}
	tree := &pathTree{children: map[string]*pathTree{}}
	for _, path := range mutable {
		node := tree
		for _, part := range strings.Split(path, ".") {
			if part == "" {
				return nil, fmt.Errorf("invalid mutable path %q", path)
			}
			if node.children[part] == nil {
				node.children[part] = &pathTree{children: map[string]*pathTree{}}
			}
			node = node.children[part]
		}
		node.mutable = true
	}

	servedVersions := 0
	for _, version := range crd.Spec.Versions {
		if version.Served {
			servedVersions++
		}
	}
	var result []any
	for _, version := range crd.Spec.Versions {
		if !version.Served {
			continue
		}
		if version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
			return nil, fmt.Errorf("version %s has no schema", version.Name)
		}
		if version.Subresources != nil && version.Subresources.Scale != nil {
			return nil, fmt.Errorf("version %s has a scale subresource, which is not supported", version.Name)
		}
		root := version.Schema.OpenAPIV3Schema.DeepCopy()
		if root.Type != "object" || root.XPreserveUnknownFields != nil && *root.XPreserveUnknownFields {
			return nil, fmt.Errorf("version %s must have an object root without preserved unknown fields", version.Name)
		}
		if root.Properties == nil {
			root.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
		}
		root.Properties["apiVersion"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
		root.Properties["kind"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
		root.Properties["metadata"] = metadataSchema()

		var validations []admissionv1.Validation
		if err := buildValidations(root, tree, nil, &validations); err != nil {
			return nil, fmt.Errorf("version %s: %w", version.Name, err)
		}
		if len(validations) == 0 {
			validations = append(validations, admissionv1.Validation{Expression: "true"})
		}
		name := "immutable." + version.Name + "." + crd.Name
		if policyName != "" {
			name = policyName
			if servedVersions > 1 {
				name += "." + version.Name
			}
		}
		if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
			return nil, fmt.Errorf("invalid policy name %q: %s", name, strings.Join(errs, ", "))
		}
		resources := []string{crd.Spec.Names.Plural}
		if version.Subresources != nil && version.Subresources.Status != nil {
			resources = append(resources, crd.Spec.Names.Plural+"/status")
		}
		fail := admissionv1.Fail
		exact := admissionv1.Exact
		var matchConditions []admissionv1.MatchCondition
		if matchCondition != "" {
			matchConditions = []admissionv1.MatchCondition{{
				Name: "custom-match-condition", Expression: matchCondition,
			}}
		}
		policy := admissionv1.ValidatingAdmissionPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicy"},
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionv1.ValidatingAdmissionPolicySpec{
				FailurePolicy:   &fail,
				MatchConditions: matchConditions,
				MatchConstraints: &admissionv1.MatchResources{
					MatchPolicy: &exact,
					ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Update},
						Rule:       admissionv1.Rule{APIGroups: []string{crd.Spec.Group}, APIVersions: []string{version.Name}, Resources: resources},
					}}},
				},
				Validations: validations,
			},
		}
		binding := admissionv1.ValidatingAdmissionPolicyBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicyBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName: name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
			},
		}
		result = append(result, policy, binding)
	}
	if len(result) == 0 {
		return nil, errors.New("CRD has no served versions")
	}
	return result, nil
}

func metadataSchema() apiextensionsv1.JSONSchemaProps {
	properties := map[string]apiextensionsv1.JSONSchemaProps{}
	t := reflect.TypeOf(metav1.ObjectMeta{})
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			properties[name] = apiextensionsv1.JSONSchemaProps{}
		}
	}
	return apiextensionsv1.JSONSchemaProps{Type: "object", Properties: properties}
}

func buildValidations(schema *apiextensionsv1.JSONSchemaProps, tree *pathTree, path []string, validations *[]admissionv1.Validation) error {
	if tree.mutable && len(tree.children) > 0 {
		return fmt.Errorf("mutable path %q overlaps another mutable path", strings.Join(path, "."))
	}
	if tree.mutable {
		return nil
	}
	if len(tree.children) == 0 && len(path) != 0 {
		newPresent, newValue := access("object", path)
		oldPresent, oldValue := access("oldObject", path)
		*validations = append(*validations, admissionv1.Validation{
			Expression: fmt.Sprintf("(%s) == (%s) && (!(%s) || %s == %s)", newPresent, oldPresent, newPresent, newValue, oldValue),
			Message:    fmt.Sprintf("%s is immutable", strings.Join(path, ".")),
		})
		return nil
	}
	if schema.Type != "object" || schema.AdditionalProperties != nil || schema.XEmbeddedResource ||
		schema.XPreserveUnknownFields != nil && *schema.XPreserveUnknownFields {
		return fmt.Errorf("mutable paths cannot descend into %q: only fixed-property objects are supported", strings.Join(path, "."))
	}
	for name := range tree.children {
		if _, ok := schema.Properties[name]; !ok {
			return fmt.Errorf("mutable path %q is not in the schema", strings.Join(append(path, name), "."))
		}
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		child := tree.children[name]
		if child == nil {
			child = &pathTree{}
		}
		prop := schema.Properties[name]
		if err := buildValidations(&prop, child, append(path, name), validations); err != nil {
			return err
		}
	}
	return nil
}

func access(root string, path []string) (string, string) {
	value := root
	guards := make([]string, 0, len(path)*2)
	for i, part := range path {
		escaped, ok := apiservercel.Escape(part)
		if ok && escaped == part {
			value += "." + part
			guards = append(guards, "has("+value+")")
		} else {
			key := strconv.Quote(part)
			guards = append(guards, key+" in "+value)
			value += "[" + key + "]"
		}
		if i < len(path)-1 {
			guards = append(guards, value+" != null")
		}
	}
	return strings.Join(guards, " && "), value
}
