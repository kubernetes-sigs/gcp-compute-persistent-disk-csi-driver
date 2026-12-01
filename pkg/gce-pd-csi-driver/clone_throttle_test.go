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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSourceCloneThrottleSpacesSameSource(t *testing.T) {
	const interval = 60 * time.Millisecond
	const count = 4

	throttle := newSourceCloneThrottle(interval)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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

	// First request should proceed immediately; subsequent requests should be spaced by ~interval.
	if firstDelay := times[0].Sub(start); firstDelay > interval/2 {
		t.Errorf("first clone delayed by %v, expected immediate", firstDelay)
	}
	for i := 1; i < len(times); i++ {
		gap := times[i].Sub(times[i-1])
		// Allow small timer jitter below interval.
		if gap < interval-15*time.Millisecond {
			t.Errorf("gap between clone %d and %d was %v, want >= %v", i-1, i, gap, interval-15*time.Millisecond)
		}
	}
}

func TestSourceCloneThrottleDifferentSourcesDoNotBlock(t *testing.T) {
	const interval = 500 * time.Millisecond
	throttle := newSourceCloneThrottle(interval)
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

func TestSourceCloneThrottleExceedsDeadlineReturnsResourceExhausted(t *testing.T) {
	const interval = 200 * time.Millisecond
	throttle := newSourceCloneThrottle(interval)

	// Consume the immediate slot so the next slot is 200ms away.
	if err := throttle.wait(context.Background(), "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("first clone failed: %v", err)
	}

	// Second request has a 50ms deadline, which cannot fit the 200ms wait.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := throttle.wait(ctx, "projects/p/zones/z/disks/src")
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("got err %v (code %v), want codes.ResourceExhausted", err, status.Code(err))
	}
	if elapsed := time.Since(start); elapsed >= 40*time.Millisecond {
		t.Errorf("expected immediate rejection when wait exceeds deadline, took %v", elapsed)
	}

	// Rejected request must not have advanced the slot; a request with enough
	// deadline should still get the ~200ms slot (not ~400ms).
	ctx2, cancel2 := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel2()
	if err := throttle.wait(ctx2, "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("third clone with sufficient deadline failed: %v", err)
	}
}

func TestSourceCloneThrottleContextCanceledWhileWaiting(t *testing.T) {
	const interval = 500 * time.Millisecond
	throttle := newSourceCloneThrottle(interval)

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
	throttle := newSourceCloneThrottle(30 * time.Second)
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

func TestSourceCloneThrottleNilIsNoop(t *testing.T) {
	var throttle *sourceCloneThrottle
	if err := throttle.wait(context.Background(), "projects/p/zones/z/disks/src"); err != nil {
		t.Fatalf("nil throttle returned error: %v", err)
	}
}
