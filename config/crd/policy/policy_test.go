//go:build integration

package policy_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestImmutableFields(t *testing.T) {
	scheme, cfg := SetupEnvtestEnv(t)
	cfg.Impersonate.UserName = "system:serviceaccount:default:c-policy-test"
	cfg.Impersonate.Groups = []string{"system:masters"}
	kubeClient, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()

	installPolicy(t, kubeClient, "cluster-sa-change-validation.yaml")
	message := `spec.displayName is immutable`
	probe := newCluster("c-probe", nil)
	require.NoError(t, kubeClient.Create(ctx, probe))
	require.NoError(t, unstructured.SetNestedField(probe.Object, "new display name", "spec", "displayName"))
	waitForDenial(t, func() error { return kubeClient.Update(ctx, probe, client.DryRunAll) }, message)

	deployKey := func(key string) map[string]any { return map[string]any{"key": key} }
	tests := []struct {
		name   string
		old    *unstructured.Unstructured
		modify func(*unstructured.Unstructured) *unstructured.Unstructured
		want   bool
	}{
		{
			"unchanged",
			newCluster("c-unchanged", map[string]any{}),
			func(c *unstructured.Unstructured) *unstructured.Unstructured { return c },
			true,
		},
		{
			"update spec.deployKeys",
			newCluster("c-update-deploykeys", map[string]any{"steward": deployKey("old")}),
			func(o *unstructured.Unstructured) *unstructured.Unstructured {
				require.NoError(t, unstructured.SetNestedField(o.Object, map[string]any{"steward": deployKey("new")}, "spec", "gitRepoTemplate", "deployKeys"))
				return o
			},
			true,
		},
		{
			"update status.facts",
			func() *unstructured.Unstructured {
				c := newCluster("c-add-status-facts", map[string]any{"other": deployKey("fixed")})
				require.NoError(t, unstructured.SetNestedField(c.Object, "old", "status", "facts", "somekey"))
				return c
			}(),
			func(u *unstructured.Unstructured) *unstructured.Unstructured {
				require.NoError(t, unstructured.SetNestedField(u.Object, "new", "status", "facts", "somekey"))
				return u
			},
			true,
		},
		{
			"change spec.displayName",
			func() *unstructured.Unstructured {
				c := newCluster("c-change-display-name", map[string]any{})
				require.NoError(t, unstructured.SetNestedField(c.Object, "old", "spec", "displayName"))
				return c
			}(),
			func(u *unstructured.Unstructured) *unstructured.Unstructured {
				require.NoError(t, unstructured.SetNestedField(u.Object, "new", "spec", "displayName"))
				return u
			},
			false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := tc.old
			require.NoError(t, kubeClient.Create(ctx, cluster))
			modified := tc.modify(cluster.DeepCopy())
			var err error
			if !reflect.DeepEqual(cluster.Object["status"], modified.Object["status"]) {
				t.Log("updating object status")
				err = kubeClient.Status().Update(ctx, modified)
			} else {
				t.Log("updating object")
				err = kubeClient.Update(ctx, modified)
			}
			requireAdmissionResult(t, err, tc.want, message)
		})
	}
}

func TestClusterDeployKeyPolicy(t *testing.T) {
	scheme, cfg := SetupEnvtestEnv(t)
	cfg.Impersonate.UserName = "system:serviceaccount:default:c-policy-test"
	cfg.Impersonate.Groups = []string{"system:masters"}
	kubeClient, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()

	installPolicy(t, kubeClient, "cluster-deploy-key-validation.yaml")
	message := `Only spec.gitRepoTemplate.deployKeys["steward"] may be updated`
	probe := newCluster("c-probe", nil)
	require.NoError(t, kubeClient.Create(ctx, probe))
	require.NoError(t, unstructured.SetNestedField(probe.Object, map[string]any{"other": map[string]any{"key": "new"}}, "spec", "gitRepoTemplate", "deployKeys"))
	waitForDenial(t, func() error { return kubeClient.Update(ctx, probe, client.DryRunAll) }, message)

	deployKey := func(key string) map[string]any { return map[string]any{"key": key} }
	tests := []struct {
		name string
		old  map[string]any
		new  map[string]any
		want bool
	}{
		{"unchanged", map[string]any{"steward": deployKey("old"), "other": deployKey("fixed")}, map[string]any{"steward": deployKey("old"), "other": deployKey("fixed")}, true},
		{"update steward", map[string]any{"steward": deployKey("old"), "other": deployKey("fixed")}, map[string]any{"steward": deployKey("new"), "other": deployKey("fixed")}, true},
		{"add steward", map[string]any{"other": deployKey("fixed")}, map[string]any{"steward": deployKey("new"), "other": deployKey("fixed")}, true},
		{"remove steward", map[string]any{"steward": deployKey("old"), "other": deployKey("fixed")}, map[string]any{"other": deployKey("fixed")}, true},
		{"update other", map[string]any{"steward": deployKey("old"), "other": deployKey("fixed")}, map[string]any{"steward": deployKey("new"), "other": deployKey("changed")}, false},
		{"add other", map[string]any{"steward": deployKey("old")}, map[string]any{"steward": deployKey("old"), "other": deployKey("new")}, false},
		{"remove other", map[string]any{"steward": deployKey("old"), "other": deployKey("fixed")}, map[string]any{"steward": deployKey("old")}, false},
		{"change other with map creation", nil, map[string]any{"other": deployKey("new")}, false},
		{"create map with steward", nil, map[string]any{"steward": deployKey("new")}, true},
		{"remove map containing steward", map[string]any{"steward": deployKey("old")}, nil, true},
		{"remove map containing other", map[string]any{"other": deployKey("fixed")}, nil, false},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newCluster(fmt.Sprintf("c-deploy-%d", i), tc.old)
			require.NoError(t, kubeClient.Create(ctx, cluster))
			if tc.new == nil {
				unstructured.RemoveNestedField(cluster.Object, "spec", "gitRepoTemplate", "deployKeys")
			} else {
				require.NoError(t, unstructured.SetNestedField(cluster.Object, tc.new, "spec", "gitRepoTemplate", "deployKeys"))
			}
			err := kubeClient.Update(ctx, cluster)
			requireAdmissionResult(t, err, tc.want, message)
		})
	}
}

func TestClusterStewardDeployKeyWriteAccessPolicy(t *testing.T) {
	scheme, cfg := SetupEnvtestEnv(t)
	kubeClient, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx := t.Context()

	installPolicy(t, kubeClient, "cluster-steward-deploy-key-write-access-validation.yaml")
	message := `spec.gitRepoTemplate.deployKeys["steward"].writeAccess must be false or not set`
	probe := newCluster("c-probe", map[string]any{"steward": map[string]any{"writeAccess": true}})
	waitForDenial(t, func() error { return kubeClient.Create(ctx, probe.DeepCopy(), client.DryRunAll) }, message)

	tests := []struct {
		name string
		keys map[string]any
		want bool
	}{
		{"no deploy keys", nil, true},
		{"no steward key", map[string]any{"other": map[string]any{"writeAccess": true}}, true},
		{"steward write access false", map[string]any{"steward": map[string]any{"writeAccess": false}}, true},
		{"steward write access omitted", map[string]any{"steward": map[string]any{}}, true},
		{"steward write access true", map[string]any{"steward": map[string]any{"writeAccess": true}}, false},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster := newCluster(fmt.Sprintf("c-access-%d", i), tc.keys)
			err := kubeClient.Create(ctx, cluster)
			requireAdmissionResult(t, err, tc.want, message)
		})
	}
	t.Run("reject update granting write access", func(t *testing.T) {
		cluster := newCluster("c-access-update", map[string]any{"steward": map[string]any{"writeAccess": false}})
		require.NoError(t, kubeClient.Create(ctx, cluster))
		require.NoError(t, unstructured.SetNestedField(cluster.Object, true, "spec", "gitRepoTemplate", "deployKeys", "steward", "writeAccess"))
		requireAdmissionResult(t, kubeClient.Update(ctx, cluster), false, message)
	})
}

func installPolicy(t *testing.T, kubeClient client.Client, filename string) {
	t.Helper()

	file, err := os.Open(filename)
	require.NoError(t, err)
	defer file.Close()

	decoder := yamlutil.NewYAMLOrJSONDecoder(file, 4096)
	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	require.NoError(t, decoder.Decode(&policy))
	require.NoError(t, decoder.Decode(&binding))
	require.NoError(t, kubeClient.Create(t.Context(), &policy))
	require.NoError(t, kubeClient.Create(t.Context(), &binding))
}

func newCluster(name string, keys map[string]any) *unstructured.Unstructured {
	template := map[string]any{}
	if keys != nil {
		template["deployKeys"] = keys
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "syn.tools/v1alpha1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": name, "namespace": "default"},
		"spec": map[string]any{
			"tenantRef":       map[string]any{"name": "t-test"},
			"gitRepoTemplate": template,
		},
	}}
}

func waitForDenial(t *testing.T, attempt func() error, message string) {
	t.Helper()

	var lastErr error
	err := wait.PollUntilContextTimeout(t.Context(), 200*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		lastErr = attempt()
		return apierrors.IsInvalid(lastErr) && strings.Contains(lastErr.Error(), message), nil
	})
	require.NoError(t, err, "policy did not become active; last error: %v", lastErr)
}

func requireAdmissionResult(t *testing.T, err error, allowed bool, message string) {
	t.Helper()

	if allowed {
		require.NoError(t, err)
		return
	}
	require.Error(t, err)
	require.True(t, apierrors.IsInvalid(err), "expected admission denial, got: %v", err)
	require.ErrorContains(t, err, message)
}
