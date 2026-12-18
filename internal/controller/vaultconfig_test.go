/*
Copyright 2026.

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
	"errors"
	"strings"
	"testing"

	waldurclient "github.com/waldur/go-client"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

func TestVaultConfigSecretNameIsUnambiguous(t *testing.T) {
	if got := vaultConfigSecretName("ns", "c1"); got != "vault-config-ns.c1" {
		t.Fatalf("got %q", got)
	}
	// With a hyphen as the separator these two would share a Secret.
	if vaultConfigSecretName("team-a", "prod") == vaultConfigSecretName("team", "a-prod") {
		t.Fatal("two clusters in different namespaces got the same Secret name")
	}
}

// otherNamespace holds a cluster named like the one rancherVaultConfig is for.
const otherNamespace = "other"

// otherNamespaceMachine is a machine of a cluster named like the one rancherVaultConfig is
// for ("c1" in "ns"), in another namespace.
func otherNamespaceMachine(template bool) (
	*infrastructurev1beta2.WaldurMachine, *infrastructurev1beta2.WaldurCluster, *capiMachine,
) {
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateOK)
	if template {
		wm, wc, machine = templateMachine()
	}
	wm.Namespace, wc.Namespace, machine.Namespace = otherNamespace, otherNamespace, otherNamespace
	return wm, wc, machine
}

func vaultConfigCondition(t *testing.T, wm *infrastructurev1beta2.WaldurMachine) *metav1.Condition {
	t.Helper()
	cond := meta.FindStatusCondition(wm.Status.Conditions, VaultConfigReadyCondition)
	if cond == nil {
		t.Fatal("no VaultConfigReady condition")
	}
	return cond
}

func TestCreateVMRefusesAClusterOfTheSameNameInAnotherNamespace(t *testing.T) {
	for name, template := range map[string]bool{"rancher agent": false, "user data template": true} {
		t.Run(name, func(t *testing.T) {
			vault := &recordingVault{}
			otherTemplate := templateConfigMap("server", testUserDataTemplate)
			otherTemplate.Namespace = otherNamespace
			r := templateTestReconciler(t, vault, rancherVaultConfig(), otherTemplate)
			wm, wc, machine := otherNamespaceMachine(template)

			err := r.createVM(context.Background(), machine, wm, wc)
			if !errors.Is(err, errVaultConfigNotFound) {
				t.Fatalf("got %v, want errVaultConfigNotFound", err)
			}
			if len(vault.generated) != 0 {
				t.Fatalf("minted %v on another namespace's node role", vault.generated)
			}
			cond := vaultConfigCondition(t, wm)
			if cond.Status != metav1.ConditionFalse || cond.Reason != "NotFound" ||
				!strings.Contains(cond.Message, "operator/vault-config-other.c1") {
				t.Fatalf("condition %+v, want NotFound naming operator/vault-config-other.c1", cond)
			}
		})
	}
}

func TestSecretNamedAfterTheClusterAloneIsNotUsed(t *testing.T) {
	clusterOnly := rancherVaultConfig()
	clusterOnly.Name = "vault-config-c1"
	vault := &recordingVault{}
	r := templateTestReconciler(t, vault, clusterOnly)
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateOK)

	err := r.createVM(context.Background(), machine, wm, wc)
	if !errors.Is(err, errVaultConfigNotFound) || len(vault.generated) != 0 {
		t.Fatalf("got %v and minted %v: a Secret without the namespace must not be used", err, vault.generated)
	}
}

func TestReadVaultConfigSecretFindsTheClustersOwn(t *testing.T) {
	r := templateTestReconciler(t, &recordingVault{}, []client.Object{rancherVaultConfig()}...)
	wm, _, machine := rancherTestObjects(waldurclient.ResourceStateOK)

	secret, err := r.readVaultConfigSecret(context.Background(), wm, machine.ClusterName)
	if err != nil || string(secret.Data["role_name"]) != "c1-role" {
		t.Fatalf("got %v, %v", secret, err)
	}
	if cond := vaultConfigCondition(t, wm); cond.Status != metav1.ConditionTrue ||
		!strings.Contains(cond.Message, "operator/vault-config-ns.c1") {
		t.Fatalf("condition %+v, want True naming the Secret", cond)
	}
}

// A full reconcile records a missing Secret on the WaldurMachine, in VaultConfigReady and in
// Ready, mints nothing, and looks again soon.
func TestReconcileRecordsAMissingVaultConfig(t *testing.T) {
	ctx := context.Background()
	wm, wc, _ := rancherTestObjects(waldurclient.ResourceStateOK)
	wm.Finalizers = []string{machineFinalizer}
	wm.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: clusterv1beta1.GroupVersion.String(), Kind: "Machine", Name: "m1", UID: "m1-uid",
	}}
	wc.ObjectMeta = metav1.ObjectMeta{Name: "wc1", Namespace: "ns"}
	machine := &clusterv1beta1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: "ns", Labels: map[string]string{clusterv1beta1.ClusterNameLabel: "c1"}},
		Spec:       clusterv1beta1.MachineSpec{ClusterName: "c1"},
	}
	cluster := &clusterv1beta1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns"},
		Spec: clusterv1beta1.ClusterSpec{InfrastructureRef: &corev1.ObjectReference{
			APIVersion: infrastructurev1beta2.GroupVersion.String(), Kind: "WaldurCluster", Name: "wc1",
		}},
	}

	scheme := capiScheme(t)
	if err := infrastructurev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	_, waldur := newFakeWaldur(t, map[string]string{"/api/projects/": testProjectJSON})
	vault := &recordingVault{}
	r := &WaldurMachineReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wm, wc, machine, cluster).
			WithStatusSubresource(&infrastructurev1beta2.WaldurMachine{}).Build(),
		Waldur: waldur, VaultClient: vault, OperatorNamespace: "operator", CAPIVersion: CAPIv1beta1,
	}

	key := types.NamespacedName{Namespace: "ns", Name: "m1"}
	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("the machine must be looked at again")
	}
	if len(vault.generated) != 0 {
		t.Fatalf("minted %v without the cluster's Secret", vault.generated)
	}

	saved := &infrastructurev1beta2.WaldurMachine{}
	if err := r.Get(ctx, key, saved); err != nil {
		t.Fatal(err)
	}
	vc := meta.FindStatusCondition(saved.Status.Conditions, VaultConfigReadyCondition)
	if vc == nil || vc.Status != metav1.ConditionFalse || !strings.Contains(vc.Message, "operator/vault-config-ns.c1") {
		t.Fatalf("VaultConfigReady %+v, want false naming operator/vault-config-ns.c1", vc)
	}
	ready := meta.FindStatusCondition(saved.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != "VaultConfigNotFound" || ready.Message != vc.Message {
		t.Fatalf("Ready %+v, want VaultConfigNotFound with the same message", ready)
	}
}
