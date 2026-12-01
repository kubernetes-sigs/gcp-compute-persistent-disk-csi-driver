/*
Copyright 2026 The Kubernetes Authors.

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

package gceGCEDriver

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
)

// defaultCloneThrottleInterval is the minimum spacing between concurrent
// CreateVolume clone requests targeting the same source disk. GCE enforces
// at most one clone operation per source disk every 30 seconds
// (RESOURCE_OPERATION_RATE_EXCEEDED); adding a 2-second buffer avoids
// boundary collisions from API/RPC latency.
const defaultCloneThrottleInterval = 32 * time.Second

// sourceCloneThrottle serializes and paces concurrent CreateVolume clone
// requests that share the same source disk so they do not collide on GCE's
// per-source-disk clone rate limit.
type sourceCloneThrottle struct {
	mu          sync.Mutex
	nextAllowed map[string]time.Time
	interval    time.Duration
	now         func() time.Time
}

func newSourceCloneThrottle(interval time.Duration) *sourceCloneThrottle {
	return &sourceCloneThrottle{
		nextAllowed: make(map[string]time.Time),
		interval:    interval,
		now:         time.Now,
	}
}

// wait reserves the next available clone slot for sourceVolumeID and blocks
// until that slot arrives. If the required wait would exceed ctx's deadline,
// wait returns codes.ResourceExhausted immediately without reserving a slot.
func (t *sourceCloneThrottle) wait(ctx context.Context, sourceVolumeID string) error {
	if t == nil || t.interval <= 0 || sourceVolumeID == "" {
		return nil
	}

	t.mu.Lock()
	now := t.now()
	// Opportunistically prune expired entries so the map stays bounded.
	for k, exp := range t.nextAllowed {
		if !exp.After(now) {
			delete(t.nextAllowed, k)
		}
	}

	slot := now
	if next, ok := t.nextAllowed[sourceVolumeID]; ok && next.After(now) {
		slot = next
	}
	waitDur := slot.Sub(now)

	if deadline, ok := ctx.Deadline(); ok && slot.After(deadline) {
		t.mu.Unlock()
		return status.Errorf(codes.ResourceExhausted,
			"CreateVolume clone of source volume %q throttled: required wait %v exceeds context deadline",
			sourceVolumeID, waitDur)
	}

	t.nextAllowed[sourceVolumeID] = slot.Add(t.interval)
	t.mu.Unlock()

	if waitDur <= 0 {
		return nil
	}

	klog.V(4).Infof("Throttling CreateVolume clone of source volume %q for %v to respect GCE per-source-disk clone rate limit", sourceVolumeID, waitDur)
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}
