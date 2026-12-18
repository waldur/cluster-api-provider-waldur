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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	uuid "github.com/google/uuid"
	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	testProjectJSON = `[{"uuid":"22222222-2222-2222-2222-222222222222","url":"http://waldur.invalid/api/projects/2/",` +
		`"slug":"test-project","name":"proj"}]`
	liveVMUUID = "33333333-3333-3333-3333-333333333333"
	liveVM     = `{"uuid":"` + liveVMUUID + `","name":"m1","state":"OK","offering_type":"OpenStack.Instance"}`
)

// fakeWaldur serves canned list responses by path and fails the test on any order.
type fakeWaldur struct {
	t         *testing.T
	responses map[string]string
	queries   map[string]string
}

func newFakeWaldur(t *testing.T, responses map[string]string) (*fakeWaldur, waldurclient.ClientWithResponses) {
	t.Helper()
	f := &fakeWaldur{t: t, responses: responses, queries: map[string]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := waldurclient.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return f, *c
}

func (f *fakeWaldur) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/marketplace-orders/") {
		f.t.Errorf("an order was placed: POST %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.queries[r.URL.Path] = r.URL.RawQuery
	w.Header().Set("Content-Type", "application/json")
	body, ok := f.responses[r.URL.Path]
	if !ok {
		body = "[]"
	}
	_, _ = w.Write([]byte(body))
}

func TestFindLiveVM(t *testing.T) {
	project := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	resources := func(items ...string) map[string]string {
		return map[string]string{"/api/marketplace-resources/": "[" + strings.Join(items, ",") + "]"}
	}

	// Entries a server that ignored the filters could return: another name, a terminated
	// VM and a tenant with the same name are never adopted.
	noise := []string{
		`{"uuid":"44444444-4444-4444-4444-444444444444","name":"m2","state":"OK","offering_type":"OpenStack.Instance"}`,
		`{"uuid":"55555555-5555-5555-5555-555555555555","name":"m1","state":"Terminated","offering_type":"OpenStack.Instance"}`,
		`{"uuid":"66666666-6666-6666-6666-666666666666","name":"m1","state":"OK","offering_type":"OpenStack.Tenant"}`,
	}

	f, waldur := newFakeWaldur(t, resources(append(noise, liveVM)...))
	got, err := findLiveVM(context.Background(), waldur, project, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Uuid != liveVMUUID || got.State != waldurclient.ResourceStateOK {
		t.Fatalf("got %+v, want the live VM", got)
	}
	query := f.queries["/api/marketplace-resources/"]
	for _, want := range []string{"name_exact=m1", "project_uuid=22222222-2222-2222-2222-222222222222", "state=OK", "state=Creating"} {
		if !strings.Contains(query, want) {
			t.Errorf("query %q lacks %q", query, want)
		}
	}

	_, waldur = newFakeWaldur(t, resources(noise...))
	if got, err := findLiveVM(context.Background(), waldur, project, "m1"); err != nil || got != nil {
		t.Fatalf("no live VM: got %+v, %v; want nil, nil", got, err)
	}

	second := strings.Replace(liveVM, "33333333", "77777777", 1)
	_, waldur = newFakeWaldur(t, resources(liveVM, second))
	if _, err := findLiveVM(context.Background(), waldur, project, "m1"); !errors.Is(err, errAmbiguousResource) {
		t.Fatalf("two live VMs: got %v, want errAmbiguousResource", err)
	}
}

func TestCreateVMAdoptsVMOrderedEarlier(t *testing.T) {
	_, waldur := newFakeWaldur(t, map[string]string{
		"/api/projects/":              testProjectJSON,
		"/api/marketplace-resources/": "[" + liveVM + "]",
	})
	vault := &recordingVault{}
	r := &WaldurMachineReconciler{Waldur: waldur, VaultClient: vault, OperatorNamespace: "operator"}
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateOK)

	if err := r.createVM(context.Background(), machine, wm, wc); err != nil {
		t.Fatal(err)
	}
	if wm.Status.MarketplaceResourceUuid != liveVMUUID {
		t.Fatalf("status records resource %q, want the existing VM", wm.Status.MarketplaceResourceUuid)
	}
	if wm.Status.State != waldurclient.CoreStatesCREATING {
		t.Fatalf("state %q, want %q until the next refresh", wm.Status.State, waldurclient.CoreStatesCREATING)
	}
	if len(vault.generated) != 0 {
		t.Fatalf("minted %d SecretIDs for an adopted VM", len(vault.generated))
	}
}

func TestCreateVMOrdersNothingWhenTheVMIsAmbiguous(t *testing.T) {
	second := strings.Replace(liveVM, "33333333", "77777777", 1)
	_, waldur := newFakeWaldur(t, map[string]string{
		"/api/projects/":              testProjectJSON,
		"/api/marketplace-resources/": "[" + liveVM + "," + second + "]",
	})
	vault := &recordingVault{}
	r := &WaldurMachineReconciler{Waldur: waldur, VaultClient: vault, OperatorNamespace: "operator"}
	wm, wc, machine := rancherTestObjects(waldurclient.ResourceStateOK)

	if err := r.createVM(context.Background(), machine, wm, wc); !errors.Is(err, errAmbiguousResource) {
		t.Fatalf("got %v, want errAmbiguousResource", err)
	}
	if wm.Status.MarketplaceResourceUuid != "" || len(vault.generated) != 0 {
		t.Fatalf("adopted %q and minted %d SecretIDs, want neither", wm.Status.MarketplaceResourceUuid, len(vault.generated))
	}
}

func TestVMOrderedSinceCache(t *testing.T) {
	key := types.NamespacedName{Namespace: "ns", Name: "m1"}
	stale := &infrastructurev1beta2.WaldurMachine{ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: "ns"}}
	latest := stale.DeepCopy()
	latest.Status.MarketplaceResourceUuid = liveVMUUID

	// The cache still has the object without the order the previous reconcile recorded.
	r := &WaldurMachineReconciler{Client: infraClient(t, stale), APIReader: infraClient(t, latest)}
	if waiting, err := r.vmOrderedSinceCache(context.Background(), key); err != nil || !waiting {
		t.Fatalf("got %v, %v; want the reconcile to wait instead of ordering", waiting, err)
	}

	r.APIReader = infraClient(t, stale)
	if waiting, err := r.vmOrderedSinceCache(context.Background(), key); err != nil || waiting {
		t.Fatalf("nothing ordered: got %v, %v; want false", waiting, err)
	}
}

func TestTenantOrderedSinceCache(t *testing.T) {
	stale := &infrastructurev1beta2.WaldurCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns"},
		Spec:       infrastructurev1beta2.WaldurClusterSpec{Datacenters: []infrastructurev1beta2.DatacenterSpec{{OfferingSlug: "dc1"}}},
	}
	latest := stale.DeepCopy()
	latest.Status.Tenants = map[string]infrastructurev1beta2.OpenStackTenant{"dc1": {MarketplaceResourceUuid: "88888888-8888-8888-8888-888888888888"}}

	r := &WaldurClusterReconciler{Client: infraClient(t, stale), APIReader: infraClient(t, latest)}
	if waiting, err := r.tenantOrderedSinceCache(context.Background(), stale); err != nil || !waiting {
		t.Fatalf("got %v, %v; want the reconcile to wait instead of ordering", waiting, err)
	}

	r.APIReader = infraClient(t, stale)
	if waiting, err := r.tenantOrderedSinceCache(context.Background(), stale); err != nil || waiting {
		t.Fatalf("nothing ordered: got %v, %v; want false", waiting, err)
	}

	// With every tenant in the cached status, nothing is read: a nil reader would fail.
	r = &WaldurClusterReconciler{}
	if waiting, err := r.tenantOrderedSinceCache(context.Background(), latest); err != nil || waiting {
		t.Fatalf("all tenants cached: got %v, %v; want false", waiting, err)
	}
}

func infraClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := infrastructurev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}
