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
	"sync"
	"sync/atomic"
	"testing"

	providerconfigv1 "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/apis/providerconfig/v1"
	"github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/mtmetrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

func metricValue(t *testing.T, m prometheus.Metric) float64 {
	t.Helper()
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("m.Write: %v", err)
	}
	if pb.Gauge != nil {
		return pb.Gauge.GetValue()
	}
	if pb.Counter != nil {
		return pb.Counter.GetValue()
	}
	t.Fatalf("unsupported metric type: %+v", &pb)
	return 0
}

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
	if got := metricValue(t, inFlight); got != 2 {
		t.Fatalf("inFlight = %v; want 2", got)
	}
	if got := metricValue(t, throttled); got != 1 {
		t.Fatalf("throttled = %v; want 1", got)
	}

	// Double release is idempotent and frees capacity for a subsequent Acquire.
	rel1()
	rel1()
	if got := metricValue(t, inFlight); got != 1 {
		t.Fatalf("inFlight after double release = %v; want 1", got)
	}
	rel3, err := sem.Acquire()
	if err != nil {
		t.Fatalf("re-Acquire after release: %v", err)
	}

	// After detachMetrics, neither saturation nor release mutates metrics.
	sem.detachMetrics()
	if _, err := sem.Acquire(); status.Code(err) != codes.Unavailable {
		t.Fatalf("saturated Acquire after detach = %v; want Unavailable", status.Code(err))
	}
	if got := metricValue(t, throttled); got != 1 {
		t.Fatalf("throttled mutated after detachMetrics: got %v; want 1", got)
	}
	rel2()
	rel3()
	if got := metricValue(t, inFlight); got != 2 {
		t.Fatalf("inFlight mutated after detachMetrics: got %v; want 2", got)
	}

	// limit <= 0 clamps to 1 and nil metrics are safe.
	clamped := NewLROSemaphore("t1-a", opTypeAttachDetach, 0, nil, nil)
	relClamped, err := clamped.Acquire()
	if err != nil {
		t.Fatalf("clamped Acquire: %v", err)
	}
	if _, err := clamped.Acquire(); status.Code(err) != codes.Unavailable {
		t.Fatalf("clamped second Acquire = %v; want Unavailable", status.Code(err))
	}
	relClamped()

	// Concurrent Acquire/release never exceeds limit under -race.
	const limit = 3
	conc := NewLROSemaphore("t1-a", opTypeCreateDelete, limit, nil, nil)
	var cur, peak atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rel, err := conc.Acquire()
				if err != nil {
					continue
				}
				n := cur.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				cur.Add(-1)
				rel()
			}
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > limit {
		t.Fatalf("peak concurrent active = %d; want <= %d", got, limit)
	}
}

func TestValidateProviderConfig(t *testing.T) {
	cases := []struct {
		name    string
		pc      *providerconfigv1.ProviderConfig
		wantErr bool
	}{
		{name: "valid tenant", pc: makePC("t111-a", "tenant-a", 111, map[string]string{AccessLevelLabelKey: AccessLevelTenant, TenantLabelKey: "t111-a"})},
		{name: "valid tenant missing access-level", pc: makePC("t111-a", "tenant-a", 111, nil)},
		{name: "valid supervisor", pc: makePC("s999", "host-proj", 999, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor})},
		{name: "valid supervisor s0", pc: makePC("s0", "host-proj", 0, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor})},
		{name: "nil", pc: nil, wantErr: true},
		{name: "empty name", pc: makePC("", "tenant-a", 111, nil), wantErr: true},
		{name: "empty projectID", pc: makePC("t111-a", "", 111, nil), wantErr: true},
		{name: "blank projectID", pc: makePC("t111-a", "  ", 111, nil), wantErr: true},
		{name: "nil authSpec", pc: makePC("t111-a", "tenant-a", 111, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.AuthConfig = nil }), wantErr: true},
		{name: "blank tokenURL", pc: makePC("t111-a", "tenant-a", 111, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.AuthConfig.TokenURL = " " }), wantErr: true},
		{name: "blank tokenBody", pc: makePC("t111-a", "tenant-a", 111, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.AuthConfig.TokenBody = "\t" }), wantErr: true},
		{name: "supervisor label on tenant name", pc: makePC("t111-a", "tenant-a", 111, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor}), wantErr: true},
		{name: "supervisor boundary s", pc: makePC("s", "host-proj", 1, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor}), wantErr: true},
		{name: "supervisor boundary s1a", pc: makePC("s1a", "host-proj", 1, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor}), wantErr: true},
		{name: "supervisor boundary S1", pc: makePC("S1", "host-proj", 1, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor}), wantErr: true},
		{name: "supervisor with tenant label", pc: makePC("s999", "host-proj", 999, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor, TenantLabelKey: "t1"}), wantErr: true},
		{name: "supervisor name with tenant label", pc: makePC("s999", "host-proj", 999, map[string]string{AccessLevelLabelKey: AccessLevelTenant}), wantErr: true},
		{name: "supervisor name missing access-level", pc: makePC("s999", "host-proj", 999, nil), wantErr: true},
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
	ts, err := newTenantTokenSource(context.Background(), &providerconfigv1.AuthConfig{TokenURL: " https://iam.example ", TokenBody: " {} "})
	if err != nil || ts == nil {
		t.Fatalf("newTenantTokenSource = (%v, %v); want non-nil, nil", ts, err)
	}

	direct := makePC("t1", "p1", 1, nil)
	if got, err := decodeProviderConfig(direct); err != nil || got != direct {
		t.Fatalf("decodeProviderConfig(direct) = (%v, %v)", got, err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cloud.gke.io/v1", "kind": "ProviderConfig",
		"metadata": map[string]any{"name": "t111-a"},
		"spec":     map[string]any{"projectID": "tenant-a", "projectNumber": int64(111)},
	}}
	pc, err := decodeProviderConfig(cache.DeletedFinalStateUnknown{Key: "t111-a", Obj: u})
	if err != nil || pc.Name != "t111-a" || pc.Spec.ProjectID != "tenant-a" {
		t.Fatalf("decodeProviderConfig(tombstone) = (%+v, %v)", pc, err)
	}
	wrongGVK := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap"}}
	for _, bad := range []any{"not-a-pc", wrongGVK, cache.DeletedFinalStateUnknown{Key: "bad", Obj: "bad"}} {
		if _, err := decodeProviderConfig(bad); err == nil {
			t.Fatalf("expected error decoding %T", bad)
		}
	}
}

func TestExtractMetaAndAccessors(t *testing.T) {
	// resolveTenantUID fallback precedence: PrincipalInfo.ID -> tenant-uid label -> pc.UID -> pc.Name.
	uidCases := []struct {
		name string
		pc   *providerconfigv1.ProviderConfig
		want string
	}{
		{name: "principal info", pc: makePC("t1", "p", 1, map[string]string{TenantUIDLabelKey: "lbl"}), want: "principal-t1"},
		{name: "tenant-uid label", pc: makePC("t1", "p", 1, map[string]string{TenantUIDLabelKey: "lbl"}, func(p *providerconfigv1.ProviderConfig) { p.Spec.PrincipalInfo = nil }), want: "lbl"},
		{name: "object uid", pc: makePC("t1", "p", 1, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.PrincipalInfo = nil }), want: "uid-t1"},
		{name: "name fallback", pc: makePC("t1", "p", 1, nil, func(p *providerconfigv1.ProviderConfig) { p.Spec.PrincipalInfo = nil; p.UID = "" }), want: "t1"},
	}
	for _, tc := range uidCases {
		if got := resolveTenantUID(tc.pc); got != tc.want {
			t.Fatalf("%s: resolveTenantUID = %q; want %q", tc.name, got, tc.want)
		}
	}

	if IsSupervisorProviderConfig(nil) || IsSupervisorProviderConfig(makePC("t1", "p", 1, map[string]string{AccessLevelLabelKey: AccessLevelTenant})) {
		t.Fatal("IsSupervisorProviderConfig returned true for nil/tenant")
	}
	supPC := makePC("s42", " host-proj ", 42, map[string]string{AccessLevelLabelKey: AccessLevelSupervisor}, func(p *providerconfigv1.ProviderConfig) {
		p.Spec.AuthConfig.TokenURL = " https://iam.example/t "
		p.Spec.AuthConfig.TokenBody = " {} "
	})
	meta := extractProviderConfigMeta(supPC)
	if !meta.IsSupervisor || meta.ProjectID != "host-proj" || meta.AuthConfig.TokenURL != "https://iam.example/t" || meta.AuthConfig.TokenBody != "{}" {
		t.Fatalf("unexpected extractProviderConfigMeta: %+v", meta)
	}

	// Nil receiver and nil semaphores fail closed.
	var nilTC *TenantController
	if nilTC.Context() != nil {
		t.Fatal("nil TenantController.Context() != nil")
	}
	if _, err := nilTC.AcquireCreateDelete(); status.Code(err) != codes.Internal {
		t.Fatalf("nil AcquireCreateDelete = %v; want Internal", status.Code(err))
	}
	if _, err := (&TenantController{}).AcquireAttachDetach(); status.Code(err) != codes.Internal {
		t.Fatalf("nil-sem AcquireAttachDetach = %v; want Internal", status.Code(err))
	}

	ctx := context.Background()
	tc := &TenantController{
		createDeleteSem: NewLROSemaphore("t1", opTypeCreateDelete, 1, nil, nil),
		attachDetachSem: NewLROSemaphore("t1", opTypeAttachDetach, 1, nil, nil),
		ctx:             ctx,
	}
	if tc.Context() != ctx {
		t.Fatal("Context() did not return tc.ctx")
	}
	relCD, err := tc.AcquireCreateDelete()
	if err != nil {
		t.Fatalf("AcquireCreateDelete: %v", err)
	}
	relCD()
	relAD, err := tc.AcquireAttachDetach()
	if err != nil {
		t.Fatalf("AcquireAttachDetach: %v", err)
	}
	relAD()
}

func TestTenantControllerCancelAndReleaseMetrics(t *testing.T) {
	cdGauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_cd_inflight"})
	adGauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_ad_inflight"})
	cdSem := NewLROSemaphore("t1", opTypeCreateDelete, 2, cdGauge, nil)
	adSem := NewLROSemaphore("t1", opTypeAttachDetach, 2, adGauge, nil)

	globalReg := prometheus.NewRegistry()
	tracker := mtmetrics.NewGlobalMetricsTracker()
	mf := mtmetrics.NewMTMetricFactory("u1", globalReg, tracker)
	g, err := mf.NewGauge(prometheus.GaugeOpts{Name: "test_mt_active"})
	if err != nil {
		t.Fatalf("NewGauge: %v", err)
	}
	g.Set(1)

	reg := mtmetrics.NewMultiGatherer()
	if err := reg.Register("u1", mf.Registry()); err != nil {
		t.Fatalf("Register u1: %v", err)
	}
	if err := reg.Register("other", prometheus.NewRegistry()); err != nil {
		t.Fatalf("Register other: %v", err)
	}

	// cancelContext does not prevent a subsequent releaseMetrics call.
	ctx, cancel := context.WithCancel(context.Background())
	tc := &TenantController{
		Meta:               ProviderConfigMeta{Name: "t1", TenantUID: "u1"},
		createDeleteSem:    cdSem,
		attachDetachSem:    adSem,
		metricFactory:      mf,
		gathererRegistered: true,
		ctx:                ctx,
		cancel:             cancel,
	}
	relCD, _ := cdSem.Acquire()
	relAD, _ := adSem.Acquire()

	tc.cancelContext()
	if ctx.Err() == nil {
		t.Fatal("cancelContext did not cancel context")
	}
	// Semaphore metrics stay attached until releaseMetrics runs.
	relCD()
	if got := metricValue(t, cdGauge); got != 0 {
		t.Fatalf("cdGauge after cancelContext = %v; want 0", got)
	}

	relCD2, _ := cdSem.Acquire()
	tc.releaseMetrics(reg)
	tc.releaseMetrics(reg) // idempotent

	// Both semaphores detached: releases must not mutate gauges.
	relCD2()
	relAD()
	if got := metricValue(t, cdGauge); got != 1 {
		t.Fatalf("cdGauge mutated after releaseMetrics: got %v; want 1", got)
	}
	if got := metricValue(t, adGauge); got != 1 {
		t.Fatalf("adGauge mutated after releaseMetrics: got %v; want 1", got)
	}
	// Verify u1 was actually unregistered from MultiGatherer.
	if err := reg.Register("u1", prometheus.NewRegistry()); err != nil {
		t.Fatalf("re-Register u1 failed (Unregister did not run): %v", err)
	}
	// Verify gathererRegistered == false does not unregister another tenant's gatherer.
	unregTC := &TenantController{Meta: ProviderConfigMeta{Name: "other", TenantUID: "other"}, gathererRegistered: false}
	unregTC.releaseMetrics(reg)
	if err := reg.Register("other", prometheus.NewRegistry()); err == nil {
		t.Fatal("releaseMetrics with gathererRegistered=false unregistered existing gatherer")
	}
}
