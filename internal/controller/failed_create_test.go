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
	"time"

	waldurclient "github.com/waldur/go-client"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

func createOrder(state waldurclient.OrderState) *infrastructurev1beta2.WaldurOrder {
	return &infrastructurev1beta2.WaldurOrder{Uuid: "create-order", Type: waldurclient.RequestTypesCreate, State: state}
}

func TestIsCreateOrderFailed(t *testing.T) {
	for _, s := range []waldurclient.OrderState{
		waldurclient.OrderStateErred, waldurclient.OrderStateCanceled, waldurclient.OrderStateRejected,
	} {
		if !isCreateOrderFailed(createOrder(s)) {
			t.Errorf("create %s: want failed", s)
		}
	}
	for _, o := range []*infrastructurev1beta2.WaldurOrder{
		nil,
		createOrder(waldurclient.OrderStateDone),
		createOrder(waldurclient.OrderStatePendingProvider),
		{Type: waldurclient.RequestTypesTerminate, State: waldurclient.OrderStateRejected},
		{Type: waldurclient.RequestTypesUpdate, State: waldurclient.OrderStateErred},
	} {
		if isCreateOrderFailed(o) {
			t.Errorf("%+v: want not a failed creation", o)
		}
	}
}

func TestMachineReadyConditionReportsAFailedCreateOrder(t *testing.T) {
	r := &WaldurMachineReconciler{}
	for _, state := range []waldurclient.OrderState{waldurclient.OrderStateRejected, waldurclient.OrderStateCanceled} {
		m := &infrastructurev1beta2.WaldurMachine{Status: infrastructurev1beta2.WaldurMachineStatus{Order: createOrder(state)}}
		r.setMachineReadyCondition(m)
		c := meta.FindStatusCondition(m.Status.Conditions, "Ready")
		if c == nil || c.Reason != "ProvisioningFailed" || !strings.Contains(c.Message, "create-order is "+string(state)) {
			t.Fatalf("%s: condition %+v, want ProvisioningFailed naming the order", state, c)
		}
	}

	// An order still in progress is provisioning, and a running VM is provisioned whatever
	// its order says.
	m := &infrastructurev1beta2.WaldurMachine{Status: infrastructurev1beta2.WaldurMachineStatus{
		Order: createOrder(waldurclient.OrderStatePendingProvider)}}
	r.setMachineReadyCondition(m)
	if c := meta.FindStatusCondition(m.Status.Conditions, "Ready"); c == nil || c.Reason != "Provisioning" {
		t.Fatalf("pending order: condition %+v, want Provisioning", c)
	}
	m = &infrastructurev1beta2.WaldurMachine{Status: infrastructurev1beta2.WaldurMachineStatus{
		State: waldurclient.CoreStatesOK, Order: createOrder(waldurclient.OrderStateErred)}}
	r.setMachineReadyCondition(m)
	if c := meta.FindStatusCondition(m.Status.Conditions, "Ready"); c == nil || c.Reason != "Provisioned" {
		t.Fatalf("running VM: condition %+v, want Provisioned", c)
	}
}

func TestClusterReadyConditionReportsAFailedTenantCreateOrder(t *testing.T) {
	wc := &infrastructurev1beta2.WaldurCluster{
		Spec: infrastructurev1beta2.WaldurClusterSpec{Datacenters: []infrastructurev1beta2.DatacenterSpec{
			{OfferingSlug: "dc1"}, {OfferingSlug: "dc2"},
		}},
		Status: infrastructurev1beta2.WaldurClusterStatus{Tenants: map[string]infrastructurev1beta2.OpenStackTenant{
			"dc1": {State: waldurclient.CoreStatesOK},
			"dc2": {Order: createOrder(waldurclient.OrderStateRejected)},
		}},
	}
	if anyTenantPending(wc.Status.Tenants) {
		t.Fatal("a tenant whose creation order was rejected is not pending: it would be requeued every 15 s forever")
	}
	(&WaldurClusterReconciler{}).setReadyCondition(wc)
	c := meta.FindStatusCondition(wc.Status.Conditions, "Ready")
	if c == nil || c.Reason != "ProvisioningFailed" || !strings.Contains(c.Message, "dc2 (creation order create-order is rejected)") {
		t.Fatalf("condition %+v, want ProvisioningFailed naming the tenant and the order", c)
	}
	if wc.Status.Ready {
		t.Fatal("the cluster is not ready")
	}

	// A tenant being ordered is still pending.
	wc.Status.Tenants["dc2"] = infrastructurev1beta2.OpenStackTenant{Order: createOrder(waldurclient.OrderStateExecuting)}
	if !anyTenantPending(wc.Status.Tenants) {
		t.Fatal("a tenant whose order runs is pending")
	}
}

func TestClusterReadyIgnoresAStaleFailedOrderOfAnOKTenant(t *testing.T) {
	// An erred order retried in Waldur creates the tenant, but the controller does not read
	// an order again once it has failed: the tenant is OK while its order still says erred.
	wc := &infrastructurev1beta2.WaldurCluster{
		Spec: infrastructurev1beta2.WaldurClusterSpec{Datacenters: []infrastructurev1beta2.DatacenterSpec{{OfferingSlug: "dc1"}}},
		Status: infrastructurev1beta2.WaldurClusterStatus{Tenants: map[string]infrastructurev1beta2.OpenStackTenant{
			"dc1": {State: waldurclient.CoreStatesOK, Order: createOrder(waldurclient.OrderStateErred)},
		}},
	}
	if got := tenantFailures(wc.Status.Tenants); len(got) != 0 {
		t.Fatalf("failures %v: an OK tenant has not failed", got)
	}
	(&WaldurClusterReconciler{}).setReadyCondition(wc)
	if c := meta.FindStatusCondition(wc.Status.Conditions, "Ready"); c == nil || c.Status != metav1.ConditionTrue || !wc.Status.Ready {
		t.Fatalf("condition %+v, ready %v: want the cluster ready", c, wc.Status.Ready)
	}
}

func TestMachineDeleteReleasesAMachineWhoseResourceIsAlreadyTerminated(t *testing.T) {
	// A rejected creation order leaves the resource Terminated in Waldur, which refuses to
	// terminate it again: deleting the machine, the way to retry, must not wait forever.
	m := &infrastructurev1beta2.WaldurMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: "ns", Finalizers: []string{machineFinalizer},
			DeletionTimestamp: &metav1.Time{Time: time.Now()}},
		Status: infrastructurev1beta2.WaldurMachineStatus{
			MarketplaceResourceUuid: backoffResourceUUID, Order: createOrder(waldurclient.OrderStateRejected),
		},
	}
	c, waldur, f := backoffClient(t, m)
	f.resourceState = "Terminated"
	r := &WaldurMachineReconciler{Client: c, Waldur: waldur}
	ctx := context.Background()
	got := &infrastructurev1beta2.WaldurMachine{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(m), got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileDelete(ctx, got); err != nil || f.submitted != 0 {
		t.Fatalf("err %v, submitted %d: want no termination order", err, f.submitted)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(m), got); !apierrors.IsNotFound(err) {
		t.Fatalf("err %v, finalizers %v: want the finalizer released and the machine gone", err, got.Finalizers)
	}
}

func TestClusterDeleteSkipsATenantWhoseResourceIsAlreadyTerminated(t *testing.T) {
	wc := &infrastructurev1beta2.WaldurCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns", Finalizers: []string{finalizer},
			DeletionTimestamp: &metav1.Time{Time: time.Now()}},
		Status: infrastructurev1beta2.WaldurClusterStatus{Tenants: map[string]infrastructurev1beta2.OpenStackTenant{"dc1": {
			MarketplaceResourceUuid: backoffResourceUUID, Order: createOrder(waldurclient.OrderStateRejected),
		}}},
	}
	c, waldur, f := backoffClient(t, wc)
	f.resourceState = "Terminated"
	r := &WaldurClusterReconciler{Client: c, Waldur: waldur}
	ctx := context.Background()
	got := &infrastructurev1beta2.WaldurCluster{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(wc), got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileDelete(ctx, got); err != nil || f.submitted != 0 {
		t.Fatalf("err %v, submitted %d: want no termination order", err, f.submitted)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(wc), got); !apierrors.IsNotFound(err) {
		t.Fatalf("err %v, finalizers %v: want the finalizer released and the cluster gone", err, got.Finalizers)
	}
}

func TestOrderMayChange(t *testing.T) {
	cases := []struct {
		order *infrastructurev1beta2.WaldurOrder
		want  bool
	}{
		{createOrder(waldurclient.OrderStatePendingProvider), true},
		{createOrder(waldurclient.OrderStateExecuting), true},
		// Only erred orders can be retried in Waldur.
		{createOrder(waldurclient.OrderStateErred), true},
		{createOrder(waldurclient.OrderStateRejected), false},
		{createOrder(waldurclient.OrderStateCanceled), false},
		{createOrder(waldurclient.OrderStateDone), false},
		{&infrastructurev1beta2.WaldurOrder{Type: waldurclient.RequestTypesTerminate, State: waldurclient.OrderStateErred}, false},
	}
	for _, tc := range cases {
		if got := orderMayChange(tc.order); got != tc.want {
			t.Errorf("%s %s: got %v, want %v", tc.order.Type, tc.order.State, got, tc.want)
		}
	}
}

const retriedOrderUUID = "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a"

// retryWaldur serves an order that an admin retried, now executing, and its resource,
// being created again. It counts how often the order is read.
type retryWaldur struct{ orderReads int }

func (f *retryWaldur) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/marketplace-orders/"):
		f.orderReads++
		_, _ = w.Write([]byte(`{"uuid":"` + retriedOrderUUID + `","type":"Create","state":"executing"}`))
	case strings.HasPrefix(r.URL.Path, "/api/marketplace-resources/"):
		_, _ = w.Write([]byte(`{"state":"Creating"}`))
	default:
		http.NotFound(w, r)
	}
}

func retryClient(t *testing.T) (waldurclient.ClientWithResponses, *retryWaldur) {
	t.Helper()
	f := &retryWaldur{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	waldur, err := waldurclient.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return *waldur, f
}

func TestARetriedErredCreateOrderIsNoticed(t *testing.T) {
	ctx := context.Background()
	retried := func() *infrastructurev1beta2.WaldurOrder {
		o := createOrder(waldurclient.OrderStateErred)
		o.Uuid = retriedOrderUUID
		return o
	}

	// A machine: the order is read again, and the machine is provisioning, not failed.
	waldur, f := retryClient(t)
	r := &WaldurMachineReconciler{Waldur: waldur}
	m := &infrastructurev1beta2.WaldurMachine{Status: infrastructurev1beta2.WaldurMachineStatus{
		MarketplaceResourceUuid: backoffResourceUUID, Order: retried()}}
	if err := r.refreshVM(ctx, m); err != nil {
		t.Fatal(err)
	}
	r.setMachineReadyCondition(m)
	if c := meta.FindStatusCondition(m.Status.Conditions, "Ready"); m.Status.Order.State != waldurclient.OrderStateExecuting ||
		c == nil || c.Reason != "Provisioning" {
		t.Fatalf("order %s, condition %+v: want the retry noticed and the machine provisioning", m.Status.Order.State, c)
	}

	// A tenant: the same, and it is pending again, so it is looked at every 15 s.
	cr := &WaldurClusterReconciler{Waldur: waldur}
	tenant := infrastructurev1beta2.OpenStackTenant{MarketplaceResourceUuid: backoffResourceUUID, Order: retried()}
	if err := cr.refreshTenant(ctx, &tenant); err != nil {
		t.Fatal(err)
	}
	tenants := map[string]infrastructurev1beta2.OpenStackTenant{"dc1": tenant}
	if tenant.Order.State != waldurclient.OrderStateExecuting || len(tenantFailures(tenants)) != 0 || !anyTenantPending(tenants) {
		t.Fatalf("order %s, failures %v: want the retry noticed and the tenant pending", tenant.Order.State, tenantFailures(tenants))
	}

	// A rejected order is final, and is not read again.
	reads := f.orderReads
	rejected := retried()
	rejected.State = waldurclient.OrderStateRejected
	m = &infrastructurev1beta2.WaldurMachine{Status: infrastructurev1beta2.WaldurMachineStatus{
		MarketplaceResourceUuid: backoffResourceUUID, Order: rejected}}
	if err := r.refreshVM(ctx, m); err != nil {
		t.Fatal(err)
	}
	if f.orderReads != reads || m.Status.Order.State != waldurclient.OrderStateRejected {
		t.Fatalf("reads %d -> %d, state %s: a rejected order must not be read again", reads, f.orderReads, m.Status.Order.State)
	}
}
