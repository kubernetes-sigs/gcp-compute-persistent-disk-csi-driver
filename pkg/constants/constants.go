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

package constants

import (
	corev1 "k8s.io/api/core/v1"
)

const (
	DriverName = "pd.csi.storage.gke.io"

	// EnvGKEPDCSIVersion specifies the GKE component version when running on GKE
	// (distinct from the upstream driver version in main.version).
	EnvGKEPDCSIVersion = "GKE_PDCSI_VERSION"

	// Keys for Topology. This key will be shared amongst drivers from GCP
	TopologyKeyZone = "topology.gke.io/zone"

	// DiskTypeKeyPrefix is the prefix for the disk type label key used as part
	// of the Disk Topology feature.
	DiskTypeKeyPrefix = "disk-type.gke.io"

	// VolumeAttributes for Partition
	VolumeAttributePartition = "partition"

	UnspecifiedValue = "UNSPECIFIED"

	// VolumeOperationAlreadyExistsFmt is the error message format for when a volume operation already exists
	VolumeOperationAlreadyExistsFmt = "An operation with the given Volume ID %s already exists"

	// Keyword indicating a 'multi-zone' volumeHandle. Replaces "zones" in the volumeHandle:
	// eg: projects/{project}/zones/multi-zone/disks/{name} vs.
	// projects/{project}/zones/{zone}/disks/{name}
	MultiZoneValue = "multi-zone"

	// Label that is set on a disk when it is used by a 'multi-zone' VolumeHandle
	MultiZoneLabel = "goog-gke-multi-zone"

	// GCE Access Modes that are valid for hyperdisks only.
	GCEReadOnlyManyAccessMode  = "READ_ONLY_MANY"
	GCEReadWriteManyAccessMode = "READ_WRITE_MANY"
	GCEReadWriteOnceAccessMode = "READ_WRITE_SINGLE"

	// Data cache mode
	DataCacheModeWriteBack    = "writeback"
	DataCacheModeWriteThrough = "writethrough"

	ContextDataCacheSize = "data-cache-size"
	ContextDataCacheMode = "data-cache-mode"
	ContextDiskSizeGB    = "disk-size"

	// Keys in the publish context
	ContexLocalSsdCacheSize = "local-ssd-cache-size"

	// Node label for Data Cache (only applicable to GKE nodes)
	NodeLabelPrefix         = "cloud.google.com/%s"
	DataCacheLssdCountLabel = "gke-data-cache-disk"
	// Node label for attach limit override
	NodeRestrictionLabelPrefix = "node-restriction.kubernetes.io/%s"
	AttachLimitOverrideLabel   = "gke-volume-attach-limit-override"

	// Instance label for data cache (only used for non-GKE nodes, eg e2e tests)
	DatacacheLocalSsdMetadataLabel = "datacache-local-ssd-count"

	// StartupTaintKey is the key that blocks scheduling until the driver is ready.
	StartupTaintKey    = "pd.csi.storage.gke.io/not-ready"
	StartupTaintValue  = "true"
	StartupTaintEffect = corev1.TaintEffectNoSchedule

	// VolumePublishStatus is the key in volume publish context to indicate the status of the volume.
	VolumePublishStatus = "volume-publish-status-gke-io"
	ProvisioningStatus  = "provisioning"
	ProvisionedStatus   = "provisioned"
	AttachedStatus      = "attaching"

	// ClusterIDLabel is the key in disk labels to indicate the cluster identifier of the disk.
	ClusterIDLabel = "cluster-id-gke-io"

	// Annotations for Disk Type Conversion
	DiskTypeConversionOperationKey = "pdcsi.gke.io/disk-type-conversion-operation"
	// Persist request identity so an accepted conversion is not
	// submitted as a new operation after a retry or restart.
	// DiskTypeConversionRequestIDKey holds the stable GCE request ID used while
	// a conversion request is pending and its operation URL is not yet recorded.
	DiskTypeConversionRequestIDKey         = "pdcsi.gke.io/disk-type-conversion-request-id"
	DiskTypeConversionRequestIopsKey       = "pdcsi.gke.io/disk-type-conversion-request-iops"
	DiskTypeConversionRequestThroughputKey = "pdcsi.gke.io/disk-type-conversion-request-throughput"
	DiskTypeConvertedFromKey               = "pdcsi.gke.io/disk-type-converted-from"
	DiskTypeConvertedToKey                 = "pdcsi.gke.io/disk-type-converted-to"
	DiskTypeConversionTargetKey            = "pdcsi.gke.io/disk-type-conversion-target"
	// DiskTypeConversionSourceKey holds the type a disk had when its conversion
	// was requested. It is moved to DiskTypeConvertedFromKey when the
	// conversion completes, and dropped if the conversion never happens, so
	// that DiskTypeConvertedFromKey only ever describes a finished conversion.
	DiskTypeConversionSourceKey = "pdcsi.gke.io/disk-type-conversion-source"
	// Keep post-conversion reconciliation identifiable until its
	// latest VAC work succeeds, so the volume stays blocked in the meantime.
	// DiskTypeConversionReconciliationIDKey identifies the completed GCE
	// operation whose post-conversion reconciliation is still in progress.
	DiskTypeConversionReconciliationIDKey = "pdcsi.gke.io/disk-type-conversion-reconciliation-id"
	// DiskTypeConversionLastErrorKey holds the error reported by a conversion
	// that ran and failed but will be retried, so that the failure can be
	// passed through to the claim on the next attempt rather than being visible
	// only as an event.
	DiskTypeConversionLastErrorKey = "pdcsi.gke.io/disk-type-conversion-last-error"
	// DiskTypeConversionInfeasibleKey holds why the conversion a
	// VolumeAttributesClass asks for cannot be done, so that a ModifyVolume
	// retry can report it as InvalidArgument without asking GCE again.
	DiskTypeConversionInfeasibleKey = "pdcsi.gke.io/disk-type-conversion-infeasible"
	// DiskTypeConversionInfeasibleIntentKey scopes an infeasible reason to the
	// request that produced it: the target type and the requested IOPS and
	// throughput. A request that differs in any of them is tried again.
	DiskTypeConversionInfeasibleIntentKey = "pdcsi.gke.io/disk-type-conversion-infeasible-intent"

	// Conversion States
	ConversionStatePending = "Pending"
	// ConversionStateReconciling means the GCE operation completed but the
	// latest VolumeAttributesClass has not yet been fully applied.
	ConversionStateReconciling = "Reconciling"

	// Reasons and actions for the events emitted while converting a disk type.
	DiskTypeConversionStartReason    = "DiskTypeConversionStart"
	DiskTypeConversionCompleteReason = "DiskTypeConversionComplete"
	DiskTypeConversionRetryReason    = "DiskTypeConversionRetry"
	DiskTypeConversionCancelReason   = "DiskTypeConversionCancelled"
	DiskTypeConversionQueuedReason   = "DiskTypeConversionQueued"
	DiskTypeConversionFailedReason   = "DiskTypeConversionFailed"
	DiskTypeConversionAction         = "ConvertDiskType"
)

// doc https://cloud.google.com/compute/docs/general-purpose-machines
// MachineHyperdiskLimit represents the mapping between max vCPUs and hyperdisk (balanced) attach limit
type MachineHyperdiskLimit struct {
	Max   int64
	Value int64
}

// C4 Machine Types - Hyperdisk Balanced Limits
var C4MachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 2, Value: 7},
	{Max: 4, Value: 15},
	{Max: 24, Value: 31},
	{Max: 48, Value: 63},
	{Max: 96, Value: 127},
}

// C4D Machine Types - Hyperdisk Balanced Limits
var C4DMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 2, Value: 3},
	{Max: 4, Value: 7},
	{Max: 8, Value: 15},
	{Max: 96, Value: 31},
	{Max: 192, Value: 63},
	{Max: 384, Value: 127},
}

// N4 Machine Types - Hyperdisk Balanced Limits
var N4MachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 8, Value: 15},
	{Max: 80, Value: 31},
}

// N4D Machine Types - Hyperdisk Balanced Limits
var N4DMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 8, Value: 15},
	{Max: 96, Value: 31},
}

// C4A Machine Types - Hyperdisk Balanced Limits
var C4AMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 2, Value: 7},
	{Max: 8, Value: 15},
	{Max: 48, Value: 31},
	{Max: 72, Value: 63},
}

// N4A Machine Types - Hyperdisk Balanced Limits
var N4AMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 8, Value: 15},
	{Max: 64, Value: 31},
}

// A4X Machine Types - Hyperdisk Balanced Limits. The max here is actually the GPU count (not CPU, like the others).
var A4XMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 1, Value: 63},
	{Max: 2, Value: 127},
}

// C4N Machine Types - Hyperdisk Balanced Limits
var C4NMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 3, Value: 7},
	{Max: 7, Value: 15},
	{Max: 31, Value: 31},
	{Max: 63, Value: 63},
	{Max: 192, Value: 127},
}

// E4 Machine Types - Hyperdisk Balanced Limits
var E4MachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 1, Value: 3},
	{Max: 7, Value: 7},
	{Max: 31, Value: 15},
	{Max: 32, Value: 31},
}

// Z4D Machine Types - Hyperdisk Balanced Limits
var Z4DMachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 15, Value: 15},
	{Max: 63, Value: 31},
	{Max: 383, Value: 63},
	{Max: 384, Value: 127},
}

// M4 and M4N Machine Types - Hyperdisk Balanced Limits
// doc https://docs.cloud.google.com/compute/docs/memory-optimized-machines
var M4MachineHyperdiskAttachLimitMap = []MachineHyperdiskLimit{
	{Max: 15, Value: 7},
	{Max: 27, Value: 15},
	{Max: 111, Value: 31},
	{Max: 223, Value: 63},
	{Max: 224, Value: 127},
}
