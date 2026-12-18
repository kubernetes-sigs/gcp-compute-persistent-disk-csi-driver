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
	"fmt"
	"strings"
	"sync"

	providerconfigv1 "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/apis/providerconfig/v1"
	gkemtgce "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/gce"
	"github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/mtmetrics"
	providerconfigcr "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/providerconfigcr"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/cache"
	gce "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute"
	driver "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-pd-csi-driver"
)

const (
	TenancyLabelPrefix     = "tenancy.gke.io/"
	ProviderConfigLabelKey = "tenancy.gke.io/provider-config"
	AccessLevelLabelKey    = "tenancy.gke.io/access-level"
	AccessLevelSupervisor  = "supervisor"
	AccessLevelTenant      = "tenant"
	TenantLabelKey         = "tenancy.gke.io/tenant"
	ProjectLabelKey        = "tenancy.gke.io/project"
	TenantUIDLabelKey      = "tenancy.gke.io/tenant-uid"

	DefaultCreateDeleteMaxInFlight = 20
	DefaultAttachDetachMaxInFlight = 50

	opTypeCreateDelete = "create_delete"
	opTypeAttachDetach = "attach_detach"
)

// LROSemaphore bounds in-flight GCE LRO operations for one ProviderConfig and
// fails fast with codes.Unavailable (not ResourceExhausted, which causes
// csi-provisioner to strip selected-node).
type LROSemaphore struct {
	providerConfigName string
	opType             string
	limitVal           int

	mu             sync.Mutex
	active         int
	inFlightGauge  prometheus.Gauge
	throttledCount prometheus.Counter
}

func NewLROSemaphore(providerConfigName, opType string, limit int, inFlight prometheus.Gauge, throttled prometheus.Counter) *LROSemaphore {
	// Clamp non-positive limits to 1 so a misconfigured cap never blocks all LROs for a tenant.
	if limit <= 0 {
		limit = 1
	}
	return &LROSemaphore{
		providerConfigName: providerConfigName,
		opType:             opType,
		limitVal:           limit,
		inFlightGauge:      inFlight,
		throttledCount:     throttled,
	}
}

func (s *LROSemaphore) detachMetrics() {
	s.mu.Lock()
	s.inFlightGauge = nil
	s.throttledCount = nil
	s.mu.Unlock()
}

// Acquire takes one slot without blocking, returning an idempotent release func.
func (s *LROSemaphore) Acquire() (func(), error) {
	s.mu.Lock()
	if s.active >= s.limitVal {
		if s.throttledCount != nil {
			s.throttledCount.Inc()
		}
		s.mu.Unlock()
		return nil, status.Errorf(
			codes.Unavailable,
			"tenant %q %s LRO concurrency limit (%d) reached; retry later",
			s.providerConfigName, s.opType, s.limitVal,
		)
	}
	s.active++
	if s.inFlightGauge != nil {
		s.inFlightGauge.Inc()
	}
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.active--
			if s.inFlightGauge != nil {
				s.inFlightGauge.Dec()
			}
			s.mu.Unlock()
		})
	}, nil
}

func hasValidAuthConfig(auth *providerconfigv1.AuthConfig) bool {
	return auth != nil && strings.TrimSpace(auth.TokenURL) != "" && strings.TrimSpace(auth.TokenBody) != ""
}

func newTenantTokenSource(ctx context.Context, auth *providerconfigv1.AuthConfig) (oauth2.TokenSource, error) {
	if !hasValidAuthConfig(auth) {
		return nil, fmt.Errorf("empty ProviderConfig spec.authSpec; refusing host-token fallback")
	}
	return gkemtgce.NewAltTokenSource(ctx, strings.TrimSpace(auth.TokenURL), strings.TrimSpace(auth.TokenBody)), nil
}

// ProviderConfigMeta captures the routing and credential fields whose change
// requires rebuilding a TenantController.
type ProviderConfigMeta struct {
	Name          string
	TenantUID     string
	ProjectID     string
	ProjectNumber int64
	TenantName    string
	AccessLevel   string
	IsSupervisor  bool
	AuthConfig    providerconfigv1.AuthConfig
}

func extractProviderConfigMeta(pc *providerconfigv1.ProviderConfig) ProviderConfigMeta {
	meta := ProviderConfigMeta{
		Name:          pc.Name,
		TenantUID:     resolveTenantUID(pc),
		ProjectID:     strings.TrimSpace(pc.Spec.ProjectID),
		ProjectNumber: pc.Spec.ProjectNumber,
		TenantName:    pc.Labels[TenantLabelKey],
		AccessLevel:   pc.Labels[AccessLevelLabelKey],
		IsSupervisor:  IsSupervisorProviderConfig(pc),
	}
	if pc.Spec.AuthConfig != nil {
		meta.AuthConfig = providerconfigv1.AuthConfig{
			TokenURL:  strings.TrimSpace(pc.Spec.AuthConfig.TokenURL),
			TokenBody: strings.TrimSpace(pc.Spec.AuthConfig.TokenBody),
		}
	}
	return meta
}

func resolveTenantUID(pc *providerconfigv1.ProviderConfig) string {
	if pc.Spec.PrincipalInfo != nil && pc.Spec.PrincipalInfo.ID != "" {
		return pc.Spec.PrincipalInfo.ID
	}
	if uid := pc.Labels[TenantUIDLabelKey]; uid != "" {
		return uid
	}
	if pc.UID != "" {
		return string(pc.UID)
	}
	return pc.Name
}

func isStrictPrefixedNumber(s string, prefix byte) bool {
	if len(s) < 2 || s[0] != prefix {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSupervisorPCName(name string) bool { return isStrictPrefixedNumber(name, 's') }

// IsSupervisorProviderConfig returns true when pc carries access-level=supervisor
// and a strict ^s[0-9]+$ name.
func IsSupervisorProviderConfig(pc *providerconfigv1.ProviderConfig) bool {
	return pc != nil && pc.Labels[AccessLevelLabelKey] == AccessLevelSupervisor && isSupervisorPCName(pc.Name)
}

func validateProviderConfig(pc *providerconfigv1.ProviderConfig) error {
	if pc == nil || strings.TrimSpace(pc.Name) == "" || strings.TrimSpace(pc.Spec.ProjectID) == "" {
		return fmt.Errorf("ProviderConfig requires non-empty metadata.name and spec.projectID")
	}
	if !hasValidAuthConfig(pc.Spec.AuthConfig) {
		return fmt.Errorf("ProviderConfig %q has empty spec.authSpec; refusing host-token fallback", pc.Name)
	}
	accessLevel := pc.Labels[AccessLevelLabelKey]
	switch accessLevel {
	case AccessLevelSupervisor:
		if !isSupervisorPCName(pc.Name) || pc.Labels[TenantLabelKey] != "" {
			return fmt.Errorf("ProviderConfig %q has invalid supervisor name or conflicting %s label", pc.Name, TenantLabelKey)
		}
	// Accept missing access-level as tenant for compatibility with older 2-tier
	// ProviderConfigs that predate the label, while still rejecting ^s[0-9]+$.
	case AccessLevelTenant, "":
		if isSupervisorPCName(pc.Name) {
			return fmt.Errorf("ProviderConfig %q has supervisor name without %s=%q", pc.Name, AccessLevelLabelKey, AccessLevelSupervisor)
		}
	default:
		return fmt.Errorf("ProviderConfig %q has unrecognized %s=%q", pc.Name, AccessLevelLabelKey, accessLevel)
	}
	return nil
}

func decodeProviderConfig(obj any) (*providerconfigv1.ProviderConfig, error) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	if pc, ok := obj.(*providerconfigv1.ProviderConfig); ok {
		return pc, nil
	}
	return providerconfigcr.NewProviderConfig(obj)
}

// TenantController owns the isolated GCE client, CSI controller server, Node
// topology view, LRO semaphores, and metrics for one ProviderConfig.
type TenantController struct {
	Meta ProviderConfigMeta

	CloudProvider      gce.GCECompute
	ControllerServer   *driver.GCEControllerServer
	NodeTopologyGetter driver.NodeTopologyGetter
	createDeleteSem    *LROSemaphore
	attachDetachSem    *LROSemaphore
	metricFactory      *mtmetrics.MTMetricFactory
	gathererRegistered bool

	ctx         context.Context
	cancel      context.CancelFunc
	cancelOnce  sync.Once
	releaseOnce sync.Once
}

func (tc *TenantController) Context() context.Context {
	if tc == nil {
		return nil
	}
	return tc.ctx
}

func (tc *TenantController) AcquireCreateDelete() (func(), error) {
	if tc == nil || tc.createDeleteSem == nil {
		return nil, status.Error(codes.Internal, "tenant create/delete semaphore is nil")
	}
	return tc.createDeleteSem.Acquire()
}

func (tc *TenantController) AcquireAttachDetach() (func(), error) {
	if tc == nil || tc.attachDetachSem == nil {
		return nil, status.Error(codes.Internal, "tenant attach/detach semaphore is nil")
	}
	return tc.attachDetachSem.Acquire()
}

// cancelContext cancels tc's context idempotently without releasing shared metrics.
func (tc *TenantController) cancelContext() {
	tc.cancelOnce.Do(func() {
		if tc.cancel != nil {
			tc.cancel()
		}
	})
}

// releaseMetrics detaches semaphore gauges, cleans up MTMetricFactory state,
// and unregisters the tenant gatherer idempotently.
func (tc *TenantController) releaseMetrics(gathererRegistry mtmetrics.TenantGathererRegistry) {
	tc.releaseOnce.Do(func() {
		if tc.createDeleteSem != nil {
			tc.createDeleteSem.detachMetrics()
		}
		if tc.attachDetachSem != nil {
			tc.attachDetachSem.detachMetrics()
		}
		if tc.metricFactory != nil {
			tc.metricFactory.Cleanup()
		}
		if gathererRegistry != nil && tc.gathererRegistered {
			gathererRegistry.Unregister(tc.Meta.TenantUID)
		}
	})
}
