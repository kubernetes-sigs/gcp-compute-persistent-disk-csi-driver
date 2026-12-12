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

package tenancy

import (
	"context"
	"testing"

	providerconfigv1 "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/apis/providerconfig/v1"
	"github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/mtmetrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

func makePC(name, projectID string, projectNum int64, labels map[string]string, mutate ...func(*providerconfigv1.ProviderConfig)) *providerconfigv1.ProviderConfig {
	pc := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Labels: labels},
		Spec: providerconfigv1.ProviderConfigSpec{
			ProjectID:     projectID,
			ProjectNumber: projectNum,
			AuthConfig: &providerconfigv1.AuthConfig{
				TokenURL:  "https://iam.example/token",
				TokenBody: `{"scope":"compute"}`,
			},
			PrincipalInfo: &providerconfigv1.PrincipalInfo{ID: "principal-" + name},
		},
	}
	for _, fn := range mutate {
		fn(pc)
	}
	return pc
}

func TestLROSemaphore(t *testing.T) {
	inFlight := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_inflight"})
	throttled := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_throttled"})
	sem := NewLROSemaphore("t1-a", opTypeCreateDelete, 2, inFlight, throttled)

	rel1, err := sem.Acquire()
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	rel2, err := sem.Acquire()
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if _, err := sem.Acquire(); status.Code(err) != codes.Unavailable {
		t.Fatalf("saturated Acquire code = %v; want Unavailable", status.Code(err))
	}
	if got := testutil.ToFloat64(inFlight); got != 2 {
		t.Fatalf("inFlight = %v; want 2", got)
	}
	if got := testutil.ToFloat64(throttled); got != 1 {
		t.Fatalf("throttled = %v; want 1", got)
	}
	// Double release is idempotent; detached release skips gauge update.
	rel1()
	rel1()
	if got := testutil.ToFloat64(inFlight); got != 1 {
		t.Fatalf("inFlight after double release = %v; want 1", got)
	}
	sem.detachMetrics()
	rel2()
	if got := testutil.ToFloat64(inFlight); got != 1 {
		t.Fatalf("inFlight mutated after detachMetrics: got %v", got)
	}
}

func TestValidateProviderConfig(t *testing.T) {
	cases := []struct {
		name    string
		pc      *providerconfigv1.ProviderConfig
		wantErr bool
	}{
		{name: "valid tenant", pc: makePC("t111-a", "tenant-a", 111, map[string]string{AccessLevelLabelKey: AccessLevelTenant, TenantLabelKey: "t111-a"})},
		{name: "valid supervisor", pc: makePC("s999", "host-proj", 999, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor})},
		{name: "nil", pc: nil, wantErr: true},
		{name: "empty projectID", pc: makePC("t111-a", "", 111, nil), wantErr: true},
		{name: "nil authSpec", pc: makePC("t111-a", "tenant-a", 111, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.AuthConfig = nil }), wantErr: true},
		{name: "blank tokenURL", pc: makePC("t111-a", "tenant-a", 111, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.AuthConfig.TokenURL = " " }), wantErr: true},
		{name: "supervisor label on tenant name", pc: makePC("t111-a", "tenant-a", 111, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor}), wantErr: true},
		{name: "supervisor with tenant label", pc: makePC("s999", "host-proj", 999, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor, TenantLabelKey: "t1"}), wantErr: true},
		{name: "supervisor name without label", pc: makePC("s999", "host-proj", 999, map[string]string{AccessLevelLabelKey: AccessLevelTenant}), wantErr: true},
		{name: "unknown access-level", pc: makePC("t111-a", "tenant-a", 111, map[string]string{AccessLevelLabelKey: "other"}), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateProviderConfig(tc.pc); (err != nil) != tc.wantErr {
				t.Fatalf("validateProviderConfig() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestNewTenantTokenSourceAndDecode(t *testing.T) {
	if _, err := newTenantTokenSource(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil AuthConfig")
	}
	if _, err := newTenantTokenSource(context.Background(), &providerconfigv1.AuthConfig{TokenURL: "https://iam.example", TokenBody: "{}"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cloud.gke.io/v1", "kind": "ProviderConfig",
		"metadata": map[string]any{"name": "t111-a"},
		"spec":     map[string]any{"projectID": "tenant-a", "projectNumber": int64(111)},
	}}
	pc, err := decodeProviderConfig(cache.DeletedFinalStateUnknown{Key: "t111-a", Obj: u})
	if err != nil || pc.Name != "t111-a" || pc.Spec.ProjectID != "tenant-a" {
		t.Fatalf("decodeProviderConfig = (%+v, %v)", pc, err)
	}
}

func TestResolveTenantUIDAndCleanup(t *testing.T) {
	// Fallback precedence: PrincipalInfo.ID -> tenant-uid label -> pc.UID -> pc.Name.
	cases := []struct {
		name string
		pc   *providerconfigv1.ProviderConfig
		want string
	}{
		{name: "principal info", pc: makePC("t1", "p", 1, map[string]string{TenantUIDLabelKey: "lbl"}), want: "principal-t1"},
		{name: "tenant-uid label", pc: makePC("t1", "p", 1, map[string]string{TenantUIDLabelKey: "lbl"}, func(p *providerconfigv1.ProviderConfig) { p.Spec.PrincipalInfo = nil }), want: "lbl"},
		{name: "object uid", pc: makePC("t1", "p", 1, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.PrincipalInfo = nil }), want: "uid-t1"},
		{name: "name fallback", pc: makePC("t1", "p", 1, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.PrincipalInfo = nil; p.UID = "" }), want: "t1"},
	}
	for _, tc := range cases {
		if got := resolveTenantUID(tc.pc); got != tc.want {
			t.Fatalf("%s: resolveTenantUID = %q; want %q", tc.name, got, tc.want)
		}
	}

	// cleanup(releaseMetrics=false) cancels ctx without detaching semaphore metrics.
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_cleanup_inflight"})
	sem := NewLROSemaphore("t1", opTypeCreateDelete, 2, gauge, nil)
	rel, err := sem.Acquire()
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tcKeep := &TenantController{Name: "t1", TenantUID: "u1", createDeleteSem: sem, ctx: ctx, cancel: cancel}
	tcKeep.cleanup(nil, false)
	if ctx.Err() == nil {
		t.Fatal("cleanup(releaseMetrics=false) did not cancel context")
	}
	rel()
	if got := testutil.ToFloat64(gauge); got != 0 {
		t.Fatalf("gauge after release = %v; want 0 (metrics should stay attached)", got)
	}

	// cleanup(releaseMetrics=true) detaches metrics and unregisters the tenant gatherer once.
	reg := mtmetrics.NewMultiGatherer()
	if err := reg.Register("u1", prometheus.NewRegistry()); err != nil {
		t.Fatalf("Register: %v", err)
	}
	rel2, _ := sem.Acquire()
	ctx2, cancel2 := context.WithCancel(context.Background())
	tcDrop := &TenantController{Name: "t1", TenantUID: "u1", createDeleteSem: sem, gathererRegistered: true, ctx: ctx2, cancel: cancel2}
	tcDrop.cleanup(reg, true)
	tcDrop.cleanup(reg, true) // idempotent
	if ctx2.Err() == nil {
		t.Fatal("cleanup(releaseMetrics=true) did not cancel context")
	}
	rel2()
	if got := testutil.ToFloat64(gauge); got != 1 {
		t.Fatalf("gauge mutated after cleanup(releaseMetrics=true): got %v; want 1", got)
	}
}
