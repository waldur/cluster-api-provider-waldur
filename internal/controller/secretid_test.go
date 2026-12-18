/*
Copyright 2026 OpenNode OÜ.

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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// recordingVault is a vault.Client that records minted and revoked SecretIDs.
type recordingVault struct {
	generated []string
	revoked   []string
}

func (v *recordingVault) SecretExists(context.Context, string) (bool, error) { return true, nil }
func (v *recordingVault) WriteSecret(context.Context, string, map[string]string) error {
	return nil
}

func (v *recordingVault) GenerateSecretID(_ context.Context, roleName string) (string, error) {
	id := fmt.Sprintf("%s-secret-%d", roleName, len(v.generated))
	v.generated = append(v.generated, id)
	return id, nil
}

func (v *recordingVault) RevokeSecretID(_ context.Context, _, secretID string) error {
	v.revoked = append(v.revoked, secretID)
	return nil
}

func rancherTestObjects(state waldurclient.ResourceState) (
	*infrastructurev1beta2.WaldurMachine, *infrastructurev1beta2.WaldurCluster, *capiMachine,
) {
	project, tenantUUID := "test-project", "11111111-1111-1111-1111-111111111111"
	wm := &infrastructurev1beta2.WaldurMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: "ns"},
		Spec:       infrastructurev1beta2.WaldurMachineSpec{OfferingSlug: "dc1"},
	}
	wc := &infrastructurev1beta2.WaldurCluster{
		Status: infrastructurev1beta2.WaldurClusterStatus{
			Tenants: map[string]infrastructurev1beta2.OpenStackTenant{"dc1": {
				MarketplaceResourceState: state,
				ProjectSlug:              &project,
				Uuid:                     &tenantUUID,
				LimitsCover:              []string{"m1"},
			}},
		},
	}
	return wm, wc, &capiMachine{Namespace: "ns", Name: "m1", ClusterName: "c1"}
}

func rancherVaultConfig() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "vault-config-ns.c1", Namespace: "operator"},
		Data: map[string][]byte{
			"vault_addr":                []byte("http://vault.invalid:8200"),
			"role_name":                 []byte("c1-role"),
			"role_id":                   []byte("role-id"),
			"rancher_url":               []byte("https://rancher.example.invalid"),
			"rancher_vault_secret_path": []byte("secret/data/test/rancher/c1"),
		},
	}
}

func TestCreateVMMintsNoSecretIDWhileTenantIsNotReady(t *testing.T) {
	vault := &recordingVault{}
	r := &WaldurMachineReconciler{VaultClient: vault, OperatorNamespace: "operator"}
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateCreating)

	err := r.createVM(context.Background(), machine, wm, wc)
	if !errors.Is(err, errTenantNotReady) {
		t.Fatalf("got %v, want errTenantNotReady", err)
	}
	if len(vault.generated) != 0 {
		t.Fatalf("minted %d SecretIDs before the tenant was ready", len(vault.generated))
	}
}

func TestCreateVMRevokesSecretIDWhenOrderCannotBeBuilt(t *testing.T) {
	// Waldur knows the project and no VM in it, but no offering with the tenant's slug, so
	// buildOrderPayload fails after the SecretID has been minted.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/projects/" {
			_, _ = w.Write([]byte(testProjectJSON))
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	waldur, err := waldurclient.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vault := &recordingVault{}
	r := &WaldurMachineReconciler{
		Client:            fake.NewClientBuilder().WithScheme(scheme).WithObjects(rancherVaultConfig()).Build(),
		Waldur:            *waldur,
		VaultClient:       vault,
		OperatorNamespace: "operator",
	}
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateOK)

	if err := r.createVM(context.Background(), machine, wm, wc); err == nil {
		t.Fatal("expected createVM to fail")
	}
	if len(vault.generated) != 1 {
		t.Fatalf("minted %d SecretIDs, want 1", len(vault.generated))
	}
	if len(vault.revoked) != 1 || vault.revoked[0] != vault.generated[0] {
		t.Fatalf("revoked %v, want the minted %v", vault.revoked, vault.generated)
	}
}

func TestReadyTenant(t *testing.T) {
	for _, state := range []waldurclient.ResourceState{
		waldurclient.ResourceStateCreating, waldurclient.ResourceStateErred,
	} {
		wm, wc, _ := rancherTestObjects(state)
		if _, err := readyTenant(wm, wc); !errors.Is(err, errTenantNotReady) {
			t.Fatalf("state %s: got %v, want errTenantNotReady", state, err)
		}
	}
	wm, wc, _ := rancherTestObjects(waldurclient.ResourceStateOK)
	if _, err := readyTenant(wm, wc); err != nil {
		t.Fatalf("OK tenant: %v", err)
	}
	wm.Name = "m2"
	if _, err := readyTenant(wm, wc); !errors.Is(err, errTenantNotReady) {
		t.Fatalf("machine the limits do not cover: got %v, want errTenantNotReady", err)
	}
	wm.Name = "m1"
	wm.Spec.OfferingSlug = "unknown"
	if _, err := readyTenant(wm, wc); !errors.Is(err, errTenantNotReady) {
		t.Fatalf("missing tenant: got %v, want errTenantNotReady", err)
	}
}

func TestSystemDiskSizeGB(t *testing.T) {
	if got := systemDiskSizeGB(infrastructurev1beta2.WaldurMachineSpec{}); got != infrastructurev1beta2.DefaultSystemDiskSizeGB {
		t.Fatalf("unset: got %d, want the default %d", got, infrastructurev1beta2.DefaultSystemDiskSizeGB)
	}
	size := 40
	if got := systemDiskSizeGB(infrastructurev1beta2.WaldurMachineSpec{SystemDiskSize: &size}); got != 40 {
		t.Fatalf("set: got %d, want 40", got)
	}
}
