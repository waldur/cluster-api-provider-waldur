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
	"strings"
	"time"

	waldurclient "github.com/waldur/go-client"
)

// userMeFields are the only users/me fields requested at startup. Asking for named
// fields keeps the response free of the API token and of personal data such as email.
var userMeFields = []waldurclient.UserMeFieldEnum{
	waldurclient.UserMeFieldEnumUsername,
	waldurclient.UserMeFieldEnumUuid,
	waldurclient.UserMeFieldEnumIsStaff,
	waldurclient.UserMeFieldEnumIsSupport,
	waldurclient.UserMeFieldEnumTokenExpiresAt,
}

// logWaldurConnection logs which Waldur the controller talks to and whose token it
// uses, without the token. A failure is logged, not fatal: the reconcilers retry,
// and a Waldur outage at startup should not put the manager into a crash loop.
func logWaldurConnection(ctx context.Context, c *waldurclient.ClientWithResponses, apiURL string) {
	if strings.HasSuffix(strings.TrimRight(apiURL, "/"), "/api") {
		setupLog.Info("WALDUR_API_URL ends with /api: set the bare host, request paths already start with /api/",
			"url", apiURL)
	}
	details, err := waldurConnectionDetails(ctx, c, apiURL)
	if err != nil {
		setupLog.Error(err, "Unable to check the Waldur API token", details...)
		return
	}
	setupLog.Info("Waldur API connection", details...)
}

// waldurConnectionDetails returns log key-value pairs describing the Waldur API and
// the user the token belongs to. The pairs gathered so far are returned with an error.
func waldurConnectionDetails(ctx context.Context, c *waldurclient.ClientWithResponses, apiURL string) ([]any, error) {
	details := []any{"url", apiURL}

	version := "unknown"
	if resp, err := c.VersionRetrieveWithResponse(ctx); err == nil && resp.JSON200 != nil {
		version = resp.JSON200.Version
	}
	details = append(details, "version", version)

	fields := userMeFields
	resp, err := c.UsersMeRetrieveWithResponse(ctx, &waldurclient.UsersMeRetrieveParams{Field: &fields})
	if err != nil {
		return details, fmt.Errorf("GET /api/users/me/: %w", err)
	}
	if resp.JSON200 == nil {
		return details, fmt.Errorf("GET /api/users/me/ returned HTTP %d", resp.StatusCode())
	}

	me := resp.JSON200
	username := ""
	if me.Username != nil {
		username = *me.Username
	}
	userUUID := ""
	if me.Uuid != nil {
		userUUID = me.Uuid.String()
	}
	tokenExpiresAt := "never"
	if me.TokenExpiresAt != nil {
		tokenExpiresAt = me.TokenExpiresAt.UTC().Format(time.RFC3339)
	}
	details = append(details,
		"user", username,
		"userUUID", userUUID,
		"staff", me.IsStaff != nil && *me.IsStaff,
		"support", me.IsSupport != nil && *me.IsSupport,
		"tokenExpiresAt", tokenExpiresAt,
	)
	return details, nil
}
