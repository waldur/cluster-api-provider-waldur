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

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestWaldur(t *testing.T, meStatus int, meBody string, gotFields *[]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/version/":
			_, _ = fmt.Fprint(w, `{"version": "8.1.0"}`)
		case "/api/users/me/":
			*gotFields = r.URL.Query()["field"]
			w.WriteHeader(meStatus)
			_, _ = fmt.Fprint(w, meBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func detailsMap(t *testing.T, details []any) map[string]any {
	t.Helper()
	if len(details)%2 != 0 {
		t.Fatalf("odd number of key-value items: %v", details)
	}
	m := map[string]any{}
	for i := 0; i < len(details); i += 2 {
		m[details[i].(string)] = details[i+1]
	}
	return m
}

func TestWaldurConnectionDetails(t *testing.T) {
	var gotFields []string
	url := newTestWaldur(t, http.StatusOK,
		`{"username": "capw-admin", "uuid": "4b0e9a1c-6f3e-4f6a-9a51-0d6a7f4c2b11", "is_staff": true, "is_support": false,
		  "token_expires_at": "2027-01-31T10:00:00+02:00"}`, &gotFields)
	c, err := initWaldurClient(url, "test-token")
	if err != nil {
		t.Fatal(err)
	}

	details, err := waldurConnectionDetails(context.Background(), c, url)
	if err != nil {
		t.Fatal(err)
	}
	got := detailsMap(t, details)
	want := map[string]any{
		"url": url, "version": "8.1.0", "user": "capw-admin", "userUUID": "4b0e9a1c-6f3e-4f6a-9a51-0d6a7f4c2b11",
		"staff": true, "support": false, "tokenExpiresAt": "2027-01-31T08:00:00Z",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	for _, f := range gotFields {
		if f == "token" || f == "email" {
			t.Errorf("requested field %q, which must never be fetched", f)
		}
	}
	if len(gotFields) != len(userMeFields) {
		t.Errorf("requested fields %v, want only %v", gotFields, userMeFields)
	}
}

func TestWaldurConnectionDetailsNoExpiry(t *testing.T) {
	var gotFields []string
	url := newTestWaldur(t, http.StatusOK, `{"username": "capw-admin", "token_expires_at": null}`, &gotFields)
	c, err := initWaldurClient(url, "test-token")
	if err != nil {
		t.Fatal(err)
	}
	details, err := waldurConnectionDetails(context.Background(), c, url)
	if err != nil {
		t.Fatal(err)
	}
	if got := detailsMap(t, details)["tokenExpiresAt"]; got != "never" {
		t.Errorf("tokenExpiresAt = %v, want never", got)
	}
}

func TestWaldurConnectionDetailsInvalidToken(t *testing.T) {
	var gotFields []string
	url := newTestWaldur(t, http.StatusUnauthorized, `{"detail": "Invalid token."}`, &gotFields)
	c, err := initWaldurClient(url, "expired-token")
	if err != nil {
		t.Fatal(err)
	}
	details, err := waldurConnectionDetails(context.Background(), c, url)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("err = %v, want one naming HTTP 401", err)
	}
	if got := detailsMap(t, details)["version"]; got != "8.1.0" {
		t.Errorf("version = %v, want the details gathered before the failure", got)
	}
}
