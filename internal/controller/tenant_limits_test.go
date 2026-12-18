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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	tenantResourceUUID = "99999999-9999-9999-9999-999999999999"
	limitsOrderUUID    = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
)

// testFlavors resolves "small" (2 cores, 4 GiB) and "large" (8 cores, 16 GiB).
func testFlavors(name string) (int64, int64, error) {
	switch name {
	case "small":
		return 2, 4096, nil
	case "large":
		return 8, 16384, nil
	}
	return 0, 0, errors.Errorf("flavor %q not found", name)
}

func testMachine(name, offering, flavor string, dataGB int) infrastructurev1beta2.WaldurMachine {
	m := infrastructurev1beta2.WaldurMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{clusterv1.ClusterNameLabel: "c1"}},
		Spec:       infrastructurev1beta2.WaldurMachineSpec{OfferingSlug: offering, Flavor: flavor},
	}
	if dataGB > 0 {
		m.Spec.DataDiskSize = &dataGB
	}
	return m
}

func TestNodeGroupQuota(t *testing.T) {
	data, vsan := 50, 100
	dc := infrastructurev1beta2.DatacenterSpec{NodeGroups: []infrastructurev1beta2.NodeGroupSpec{
		{Type: "worker", Flavor: "small", Count: 2, DataDiskSize: &data},
		{Type: "storage", Flavor: "large", Count: 1, VsanDiskSize: &vsan},
	}}
	got, err := nodeGroupQuota(dc, testFlavors)
	if err != nil {
		t.Fatal(err)
	}
	want := quota{cores: 2*2 + 8, ramMiB: 2*4096 + 16384, storageMiB: 3*systemDiskMB + 2*50*1024 + 100*1024}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	dc.NodeGroups[0].Flavor = "missing"
	if _, err := nodeGroupQuota(dc, testFlavors); err == nil {
		t.Fatal("unknown flavor: want an error")
	}
}

func TestMachineQuota(t *testing.T) {
	deleting := testMachine("c-deleting", "dc1", "small", 0)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	gone := testMachine("d-gone", "dc1", "large", 0)
	gone.Status.Order = &infrastructurev1beta2.WaldurOrder{
		Type: waldurclient.RequestTypesTerminate, State: waldurclient.OrderStateDone,
	}
	machines := []infrastructurev1beta2.WaldurMachine{
		testMachine("b-worker", "dc1", "small", 50),
		testMachine("a-cp", "dc1", "large", 0),
		testMachine("other-dc", "dc2", "large", 0),
		deleting, gone,
	}
	sizing, err := machineQuota(machines, "dc1", testFlavors)
	if err != nil {
		t.Fatal(err)
	}
	got, names := sizing.quota, sizing.names
	if sizing.allOrdered {
		t.Fatal("no machine has its VM ordered")
	}
	sys := int64(infrastructurev1beta2.DefaultSystemDiskSizeGB) * 1024
	want := quota{cores: 2 + 8 + 2, ramMiB: 4096 + 16384 + 4096, storageMiB: 3*sys + 50*1024}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if strings.Join(names, ",") != "a-cp,b-worker,c-deleting" {
		t.Fatalf("names %v: want the dc1 machines whose VMs exist, sorted", names)
	}
}

func TestDesiredTenantQuotaTakesTheLargerPerDimension(t *testing.T) {
	spec := quota{cores: 10, ramMiB: 1000, storageMiB: 5}
	machines := quota{cores: 4, ramMiB: 3000, storageMiB: 9}
	got := desiredTenantQuota(spec, machines)
	want := reservedQuota().add(quota{cores: 10, ramMiB: 3000, storageMiB: 9})
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestPlanLimits(t *testing.T) {
	desired := map[string]int64{limitCores: 10, limitRAM: 2048, limitStorage: 4096}
	other := map[string]int64{limitCores: 6, limitRAM: 2048, limitStorage: 4096}
	larger := map[string]int64{limitCores: 12, limitRAM: 2048, limitStorage: 4096}
	update := func(state waldurclient.OrderState, limits map[string]int64) *infrastructurev1beta2.WaldurOrder {
		return &infrastructurev1beta2.WaldurOrder{Type: waldurclient.RequestTypesUpdate, State: state, Limits: limits}
	}
	ok := waldurclient.ResourceStateOK
	cases := []struct {
		name   string
		tenant infrastructurev1beta2.OpenStackTenant
		retry  bool
		shrink bool
		want   limitsAction
	}{
		{"applied", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok, Limits: desired}, false, false, limitsApplied},
		{"other keys do not matter", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: map[string]int64{limitCores: 10, limitRAM: 2048, limitStorage: 4096, "gigabytes_ssd": 7}}, false, false, limitsApplied},
		{"differs", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok, Limits: other}, false, false, limitsSubmit},
		{"tenant not ready", infrastructurev1beta2.OpenStackTenant{
			MarketplaceResourceState: waldurclient.ResourceStateCreating, Limits: other}, false, false, limitsWait},
		{"update in progress", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: waldurclient.ResourceStateUpdating,
			Limits: other, Order: update(waldurclient.OrderStatePendingProvider, desired)}, false, false, limitsWait},
		{"done update reported in another form", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: other, Order: update(waldurclient.OrderStateDone, desired)}, false, false, limitsApplied},
		{"same limits refused", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: other, Order: update(waldurclient.OrderStateRejected, desired)}, false, false, limitsFailed},
		{"same limits refused, retry due", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: other, Order: update(waldurclient.OrderStateErred, desired)}, true, false, limitsSubmit},
		{"other limits refused", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: other, Order: update(waldurclient.OrderStateCanceled, other)}, false, false, limitsSubmit},
		{"larger, shrink deferred", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: larger}, false, false, limitsShrinkDeferred},
		{"larger, stable long enough", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: larger}, false, true, limitsSubmit},
		{"grow is never deferred", infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: ok,
			Limits: other}, false, false, limitsSubmit},
	}
	for _, tc := range cases {
		if got := planLimits(tc.tenant, desired, tc.retry, tc.shrink); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRequestedLimitsKeepsUnmanagedLimits(t *testing.T) {
	got := requestedLimits(
		map[string]int64{limitCores: 1, limitRAM: 2, limitStorage: 3, "gigabytes_ssd": 40},
		map[string]int64{limitCores: 10, limitRAM: 20, limitStorage: 30},
	)
	want := map[string]float64{limitCores: 10, limitRAM: 20, limitStorage: 30, "gigabytes_ssd": 40}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// limitsWaldur serves an offering, two flavors, update_limits and the order it creates.
type limitsWaldur struct {
	t         *testing.T
	requested map[string]float64
}

func (f *limitsWaldur) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/marketplace-public-offerings/":
		_, _ = io.WriteString(w, `[{"uuid":"12121212-1212-1212-1212-121212121212","slug":"dc1","url":"http://waldur.invalid/o/","plans":[]}]`)
	case r.URL.Path == "/api/openstack-flavors/":
		switch r.URL.Query().Get("name_exact") {
		case "small":
			_, _ = io.WriteString(w, `[{"name":"small","cores":2,"ram":4096}]`)
		default:
			_, _ = io.WriteString(w, `[]`)
		}
	case r.Method == http.MethodPost && r.URL.Path == "/api/marketplace-resources/"+tenantResourceUUID+"/update_limits/":
		var body struct {
			Limits map[string]float64 `json:"limits"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Errorf("update_limits body: %v", err)
		}
		f.requested = body.Limits
		_, _ = io.WriteString(w, `{"order_uuid":"`+limitsOrderUUID+`"}`)
	case r.URL.Path == "/api/marketplace-orders/"+limitsOrderUUID+"/":
		_, _ = io.WriteString(w, `{"uuid":"`+limitsOrderUUID+`","type":"Update","state":"pending-provider",`+
			`"marketplace_resource_uuid":"`+tenantResourceUUID+`"}`)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func limitsReconciler(t *testing.T, objects ...infrastructurev1beta2.WaldurMachine) (*WaldurClusterReconciler, *limitsWaldur) {
	t.Helper()
	f := &limitsWaldur{t: t}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	waldur, err := waldurclient.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := infrastructurev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for i := range objects {
		b = b.WithObjects(&objects[i])
	}
	return &WaldurClusterReconciler{Client: b.Build(), Waldur: *waldur}, f
}

// limitsCluster is a WaldurCluster owned by the CAPI Cluster "c1" under another name, as
// ClusterClass names them: its machines carry the Cluster's name, not its own.
func limitsCluster(limits map[string]int64) *infrastructurev1beta2.WaldurCluster {
	return &infrastructurev1beta2.WaldurCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-infra", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "cluster.x-k8s.io/v1beta1", Kind: "Cluster", Name: "c1", UID: "u1",
		}}},
		Spec: infrastructurev1beta2.WaldurClusterSpec{Datacenters: []infrastructurev1beta2.DatacenterSpec{{
			Name: "dc", OfferingSlug: "dc1",
			NodeGroups: []infrastructurev1beta2.NodeGroupSpec{{Type: "worker", Flavor: "small", Count: 1}},
		}}},
		Status: infrastructurev1beta2.WaldurClusterStatus{Tenants: map[string]infrastructurev1beta2.OpenStackTenant{"dc1": {
			MarketplaceResourceUuid:  tenantResourceUUID,
			MarketplaceResourceState: waldurclient.ResourceStateOK,
			Limits:                   limits,
		}}},
	}
}

func TestReconcileTenantLimitsGrowsForANewMachine(t *testing.T) {
	// The spec has one worker (limitsCluster); a MachineDeployment scaled to two created a second machine.
	r, f := limitsReconciler(t, testMachine("w1", "dc1", "small", 0), testMachine("w2", "dc1", "small", 0))
	specOnly := desiredTenantQuota(quota{cores: 2, ramMiB: 4096, storageMiB: systemDiskMB}, quota{}).limits()
	current := map[string]int64{limitCores: specOnly[limitCores], limitRAM: specOnly[limitRAM],
		limitStorage: specOnly[limitStorage], "gigabytes_ssd": 5}
	wc := limitsCluster(current)
	tenants := wc.Status.Tenants

	results := r.reconcileTenantLimits(context.Background(), wc, tenants)
	if len(results) != 1 || results[0].err != nil || results[0].action != limitsSubmit {
		t.Fatalf("results %+v, want one submitted update", results)
	}
	sys := int64(infrastructurev1beta2.DefaultSystemDiskSizeGB) * 1024
	want := desiredTenantQuota(quota{cores: 2, ramMiB: 4096, storageMiB: systemDiskMB},
		quota{cores: 4, ramMiB: 8192, storageMiB: 2 * sys}).limits()
	for k, v := range want {
		if f.requested[k] != float64(v) {
			t.Fatalf("requested %v, want %v", f.requested, want)
		}
	}
	if f.requested["gigabytes_ssd"] != 5 {
		t.Fatalf("requested %v: an unmanaged limit was dropped", f.requested)
	}
	tenant := tenants["dc1"]
	if tenant.Order == nil || tenant.Order.Uuid != limitsOrderUUID || tenant.Order.State != waldurclient.OrderStatePendingProvider ||
		!managedLimitsEqual(tenant.Order.Limits, want) {
		t.Fatalf("order %+v, want the update order with the requested limits", tenant.Order)
	}
	if len(tenant.LimitsCover) != 0 {
		t.Fatalf("cover %v: the current limits fit one worker, not two", tenant.LimitsCover)
	}
	if !setTenantLimitsCondition(wc, tenants, results) {
		t.Fatal("the condition must report an update in progress")
	}
	if c := meta.FindStatusCondition(wc.Status.Conditions, TenantLimitsReadyCondition); c == nil || c.Reason != "Updating" {
		t.Fatalf("condition %+v, want Updating", c)
	}

	// The update completed: the machines are covered and nothing is requested again.
	f.requested = nil
	tenant.Order.State = waldurclient.OrderStateDone
	tenant.Limits = want
	tenants["dc1"] = tenant
	results = r.reconcileTenantLimits(context.Background(), wc, tenants)
	if results[0].action != limitsApplied || f.requested != nil {
		t.Fatalf("results %+v, requested %v: want applied and no request", results, f.requested)
	}
	if got := strings.Join(tenants["dc1"].LimitsCover, ","); got != "w1,w2" {
		t.Fatalf("cover %q, want w1,w2", got)
	}
	if setTenantLimitsCondition(wc, tenants, results) {
		t.Fatal("no update is in progress any more")
	}
	if c := meta.FindStatusCondition(wc.Status.Conditions, TenantLimitsReadyCondition); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v, want True", c)
	}
}

func orderedMachine(name string) infrastructurev1beta2.WaldurMachine {
	m := testMachine(name, "dc1", "small", 0)
	m.Status.MarketplaceResourceUuid = "vm-" + name
	return m
}

func TestReconcileTenantLimitsShrinksOnlyOnceStable(t *testing.T) {
	// The spec went from three workers to one, and one machine is left. The machine fits
	// in the larger limits, and the shrink waits until the cluster has been stable: an
	// Update order puts the tenant in Updating until it is approved, and no VM is ordered
	// into it meanwhile.
	r, f := limitsReconciler(t, orderedMachine("w1"))
	large := desiredTenantQuota(quota{cores: 6, ramMiB: 3 * 4096, storageMiB: 3 * systemDiskMB}, quota{}).limits()
	wc := limitsCluster(large)
	dc := wc.Spec.Datacenters[0]
	t0 := time.Now()

	tenant := wc.Status.Tenants["dc1"]
	action, _, err := r.reconcileOneTenantLimits(context.Background(), dc, &tenant, []infrastructurev1beta2.WaldurMachine{orderedMachine("w1")}, t0)
	if err != nil || action != limitsShrinkDeferred || f.requested != nil {
		t.Fatalf("action %d, err %v, requested %v: want the shrink deferred", action, err, f.requested)
	}
	if got := strings.Join(tenant.LimitsCover, ","); got != "w1" {
		t.Fatalf("cover %q: the machine fits in the current limits", got)
	}
	since := tenant.DesiredLimitsSince

	// Still deferred shortly after; the stable-since time is kept.
	action, _, _ = r.reconcileOneTenantLimits(context.Background(), dc, &tenant, []infrastructurev1beta2.WaldurMachine{orderedMachine("w1")}, t0.Add(time.Minute))
	if action != limitsShrinkDeferred || !tenant.DesiredLimitsSince.Equal(since) {
		t.Fatalf("action %d, since %v: want deferred since %v", action, tenant.DesiredLimitsSince, since)
	}

	// A machine still waiting for its VM keeps the shrink deferred, however long it waits.
	waiting := testMachine("w2", "dc1", "small", 0)
	both := []infrastructurev1beta2.WaldurMachine{orderedMachine("w1"), waiting}
	tenant.DesiredLimitsSince = &metav1.Time{Time: t0.Add(-time.Hour)}
	tenant.DesiredLimits = desiredLimitsFor(t, r, dc, both)
	action, _, _ = r.reconcileOneTenantLimits(context.Background(), dc, &tenant, both, t0)
	if action != limitsShrinkDeferred || f.requested != nil {
		t.Fatalf("action %d, requested %v: a waiting machine must defer the shrink", action, f.requested)
	}

	// Stable long enough, every VM ordered: the shrink is requested.
	tenant.DesiredLimits = desiredLimitsFor(t, r, dc, []infrastructurev1beta2.WaldurMachine{orderedMachine("w1")})
	tenant.DesiredLimitsSince = &metav1.Time{Time: t0.Add(-shrinkStableFor - time.Minute)}
	action, _, err = r.reconcileOneTenantLimits(context.Background(), dc, &tenant, []infrastructurev1beta2.WaldurMachine{orderedMachine("w1")}, t0)
	if err != nil || action != limitsSubmit || f.requested == nil {
		t.Fatalf("action %d, err %v, requested %v: want the shrink requested", action, err, f.requested)
	}
}

// desiredLimitsFor computes what a tenant needs for machines, as the reconcile does.
func desiredLimitsFor(
	t *testing.T, r *WaldurClusterReconciler, dc infrastructurev1beta2.DatacenterSpec, machines []infrastructurev1beta2.WaldurMachine,
) map[string]int64 {
	t.Helper()
	scratch := infrastructurev1beta2.OpenStackTenant{MarketplaceResourceState: waldurclient.ResourceStateCreating}
	_, _, err := r.reconcileOneTenantLimits(context.Background(), dc, &scratch, machines, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return scratch.DesiredLimits
}

func TestReconcileTenantLimitsWaitsAfterAFailureFromWhenItIsSeen(t *testing.T) {
	// The update was submitted long ago and rejected only now, as a manual approval would
	// be: the retry delay runs from the rejection, not from the submission.
	r, f := limitsReconciler(t, orderedMachine("w1"), orderedMachine("w2"))
	machines := []infrastructurev1beta2.WaldurMachine{orderedMachine("w1"), orderedMachine("w2")}
	wc := limitsCluster(nil)
	dc := wc.Spec.Datacenters[0]
	want := desiredLimitsFor(t, r, dc, machines)
	small := desiredTenantQuota(quota{cores: 2, ramMiB: 4096, storageMiB: systemDiskMB}, quota{}).limits()
	tenant := wc.Status.Tenants["dc1"]
	tenant.Limits = small
	tenant.Order = &infrastructurev1beta2.WaldurOrder{Uuid: limitsOrderUUID, Type: waldurclient.RequestTypesUpdate,
		State: waldurclient.OrderStateRejected, Limits: want}
	t0 := time.Now()

	for _, after := range []time.Duration{0, limitsRetryAfter - time.Minute} {
		action, _, err := r.reconcileOneTenantLimits(context.Background(), dc, &tenant, machines, t0.Add(after))
		if err != nil || action != limitsFailed || f.requested != nil {
			t.Fatalf("%s after the rejection: action %d, err %v, requested %v: want no new request", after, action, err, f.requested)
		}
		if tenant.LimitsUpdateFailedAt == nil || !tenant.LimitsUpdateFailedAt.Time.Equal(t0) {
			t.Fatalf("failed at %v, want %v", tenant.LimitsUpdateFailedAt, t0)
		}
	}
	action, _, err := r.reconcileOneTenantLimits(context.Background(), dc, &tenant, machines, t0.Add(limitsRetryAfter))
	if err != nil || action != limitsSubmit || f.requested == nil {
		t.Fatalf("action %d, err %v: want the same limits requested again after the delay", action, err)
	}
	if tenant.LimitsUpdateFailedAt != nil {
		t.Fatal("a new update clears the failure time")
	}
}

func TestReconcileTenantLimitsRefusesWhenCurrentLimitsAreUnknown(t *testing.T) {
	// Waldur replaces the limits as a whole: without the current ones, the tenant's other
	// limits would be wiped.
	r, f := limitsReconciler(t, orderedMachine("w1"))
	wc := limitsCluster(nil)
	tenant := wc.Status.Tenants["dc1"]
	action, _, err := r.reconcileOneTenantLimits(context.Background(), wc.Spec.Datacenters[0], &tenant,
		[]infrastructurev1beta2.WaldurMachine{orderedMachine("w1")}, time.Now())
	if err == nil || action != limitsWait || f.requested != nil {
		t.Fatalf("action %d, err %v, requested %v: want no request and an error", action, err, f.requested)
	}
}

func TestWaldurMachineToClusterFindsTheOwnedWaldurCluster(t *testing.T) {
	wc := limitsCluster(nil)
	other := limitsCluster(nil)
	other.Name, other.OwnerReferences[0].Name = "c2-infra", "c2"
	scheme := runtime.NewScheme()
	if err := infrastructurev1beta2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &WaldurClusterReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(wc, other).Build()}
	m := testMachine("w1", "dc1", "small", 0)
	got := r.waldurMachineToCluster(context.Background(), &m)
	if len(got) != 1 || got[0].Name != "c1-infra" || got[0].Namespace != "ns" {
		t.Fatalf("requests %v, want ns/c1-infra", got)
	}
}

func TestSetTenantLimitsConditionWaitsForTenants(t *testing.T) {
	wc := limitsCluster(nil)
	setTenantLimitsCondition(wc, wc.Status.Tenants, nil)
	if c := meta.FindStatusCondition(wc.Status.Conditions, TenantLimitsReadyCondition); c == nil || c.Reason != "WaitingForTenants" {
		t.Fatalf("no tenant ordered yet: condition %+v, want WaitingForTenants", c)
	}
	setTenantLimitsCondition(wc, wc.Status.Tenants, []tenantLimitsResult{{offering: "dc1", action: limitsWait}})
	if c := meta.FindStatusCondition(wc.Status.Conditions, TenantLimitsReadyCondition); c == nil || c.Reason != "WaitingForTenants" {
		t.Fatalf("tenant being created: condition %+v, want WaitingForTenants", c)
	}
}

func TestSetTenantLimitsConditionReportsAFailedUpdate(t *testing.T) {
	wc := limitsCluster(nil)
	wc.Status.Tenants["dc1"] = infrastructurev1beta2.OpenStackTenant{Order: &infrastructurev1beta2.WaldurOrder{
		Uuid: limitsOrderUUID, Type: waldurclient.RequestTypesUpdate, State: waldurclient.OrderStateRejected,
	}}
	setTenantLimitsCondition(wc, wc.Status.Tenants, []tenantLimitsResult{{offering: "dc1", action: limitsFailed}})
	c := meta.FindStatusCondition(wc.Status.Conditions, TenantLimitsReadyCondition)
	if c == nil || c.Reason != "UpdateFailed" || !strings.Contains(c.Message, limitsOrderUUID) {
		t.Fatalf("condition %+v, want UpdateFailed naming the order", c)
	}
}

func TestMachineQuotaSkipsAnUnknownFlavorOnlyWithoutAVM(t *testing.T) {
	ordered := orderedMachine("w1")
	sizing, err := machineQuota([]infrastructurev1beta2.WaldurMachine{ordered, testMachine("typo", "dc1", "smal", 0)},
		"dc1", testFlavors)
	if err != nil {
		t.Fatalf("a machine without a VM must not fail the tenant: %v", err)
	}
	if strings.Join(sizing.names, ",") != "w1" || len(sizing.unresolved) != 1 ||
		!strings.HasPrefix(sizing.unresolved[0], "typo (") || !sizing.allOrdered {
		t.Fatalf("sizing %+v: want w1 counted, typo unresolved, and nothing waiting to be ordered", sizing)
	}

	// Its VM exists: leaving it out could shrink the tenant below it.
	typoWithVM := testMachine("typo", "dc1", "smal", 0)
	typoWithVM.Status.MarketplaceResourceUuid = "vm-typo"
	if _, err := machineQuota([]infrastructurev1beta2.WaldurMachine{ordered, typoWithVM}, "dc1", testFlavors); err == nil {
		t.Fatal("a machine with a VM and an unknown flavor: want an error")
	}
}

func TestReconcileTenantLimitsCoversOtherMachinesDespiteAnUnknownFlavor(t *testing.T) {
	r, _ := limitsReconciler(t, testMachine("w1", "dc1", "small", 0), testMachine("typo", "dc1", "smal", 0))
	wc := limitsCluster(map[string]int64{limitCores: 1000, limitRAM: 1 << 20, limitStorage: 1 << 24})
	tenants := wc.Status.Tenants

	results := r.reconcileTenantLimits(context.Background(), wc, tenants)
	if len(results) != 1 || results[0].err != nil || len(results[0].unresolved) != 1 {
		t.Fatalf("results %+v: want no error and one unresolved machine", results)
	}
	if got := strings.Join(tenants["dc1"].LimitsCover, ","); got != "w1" {
		t.Fatalf("cover %q: want w1, which the limits fit", got)
	}
	setTenantLimitsCondition(wc, tenants, results)
	c := meta.FindStatusCondition(wc.Status.Conditions, TenantLimitsReadyCondition)
	if c == nil || c.Reason != "FlavorUnknown" || !strings.Contains(c.Message, "dc1: typo (") {
		t.Fatalf("condition %+v, want FlavorUnknown naming the machine", c)
	}
}
