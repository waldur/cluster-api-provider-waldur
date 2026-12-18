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
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// The tenant limits the provider manages. Any other limit of the tenant (per volume
// type, say) is passed back to Waldur unchanged.
const (
	limitCores   = "cores"
	limitRAM     = "ram"
	limitStorage = "storage"
)

// TenantLimitsReadyCondition reports whether every tenant's limits fit the cluster.
const TenantLimitsReadyCondition = "TenantLimitsReady"

// limitsRetryAfter is how long a failed or rejected limits update waits before the same
// limits are requested again. A changed request is submitted at once.
const limitsRetryAfter = 30 * time.Minute

// quota is what a set of nodes takes from a tenant.
type quota struct {
	cores, ramMiB, storageMiB int64
}

func (q quota) add(o quota) quota {
	return quota{q.cores + o.cores, q.ramMiB + o.ramMiB, q.storageMiB + o.storageMiB}
}

// max takes the larger value in each dimension.
func (q quota) max(o quota) quota {
	return quota{max(q.cores, o.cores), max(q.ramMiB, o.ramMiB), max(q.storageMiB, o.storageMiB)}
}

func (q quota) limits() map[string]int64 {
	return map[string]int64{limitCores: q.cores, limitRAM: q.ramMiB, limitStorage: q.storageMiB}
}

// reservedQuota is the fixed reservation for the controllers and the load balancer
// every tenant is sized for.
func reservedQuota() quota {
	return quota{
		cores:      3*controllerNodeCores + lbNodeCores,
		ramMiB:     3*controllerNodeRamMB + lbNodeRamMB,
		storageMiB: (3 + 1) * systemDiskMB,
	}
}

// flavorQuota resolves a flavor by name, once per name.
type flavorQuota func(name string) (cores, ramMiB int64, err error)

func cachedFlavors(
	ctx context.Context, waldur waldurclient.ClientWithResponses, offering *waldurclient.PublicOfferingDetails,
) flavorQuota {
	type entry struct{ cores, ram int64 }
	cache := map[string]entry{}
	return func(name string) (int64, int64, error) {
		if e, ok := cache[name]; ok {
			return e.cores, e.ram, nil
		}
		flavor, err := getFlavor(ctx, waldur, offering, name)
		if err != nil {
			return 0, 0, errors.Wrapf(err, "unable to get flavor %q", name)
		}
		if flavor.Cores == nil || flavor.Ram == nil {
			return 0, 0, errors.Errorf("flavor %q has no cores or RAM", name)
		}
		e := entry{int64(*flavor.Cores), int64(*flavor.Ram)}
		cache[name] = e
		return e.cores, e.ram, nil
	}
}

// nodeGroupQuota is what the datacenter's node groups take, as the spec declares them.
func nodeGroupQuota(dc infrastructurev1beta2.DatacenterSpec, flavors flavorQuota) (quota, error) {
	var q quota
	for _, ng := range dc.NodeGroups {
		cores, ram, err := flavors(ng.Flavor)
		if err != nil {
			return quota{}, err
		}
		n := int64(ng.Count)
		q.cores += n * cores
		q.ramMiB += n * ram
		q.storageMiB += n * systemDiskMB
		if ng.DataDiskSize != nil {
			q.storageMiB += n * int64(*ng.DataDiskSize) * 1024
		}
		if ng.VsanDiskSize != nil {
			q.storageMiB += n * int64(*ng.VsanDiskSize) * 1024
		}
	}
	return q, nil
}

// machineTakesQuota reports whether a machine's VM takes, or is about to take, quota in
// its tenant. A machine whose VM was terminated takes none, though the object remains
// until its finalizer is removed.
func machineTakesQuota(m *infrastructurev1beta2.WaldurMachine) bool {
	o := m.Status.Order
	return o == nil || o.Type != waldurclient.RequestTypesTerminate || o.State != waldurclient.OrderStateDone
}

// machineSizing is what the machines going into one tenant take.
type machineSizing struct {
	quota quota
	// names are the machines counted in quota, sorted.
	names []string
	// unresolved describes the machines left out because their flavor could not be
	// resolved. None of them has a VM yet.
	unresolved []string
	// allOrdered reports whether every counted machine has its VM ordered, so none is
	// waiting for the tenant.
	allOrdered bool
}

// machineQuota is what the machines going into one tenant take. Machines being deleted
// count until their VM is gone: the VM still holds its quota.
//
// A machine whose flavor cannot be resolved is left out while it has no VM: it takes no
// quota, its VM could not be ordered anyway, and it must not hold back the others. Once
// a machine has a VM, its flavor must be known, or the tenant could be shrunk below it.
func machineQuota(
	machines []infrastructurev1beta2.WaldurMachine, offeringSlug string, flavors flavorQuota,
) (machineSizing, error) {
	s := machineSizing{allOrdered: true}
	q := &s.quota
	for i := range machines {
		m := &machines[i]
		if m.Spec.OfferingSlug != offeringSlug || !machineTakesQuota(m) {
			continue
		}
		cores, ram, flavorErr := flavors(m.Spec.Flavor)
		if flavorErr != nil {
			if m.Status.MarketplaceResourceUuid != "" {
				return machineSizing{}, errors.Wrapf(flavorErr, "machine %s", m.Name)
			}
			s.unresolved = append(s.unresolved, fmt.Sprintf("%s (%v)", m.Name, flavorErr))
			continue
		}
		if m.Status.MarketplaceResourceUuid == "" {
			s.allOrdered = false
		}
		q.cores += cores
		q.ramMiB += ram
		q.storageMiB += int64(systemDiskSizeGB(m.Spec)) * 1024
		if m.Spec.DataDiskSize != nil {
			q.storageMiB += int64(*m.Spec.DataDiskSize) * 1024
		}
		s.names = append(s.names, m.Name)
	}
	sort.Strings(s.names)
	sort.Strings(s.unresolved)
	return s, nil
}

// desiredTenantQuota is what a tenant must hold: the fixed reservation plus the node
// groups in the spec or the machines that exist, whichever is larger. Taking the
// machines into account grows the tenant as soon as a machine is added, and never
// shrinks it below the VMs that still exist.
func desiredTenantQuota(spec, machines quota) quota {
	return reservedQuota().add(spec.max(machines))
}

// managedLimitsEqual reports whether two limit sets agree on the managed limits.
func managedLimitsEqual(a, b map[string]int64) bool {
	for _, k := range []string{limitCores, limitRAM, limitStorage} {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

// managedLimitsCover reports whether limits are at least desired in every managed limit.
func managedLimitsCover(limits, desired map[string]int64) bool {
	for _, k := range []string{limitCores, limitRAM, limitStorage} {
		if limits[k] < desired[k] {
			return false
		}
	}
	return true
}

func orderInProgress(state waldurclient.OrderState) bool {
	return !isOrderTerminal(state)
}

// limitsAction is what to do about a tenant's limits.
type limitsAction int

const (
	// limitsApplied: the tenant has the desired limits.
	limitsApplied limitsAction = iota
	// limitsWait: the tenant is not ready, or an update is in progress.
	limitsWait
	// limitsSubmit: request the desired limits.
	limitsSubmit
	// limitsFailed: the same limits were refused recently; do not ask again yet.
	limitsFailed
	// limitsShrinkDeferred: the tenant is larger than needed, but not stable enough to
	// shrink. Waldur marks a tenant Updating as soon as an Update order exists, until it is
	// approved and done, and no VM is ordered into it meanwhile: a shrink must not stand
	// in the way of a machine.
	limitsShrinkDeferred
)

// shrinkStableFor is how long what a tenant needs must stay unchanged before the tenant
// is shrunk.
const shrinkStableFor = 10 * time.Minute

// planLimits decides what to do about a tenant's limits. retryFailed allows a failed
// request to be repeated as is; shrinkReady allows a request that only lowers limits.
func planLimits(
	t infrastructurev1beta2.OpenStackTenant, desired map[string]int64, retryFailed, shrinkReady bool,
) limitsAction {
	last := t.Order
	isUpdate := last != nil && last.Type == waldurclient.RequestTypesUpdate
	switch {
	case updateInProgress(t):
		return limitsWait
	case t.MarketplaceResourceState != waldurclient.ResourceStateOK:
		return limitsWait
	case managedLimitsEqual(t.Limits, desired):
		return limitsApplied
	// Waldur may store the limits it was sent in another form; an update that completed
	// with exactly these limits is applied, or the request would repeat forever.
	case isUpdate && last.State == waldurclient.OrderStateDone && managedLimitsEqual(last.Limits, desired):
		return limitsApplied
	case isUpdate && isOrderFailed(last.State) && managedLimitsEqual(last.Limits, desired) && !retryFailed:
		return limitsFailed
	case managedLimitsCover(t.Limits, desired) && !shrinkReady:
		return limitsShrinkDeferred
	}
	return limitsSubmit
}

// requestedLimits are the tenant's current limits with the managed ones replaced, so
// limits the provider does not manage stay as they are.
func requestedLimits(current, desired map[string]int64) map[string]float64 {
	out := make(map[string]float64, len(current)+3)
	for k, v := range current {
		out[k] = float64(v)
	}
	for _, k := range []string{limitCores, limitRAM, limitStorage} {
		out[k] = float64(desired[k])
	}
	return out
}

// toInt64Limits converts the limits Waldur reports.
func toInt64Limits(limits *map[string]float64) map[string]int64 {
	if limits == nil {
		return nil
	}
	out := make(map[string]int64, len(*limits))
	for k, v := range *limits {
		out[k] = int64(math.Round(v))
	}
	return out
}

// tenantLimitsResult is the outcome for one tenant, for the condition.
type tenantLimitsResult struct {
	offering string
	action   limitsAction
	// unresolved describes the machines left out of the sizing: their flavor is unknown.
	unresolved []string
	err        error
}

// reconcileTenantLimits brings every ready tenant's limits in line with the cluster, and
// records which machines the current limits cover. It updates tenants in place.
func (r *WaldurClusterReconciler) reconcileTenantLimits(
	ctx context.Context, waldurCluster *infrastructurev1beta2.WaldurCluster,
	tenants map[string]infrastructurev1beta2.OpenStackTenant,
) []tenantLimitsResult {
	log := logf.FromContext(ctx)
	machines, err := listClusterMachines(ctx, r.Client, waldurCluster)
	if err != nil {
		return []tenantLimitsResult{{err: err}}
	}

	var results []tenantLimitsResult
	for _, dc := range waldurCluster.Spec.Datacenters {
		t, ok := tenants[dc.OfferingSlug]
		if !ok || t.MarketplaceResourceUuid == "" {
			continue
		}
		action, unresolved, err := r.reconcileOneTenantLimits(ctx, dc, &t, machines, time.Now())
		if err != nil {
			log.Error(err, "Unable to reconcile tenant limits", "offering", dc.OfferingSlug)
		}
		if len(unresolved) > 0 {
			log.Info("Machines with an unknown flavor are not sized for", "offering", dc.OfferingSlug,
				"machines", unresolved)
		}
		tenants[dc.OfferingSlug] = t
		results = append(results, tenantLimitsResult{
			offering: dc.OfferingSlug, action: action, unresolved: unresolved, err: err,
		})
	}
	return results
}

func (r *WaldurClusterReconciler) reconcileOneTenantLimits(
	ctx context.Context, dc infrastructurev1beta2.DatacenterSpec, t *infrastructurev1beta2.OpenStackTenant,
	machines []infrastructurev1beta2.WaldurMachine, now time.Time,
) (limitsAction, []string, error) {
	offering, err := getOffering(ctx, r.Waldur, dc.OfferingSlug)
	if err != nil {
		return limitsWait, nil, errors.Wrap(err, "unable to get offering details")
	}
	flavors := cachedFlavors(ctx, r.Waldur, offering)
	spec, err := nodeGroupQuota(dc, flavors)
	if err != nil {
		return limitsWait, nil, err
	}
	sizing, err := machineQuota(machines, dc.OfferingSlug, flavors)
	if err != nil {
		return limitsWait, nil, err
	}
	action, err := r.applyTenantLimits(ctx, dc, t, spec, sizing, now)
	return action, sizing.unresolved, err
}

// applyTenantLimits sizes the tenant for the node groups in the spec and the machines,
// records which machines its limits cover, and requests new limits when needed.
func (r *WaldurClusterReconciler) applyTenantLimits(
	ctx context.Context, dc infrastructurev1beta2.DatacenterSpec, t *infrastructurev1beta2.OpenStackTenant,
	spec quota, sizing machineSizing, now time.Time,
) (limitsAction, error) {
	names := sizing.names
	desired := desiredTenantQuota(spec, sizing.quota).limits()
	if t.DesiredLimitsSince == nil || !managedLimitsEqual(t.DesiredLimits, desired) {
		t.DesiredLimitsSince = &metav1.Time{Time: now}
	}
	t.DesiredLimits = desired

	// The retry delay runs from when the failure was first seen, per tenant.
	if last := t.Order; last != nil && last.Type == waldurclient.RequestTypesUpdate && isOrderFailed(last.State) {
		if t.LimitsUpdateFailedAt == nil {
			t.LimitsUpdateFailedAt = &metav1.Time{Time: now}
		}
	} else {
		t.LimitsUpdateFailedAt = nil
	}
	retryFailed := t.LimitsUpdateFailedAt != nil && now.Sub(t.LimitsUpdateFailedAt.Time) >= limitsRetryAfter
	shrinkReady := sizing.allOrdered && now.Sub(t.DesiredLimitsSince.Time) >= shrinkStableFor

	action := planLimits(*t, desired, retryFailed, shrinkReady)
	// Limits at least as large as needed already fit every machine, also while a smaller
	// limit is deferred, being requested or was refused.
	if action == limitsApplied || (t.MarketplaceResourceState == waldurclient.ResourceStateOK &&
		managedLimitsCover(t.Limits, desired)) {
		t.LimitsCover = names
	}
	if action != limitsSubmit {
		return action, nil
	}
	// Waldur replaces a resource's limits as a whole: without the current ones, limits the
	// provider does not manage would be dropped.
	if len(t.Limits) == 0 {
		return limitsWait, errors.New("the tenant's current limits are unknown, so they cannot be changed safely")
	}

	log := logf.FromContext(ctx)
	log.Info("Submitting tenant limits update", "offering", dc.OfferingSlug, "tenant", t.Name,
		"current", formatLimits(t.Limits), "desired", formatLimits(desired))
	order, err := submitLimitsUpdate(ctx, r.Waldur, t.MarketplaceResourceUuid, requestedLimits(t.Limits, desired))
	if err != nil {
		return limitsWait, err
	}
	order.Limits = desired
	if err := refreshOrder(ctx, r.Waldur, order); err != nil {
		log.Error(err, "Unable to read the new limits update order", "order", order.Uuid)
	}
	log.Info("Tenant limits update submitted", "offering", dc.OfferingSlug, "order", order.Uuid, "state", order.State)
	t.Order = order
	t.LimitsUpdateFailedAt = nil
	return limitsSubmit, nil
}

// listClusterMachines lists the cluster's WaldurMachines: those labelled with the name of
// the CAPI Cluster that owns the WaldurCluster.
func listClusterMachines(
	ctx context.Context, c client.Reader, waldurCluster *infrastructurev1beta2.WaldurCluster,
) ([]infrastructurev1beta2.WaldurMachine, error) {
	clusterName := ownerClusterName(waldurCluster)
	if clusterName == "" {
		return nil, errors.New("the WaldurCluster has no owning Cluster yet")
	}
	list := &infrastructurev1beta2.WaldurMachineList{}
	if err := c.List(ctx, list,
		client.InNamespace(waldurCluster.Namespace),
		client.MatchingLabels{clusterv1.ClusterNameLabel: clusterName},
	); err != nil {
		return nil, errors.Wrap(err, "unable to list WaldurMachines")
	}
	return list.Items, nil
}

// setTenantLimitsCondition summarises the tenants' limits in one condition, and reports
// whether an update is in progress.
func setTenantLimitsCondition(
	waldurCluster *infrastructurev1beta2.WaldurCluster, tenants map[string]infrastructurev1beta2.OpenStackTenant,
	results []tenantLimitsResult,
) bool {
	var failed, unknown, updating, waiting, larger []string
	unresolved := make([]string, 0, len(results))
	for _, res := range results {
		for _, m := range res.unresolved {
			unresolved = append(unresolved, res.offering+": "+m)
		}
		switch {
		case res.err != nil:
			unknown = append(unknown, describeLimitsError(res))
		case res.action == limitsFailed:
			t := tenants[res.offering]
			failed = append(failed, fmt.Sprintf("%s (order %s %s)", res.offering, t.Order.Uuid, t.Order.State))
		case res.action == limitsSubmit || (res.action == limitsWait && updateInProgress(tenants[res.offering])):
			updating = append(updating, res.offering)
		case res.action == limitsWait:
			waiting = append(waiting, res.offering)
		case res.action == limitsShrinkDeferred:
			larger = append(larger, res.offering)
		}
	}
	if len(results) < len(waldurCluster.Spec.Datacenters) {
		waiting = append(waiting, "tenants not ordered yet")
	}
	cond := metav1.Condition{Type: TenantLimitsReadyCondition, Status: metav1.ConditionTrue,
		Reason: "Applied", Message: "Every tenant's limits fit the cluster"}
	if len(larger) > 0 {
		cond.Message = fmt.Sprintf("Every tenant's limits fit the cluster; %s will shrink once the cluster has been "+
			"stable for %s", strings.Join(larger, ", "), shrinkStableFor)
	}
	switch {
	case len(failed) > 0:
		cond = metav1.Condition{Type: TenantLimitsReadyCondition, Status: metav1.ConditionFalse, Reason: "UpdateFailed",
			Message: fmt.Sprintf("Limits update failed or was rejected for %s; the same limits are requested again %s after the failure",
				strings.Join(failed, ", "), limitsRetryAfter)}
	case len(unknown) > 0:
		cond = metav1.Condition{Type: TenantLimitsReadyCondition, Status: metav1.ConditionFalse, Reason: "LimitsUnknown",
			Message: strings.Join(unknown, "; ")}
	case len(unresolved) > 0:
		cond = metav1.Condition{Type: TenantLimitsReadyCondition, Status: metav1.ConditionFalse, Reason: "FlavorUnknown",
			Message: "These machines are not sized for, and their VMs are not ordered, until their flavor is known: " +
				strings.Join(unresolved, "; ")}
	case len(updating) > 0:
		cond = metav1.Condition{Type: TenantLimitsReadyCondition, Status: metav1.ConditionFalse, Reason: "Updating",
			Message: "Updating the limits of " + strings.Join(updating, ", ")}
	case len(waiting) > 0:
		cond = metav1.Condition{Type: TenantLimitsReadyCondition, Status: metav1.ConditionFalse, Reason: "WaitingForTenants",
			Message: "Waiting for tenants to be provisioned: " + strings.Join(waiting, ", ")}
	}
	meta.SetStatusCondition(&waldurCluster.Status.Conditions, cond)
	return len(updating) > 0
}

// updateInProgress reports whether the tenant's latest order is a limits update that has
// not finished.
func updateInProgress(t infrastructurev1beta2.OpenStackTenant) bool {
	return t.Order != nil && t.Order.Type == waldurclient.RequestTypesUpdate && orderInProgress(t.Order.State)
}

func describeLimitsError(res tenantLimitsResult) string {
	if res.offering == "" {
		return res.err.Error()
	}
	return res.offering + ": " + res.err.Error()
}

func formatLimits(l map[string]int64) string {
	return fmt.Sprintf("cores=%d ram=%dMiB storage=%dMiB", l[limitCores], l[limitRAM], l[limitStorage])
}

// limitsCoverMachine reports whether the tenant's limits were sized for the machine.
func limitsCoverMachine(t infrastructurev1beta2.OpenStackTenant, machineName string) bool {
	return slices.Contains(t.LimitsCover, machineName)
}
