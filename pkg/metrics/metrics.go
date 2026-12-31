/*
Copyright 2020 The Kubernetes Authors.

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

package metrics

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"k8s.io/component-base/metrics"
	"k8s.io/klog/v2"
	"k8s.io/mount-utils"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/common"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/constants"
)

const (
	pdcsiDriverName                  = "pd.csi.storage.gke.io"
	DefaultDiskTypeForMetric         = "unknownDiskType"
	DefaultEnableConfidentialCompute = "unknownConfidentialMode"
	DefaultEnableStoragePools        = "unknownStoragePools"
	DefaultConversionResult          = "none"
)

var (
	// This metric is exposed only from the controller driver component when GKE_PDCSI_VERSION env variable is set.
	gkeComponentVersion = metrics.NewGaugeVec(&metrics.GaugeOpts{
		Name: "component_version",
		Help: "Metric to expose the version of the PDCSI GKE component.",
	}, []string{"component_version"})

	pdcsiOperationErrorsMetric = metrics.NewCounterVec(
		&metrics.CounterOpts{
			Subsystem:      "csidriver",
			Name:           "operation_errors",
			Help:           "CSI server side error metrics",
			StabilityLevel: metrics.ALPHA,
		},
		[]string{"driver_name", "method_name", "grpc_status_code", "disk_type", "enable_confidential_storage", "enable_storage_pools"})

	mountErrorMetric = metrics.NewCounterVec(&metrics.CounterOpts{
		Subsystem:      "node",
		Name:           "mount_errors",
		Help:           "Node server file system mounting errors",
		StabilityLevel: metrics.ALPHA,
	},
		[]string{"driver_name", "file_system_format", "error_type"},
	)

	unexpectedDevicePathChangesMetric = metrics.NewCounterVec(&metrics.CounterOpts{
		Subsystem:      "node",
		Name:           "unexpected_device_path_changes",
		Help:           "Unexpected device path changes",
		StabilityLevel: metrics.ALPHA,
	},
		[]string{"driver_name"},
	)
)

type MetricsManager struct {
	registry metrics.KubeRegistry
}

func NewMetricsManager() MetricsManager {
	mm := MetricsManager{
		registry: metrics.NewKubeRegistry(),
	}
	return mm
}

func (mm *MetricsManager) GetRegistry() metrics.KubeRegistry {
	return mm.registry
}

func (mm *MetricsManager) registerComponentVersionMetric() {
	mm.registry.MustRegister(gkeComponentVersion)
}

func (mm *MetricsManager) RegisterRuntimeMetrics() {
	mm.registry.RawMustRegister(
		prometheus.NewGoCollector(),
		prometheus.NewProcessCollector(prometheus.ProcessCollectorOpts{}),
	)
}

func (mm *MetricsManager) RegisterPDCSIMetric() {
	mm.registry.MustRegister(pdcsiOperationErrorsMetric)
}

func (mm *MetricsManager) RegisterMountMetric() {
	mm.registry.MustRegister(mountErrorMetric)
}

func (mm *MetricsManager) RegisterUnexpectedDevicePathChangesMetric() {
	mm.registry.MustRegister(unexpectedDevicePathChangesMetric)
}

func (mm *MetricsManager) recordComponentVersionMetric() error {
	v := getEnvVar(constants.EnvGKEPDCSIVersion)
	if v == "" {
		klog.V(2).Info("Skip emitting component version metric")
		return fmt.Errorf("Failed to register GKE component version metric, env variable %v not defined", constants.EnvGKEPDCSIVersion)
	}

	gkeComponentVersion.WithLabelValues(v).Set(1.0)
	klog.Infof("Recorded GKE component version : %v", v)
	return nil
}

func (mm *MetricsManager) RecordOperationErrorMetrics(
	fullMethodName string,
	operationErr error,
	diskType string,
	enableConfidentialStorage string,
	enableStoragePools string) {
	errCode := errorCodeLabelValue(operationErr)
	pdcsiOperationErrorsMetric.WithLabelValues(pdcsiDriverName, fullMethodName, errCode, diskType, enableConfidentialStorage, enableStoragePools).Inc()
	klog.Infof("Recorded PDCSI operation error code: %q", errCode)
}

func (mm *MetricsManager) RecordMountErrorMetric(fs_format string, err error) {
	errType := mountErrorType(err)
	mountErrorMetric.WithLabelValues(pdcsiDriverName, fs_format, errType).Inc()
	klog.Infof("Recorded mount error type: %q", errType)
}

func (mm *MetricsManager) RecordUnexpectedDevicePathChangesMetric() {
	unexpectedDevicePathChangesMetric.WithLabelValues(pdcsiDriverName).Inc()
	klog.Infof("Recorded unexpected device path change")
}

func (mm *MetricsManager) EmmitProcessStartTime() error {
	return metrics.RegisterProcessStartTime(mm.registry.Register)
}

func (mm *MetricsManager) EmitGKEComponentVersion() error {
	mm.registerComponentVersionMetric()
	if err := mm.recordComponentVersionMetric(); err != nil {
		return err
	}

	return nil
}

// Server represents any type that could serve HTTP requests for the metrics
// endpoint.
type Server interface {
	Handle(pattern string, handler http.Handler)
}

// RegisterToServer registers an HTTP handler for this metrics manager to the
// given server at the specified address/path.
func (mm *MetricsManager) registerToServer(s Server, metricsPath string) {
	s.Handle(metricsPath, metrics.HandlerFor(
		mm.GetRegistry(),
		metrics.HandlerOpts{
			ErrorHandling: metrics.ContinueOnError}))
}

// newHTTPHandler creates an HTTP mux for metrics and optionally registers pprof handlers.
func (mm *MetricsManager) newHTTPHandler(path string, enablePprof bool) *http.ServeMux {
	mux := http.NewServeMux()
	mm.registerToServer(mux, path)
	if enablePprof {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	return mux
}

// InitializeHttpHandler sets up a server and creates a handler for metrics and,
// when enablePprof is true, pprof endpoints under /debug/pprof/.
func (mm *MetricsManager) InitializeHttpHandler(address, path string, enablePprof bool) {
	mux := mm.newHTTPHandler(path, enablePprof)
	go func() {
		klog.Infof("Metric server listening at %q", address)
		if err := http.ListenAndServe(address, mux); err != nil {
			klog.Fatalf("Failed to start metric server at specified address (%q) and path (%q): %v", address, path, err.Error())
		}
	}()
}

func getEnvVar(envVarName string) string {
	v, ok := os.LookupEnv(envVarName)
	if !ok {
		klog.Warningf("%q env not set", envVarName)
		return ""
	}

	return v
}

func IsGKEComponentVersionAvailable() bool {
	if getEnvVar(constants.EnvGKEPDCSIVersion) == "" {
		return false
	}

	return true
}

// errorCodeLabelValue returns the label value for the given operation error.
// This was separated into a helper function for unit testing purposes.
func errorCodeLabelValue(operationErr error) string {
	err := codes.OK.String()
	if operationErr != nil {
		// If the operationErr is a TemporaryError, unwrap the temporary error before passing it to CodeForError.
		var tempErr *common.TemporaryError
		if errors.As(operationErr, &tempErr) {
			operationErr = tempErr.Unwrap()
		}
		err = common.CodeForError(operationErr).String()
	}
	return err
}

func mountErrorType(err error) string {
	if err == nil {
		return "OK"
	}

	mntErr := &mount.MountError{}
	if !errors.As(err, mntErr) {
		return "UnknownError"
	}

	return string(mntErr.Type)
}
