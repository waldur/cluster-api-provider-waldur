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
	waldurclient "github.com/waldur/go-client"
)

// stopWaldur serves a VM's state and answers stop requests with stopStatus.
type stopWaldur struct {
	state, runtimeState string
	stopStatus          int
	stops               int
}

func (f *stopWaldur) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop/"):
		f.stops++
		w.WriteHeader(f.stopStatus)
		_, _ = w.Write([]byte(`{"detail":"refused"}`))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/openstack-instances/"):
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"state":%q,"runtime_state":%q}`, f.state, f.runtimeState)
	default:
		http.NotFound(w, r)
	}
}

func TestStopVMBeforeTermination(t *testing.T) {
	cases := []struct {
		name                string
		state, runtimeState string
		stopStatus          int
		wantStops           int
		wantWait            bool
	}{
		// A VM that failed to be created never ran: Waldur refuses to stop it, and
		// asking again forever kept the machine from being deleted.
		{"creation failed", "ERRED", "", http.StatusBadRequest, 0, false},
		{"already stopped", "OK", "SHUTOFF", http.StatusAccepted, 0, false},
		{"in error", "OK", "ERROR", http.StatusAccepted, 0, false},
		// A stop puts the VM in UPDATING until it is SHUTOFF. Waldur terminates only an
		// OK or ERRED VM, so terminating now would fail: wait, without stopping again.
		{"stop in progress", "UPDATING", "ACTIVE", http.StatusConflict, 0, true},
		{"stop scheduled", "UPDATE_SCHEDULED", "ACTIVE", http.StatusConflict, 0, true},
		{"still being created", "CREATING", "", http.StatusConflict, 0, true},
		{"running", "OK", "ACTIVE", http.StatusAccepted, 1, true},
		{"running, stop refused", "OK", "ACTIVE", http.StatusConflict, 1, false},
		{"running, Waldur failing", "OK", "ACTIVE", http.StatusBadGateway, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &stopWaldur{state: tc.state, runtimeState: tc.runtimeState, stopStatus: tc.stopStatus}
			srv := httptest.NewServer(f)
			defer srv.Close()
			waldur, err := waldurclient.NewClientWithResponses(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			wait, err := stopVMBeforeTermination(context.Background(), *waldur, uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			if wait != tc.wantWait || f.stops != tc.wantStops {
				t.Fatalf("wait %v, stops %d; want wait %v, stops %d", wait, f.stops, tc.wantWait, tc.wantStops)
			}
		})
	}
}
