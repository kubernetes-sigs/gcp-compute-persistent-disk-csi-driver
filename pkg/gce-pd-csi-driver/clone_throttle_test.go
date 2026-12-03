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
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gce "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/parameters"
)

func TestSourceCloneThrottleSpacesSameSource(t *testing.T) {
	const interval = 150 * time.Millisecond
	const count = 4

	throttle := newSourceCloneThrottle(interval, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		times []time.Time
		errs  []error
	)

	start := time.Now()
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := throttle.wait(ctx, "projects/p/zones/z/disks/src")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			times = append(times, time.Now())
		}()
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if len(times) != count {
		t.Fatalf("got %d completions, want %d", len(times), count)
	}

	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })

	// First request should proceed without waiting a full interval; subsequent
	// requests should be spaced by ~interval.
	if firstDelay := times[0].Sub(start); firstDelay >= interval {
		t.Errorf("first clone delayed by %v, expected < %v", firstDelay, interval)
	}
	for i := 1; i < len(times); i++ {
		gap := times[i].Sub(times[i-1])
		if gap < interval-30*time.Millisecond {
			t.Errorf("gap between clone %d and %d was %v, want >= %v", i-1, i, gap, interval-30*time.Millisecond)
		}
	}
}

func TestSourceCloneThrottleDifferentSourcesDoNotBlock(t *testing.T) {
	const interval = 500 * time.Millisecond
	throttle := newSourceCloneThrottle(interval, 50*time.Millisecond)
	ctx := context.Background()

	start := time.Now()
	if err := throttle.wait(ctx, "projects/p/zones/z/disks/src-a"); err != nil {
		t.Fatalf("src-a failed: %v", err)
	}
	if err := throttle.wait(ctx, "projects/p/zones/z/disks/src-b"); err != nil {
		t.Fatalf("src-b failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= interval/2 {
		t.Errorf("different sources took %v, expected no throttling", elapsed)
	}
}

func TestSourceCloneThrottleExceedsDeadlineWithExecutionBudget(t *testing.T) {
	const interval = 250 * time.Millisecond
	const budget = 100 * time.Millisecond
	throttle := newSourceCloneThrottle(interval, budget)

	// Immediate slot (waitDur == 0) should succeed even when the remaining
	// context deadline is smaller than minExecutionBudget.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if err := throttle.wait(shortCtx, "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("first clone with short deadline failed: %v", err)
	}

	// Next slot is ~250ms away; with 100ms execution budget it needs ~350ms,
	// so a 300ms deadline (even though > 250ms) must be rejected immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := throttle.wait(ctx, "projects/p/zones/z/disks/src")
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("got err %v (code %v), want codes.ResourceExhausted", err, status.Code(err))
	}
	if elapsed := time.Since(start); elapsed >= interval/2 {
		t.Errorf("expected immediate rejection when wait+budget exceeds deadline, took %v", elapsed)
	}

	// Rejected request must not have advanced the slot; a request with enough
	// deadline should still get the ~250ms slot (not ~500ms).
	ctx2, cancel2 := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer cancel2()
	if err := throttle.wait(ctx2, "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("third clone with sufficient deadline failed: %v", err)
	}
}

func TestSourceCloneThrottleAlreadyCanceledContextDoesNotReserveSlot(t *testing.T) {
	throttle := newSourceCloneThrottle(30*time.Second, 15*time.Second)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := throttle.wait(canceledCtx, "projects/p/zones/z/disks/src")
	if status.Code(err) != codes.Canceled {
		t.Fatalf("got err %v (code %v), want codes.Canceled", err, status.Code(err))
	}

	throttle.mu.Lock()
	_, reserved := throttle.nextAllowed["projects/p/zones/z/disks/src"]
	throttle.mu.Unlock()
	if reserved {
		t.Fatalf("already-canceled context should not reserve a throttle slot")
	}
}

func TestSourceCloneThrottleContextCanceledWhileWaiting(t *testing.T) {
	const interval = 500 * time.Millisecond
	throttle := newSourceCloneThrottle(interval, 0)

	if err := throttle.wait(context.Background(), "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("first clone failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	err := throttle.wait(ctx, "projects/p/zones/z/disks/src")
	if status.Code(err) != codes.Canceled {
		t.Fatalf("got err %v (code %v), want codes.Canceled", err, status.Code(err))
	}
}

func TestSourceCloneThrottlePrunesExpiredEntries(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	throttle := newSourceCloneThrottle(30*time.Second, 15*time.Second)
	throttle.now = func() time.Time { return now }

	if err := throttle.wait(context.Background(), "src-old"); err != nil {
		t.Fatalf("src-old failed: %v", err)
	}
	now = now.Add(31 * time.Second)
	if err := throttle.wait(context.Background(), "src-new"); err != nil {
		t.Fatalf("src-new failed: %v", err)
	}

	throttle.mu.Lock()
	defer throttle.mu.Unlock()
	if _, exists := throttle.nextAllowed["src-old"]; exists {
		t.Errorf("expected expired entry src-old to be pruned")
	}
	if _, exists := throttle.nextAllowed["src-new"]; !exists {
		t.Errorf("expected active entry src-new to be present")
	}
}

func TestSourceCloneThrottleNoopCases(t *testing.T) {
	var nilThrottle *sourceCloneThrottle
	if err := nilThrottle.wait(context.Background(), "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("nil throttle returned error: %v", err)
	}

	zeroThrottle := newSourceCloneThrottle(0, 0)
	if err := zeroThrottle.wait(context.Background(), "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("zero-interval throttle returned error: %v", err)
	}

	negThrottle := newSourceCloneThrottle(-time.Second, 0)
	if err := negThrottle.wait(context.Background(), "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("negative-interval throttle returned error: %v", err)
	}

	activeThrottle := newSourceCloneThrottle(30*time.Second, 15*time.Second)
	if err := activeThrottle.wait(context.Background(), ""); err != nil {
		t.Fatalf("empty sourceVolumeID returned error: %v", err)
	}
}

func TestCreateVolumeCloneThrottleIntegration(t *testing.T) {
	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})
	gceDriver.cs.cloneThrottle = newSourceCloneThrottle(30*time.Second, 15*time.Second)

	zonalParams := map[string]string{
		parameters.ParameterKeyType:            stdDiskType,
		parameters.ParameterKeyReplicationType: replicationTypeNone,
	}
	topo := &csi.TopologyRequirement{
		Requisite: []*csi.Topology{{Segments: map[string]string{"topology.gke.io/zone": zone}}},
		Preferred: []*csi.Topology{{Segments: map[string]string{"topology.gke.io/zone": zone}}},
	}

	// 1. Blank volume creation must not touch cloneThrottle.
	srcResp, err := gceDriver.cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name:                      "source-vol",
		CapacityRange:             stdCapRange,
		VolumeCapabilities:        stdVolCaps,
		Parameters:                zonalParams,
		AccessibilityRequirements: topo,
	})
	if err != nil {
		t.Fatalf("creating source volume failed: %v", err)
	}
	gceDriver.cs.cloneThrottle.mu.Lock()
	nEntries := len(gceDriver.cs.cloneThrottle.nextAllowed)
	gceDriver.cs.cloneThrottle.mu.Unlock()
	if nEntries != 0 {
		t.Fatalf("blank CreateVolume populated cloneThrottle with %d entries, want 0", nEntries)
	}

	sourceVolID := srcResp.GetVolume().GetVolumeId()
	cloneReq := func(name string) *csi.CreateVolumeRequest {
		return &csi.CreateVolumeRequest{
			Name:               name,
			CapacityRange:      stdCapRange,
			VolumeCapabilities: stdVolCaps,
			Parameters:         zonalParams,
			VolumeContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Volume{
					Volume: &csi.VolumeContentSource_VolumeSource{
						VolumeId: sourceVolID,
					},
				},
			},
			AccessibilityRequirements: topo,
		}
	}

	// 2. First clone succeeds immediately and reserves a 30s slot.
	if _, err := gceDriver.cs.CreateVolume(context.Background(), cloneReq("clone-1")); err != nil {
		t.Fatalf("first clone failed: %v", err)
	}

	// 3. Idempotent retry of clone-1 hits the existing-disk check before
	// cloneThrottle and succeeds immediately even with a tight deadline.
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer retryCancel()
	if _, err := gceDriver.cs.CreateVolume(retryCtx, cloneReq("clone-1")); err != nil {
		t.Fatalf("idempotent retry of existing clone failed: %v", err)
	}

	// 4. Second distinct clone with a deadline shorter than wait+budget fails
	// fast with codes.ResourceExhausted and does not call InsertDisk.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shortCancel()
	_, err = gceDriver.cs.CreateVolume(shortCtx, cloneReq("clone-2"))
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("second clone got err %v (code %v), want codes.ResourceExhausted", err, status.Code(err))
	}
	_, getErr := gceDriver.cs.CloudProvider.GetDisk(context.Background(), project, meta.ZonalKey("clone-2", zone))
	if !gce.IsGCEError(getErr, "notFound") {
		t.Fatalf("expected clone-2 not to be created when throttled, GetDisk err: %v", getErr)
	}
}
