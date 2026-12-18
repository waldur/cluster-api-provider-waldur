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
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// cacheCatchUpDelay is how long a reconcile waits when the API server already records an
// order that the manager's cache does not show yet.
const cacheCatchUpDelay = 2 * time.Second

// getLatest reads obj from the API server, bypassing the manager's cache.
//
// Reconciles of one object never overlap, but the cache can lag behind a status the
// previous reconcile has just written. A reconcile that decides from the cache that
// nothing was ordered yet would then order a second VM or tenant. The controllers
// therefore confirm with an uncached read right before ordering. Without an APIReader
// (in tests) the client itself is read.
func getLatest(ctx context.Context, apiReader client.Reader, fallback client.Reader, key client.ObjectKey, obj client.Object) error {
	if apiReader == nil {
		apiReader = fallback
	}
	return apiReader.Get(ctx, key, obj)
}
