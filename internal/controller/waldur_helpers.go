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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	uuid "github.com/google/uuid"
	openapitypes "github.com/oapi-codegen/runtime/types"
	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// statusCoder is the part of every generated Waldur response decoded needs.
type statusCoder interface{ StatusCode() int }

// decoded returns the decoded body of a Waldur response, or an error naming the call, the
// HTTP status and the start of the body when the status is not want or the body did not
// decode (for example a 401, a 500, or an HTML error page). The generated client leaves
// JSON200/JSON201 nil in those cases, so dereferencing them directly panics the reconcile.
func decoded[T any](what string, resp statusCoder, want int, body []byte, value *T) (*T, error) {
	if resp.StatusCode() != want || value == nil {
		const limit = 300
		if len(body) > limit {
			body = append(body[:limit:limit], "..."...)
		}
		return nil, errors.Errorf("unable to %s: status %d: %s", what, resp.StatusCode(), string(body))
	}
	return value, nil
}

// getFlavor looks up an OpenStack flavor by name within an offering.
func getFlavor(ctx context.Context, waldur waldurclient.ClientWithResponses, offering *waldurclient.PublicOfferingDetails, flavorName string) (*waldurclient.OpenStackFlavor, error) {
	resp, err := waldur.OpenstackFlavorsListWithResponse(ctx, &waldurclient.OpenstackFlavorsListParams{
		OfferingUuid: offering.Uuid,
		NameExact:    &flavorName,
	})
	if err != nil {
		return nil, err
	}
	flavors, err := decoded("list flavors", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	if len(*flavors) == 0 {
		return nil, errors.Errorf("flavor %q not found in offering %s", flavorName, *offering.Slug)
	}
	return &(*flavors)[0], nil
}

// getImage looks up an OpenStack image by name within an offering.
func getImage(ctx context.Context, waldur waldurclient.ClientWithResponses, offering *waldurclient.PublicOfferingDetails, imageName string) (*waldurclient.OpenStackImage, error) {
	resp, err := waldur.OpenstackImagesListWithResponse(ctx, &waldurclient.OpenstackImagesListParams{
		OfferingUuid: offering.Uuid,
		NameExact:    &imageName,
	})
	if err != nil {
		return nil, err
	}
	images, err := decoded("list images", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	if len(*images) == 0 {
		return nil, errors.Errorf("image %q not found in offering %s", imageName, *offering.Slug)
	}
	return &(*images)[0], nil
}

// getTenantSecurityGroups returns all security groups belonging to a tenant.
func getTenantSecurityGroups(ctx context.Context, waldur waldurclient.ClientWithResponses, tenantUuid uuid.UUID) ([]waldurclient.OpenStackSecurityGroup, error) {
	resp, err := waldur.OpenstackSecurityGroupsListWithResponse(ctx, &waldurclient.OpenstackSecurityGroupsListParams{
		TenantUuid: &tenantUuid,
	})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list security groups")
	}
	groups, err := decoded("list security groups", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	return *groups, nil
}

// getTenantSubnets returns all subnets belonging to a tenant.
func getTenantSubnets(ctx context.Context, waldur waldurclient.ClientWithResponses, tenantUuid uuid.UUID) ([]waldurclient.OpenStackSubNet, error) {
	resp, err := waldur.OpenstackSubnetsListWithResponse(ctx, &waldurclient.OpenstackSubnetsListParams{
		TenantUuid: &tenantUuid,
	})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list subnets")
	}
	subnets, err := decoded("list subnets", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	return *subnets, nil
}

// getTenantVolumeTypes returns all volume types available in a tenant.
func getTenantVolumeTypes(ctx context.Context, waldur waldurclient.ClientWithResponses, tenantUuid uuid.UUID) ([]waldurclient.OpenStackVolumeType, error) {
	resp, err := waldur.OpenstackVolumeTypesListWithResponse(ctx, &waldurclient.OpenstackVolumeTypesListParams{
		TenantUuid: &tenantUuid,
	})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list volume types")
	}
	volumeTypes, err := decoded("list volume types", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	return *volumeTypes, nil
}

// offeringFields is the part of a public offering the provider uses. Offerings are decoded
// into it by hand instead of through the generated client: the generated BasePublicPlan
// declares minimal_price as a string while Waldur sends a number, so the generated decoder
// rejects every offering that has plans (waldur/waldur-mastermind#1266). Leaving
// minimal_price out of this struct means it is never decoded.
type offeringFields struct {
	Uuid  *openapitypes.UUID `json:"uuid"`
	Slug  *string            `json:"slug"`
	Url   *string            `json:"url"`
	Name  *string            `json:"name"`
	Type  *string            `json:"type"`
	Plans []struct {
		Uuid     *openapitypes.UUID `json:"uuid"`
		Url      *string            `json:"url"`
		Name     *string            `json:"name"`
		Archived *bool              `json:"archived"`
	} `json:"plans"`
}

func (o offeringFields) details() *waldurclient.PublicOfferingDetails {
	plans := make([]waldurclient.BasePublicPlan, 0, len(o.Plans))
	for _, p := range o.Plans {
		plans = append(plans, waldurclient.BasePublicPlan{Uuid: p.Uuid, Url: p.Url, Name: p.Name, Archived: p.Archived})
	}
	return &waldurclient.PublicOfferingDetails{
		Uuid: o.Uuid, Slug: o.Slug, Url: o.Url, Name: o.Name, Type: o.Type, Plans: &plans,
	}
}

// decodeRaw reads a raw Waldur response into value, with the same errors as decoded. It is
// used where the generated response types disagree with what Waldur sends
// (waldur/waldur-mastermind#1266): value is a local struct holding only the fields the
// provider reads, so a mistyped field elsewhere in the response is never decoded.
func decodeRaw(what string, resp *http.Response, err error, want int, value any) error {
	if err != nil {
		return errors.Wrapf(err, "unable to %s", what)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return errors.Wrapf(err, "unable to %s: reading the response", what)
	}
	if _, err := decoded(what, httpStatus(resp.StatusCode), want, body, &body); err != nil {
		return err
	}
	if err := json.Unmarshal(body, value); err != nil {
		return errors.Wrapf(err, "unable to %s: decoding the response", what)
	}
	return nil
}

type httpStatus int

func (s httpStatus) StatusCode() int { return int(s) }

// getOffering looks up a Waldur marketplace offering by slug.
func getOffering(ctx context.Context, waldur waldurclient.ClientWithResponses, offeringSlug string) (*waldurclient.PublicOfferingDetails, error) {
	resp, err := waldur.MarketplacePublicOfferingsList(ctx, &waldurclient.MarketplacePublicOfferingsListParams{
		Slug: &offeringSlug,
	})
	var offerings []offeringFields
	if err := decodeRaw("list offerings", resp, err, 200, &offerings); err != nil {
		return nil, err
	}
	if len(offerings) == 0 {
		return nil, errors.Errorf("unable to find an offering with slug %s", offeringSlug)
	}
	return offerings[0].details(), nil
}

// getOfferingByUUID looks up a Waldur marketplace offering by UUID.
func getOfferingByUUID(ctx context.Context, waldur waldurclient.ClientWithResponses, offeringUuid openapitypes.UUID) (*waldurclient.PublicOfferingDetails, error) {
	resp, err := waldur.MarketplacePublicOfferingsRetrieve(ctx, offeringUuid, &waldurclient.MarketplacePublicOfferingsRetrieveParams{})
	var offering offeringFields
	if err := decodeRaw("get offering", resp, err, 200, &offering); err != nil {
		return nil, err
	}
	return offering.details(), nil
}

// firstActivePlan returns the first plan of the offering that is not archived.
func firstActivePlan(offering *waldurclient.PublicOfferingDetails) (*waldurclient.BasePublicPlan, error) {
	if offering.Plans != nil {
		for i, p := range *offering.Plans {
			if p.Url != nil && (p.Archived == nil || !*p.Archived) {
				return &(*offering.Plans)[i], nil
			}
		}
	}
	return nil, errors.Errorf("offering %s has no active plan", ptrStr(offering.Slug))
}

// orderFields is the part of an order the provider reads. The generated OrderDetails
// declares old_cost_estimate as a number while Waldur sends a string, so the generated
// decoder rejects every order (waldur/waldur-mastermind#1266).
type orderFields struct {
	Uuid                    *openapitypes.UUID         `json:"uuid"`
	Type                    *waldurclient.RequestTypes `json:"type"`
	State                   *waldurclient.OrderState   `json:"state"`
	MarketplaceResourceUuid *openapitypes.UUID         `json:"marketplace_resource_uuid"`
	ResourceUuid            *openapitypes.UUID         `json:"resource_uuid"`
	ResourceName            *string                    `json:"resource_name"`
}

func (o orderFields) details() *waldurclient.OrderDetails {
	return &waldurclient.OrderDetails{
		Uuid: o.Uuid, Type: o.Type, State: o.State, MarketplaceResourceUuid: o.MarketplaceResourceUuid,
		ResourceUuid: o.ResourceUuid, ResourceName: o.ResourceName,
	}
}

// errOrderUncertain marks a submitOrder failure after which the order may exist in Waldur:
// the request may have arrived, or Waldur answered 201 with a body that could not be read.
// Credentials embedded in the order must then not be revoked.
var errOrderUncertain = errors.New("the order may have been created")

// submitOrder places a marketplace order and returns it. It never fails on a field of the
// response the provider does not read, so an order Waldur accepted is not mistaken for a
// failed one.
func submitOrder(
	ctx context.Context, waldur waldurclient.ClientWithResponses, what string,
	payload waldurclient.MarketplaceOrdersCreateJSONRequestBody,
) (*waldurclient.OrderDetails, error) {
	resp, err := waldur.MarketplaceOrdersCreate(ctx, payload)
	if err != nil {
		return nil, errors.Wrapf(errOrderUncertain, "unable to %s: %v", what, err)
	}
	var order orderFields
	if err := decodeRaw(what, resp, nil, 201, &order); err != nil {
		if resp.StatusCode == 201 {
			return nil, errors.Wrapf(errOrderUncertain, "%v", err)
		}
		return nil, err
	}
	if order.Uuid == nil || order.MarketplaceResourceUuid == nil || order.Type == nil || order.State == nil {
		return nil, errors.Errorf("unable to %s: the response lacks the order's uuid, type, state or resource", what)
	}
	return order.details(), nil
}

// getMarketplaceResource fetches a Waldur marketplace resource by its UUID string.
func getMarketplaceResource(ctx context.Context, waldur waldurclient.ClientWithResponses, marketplaceResourceUuid string) (*waldurclient.Resource, error) {
	resourceUuid, err := uuid.Parse(marketplaceResourceUuid)
	if err != nil {
		return nil, errors.Wrap(err, "unable to parse marketplace resource UUID")
	}

	// The generated Resource embeds creation_order, whose old_cost_estimate is declared a
	// number but sent as a string (waldur/waldur-mastermind#1266).
	resp, err := waldur.MarketplaceResourcesRetrieve(ctx, resourceUuid, &waldurclient.MarketplaceResourcesRetrieveParams{})
	var resource struct {
		State        *waldurclient.ResourceState `json:"state"`
		Scope        *string                     `json:"scope"`
		ResourceUuid *openapitypes.UUID          `json:"resource_uuid"`
		Limits       *map[string]float64         `json:"limits"`
	}
	if err := decodeRaw("get marketplace resource", resp, err, 200, &resource); err != nil {
		return nil, err
	}
	return &waldurclient.Resource{
		State: resource.State, Scope: resource.Scope, ResourceUuid: resource.ResourceUuid, Limits: resource.Limits,
	}, nil
}

// submitLimitsUpdate asks Waldur to change a resource's limits, which creates an Update
// order, and returns that order. limits must hold every limit of the resource: Waldur
// replaces them as a whole.
func submitLimitsUpdate(
	ctx context.Context, waldur waldurclient.ClientWithResponses, marketplaceResourceUuid string, limits map[string]float64,
) (*infrastructurev1beta2.WaldurOrder, error) {
	resourceUuid, err := uuid.Parse(marketplaceResourceUuid)
	if err != nil {
		return nil, errors.Wrap(err, "unable to parse marketplace resource UUID")
	}
	comment := "Resized by the Cluster API provider for the cluster's nodes"
	resp, err := waldur.MarketplaceResourcesUpdateLimitsWithResponse(ctx, resourceUuid,
		waldurclient.MarketplaceResourcesUpdateLimitsJSONRequestBody{Limits: limits, RequestComment: &comment})
	if err != nil {
		return nil, errors.Wrap(err, "unable to submit limits update")
	}
	result, err := decoded("submit limits update", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	if result.OrderUuid == nil {
		return nil, errors.New("limits update response missing order UUID")
	}
	return &infrastructurev1beta2.WaldurOrder{
		Uuid:                    result.OrderUuid.String(),
		Type:                    waldurclient.RequestTypesUpdate,
		State:                   waldurclient.OrderStatePendingConsumer,
		MarketplaceResourceUuid: marketplaceResourceUuid,
	}, nil
}

// refreshOrder fetches the current state of a Waldur order and updates the in-memory record.
func refreshOrder(ctx context.Context, waldur waldurclient.ClientWithResponses, existingOrder *infrastructurev1beta2.WaldurOrder) error {
	orderUuid, err := uuid.Parse(existingOrder.Uuid)
	if err != nil {
		return err
	}

	resp, err := waldur.MarketplaceOrdersRetrieve(ctx, orderUuid, &waldurclient.MarketplaceOrdersRetrieveParams{})
	var fields orderFields
	if err := decodeRaw("get order", resp, err, 200, &fields); err != nil {
		return err
	}
	order := fields.details()
	if order.State == nil {
		return errors.Errorf("order %s has no state", existingOrder.Uuid)
	}
	existingOrder.State = *order.State

	if order.ResourceUuid != nil {
		tenantUuid := order.ResourceUuid.String()
		existingOrder.ResourceUuid = &tenantUuid
	}

	return nil
}

// submitTerminationOrder submits a Waldur marketplace termination order for the given
// marketplace resource UUID and returns the resulting WaldurOrder.
func submitTerminationOrder(ctx context.Context, waldur waldurclient.ClientWithResponses, marketplaceResourceUuid string) (*infrastructurev1beta2.WaldurOrder, error) {
	resourceUuid, err := uuid.Parse(marketplaceResourceUuid)
	if err != nil {
		return nil, errors.Wrap(err, "unable to parse marketplace resource UUID")
	}

	resp, err := waldur.MarketplaceResourcesTerminateWithResponse(ctx, resourceUuid, waldurclient.ResourceTerminateRequest{})
	if err != nil {
		return nil, err
	}

	if resp.StatusCode() != 200 && resp.StatusCode() != 202 {
		return nil, errors.Errorf("unable to submit termination order, status %d: %s", resp.StatusCode(), string(resp.Body))
	}

	if resp.JSON200 == nil || resp.JSON200.OrderUuid == nil {
		return nil, errors.New("termination order response missing order UUID")
	}

	return &infrastructurev1beta2.WaldurOrder{
		Uuid:                    resp.JSON200.OrderUuid.String(),
		Type:                    waldurclient.RequestTypesTerminate,
		State:                   waldurclient.OrderStatePendingProvider,
		MarketplaceResourceUuid: marketplaceResourceUuid,
	}, nil
}

// isOrderTerminal reports whether an order has reached a terminal state.
func isOrderTerminal(state waldurclient.OrderState) bool {
	return state == waldurclient.OrderStateDone || isOrderFailed(state)
}

// isOrderFailed reports whether an order ended without doing its work.
func isOrderFailed(state waldurclient.OrderState) bool {
	return state == waldurclient.OrderStateErred ||
		state == waldurclient.OrderStateCanceled ||
		state == waldurclient.OrderStateRejected
}

// isCreateOrderFailed reports whether order is a Create order that ended without creating
// anything: erred, canceled or rejected. Such a resource will not appear on its own.
func isCreateOrderFailed(order *infrastructurev1beta2.WaldurOrder) bool {
	return order != nil && order.Type == waldurclient.RequestTypesCreate && isOrderFailed(order.State)
}

// orderMayChange reports whether an order is worth reading again: it is still in progress,
// or it is an erred Create order, which a Waldur admin can retry (only erred orders can be
// retried; rejected and canceled ones are final). Without reading it again, a retried
// creation would be reported failed until its resource is up.
func orderMayChange(order *infrastructurev1beta2.WaldurOrder) bool {
	return !isOrderTerminal(order.State) ||
		(order.Type == waldurclient.RequestTypesCreate && order.State == waldurclient.OrderStateErred)
}

// erredCreateRecheck and finalCreateRecheck are how often to look again at a resource whose
// creation order failed: soon while the order is erred, which can be retried, and rarely
// once it is final.
const (
	erredCreateRecheck = time.Minute
	finalCreateRecheck = 5 * time.Minute
)

// resourceAlreadyTerminated reports whether Waldur already counts a marketplace resource as
// terminated: a refused or canceled Create order leaves it so, and so does an erred one
// that never reached the backend. Waldur terminates only OK or ERRED resources, so asking
// again would be refused forever. A resource that cannot be read is not assumed gone.
func resourceAlreadyTerminated(ctx context.Context, waldur waldurclient.ClientWithResponses, marketplaceResourceUuid string) bool {
	resource, err := getMarketplaceResource(ctx, waldur, marketplaceResourceUuid)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Unable to read the resource before terminating it", "resource", marketplaceResourceUuid)
		return false
	}
	return resource.State != nil && *resource.State == waldurclient.ResourceStateTerminated
}

// terminationBackoff is how long to wait before submitting another termination order
// after the failures-th one failed.
func terminationBackoff(failures int32) time.Duration {
	switch {
	case failures <= 1:
		return time.Minute
	case failures == 2:
		return 5 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// terminationRetryWait records a failed termination order and returns how long to wait
// before submitting another one; zero means submit now. failures and failedAt are the
// owner's TerminationFailures and TerminationFailedAt: a failure is counted once, when
// failedAt is first set, and failedAt is cleared when the next order is submitted.
func terminationRetryWait(
	order *infrastructurev1beta2.WaldurOrder, failures *int32, failedAt **metav1.Time, now time.Time,
) time.Duration {
	if order == nil || order.Type != waldurclient.RequestTypesTerminate || !isOrderFailed(order.State) {
		return 0
	}
	if *failedAt == nil {
		*failures++
		*failedAt = &metav1.Time{Time: now}
	}
	if wait := (*failedAt).Add(terminationBackoff(*failures)).Sub(now); wait > 0 {
		return wait
	}
	return 0
}

// terminationFailedMessage describes a failed termination order and when the next one is
// submitted. The time is absolute, and comes from when the failure was first seen, so the
// message stays the same for the whole wait: a message that changed with every reconcile
// would change the status, and every status change triggers another reconcile.
func terminationFailedMessage(order *infrastructurev1beta2.WaldurOrder, failures int32, failedAt *metav1.Time) string {
	next := failedAt.Add(terminationBackoff(failures)).UTC().Format(time.RFC3339)
	return fmt.Sprintf("termination order %s is %s (failure %d); the next one is submitted at %s",
		order.Uuid, order.State, failures, next)
}

// liveResourceStates are the marketplace resource states of a resource that still exists
// and is not on its way out.
var liveResourceStates = []waldurclient.ResourceState{
	waldurclient.ResourceStateCreating,
	waldurclient.ResourceStateOK,
	waldurclient.ResourceStateErred,
	waldurclient.ResourceStateUpdating,
}

// existingResource is a live marketplace resource found by findLiveVM.
type existingResource struct {
	Uuid  string
	State waldurclient.ResourceState
}

// errAmbiguousResource marks a lookup that found more than one live resource with the
// name: the controller cannot tell which one is its own, so it must neither adopt one nor
// order another.
var errAmbiguousResource = errors.New("more than one live resource has this name")

// findLiveVM returns the live VM named name in the project, or nil if there is none. The
// WaldurMachine controller calls it before ordering a VM, so that a VM ordered earlier is
// adopted instead of ordered twice: after a status write that failed or an order whose
// outcome was uncertain, the VM exists in Waldur but not in the object's status.
func findLiveVM(
	ctx context.Context, waldur waldurclient.ClientWithResponses, projectUuid openapitypes.UUID, name string,
) (*existingResource, error) {
	const offeringType = waldurclient.OfferingTypeEnumOpenStackInstance
	states := liveResourceStates
	resp, err := waldur.MarketplaceResourcesList(ctx, &waldurclient.MarketplaceResourcesListParams{
		ProjectUuid: &projectUuid,
		NameExact:   &name,
		State:       &states,
	})
	var resources []struct {
		Uuid         *openapitypes.UUID          `json:"uuid"`
		Name         *string                     `json:"name"`
		State        *waldurclient.ResourceState `json:"state"`
		OfferingType *string                     `json:"offering_type"`
	}
	if err := decodeRaw("list marketplace resources named "+name, resp, err, 200, &resources); err != nil {
		return nil, err
	}
	var found []existingResource
	for _, res := range resources {
		// Filter again here: a server that ignores a query parameter must not make the
		// controller adopt another resource.
		if res.Uuid == nil || res.Name == nil || *res.Name != name ||
			res.OfferingType == nil || *res.OfferingType != string(offeringType) ||
			res.State == nil || !slices.Contains(liveResourceStates, *res.State) {
			continue
		}
		found = append(found, existingResource{Uuid: res.Uuid.String(), State: *res.State})
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	default:
		uuids := make([]string, len(found))
		for i, f := range found {
			uuids[i] = f.Uuid
		}
		return nil, errors.Wrapf(errAmbiguousResource, "%d live %s resources named %q in the project (%s): terminate the extra ones in Waldur",
			len(found), offeringType, name, strings.Join(uuids, ", "))
	}
}

// getProjectBySlug looks up a Waldur project by slug.
func getProjectBySlug(ctx context.Context, waldur waldurclient.ClientWithResponses, slug string) (*waldurclient.Project, error) {
	resp, err := waldur.ProjectsListWithResponse(ctx, &waldurclient.ProjectsListParams{Slug: &slug})
	if err != nil {
		return nil, errors.Wrap(err, "unable to list projects")
	}
	projects, err := decoded("list projects", resp, 200, resp.Body, resp.JSON200)
	if err != nil {
		return nil, err
	}
	if len(*projects) == 0 {
		return nil, errors.Errorf("project with slug %q not found", slug)
	}
	return &(*projects)[0], nil
}
