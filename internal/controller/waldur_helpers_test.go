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
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	infrastructurev1beta2 "github.com/waldur/cluster-api-provider-waldur/api/v1beta2"
	waldurclient "github.com/waldur/go-client"
)

// waldurReturning is a Waldur client whose every call gets the given status and body.
func waldurReturning(t *testing.T, status int, contentType, body string) waldurclient.ClientWithResponses {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := waldurclient.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return *c
}

type fakeStatus int

func (s fakeStatus) StatusCode() int { return int(s) }

func TestDecoded(t *testing.T) {
	v := []string{"x"}
	if got, err := decoded("list things", fakeStatus(200), 200, nil, &v); err != nil || got != &v {
		t.Fatalf("200 with a body: got %v, %v", got, err)
	}
	if _, err := decoded("list things", fakeStatus(200), 200, []byte("<html>"), (*[]string)(nil)); err == nil {
		t.Fatal("200 without a decoded body must be an error")
	}
	_, err := decoded("list things", fakeStatus(500), 200, []byte(strings.Repeat("e", 1000)), &v)
	if err == nil || !strings.Contains(err.Error(), "list things: status 500") || len(err.Error()) > 400 {
		t.Fatalf("500: got %v", err)
	}
}

// Every one of these used to dereference a nil JSON200 and panic.
func TestHelpersReturnErrorsInsteadOfPanicking(t *testing.T) {
	ctx := context.Background()
	slug := "slug"
	offering := &waldurclient.PublicOfferingDetails{Slug: &slug}
	id := uuid.New()
	cases := []struct {
		status      int
		contentType string
		body        string
	}{
		{500, "application/json", `{"detail":"boom"}`},
		{401, "application/json", `{"detail":"Invalid token."}`},
		{200, "text/html", "<html>maintenance</html>"},
	}
	for _, tc := range cases {
		w := waldurReturning(t, tc.status, tc.contentType, tc.body)
		calls := map[string]func() error{
			"getFlavor": func() error { _, err := getFlavor(ctx, w, offering, "f"); return err },
			"getImage":  func() error { _, err := getImage(ctx, w, offering, "i"); return err },
			"getTenantSecurityGroups": func() error {
				_, err := getTenantSecurityGroups(ctx, w, id)
				return err
			},
			"getTenantSubnets":     func() error { _, err := getTenantSubnets(ctx, w, id); return err },
			"getTenantVolumeTypes": func() error { _, err := getTenantVolumeTypes(ctx, w, id); return err },
			"getOffering":          func() error { _, err := getOffering(ctx, w, "slug"); return err },
			"getOfferingByUUID":    func() error { _, err := getOfferingByUUID(ctx, w, id); return err },
			"getMarketplaceResource": func() error {
				_, err := getMarketplaceResource(ctx, w, id.String())
				return err
			},
			"refreshOrder": func() error {
				return refreshOrder(ctx, w, &infrastructurev1beta2.WaldurOrder{Uuid: id.String()})
			},
		}
		for name, call := range calls {
			if err := call(); err == nil {
				t.Errorf("%s with status %d %s: expected an error", name, tc.status, tc.contentType)
			}
		}
	}
}

// An offering exactly as current Waldur sends it: minimal_price is a number, which the
// generated client cannot decode (waldur/waldur-mastermind#1266).
const offeringJSON = `{
  "uuid": "%s", "slug": "os-tenant", "url": "http://waldur/api/marketplace-public-offerings/x/",
  "name": "OpenStack", "type": "OpenStack.Tenant",
  "plans": [
    {"uuid": "11111111-1111-1111-1111-111111111111", "url": "http://waldur/plans/archived/",
     "name": "old", "archived": true, "minimal_price": 12.5},
    {"uuid": "22222222-2222-2222-2222-222222222222", "url": "http://waldur/plans/active/",
     "name": "default", "archived": false, "minimal_price": 0}
  ]
}`

func TestOfferingLookupsDecodeNumericMinimalPrice(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	one := fmt.Sprintf(offeringJSON, id)

	list := waldurReturning(t, 200, "application/json", "["+one+"]")
	offering, err := getOffering(ctx, list, "os-tenant")
	if err != nil {
		t.Fatalf("getOffering: %v", err)
	}
	if *offering.Slug != "os-tenant" || *offering.Type != "OpenStack.Tenant" || offering.Uuid.String() != id.String() {
		t.Fatalf("getOffering decoded %+v", offering)
	}

	retrieve := waldurReturning(t, 200, "application/json", one)
	offering, err = getOfferingByUUID(ctx, retrieve, id)
	if err != nil {
		t.Fatalf("getOfferingByUUID: %v", err)
	}
	if *offering.Url != "http://waldur/api/marketplace-public-offerings/x/" || len(*offering.Plans) != 2 {
		t.Fatalf("getOfferingByUUID decoded %+v", offering)
	}

	plan, err := firstActivePlan(offering)
	if err != nil || *plan.Url != "http://waldur/plans/active/" {
		t.Fatalf("firstActivePlan: got %v, %v; want the non-archived plan", plan, err)
	}
}

func TestGetOfferingNotFoundAndNoActivePlan(t *testing.T) {
	ctx := context.Background()
	if _, err := getOffering(ctx, waldurReturning(t, 200, "application/json", "[]"), "missing"); err == nil {
		t.Fatal("expected an error for an unknown slug")
	}
	slug := "s"
	archived := true
	url := "http://waldur/plans/old/"
	for name, o := range map[string]*waldurclient.PublicOfferingDetails{
		"no plans":        {Slug: &slug},
		"only archived":   {Slug: &slug, Plans: &[]waldurclient.BasePublicPlan{{Url: &url, Archived: &archived}}},
		"empty plan list": {Slug: &slug, Plans: &[]waldurclient.BasePublicPlan{}},
	} {
		if _, err := firstActivePlan(o); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

// An order as current Waldur sends it: old_cost_estimate is a string although the schema
// declares a number (waldur/waldur-mastermind#1266).
const orderJSON = `{"uuid": "%s", "type": "Create", "state": "done",
  "marketplace_resource_uuid": "33333333-3333-3333-3333-333333333333",
  "resource_uuid": "44444444-4444-4444-4444-444444444444", "resource_name": "tenant-1",
  "old_cost_estimate": "0E-10", "cost": "0.0000000000", "fixed_price": 0}`

func TestOrderAndResourceDecodeDespiteMistypedCost(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()

	w := waldurReturning(t, 200, "application/json", fmt.Sprintf(orderJSON, id))
	order := &infrastructurev1beta2.WaldurOrder{Uuid: id.String(), State: waldurclient.OrderStateExecuting}
	if err := refreshOrder(ctx, w, order); err != nil {
		t.Fatalf("refreshOrder: %v", err)
	}
	if order.State != waldurclient.OrderStateDone || order.ResourceUuid == nil ||
		*order.ResourceUuid != "44444444-4444-4444-4444-444444444444" {
		t.Fatalf("refreshOrder recorded %+v", order)
	}

	w = waldurReturning(t, 200, "application/json", `{"state": "OK", "scope": "http://waldur/api/openstack-tenants/x/",
	  "resource_uuid": "44444444-4444-4444-4444-444444444444",
	  "creation_order": {"old_cost_estimate": "0E-10"}}`)
	resource, err := getMarketplaceResource(ctx, w, uuid.New().String())
	if err != nil {
		t.Fatalf("getMarketplaceResource: %v", err)
	}
	if *resource.State != waldurclient.ResourceStateOK || resource.Scope == nil || resource.ResourceUuid == nil {
		t.Fatalf("getMarketplaceResource decoded %+v", resource)
	}
}

func TestSubmitOrder(t *testing.T) {
	ctx := context.Background()
	payload := waldurclient.MarketplaceOrdersCreateJSONRequestBody{}
	id := uuid.New()

	order, err := submitOrder(ctx, waldurReturning(t, 201, "application/json", fmt.Sprintf(orderJSON, id)), "submit", payload)
	if err != nil || order.Uuid.String() != id.String() || *order.ResourceName != "tenant-1" {
		t.Fatalf("201 with an order: got %+v, %v", order, err)
	}

	// Waldur created the order but the body cannot be read: the order may exist.
	_, err = submitOrder(ctx, waldurReturning(t, 201, "text/html", "<html>"), "submit", payload)
	if !errors.Is(err, errOrderUncertain) {
		t.Fatalf("201 with an unreadable body: got %v, want errOrderUncertain", err)
	}

	// Waldur refused the order: it certainly does not exist.
	_, err = submitOrder(ctx, waldurReturning(t, 400, "application/json", `{"plan": ["invalid"]}`), "submit", payload)
	if err == nil || errors.Is(err, errOrderUncertain) {
		t.Fatalf("400: got %v, want a definite error", err)
	}

	// The request never got an answer: the order may exist.
	dead, _ := waldurclient.NewClientWithResponses("http://127.0.0.1:1")
	_, err = submitOrder(ctx, *dead, "submit", payload)
	if !errors.Is(err, errOrderUncertain) {
		t.Fatalf("transport error: got %v, want errOrderUncertain", err)
	}
}
