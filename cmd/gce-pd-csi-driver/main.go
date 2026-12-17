/*
Copyright 2018 The Kubernetes Authors.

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

// Package main is the GCE PD CSI Driver entrypoint.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"
	"k8s.io/utils/strings/slices"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/constants"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/convert"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/deviceutils"
	gce "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute"
	metadataservice "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/metadata"
	driver "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-pd-csi-driver"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/k8sclient"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/linkcache"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/metrics"
	mountmanager "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/mount-manager"

	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/controller/taint"
	taintwebhook "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/webhook/taint"
)

var (
	cloudConfigFilePath  = flag.String("cloud-config", "", "Path to GCE cloud provider config")
	failCloseOnAuthError = flag.Bool("fail-close-on-auth-error", false, "If set to true, the CSI driver will fail its controller service to start if it cannot fetch the initial authentication token during startup. Default is false (legacy behavior).")
	endpoint             = flag.String("endpoint", "unix:/tmp/csi.sock", "CSI endpoint")
	runControllerService = flag.Bool("run-controller-service", true, "If set to false then the CSI driver does not activate its controller service (default: true)")
	runNodeService       = flag.Bool("run-node-service", true, "If set to false then the CSI driver does not activate its node service (default: true)")
	httpEndpoint         = flag.String("http-endpoint", "", "The TCP network address where the prometheus metrics endpoint will listen (example: `127.0.0.1:8080`). The default is empty string, which means metrics endpoint is disabled. The endpoint contains internal system state (go runtime), which can help attackers better understand system internals, so should not be publicly exposed")
	metricsPath          = flag.String("metrics-path", "/metrics", "The HTTP path where prometheus metrics will be exposed. Default is `/metrics`.")
	grpcLogCharCap       = flag.Int("grpc-log-char-cap", 10000, "The maximum amount of characters logged for every grpc responses")
	enableOtelTracing    = flag.Bool("enable-otel-tracing", false, "If set, enable opentelemetry tracing for the driver. The tracing is disabled by default. Configure the exporter endpoint with OTEL_EXPORTER_OTLP_ENDPOINT and other env variables, see https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/#general-sdk-configuration.")

	errorBackoffInitialDurationMs = flag.Int("backoff-initial-duration-ms", 200, "The amount of ms for the initial duration of the backoff condition for controller publish/unpublish CSI operations. Default is 200.")
	errorBackoffMaxDurationMs     = flag.Int("backoff-max-duration-ms", 300000, "The amount of ms for the max duration of the backoff condition for controller publish/unpublish CSI operations. Default is 300000 (5m).")
	extraVolumeLabelsStr          = flag.String("extra-labels", "", "Extra labels to attach to each PD created. It is a comma separated list of key value pairs like '<key1>=<value1>,<key2>=<value2>'. See https://cloud.google.com/compute/docs/labeling-resources for details")

	attachDiskBackoffDuration = flag.Duration("attach-disk-backoff-duration", 5*time.Second, "Duration for attachDisk backoff")
	attachDiskBackoffFactor   = flag.Float64("attach-disk-backoff-factor", 0.0, "Factor for attachDisk backoff")
	attachDiskBackoffJitter   = flag.Float64("attach-disk-backoff-jitter", 0.0, "Jitter for attachDisk backoff")
	attachDiskBackoffSteps    = flag.Int("attach-disk-backoff-steps", 24, "Steps for attachDisk backoff")
	attachDiskBackoffCap      = flag.Duration("attach-disk-backoff-cap", 0, "Cap for attachDisk backoff")
	waitForOpBackoffDuration  = flag.Duration("wait-op-backoff-duration", 2*time.Minute, "Duration for wait for operation backoff")
	waitForOpBackoffFactor    = flag.Float64("wait-op-backoff-factor", 0.0, "Factor for wait for operation backoff")
	waitForOpBackoffJitter    = flag.Float64("wait-op-backoff-jitter", 0.0, "Jitter for wait for operation backoff")
	waitForOpBackoffSteps     = flag.Int("wait-op-backoff-steps", 3, "Steps for wait for operation backoff")
	waitForOpBackoffCap       = flag.Duration("wait-op-backoff-cap", 0, "Cap for wait for operation backoff")

	enableDeviceInUseCheck = flag.Bool("enable-device-in-use-check-on-node-unstage", true, "If set to true, block NodeUnstageVolume requests until the specified device is not in use")
	deviceInUseTimeout     = flag.Duration("device-in-use-timeout", 30*time.Second, "Max time to wait for a device to be unused when attempting to unstage. Exceeding the timeout will cause an unstage request to return success and ignore the device in use check.")

	maxProcs                = flag.Int("maxprocs", 1, "GOMAXPROCS override")
	maxConcurrentFormat     = flag.Int("max-concurrent-format", 1, "The maximum number of concurrent format exec calls")
	concurrentFormatTimeout = flag.Duration("concurrent-format-timeout", 1*time.Minute, "The maximum duration of a format operation before its concurrency token is released")

	maxConcurrentFormatAndMount = flag.Int("max-concurrent-format-and-mount", 1, "If set then format and mount operations are serialized on each node. This is stronger than max-concurrent-format as it includes fsck and other mount operations")
	formatAndMountTimeout       = flag.Duration("format-and-mount-timeout", 1*time.Minute, "The maximum duration of a format and mount operation before another such operation will be started. Used only if --serialize-format-and-mount")
	fallbackRequisiteZonesFlag  = flag.String("fallback-requisite-zones", "", "Comma separated list of requisite zones that will be used if there are not sufficient zones present in requisite topologies when provisioning a disk")
	enableStoragePoolsFlag      = flag.Bool("enable-storage-pools", false, "If set to true, the CSI Driver will allow volumes to be provisioned in Storage Pools")
	enableHdHAFlag              = flag.Bool("allow-hdha-provisioning", false, "If set to true, will allow the driver to provision Hyperdisk-balanced High Availability disks")
	enableDataCacheFlag         = flag.Bool("enable-data-cache", false, "If set to true, the CSI Driver will allow volumes to be provisioned with Data Cache configuration")
	enableNonK8sDataCacheIfSSDs = flag.Bool("enable-non-k8s-data-cache-if-ssds", false, "If set to true, enable data cache when not running on in k8s if the node has SSDs")
	enableMultitenancyFlag      = flag.Bool("enable-multitenancy", false, "If set to true, the CSI Driver will support running on multitenant GKE clusters")
	enablePdConversion          = flag.Bool("enable-pd-conversion", false, "If set to true, the CSI Driver will attempt to convert eligible PD disks to be compatible with attaching machine types during the attach operation")
	enableDiskTypeConversion    = flag.Bool("enable-disk-type-conversion", false, "If set to true, the CSI Driver will convert a disk to the type its VolumeAttributesClass asks for, such as from a Persistent Disk type to a Hyperdisk type")
	nodeName                    = flag.String("node-name", "", "The node this driver is running on")

	multiZoneVolumeHandleDiskTypesFlag = flag.String("multi-zone-volume-handle-disk-types", "", "Comma separated list of allowed disk types that can use the multi-zone volumeHandle. Used only if --multi-zone-volume-handle-enable")
	multiZoneVolumeHandleEnableFlag    = flag.Bool("multi-zone-volume-handle-enable", false, "If set to true, the multi-zone volumeHandle feature will be enabled")

	computeEnvironment        gce.Environment = gce.EnvironmentProduction
	computeEndpoint           *url.URL
	allowedComputeEnvironment = []gce.Environment{gce.EnvironmentStaging, gce.EnvironmentProduction}

	useInstanceAPIOnWaitForAttachDiskTypesFlag     = flag.String("use-instance-api-to-poll-attachment-disk-types", "", "Comma separated list of disk types that should use instances.get API when polling for disk attach during ControllerPublish")
	useInstanceAPIForListVolumesPublishedNodesFlag = flag.Bool("use-instance-api-to-list-volumes-published-nodes", false, "Enables using the instances.list API to determine published_node_ids in ListVolumes. When false (default), the disks.list API is used")
	instancesListFiltersFlag                       = flag.String("instances-list-filters", "", "Comma separated list of filters to use when calling the instances.list API. By default instances.list fetches all instances in a region")

	diskSupportsIopsChangeFlag       = flag.String("supports-dynamic-iops-provisioning", "", "Comma separated list of disk types that support dynamic IOPS provisioning")
	diskSupportsThroughputChangeFlag = flag.String("supports-dynamic-throughput-provisioning", "", "Comma separated list of disk types that support dynamic throughput provisioning")

	extraTagsStr = flag.String("extra-tags", "", "Extra tags to attach to each Compute Disk, Image, Snapshot created. It is a comma separated list of parent id, key and value like '<parent_id1>/<tag_key1>/<tag_value1>,...,<parent_idN>/<tag_keyN>/<tag_valueN>'. parent_id is the Organization or the Project ID or Project name where the tag key and the tag value resources exist. A maximum of 50 tags bindings is allowed for a resource. See https://cloud.google.com/resource-manager/docs/tags/tags-overview, https://cloud.google.com/resource-manager/docs/tags/tags-creating-and-managing for details")

	diskTopology = flag.Bool("disk-topology", false, "If set to true, the driver will add a disk-type.gke.io/[disk-type] topology label when the StorageClass has the use-allowed-disk-topology parameter set to true. That topology label is included in the Topologies returned in CreateVolumeResponse. This flag is disabled by default.")

	diskTypeLabelsTimeout = flag.Duration("disk-type-labels-timeout", 30*time.Second, "Max time NodeGetInfo waits for a node without disk type labels to get them, when dynamic volumes are enabled. Exceeding the timeout registers the node without them. 0 disables the wait. Must stay well below the kubelet's 2-minute timeout for NodeGetInfo.")
	dynamicVolumes        = flag.Bool("dynamic-volumes", false, "If set to true, the CSI driver will automatically select a compatible disk type based on the presence of the dynamic-volume parameter and disk types defined in the StorageClass. Disabled by default.")

	gceDiskStatus      = flag.Bool("gce-disk-status", false, "If set to true, the CSI driver will update the volume-publish-status-gke-io label on the GCE disk resource after successful attachment to indicate the attachment status. Disabled by default.")
	enableDiskCleanup  = flag.Bool("enable-disk-cleanup", false, "If set to true, the CSI driver will run a routine on startup to cleanup leaked GCE disks resources. Requires the cluster-ownership-id flag to be set. Disabled by default.")
	clusterOwnershipID = flag.String("cluster-ownership-id", "", "The identifier for the cluster to which the CSI driver belongs. When specified, the id is applied to the GCE disk resource as a label")

	diskCacheSyncPeriod = flag.Duration("disk-cache-sync-period", 10*time.Minute, "Period for the disk cache to check the /dev/disk/by-id/ directory and evaluate the symlinks")

	enableDiskSizeValidation = flag.Bool("enable-disk-size-validation", false, "If set to true, the driver will validate that the requested disk size is matches the physical disk size. This flag is disabled by default.")

	runTaintController = flag.Bool("run-taint-controller", false, "Enables the Taint Cleanup Controller (watches CSINodes and removes startup taints once CSINode resource is created)")
	runTaintWebhook    = flag.Bool("run-taint-webhook", false, "Enables the Mutating Admission Webhook (adds startup taints to Nodes to delay workloads until the CSINode resource is created)")
	webhookPort        = flag.Int("webhook-port", 9443, "The port for the admission webhook to listen on")
	taintMetricsAddr   = flag.String("taint-metrics-addr", ":8081", "The address the taint controller metrics endpoint binds to.")

	enableNodeReadinessCondition = flag.Bool("enable-node-readiness-condition", false, "If set to true, the node driver sets the --node-readiness-condition-type condition to True on its Node once csi-driver-registrar is healthy.")
	nodeReadinessConditionType   = flag.String("node-readiness-condition-type", "pd.csi.storage.gke.io/Ready", "The Node condition type set when --enable-node-readiness-condition is true.")
	registrarHealthzEndpoint     = flag.String("registrar-healthz-endpoint", "127.0.0.1:9931", "The host:port of the csi-driver-registrar healthz endpoint polled by the node readiness reporter.")

	version string
)

func init() {
	// klog verbosity guide for this package
	// Use V(2) for one time config information
	// Use V(4) for general debug information logging
	// Use V(5) for GCE Cloud Provider Call informational logging
	// Use V(6) for extra repeated/polling information
	stringEnumFlag(&computeEnvironment, "compute-environment", allowedComputeEnvironment, "Operating compute environment")
	urlFlag(&computeEndpoint, "compute-endpoint", "Compute endpoint")
	klog.InitFlags(flag.CommandLine)
	flag.Set("logtostderr", "true")

	// Opt into the new klog behavior where -stderrthreshold is honored even
	// when -logtostderr=true (see kubernetes/klog#212, kubernetes/klog#432).
	flag.Set("legacy_stderr_threshold_behavior", "false") //nolint:errcheck
	flag.Set("stderrthreshold", "INFO")                   //nolint:errcheck
}

func main() {
	flag.Parse()
	rand.Seed(time.Now().UnixNano())
	klog.Infof("Operating compute environment set to: %s and computeEndpoint is set to: %v", computeEnvironment, computeEndpoint)
	handle()
	os.Exit(0)
}

func handle() {
	var err error

	runtime.GOMAXPROCS(*maxProcs)
	klog.Infof("Sys info: NumCPU: %v MAXPROC: %v", runtime.NumCPU(), runtime.GOMAXPROCS(0))

	if version == "" {
		klog.Fatalf("version must be set at compile time")
	}
	klog.V(4).Infof("Driver vendor version %v", version)

	// Start tracing as soon as possible
	if *enableOtelTracing {
		exporter, err := driver.InitOtelTracing()
		if err != nil {
			klog.Fatalf("Failed to initialize otel tracing: %v", err.Error())
		}
		// Exporter will flush traces on shutdown
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := exporter.Shutdown(ctx); err != nil {
				klog.Errorf("Could not shutdown otel exporter: %v", err.Error())
			}
		}()
	}

	// Run taint services if enabled
	if *runTaintController || *runTaintWebhook {
		// This blocks forever until the pod is killed.
		if err := runTaintManager(*runTaintController, *runTaintWebhook); err != nil {
			klog.Fatalf("Failed to run taint manager: %v", err)
		}
		// When manager stops, we return to main() and exit.
		return
	}

	var metricsManager *metrics.MetricsManager = nil
	runServiceWithMetrics := *runControllerService || *runNodeService
	if runServiceWithMetrics && *httpEndpoint != "" {
		mm := metrics.NewMetricsManager()
		mm.RegisterRuntimeMetrics()
		mm.InitializeHttpHandler(*httpEndpoint, *metricsPath)

		switch {
		case *runControllerService:
			mm.RegisterPDCSIMetric()
			if metrics.IsGKEComponentVersionAvailable() {
				mm.EmitGKEComponentVersion()
			}
		case *runNodeService:
			if err := mm.EmmitProcessStartTime(); err != nil {
				klog.Errorf("Failed to emit process start time: %v", err.Error())
			}
			mm.RegisterMountMetric()
			mm.RegisterUnexpectedDevicePathChangesMetric()
		}
		metricsManager = &mm
	}

	if len(*extraVolumeLabelsStr) > 0 && !*runControllerService {
		klog.Fatalf("Extra volume labels provided but not running controller")
	}
	extraVolumeLabels, err := convert.ConvertLabelsStringToMap(*extraVolumeLabelsStr)
	if err != nil {
		klog.Fatalf("Bad extra volume labels: %v", err.Error())
	}

	if len(*extraTagsStr) > 0 && !*runControllerService {
		klog.Fatalf("Extra tags provided but not running controller")
	}
	extraTags, err := convert.ConvertTagsStringToMap(*extraTagsStr)
	if err != nil {
		klog.Fatalf("Bad extra tags: %v", err.Error())
	}

	if convert.CheckLabelValue(*clusterOwnershipID) != nil {
		klog.Fatalf("Bad cluster ownership ID: %v", *clusterOwnershipID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize driver
	gceDriver := driver.GetGCEDriver()

	// Initialize identity server
	identityServer := driver.NewIdentityServer(gceDriver)

	// Initialize requisite zones
	fallbackRequisiteZones := parseCSVFlag(*fallbackRequisiteZonesFlag)

	// Initialize multi-zone disk types
	multiZoneVolumeHandleDiskTypes := parseCSVFlag(*multiZoneVolumeHandleDiskTypesFlag)
	multiZoneVolumeHandleConfig := driver.MultiZoneVolumeHandleConfig{
		Enable:    *multiZoneVolumeHandleEnableFlag,
		DiskTypes: multiZoneVolumeHandleDiskTypes,
	}

	// Initialize waitForAttach config
	useInstanceAPIOnWaitForAttachDiskTypes := parseCSVFlag(*useInstanceAPIOnWaitForAttachDiskTypesFlag)
	waitForAttachConfig := gce.WaitForAttachConfig{
		UseInstancesAPIForDiskTypes: useInstanceAPIOnWaitForAttachDiskTypes,
	}

	// Initialize listVolumes config
	instancesListFilters := parseCSVFlag(*instancesListFiltersFlag)
	listInstancesConfig := gce.ListInstancesConfig{
		Filters: instancesListFilters,
	}
	listVolumesConfig := driver.ListVolumesConfig{
		UseInstancesAPIForPublishedNodes: *useInstanceAPIForListVolumesPublishedNodesFlag,
	}

	// Initialize provisionableDisks config
	supportsIopsChange := parseCSVFlag(*diskSupportsIopsChangeFlag)
	supportsThroughputChange := parseCSVFlag(*diskSupportsThroughputChangeFlag)
	provisionableDisksConfig := driver.ProvisionableDisksConfig{
		SupportsIopsChange:       supportsIopsChange,
		SupportsThroughputChange: supportsThroughputChange,
	}

	// Initialize requirements for the controller service
	var controllerServer *driver.GCEControllerServer
	if *runControllerService {
		cloudProvider, err := gce.CreateCloudProvider(ctx, version, *cloudConfigFilePath, computeEndpoint, computeEnvironment, waitForAttachConfig, listInstancesConfig, *enableMultitenancyFlag, *failCloseOnAuthError)
		if err != nil {
			klog.Fatalf("Failed to get cloud provider: %v", err.Error())
		}

		if *enableMultitenancyFlag {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go cloudProvider.TenantInformer.Run(ctx.Done())
		}

		initialBackoffDuration := time.Duration(*errorBackoffInitialDurationMs) * time.Millisecond
		maxBackoffDuration := time.Duration(*errorBackoffMaxDurationMs) * time.Millisecond
		// TODO(2042): Move more of the constructor args into this struct
		args := &driver.GCEControllerServerArgs{
			EnableDiskTopology:       *diskTopology,
			EnableDiskSizeValidation: *enableDiskSizeValidation,
			EnableDynamicVolumes:     *dynamicVolumes,
			EnableGCEDiskStatus:      *gceDiskStatus,
			EnablePdConversion:       *enablePdConversion,
			EnableDiskTypeConversion: *enableDiskTypeConversion,
			ClusterOwnershipID:       *clusterOwnershipID,
		}

		controllerServer = driver.NewControllerServer(gceDriver, cloudProvider, initialBackoffDuration, maxBackoffDuration, fallbackRequisiteZones, *enableStoragePoolsFlag, *enableDataCacheFlag, multiZoneVolumeHandleConfig, listVolumesConfig, provisionableDisksConfig, *enableHdHAFlag, args)
		if *gceDiskStatus {
			// Block startup if configured incorrectly, but fail-open on the cleanup routine.
			if *clusterOwnershipID == "" {
				klog.Fatalf("Cannot enable cleanup routine without cluster ownership ID specified")
			}
			if err := controllerServer.VerifyClusterDisks(ctx, *enableDiskCleanup); err != nil {
				klog.Errorf("Failed to verify cluster disks: %v", err)
			}
		}
	} else if *cloudConfigFilePath != "" {
		klog.Warningf("controller service is disabled but cloud config given - it has no effect")
	}

	// Initialize requirements for the node service
	var nodeServer *driver.GCENodeServer
	if *runNodeService {
		mounter, err := mountmanager.NewSafeMounter(*maxConcurrentFormat, *concurrentFormatTimeout)
		if err != nil {
			klog.Fatalf("Failed to get safe mounter: %v", err.Error())
		}

		deviceUtils := deviceutils.NewDeviceUtils()
		statter := mountmanager.NewStatter(mounter)
		meta, err := metadataservice.NewMetadataService(ctx)
		if err != nil {
			klog.Fatalf("Failed to set up metadata service: %v", err.Error())
		}
		isDataCacheEnabledNodePool, err := driver.IsDataCacheEnabledNodePool(ctx, *nodeName, *enableDataCacheFlag)
		if *enableNonK8sDataCacheIfSSDs && (*nodeName == "" || errors.Is(err, k8sclient.NoKubernetesError)) {
			klog.Warningf("Datacache enabled for non-k8s, will get datacache node pool information from metadata server")
			if getLocalSsdFromMetadata(ctx, meta) > 0 {
				klog.Infof("Have ssds reported in metadata, treating like datacache node pool")
				isDataCacheEnabledNodePool = true
			} else {
				klog.Infof("No ssds reported, treating like not a datacache node pool")
			}
		} else if err != nil {
			klog.Fatalf("Failed to get node info from API server: %v", err.Error())
		}

		deviceCache, err := linkcache.NewDeviceCacheForNode(ctx, *diskCacheSyncPeriod, *nodeName, constants.DriverName, deviceUtils, metricsManager)
		if err != nil {
			klog.Warningf("Failed to create device cache: %v", err.Error())
		} else {
			go deviceCache.Run(ctx)
		}

		// TODO(2042): Move more of the constructor args into this struct
		nsArgs := &driver.NodeServerArgs{
			EnableDeviceInUseCheck:   *enableDeviceInUseCheck,
			DeviceInUseTimeout:       *deviceInUseTimeout,
			EnableDataCache:          *enableDataCacheFlag,
			DataCacheEnabledNodePool: isDataCacheEnabledNodePool,
			SysfsPath:                "/sys",
			MetricsManager:           metricsManager,
			DeviceCache:              deviceCache,
			EnableDynamicVolumes:     *dynamicVolumes,
			DiskTypeLabelsTimeout:    *diskTypeLabelsTimeout,
			NodeName:                 *nodeName,
		}
		nodeServer = driver.NewNodeServer(gceDriver, mounter, deviceUtils, meta, statter, nsArgs)

		if *maxConcurrentFormatAndMount > 0 {
			nodeServer = nodeServer.WithSerializedFormatAndMount(*formatAndMountTimeout, *maxConcurrentFormatAndMount)
		}
		klog.Infof("Data Cache driver enabled: %t. Node enabled: %t", *enableDataCacheFlag, nsArgs.DataCacheEnabledNodePool)
		if *enableDataCacheFlag {
			if nsArgs.DataCacheEnabledNodePool {
				if err := setupDataCache(ctx, meta, *nodeName, nodeServer.MetadataService.GetName()); err != nil {
					klog.Errorf("Data Cache setup failed: %v", err)
				}
				// Note there are subtle differences between --node-name and the metadata service instance name, see #2279
				// for an example. The data cache subsystem uses the metadata service consistently with the instance name.
				// See for example NodeStageVolume and its use of setupCaching and nodeId from the metadata service.
				go driver.StartWatcher(ctx, nodeServer.MetadataService.GetName())
			}
		}

		if *enableNodeReadinessCondition {
			kubeClient, err := k8sclient.GetClient()
			if err != nil {
				klog.Fatalf("Failed to create k8s client for node readiness reporter: %v", err.Error())
			}
			reporter, err := driver.NewNodeReadinessReporter(*nodeName, *nodeReadinessConditionType, *registrarHealthzEndpoint, kubeClient)
			if err != nil {
				klog.Fatalf("Failed to create node readiness reporter: %v", err.Error())
			}
			go reporter.Run(ctx)
		}

	}

	err = gceDriver.SetupGCEDriver(constants.DriverName, version, extraVolumeLabels, extraTags, identityServer, controllerServer, nodeServer)
	if err != nil {
		klog.Fatalf("Failed to initialize GCE CSI Driver: %v", err.Error())
	}

	gce.AttachDiskBackoff.Duration = *attachDiskBackoffDuration
	gce.AttachDiskBackoff.Factor = *attachDiskBackoffFactor
	gce.AttachDiskBackoff.Jitter = *attachDiskBackoffJitter
	gce.AttachDiskBackoff.Steps = *attachDiskBackoffSteps
	gce.AttachDiskBackoff.Cap = *attachDiskBackoffCap

	gce.WaitForOpBackoff.Duration = *waitForOpBackoffDuration
	gce.WaitForOpBackoff.Factor = *waitForOpBackoffFactor
	gce.WaitForOpBackoff.Jitter = *waitForOpBackoffJitter
	gce.WaitForOpBackoff.Steps = *waitForOpBackoffSteps
	gce.WaitForOpBackoff.Cap = *waitForOpBackoffCap

	gceDriver.Run(*endpoint, *grpcLogCharCap, *enableOtelTracing, metricsManager)
}

func notEmpty(v string) bool {
	return v != ""
}

func parseCSVFlag(list string) []string {
	return slices.Filter(nil, strings.Split(list, ","), notEmpty)
}

type enumConverter[T any] interface {
	convert(v string) (T, error)
	eq(a, b T) bool
}

type stringConverter[T ~string] struct{}

func (s stringConverter[T]) convert(v string) (T, error) {
	return T(v), nil
}

func (s stringConverter[T]) eq(a, b T) bool {
	return a == b
}

func stringEnumFlag[T ~string](target *T, name string, allowed []T, usage string) {
	enumFlag(target, name, stringConverter[T]{}, allowed, usage)
}

func enumFlag[T any](target *T, name string, converter enumConverter[T], allowed []T, usage string) {
	flag.Func(name, usage, func(flagValue string) error {
		tValue, err := converter.convert(flagValue)
		if err != nil {
			return err
		}
		for _, allowedValue := range allowed {
			if converter.eq(allowedValue, tValue) {
				*target = tValue
				return nil
			}
		}
		errMsg := fmt.Sprintf(`must be one of %v`, allowedComputeEnvironment)
		return errors.New(errMsg)
	})
}

func urlFlag(target **url.URL, name string, usage string) {
	flag.Func(name, usage, func(flagValue string) error {
		if flagValue == "" {
			return nil
		}
		computeURL, err := url.ParseRequestURI(flagValue)
		if err == nil {
			*target = computeURL
			return nil
		}
		klog.Errorf("Error parsing endpoint compute endpoint %v", err)
		return err
	})
}

func fetchLssdsForRaiding(lssdCount int) ([]string, error) {
	allLssds, err := driver.FetchAllLssds()
	if err != nil {
		return nil, fmt.Errorf("Error listing all LSSDs %v", err)
	}

	raidedLssds, err := driver.FetchRaidedLssds()
	if err != nil {
		return nil, fmt.Errorf("Error listing RAIDed LSSDs %v", err)
	}

	LSSDsWithEmptyMountPoint, err := driver.FetchLSSDsWihtEmptyMountPoint()
	if err != nil {
		return nil, fmt.Errorf("Error listing LSSDs with empty mountpoint: %v", err)
	}

	// We need to ensure the disks to be used for Data Cache are both unRAIDed & not containing mountpoints for ephemeral storage already
	availableLssds := slices.Filter(nil, allLssds, func(e string) bool {
		return slices.Contains(LSSDsWithEmptyMountPoint, e) && !slices.Contains(raidedLssds, e)
	})

	if len(availableLssds) == 0 {
		return nil, fmt.Errorf("No LSSDs available to set up caching")
	}

	if len(availableLssds) < lssdCount {
		return nil, fmt.Errorf("Not enough LSSDs available to set up caching. Available LSSDs: %v, wanted LSSDs: %v", len(availableLssds), lssdCount)
	}

	return availableLssds[:lssdCount], nil
}

func getLocalSsdFromMetadata(ctx context.Context, meta metadataservice.MetadataService) int {
	ssdStr, err := meta.GetValue(ctx, constants.DatacacheLocalSsdMetadataLabel)
	if err != nil {
		klog.Warningf("Could not fetch %s, assuming no local ssd: %v", constants.DatacacheLocalSsdMetadataLabel, err)
		return 0
	}
	ssdCount, err := strconv.Atoi(ssdStr)
	if err != nil {
		klog.Warningf("Could not parse %s value, assuming no local ssd; value: %s; err: %v", constants.DatacacheLocalSsdMetadataLabel, ssdStr, err)
		return 0
	}
	return ssdCount
}

func setupDataCache(ctx context.Context, meta metadataservice.MetadataService, nodeName string, nodeId string) error {
	klog.V(4).Infof("Setting up data cache on %s", nodeName)
	isAlreadyRaided, err := driver.IsRaided()
	if err != nil {
		klog.V(4).Infof("Errored while scanning for available LocalSSDs err:%v; continuing Raiding", err)
	} else if isAlreadyRaided {
		klog.V(4).Infof("Local SSDs are already RAIDed. Skipping Data Cache setup.")
		return nil
	}

	var lssdCount int
	if nodeName != "" {
		lssdCount, err = driver.GetDataCacheCountFromNodeLabel(ctx, nodeName)
	}
	if nodeName == "" || errors.Is(err, k8sclient.NoKubernetesError) {
		klog.V(4).Infof("No kubernetes, will get local ssd count from card list (error: %v)", err)
		lssdCount = getLocalSsdFromMetadata(ctx, meta)
	} else if err != nil {
		return err
	}
	if lssdCount == 0 {
		klog.V(4).Infof("No ssds found on node %v, skipping data cache setup", nodeName)
		return nil
	}

	lssdNames, err := fetchLssdsForRaiding(lssdCount)
	if err != nil {
		klog.Fatalf("Failed to get sufficient SSDs for Data Cache's caching setup: %v", err)
	}
	klog.V(4).Infof("Raiding local ssds to setup Data Cache: %v", lssdNames)
	if err := driver.RaidLocalSsds(lssdNames); err != nil {
		return fmt.Errorf("Failed to Raid local SSDs, unable to setup Data Cache, got error %v", err)
	}

	// Initializing data cache node (VG checks w/ raided lssd)
	if err := driver.InitializeDataCacheNode(nodeId); err != nil {
		return err
	}

	klog.V(4).Infof("LSSD caching is setup for the Data Cache enabled node %s", nodeName)
	return nil
}

func runTaintManager(enableController, enableWebhook bool) error {
	klog.Info("Initializing Taint Feature Manager...")

	kubeConfig, err := config.GetConfig()
	if err != nil {
		return fmt.Errorf("failed to get kubeconfig: %v", err)
	}

	// Setup Manager
	mgr, err := manager.New(kubeConfig, manager.Options{
		WebhookServer: webhook.NewServer(webhook.Options{
			Port: *webhookPort,
		}),

		Metrics: metricsserver.Options{
			BindAddress: *taintMetricsAddr,
		},

		HealthProbeBindAddress: "0",
		LeaderElection:         enableController,
		LeaderElectionID:       "pd-csi-taint-controller-leader",
	})
	if err != nil {
		return fmt.Errorf("unable to start manager: %v", err)
	}

	if enableWebhook {
		klog.Infof("Registering Mutating Webhook on port %d...", *webhookPort)
		hookServer := mgr.GetWebhookServer()
		decoder := admission.NewDecoder(mgr.GetScheme())

		taintHandler := &taintwebhook.NodeTainter{}
		if err := taintHandler.InjectDecoder(&decoder); err != nil {
			return fmt.Errorf("failed to inject decoder: %v", err)
		}

		hookServer.Register("/mutate-v1-node", &webhook.Admission{
			Handler: taintHandler,
		})
	}

	if enableController {
		klog.Info("Registering Taint Cleanup Controller...")
		if err := taint.Add(mgr); err != nil {
			return fmt.Errorf("unable to add taint controller: %v", err)
		}
	}

	klog.Info("Starting Taint Manager...")
	// This blocks until the pod is killed
	return mgr.Start(signals.SetupSignalHandler())
}
