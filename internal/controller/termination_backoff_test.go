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
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
)

const (
	backoffResourceUUID = "6a1b8f5e-1f4b-4c39-9d2a-0d6a8e2f7c11"
	backoffNewOrderUUID = "0b3c7d2e-5a6f-4e8b-9c1d-2e3f4a5b6c7d"
)

func terminateOrder(state waldurclient.OrderState) *infrastructurev1beta2.WaldurOrder {
	return &infrastructurev1beta2.WaldurOrder{
		Uuid: "old-order", Type: waldurclient.RequestTypesTerminate, State: state,
		MarketplaceResourceUuid: backoffResourceUUID,
	}
}

func TestOrderStates(t *testing.T) {
	for _, s := range []waldurclient.OrderState{
		waldurclient.OrderStateErred, waldurclient.OrderStateCanceled, waldurclient.OrderStateRejected,
	} {
		if !isOrderFailed(s) || !isOrderTerminal(s) {
			t.Errorf("%s: want failed and terminal", s)
		}
	}
	if isOrderFailed(waldurclient.OrderStateDone) || !isOrderTerminal(waldurclient.OrderStateDone) {
		t.Error("done: want terminal, not failed")
	}
	for _, s := range []waldurclient.OrderState{waldurclient.OrderStatePendingProvider, waldurclient.OrderStateExecuting} {
		if isOrderFailed(s) || isOrderTerminal(s) {
			t.Errorf("%s: want neither failed nor terminal", s)
		}
	}
}

func TestTerminationRetryWait(t *testing.T) {
	t0 := time.Now()
	var failures int32
	var failedAt *metav1.Time

	if wait := terminationRetryWait(terminateOrder(waldurclient.OrderStatePendingProvider), &failures, &failedAt, t0); wait != 0 || failures != 0 {
		t.Fatalf("an order in progress: wait %s, failures %d", wait, failures)
	}
	create := terminateOrder(waldurclient.OrderStateErred)
	create.Type = waldurclient.RequestTypesCreate
	if wait := terminationRetryWait(create, &failures, &failedAt, t0); wait != 0 || failures != 0 {
		t.Fatalf("a failed create order is not a failed termination: wait %s, failures %d", wait, failures)
	}

	rejected := terminateOrder(waldurclient.OrderStateRejected)
	if wait := terminationRetryWait(rejected, &failures, &failedAt, t0); wait != time.Minute || failures != 1 {
		t.Fatalf("first failure: wait %s, failures %d; want 1m, 1", wait, failures)
	}
	// Seen again: counted once, and the wait runs from when it was first seen.
	if wait := terminationRetryWait(rejected, &failures, &failedAt, t0.Add(20*time.Second)); wait != 40*time.Second || failures != 1 {
		t.Fatalf("seen again: wait %s, failures %d; want 40s, 1", wait, failures)
	}
	if wait := terminationRetryWait(rejected, &failures, &failedAt, t0.Add(time.Minute)); wait != 0 {
		t.Fatalf("after the back-off: wait %s, want 0", wait)
	}

	// The next orders fail too: the wait grows, up to 30 minutes.
	for _, want := range []time.Duration{5 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		failedAt = nil // a new order was submitted
		if wait := terminationRetryWait(terminateOrder(waldurclient.OrderStateErred), &failures, &failedAt, t0); wait != want {
			t.Fatalf("failure %d: wait %s, want %s", failures, wait, want)
		}
	}
}

// terminateWaldur serves an erred VM and its marketplace resource, and counts termination
// orders. resourceState is the resource's state, Erred unless set.
type terminateWaldur struct {
	submitted     int
	resourceState string
}

func (f *terminateWaldur) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/terminate/"):
		f.submitted++
		_, _ = w.Write([]byte(`{"order_uuid":"` + backoffNewOrderUUID + `"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/marketplace-resources/"):
		state := f.resourceState
		if state == "" {
			state = "Erred"
		}
		_, _ = w.Write([]byte(`{"state":"` + state + `"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/openstack-instances/"):
		_, _ = w.Write([]byte(`{"state":"ERRED","runtime_state":""}`))
	default:
		http.NotFound(w, r)
	}
}

func backoffClient(t *testing.T, objects ...client.Object) (client.Client, waldurclient.ClientWithResponses, *terminateWaldur) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := infrastructurev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&infrastructurev1beta2.WaldurMachine{}, &infrastructurev1beta2.WaldurCluster{}).Build()
	f := &terminateWaldur{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	waldur, err := waldurclient.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return c, *waldur, f
}

func TestMachineDeleteBacksOffAfterARejectedTermination(t *testing.T) {
	vm := "3f2e1d0c-9b8a-4765-8432-10fedcba9876"
	m := &infrastructurev1beta2.WaldurMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: "ns", Finalizers: []string{machineFinalizer},
			DeletionTimestamp: &metav1.Time{Time: time.Now()}},
		Status: infrastructurev1beta2.WaldurMachineStatus{
			MarketplaceResourceUuid: backoffResourceUUID, VmUuid: &vm,
			Order: terminateOrder(waldurclient.OrderStateRejected),
		},
	}
	c, waldur, f := backoffClient(t, m)
	r := &WaldurMachineReconciler{Client: c, Waldur: waldur}
	ctx := context.Background()
	get := func() *infrastructurev1beta2.WaldurMachine {
		got := &infrastructurev1beta2.WaldurMachine{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(m), got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// A rejected order is not polled forever, and no new order is submitted yet.
	res, err := r.reconcileDelete(ctx, get())
	if err != nil || f.submitted != 0 || res.RequeueAfter <= 30*time.Second || res.RequeueAfter > time.Minute {
		t.Fatalf("result %+v, err %v, submitted %d: want a wait of up to a minute and no order", res, err, f.submitted)
	}
	got := get()
	cond := meta.FindStatusCondition(got.Status.Conditions, "Deleting")
	if got.Status.TerminationFailures != 1 || got.Status.TerminationFailedAt == nil ||
		cond == nil || cond.Reason != "TerminationFailed" || !strings.Contains(cond.Message, "old-order is rejected") ||
		!strings.Contains(cond.Message, got.Status.TerminationFailedAt.Add(time.Minute).UTC().Format(time.RFC3339)) {
		t.Fatalf("status %+v, condition %+v: want the failure recorded and explained", got.Status, cond)
	}

	// Reconciles during the back-off submit nothing, and leave the status as it is: every
	// status change triggers another reconcile, so a message counting down would make the
	// controller reconcile about once a second for the whole back-off.
	time.Sleep(1100 * time.Millisecond)
	if _, err := r.reconcileDelete(ctx, get()); err != nil || f.submitted != 0 {
		t.Fatalf("err %v, submitted %d: want no order during the back-off", err, f.submitted)
	}
	if again := get(); !equality.Semantic.DeepEqual(again.Status, got.Status) {
		t.Fatalf("status changed during the back-off:\n%+v\nthen\n%+v", got.Status, again.Status)
	}

	// Once the back-off has passed, a new order is submitted and the failure time cleared.
	got = get()
	got.Status.TerminationFailedAt = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	if err := c.Status().Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileDelete(ctx, get()); err != nil || f.submitted != 1 {
		t.Fatalf("err %v, submitted %d: want one new order", err, f.submitted)
	}
	got = get()
	if got.Status.Order.Uuid != backoffNewOrderUUID || got.Status.TerminationFailedAt != nil || got.Status.TerminationFailures != 1 {
		t.Fatalf("status %+v: want the new order, the failure time cleared and the count kept", got.Status)
	}
}

func TestClusterDeleteBacksOffAfterAFailedTenantTermination(t *testing.T) {
	wc := &infrastructurev1beta2.WaldurCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "ns", Finalizers: []string{finalizer},
			DeletionTimestamp: &metav1.Time{Time: time.Now()}},
		Status: infrastructurev1beta2.WaldurClusterStatus{Tenants: map[string]infrastructurev1beta2.OpenStackTenant{"dc1": {
			MarketplaceResourceUuid: backoffResourceUUID, Order: terminateOrder(waldurclient.OrderStateErred),
		}}},
	}
	c, waldur, f := backoffClient(t, wc)
	r := &WaldurClusterReconciler{Client: c, Waldur: waldur}
	ctx := context.Background()
	got := &infrastructurev1beta2.WaldurCluster{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(wc), got); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileDelete(ctx, got); err != nil || f.submitted != 0 {
		t.Fatalf("err %v, submitted %d: want no new tenant order during the back-off", err, f.submitted)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(wc), got); err != nil {
		t.Fatal(err)
	}
	first := got.Status.DeepCopy()
	time.Sleep(1100 * time.Millisecond)
	if _, err := r.reconcileDelete(ctx, got.DeepCopy()); err != nil || f.submitted != 0 {
		t.Fatalf("err %v, submitted %d: want no new tenant order during the back-off", err, f.submitted)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(wc), got); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(*first, got.Status) {
		t.Fatalf("status changed during the back-off:\n%+v\nthen\n%+v", *first, got.Status)
	}
	tenant := got.Status.Tenants["dc1"]
	cond := meta.FindStatusCondition(got.Status.Conditions, "Deleting")
	if tenant.TerminationFailures != 1 || tenant.TerminationFailedAt == nil ||
		cond == nil || cond.Reason != "TerminationFailed" || !strings.Contains(cond.Message, "dc1") {
		t.Fatalf("tenant %+v, condition %+v: want the failure recorded and explained", tenant, cond)
	}
}
