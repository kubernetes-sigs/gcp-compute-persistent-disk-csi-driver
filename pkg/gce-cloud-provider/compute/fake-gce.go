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

package gcecloudprovider

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	csi "github.com/container-storage-interface/spec/lib/go/csi"
	computebeta "google.golang.org/api/compute/v0.beta"
	computev1 "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/common"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/parameters"

	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	DiskSizeGb                = 10
	Timestamp                 = "2018-09-05T15:17:08.270-07:00"
	BasePath                  = "https://www.googleapis.com/compute/v1/"
	snapshotURITemplateGlobal = "projects/%s/global/snapshots/%s" //{gce.projectID}/global/snapshots/{snapshot.Name}"
	imageURITemplateGlobal    = "projects/%s/global/images/%s"    //{gce.projectID}/global/images/{image.Name}"
)

var (
	// Snaphsot and Image Regex must comply with RFC1035
	rfc1035Regex = regexp.MustCompile("^[a-z]([-a-z0-9]*[a-z0-9])?$")
)

func isRFC1035(value string) bool {
	return rfc1035Regex.MatchString(strings.ToLower(value))
}

type FakeCloudProvider struct {
	project string
	zone    string

	disks                           map[string]*CloudDisk
	pageTokens                      map[string]sets.String
	conversionOperationsByRequestID map[string]string
	instances                       map[string]*computev1.Instance
	snapshots                       map[string]*computev1.Snapshot
	images                          map[string]*computev1.Image

	// PD-on-Gen4 conversion testing fields
	ConversionTestParams ConversionTestParams

	// Controls for IsConvertOperationDone. PollNotDoneTimes is how many checks
	// report the conversion as still running before it finishes, so a test can
	// exercise a conversion that takes more than one check.
	PollNotDoneTimes  int
	PollErr           error
	PollOperationErr  error
	pollCallCount     int
	pollOperationName string
	pollLock          sync.Mutex

	// marker to set disk status during InsertDisk operation.
	mockDiskStatus string

	SetDiskLabelsAsyncCalls int
}

type ConversionTestParams struct {
	InitialAttachFails   bool
	FastConversionFails  bool
	SlowConversionFails  bool
	SecondAttachFails    bool
	SlowConversionCalled bool
	FastConversionCalled bool
	AttachCallCount      int

	// Disk type conversion (ConvertDiskType).
	TypeConversionCalled     bool
	TypeConversionCallCount  int
	TypeConversionErr        error
	TypeConversionTargetType string
	TypeConversionIops       *int64
	TypeConversionThroughput *int64
	TypeConversionRequestIDs []string
}

var _ GCECompute = &FakeCloudProvider{}

func CreateFakeCloudProvider(project, zone string, cloudDisks []*CloudDisk) (*FakeCloudProvider, error) {
	fcp := &FakeCloudProvider{
		project:                         project,
		zone:                            zone,
		disks:                           map[string]*CloudDisk{},
		instances:                       map[string]*computev1.Instance{},
		snapshots:                       map[string]*computev1.Snapshot{},
		images:                          map[string]*computev1.Image{},
		pageTokens:                      map[string]sets.String{},
		conversionOperationsByRequestID: map[string]string{},
		// A newly created disk is marked READY by default.
		mockDiskStatus: "READY",
	}
	for _, d := range cloudDisks {
		if d.LocationType() == meta.Regional {
			fcp.disks[meta.RegionalKey(d.GetName(), d.GetRegion()).String()] = d
			continue
		}
		diskZone := d.GetZone()
		if diskZone == "" {
			diskZone = zone
		}
		fcp.disks[meta.ZonalKey(d.GetName(), diskZone).String()] = d
	}
	return fcp, nil
}

func (cloud *FakeCloudProvider) GetDefaultProject() string {
	return cloud.project
}

func (cloud *FakeCloudProvider) GetDefaultZone() string {
	return cloud.zone
}

func (cloud *FakeCloudProvider) RepairUnderspecifiedVolumeKey(ctx context.Context, project string, volumeKey *meta.Key, fallbackZone string) (string, *meta.Key, error) {
	return repairUnderspecifiedVolumeKeyWithProvider(ctx, cloud, project, volumeKey, fallbackZone)
}

func (cloud *FakeCloudProvider) ListZones(ctx context.Context, region string) ([]string, error) {
	return []string{cloud.zone, "country-region-fakesecondzone"}, nil
}

func (cloud *FakeCloudProvider) ListCompatibleDiskTypeZones(ctx context.Context, project string, zones []string, diskType string) ([]string, error) {
	// Assume all zones are compatible
	return zones, nil
}

func (cloud *FakeCloudProvider) ListDisksWithFilter(ctx context.Context, fields []googleapi.Field, filter string) ([]*computev1.Disk, string, error) {
	return cloud.ListDisks(ctx, fields)
}

func (cloud *FakeCloudProvider) ListDisks(ctx context.Context, fields []googleapi.Field) ([]*computev1.Disk, string, error) {
	d := []*computev1.Disk{}
	for _, cd := range cloud.disks {
		if cd.disk != nil {
			d = append(d, cd.disk)
		} else if cd.betaDisk != nil {
			betaDisk := convertBetaDiskToV1Disk(cd.betaDisk)
			d = append(d, betaDisk)
		}
	}
	return d, "", nil
}

func (cloud *FakeCloudProvider) ListInstances(ctx context.Context, fields []googleapi.Field) ([]*computev1.Instance, string, error) {
	instances := []*computev1.Instance{}
	for _, instance := range cloud.instances {
		instances = append(instances, instance)
	}
	return instances, "", nil
}

func (cloud *FakeCloudProvider) ListSnapshots(ctx context.Context, filter string) ([]*computev1.Snapshot, string, error) {
	var sourceDisk string
	snapshots := []*computev1.Snapshot{}
	if len(filter) > 0 {
		filterSplits := strings.Fields(filter)
		if len(filterSplits) != 3 || filterSplits[0] != "sourceDisk" {
			return nil, "", invalidError()
		}
		sourceDisk = filterSplits[2]
	}
	for _, snapshot := range cloud.snapshots {
		if len(sourceDisk) > 0 {
			if snapshot.SourceDisk == sourceDisk {
				continue
			}
		}
		snapshots = append(snapshots, snapshot)
	}

	return snapshots, "", nil
}

// Disk Methods
func (cloud *FakeCloudProvider) GetDisk(ctx context.Context, project string, volKey *meta.Key) (*CloudDisk, error) {
	disk, ok := cloud.disks[volKey.String()]
	if !ok {
		return nil, notFoundError()
	}
	return disk, nil
}

func (cloud *FakeCloudProvider) InsertDisk(ctx context.Context, project string, volKey *meta.Key, params parameters.DiskParameters, capBytes int64, capacityRange *csi.CapacityRange, replicaZones []string, snapshotID string, volumeContentSourceVolumeID string, multiWriter bool, accessMode string) error {
	if disk, ok := cloud.disks[volKey.String()]; ok {
		err := ValidateExistingDisk(ctx, disk, params,
			int64(capacityRange.GetRequiredBytes()),
			int64(capacityRange.GetLimitBytes()),
			multiWriter, accessMode)
		if err != nil {
			return err
		}
	}

	computeDisk := &computebeta.Disk{
		Name:                      volKey.Name,
		SizeGb:                    common.BytesToGbRoundUp(capBytes),
		Description:               "Disk created by GCE-PD CSI Driver",
		Type:                      cloud.GetDiskTypeURI(project, volKey, params.DiskType),
		SourceDiskId:              volumeContentSourceVolumeID,
		Status:                    cloud.mockDiskStatus,
		Labels:                    params.Labels,
		ProvisionedIops:           params.ProvisionedIOPSOnCreate,
		ProvisionedThroughput:     params.ProvisionedThroughputOnCreate,
		AccessMode:                accessMode,
		MultiWriter:               multiWriter,
		EnableConfidentialCompute: params.EnableConfidentialCompute,
	}

	if snapshotID != "" {
		_, snapshotType, _, err := common.SnapshotIDToProjectKey(snapshotID)
		if err != nil {
			return err
		}
		switch snapshotType {
		case parameters.DiskSnapshotType:
			computeDisk.SourceSnapshotId = snapshotID
		case parameters.DiskImageType:
			computeDisk.SourceImageId = snapshotID
		default:
			return fmt.Errorf("invalid snapshot type in snapshot ID: %s", snapshotType)
		}
	}

	if params.DiskEncryptionKMSKey != "" {
		computeDisk.DiskEncryptionKey = &computebeta.CustomerEncryptionKey{
			KmsKeyName: params.DiskEncryptionKMSKey,
		}
	}
	switch volKey.Type() {
	case meta.Zonal:
		computeDisk.Zone = volKey.Zone
		computeDisk.SelfLink = fmt.Sprintf("%sprojects/%s/zones/%s/disks/%s", BasePath, project, volKey.Zone, volKey.Name)
	case meta.Regional:
		computeDisk.Region = volKey.Region
		computeDisk.SelfLink = fmt.Sprintf("%sprojects/%s/regions/%s/disks/%s", BasePath, project, volKey.Region, volKey.Name)
	default:
		return fmt.Errorf("could not create disk, key was neither zonal nor regional, instead got: %v", volKey.String())
	}

	cloud.disks[volKey.String()] = CloudDiskFromBeta(computeDisk)
	return nil
}

func (cloud *FakeCloudProvider) UpdateDisk(ctx context.Context, project string, volKey *meta.Key, existingDisk *CloudDisk, params parameters.ModifyVolumeParameters) error {
	_, ok := cloud.disks[volKey.String()]
	if !ok {
		return notFoundError()
	}
	specifiedIops := params.IOPS != nil && *params.IOPS != 0
	specifiedThroughput := params.Throughput != nil && *params.Throughput != 0
	if !specifiedIops && !specifiedThroughput {
		return fmt.Errorf("no IOPS or Throughput specified for disk %v", existingDisk.GetSelfLink())
	}

	if params.IOPS != nil {
		if existingDisk.betaDisk != nil {
			existingDisk.betaDisk.ProvisionedIops = *params.IOPS
		} else if existingDisk.disk != nil {
			existingDisk.disk.ProvisionedIops = *params.IOPS
		}
	}
	if params.Throughput != nil {
		if existingDisk.betaDisk != nil {
			existingDisk.betaDisk.ProvisionedThroughput = *params.Throughput
		} else if existingDisk.disk != nil {
			existingDisk.disk.ProvisionedThroughput = *params.Throughput
		}
	}
	cloud.disks[volKey.String()] = existingDisk
	return nil
}

func (cloud *FakeCloudProvider) DeleteDisk(ctx context.Context, project string, volKey *meta.Key) error {
	delete(cloud.disks, volKey.String())
	return nil
}

func (cloud *FakeCloudProvider) AttachDisk(ctx context.Context, project string, volKey *meta.Key, readWrite, diskType, instanceZone, instanceName string, forceAttach bool) error {
	cloud.ConversionTestParams.AttachCallCount++
	if cloud.ConversionTestParams.AttachCallCount == 1 && cloud.ConversionTestParams.InitialAttachFails {
		return fmt.Errorf("Please run the conversion tool to reset the supported VM families of this disk")
	}
	if cloud.ConversionTestParams.AttachCallCount == 2 && cloud.ConversionTestParams.SecondAttachFails {
		return fmt.Errorf("internal test error")
	}
	source := cloud.GetDiskSourceURI(project, volKey)

	attachedDiskV1 := &computev1.AttachedDisk{
		DeviceName:  volKey.Name,
		Kind:        diskKind,
		Mode:        readWrite,
		Source:      source,
		Type:        diskType,
		ForceAttach: forceAttach,
	}
	instance, ok := cloud.instances[instanceName]
	if !ok {
		return fmt.Errorf("failed to get instance %v", instanceName)
	}
	instance.Disks = append(instance.Disks, attachedDiskV1)
	return nil
}

func (cloud *FakeCloudProvider) ConvertDisk(ctx context.Context, project string, volKey *meta.Key, instanceName, instanceZone string, quickConversionOnly bool) error {
	if quickConversionOnly {
		cloud.ConversionTestParams.FastConversionCalled = true
		if cloud.ConversionTestParams.FastConversionFails {
			return fmt.Errorf("Quick conversion is not supported on disk")
		}
		return nil
	}
	cloud.ConversionTestParams.SlowConversionCalled = true
	if cloud.ConversionTestParams.SlowConversionFails {
		return fmt.Errorf("internal test error")
	}
	return nil
}

func (cloud *FakeCloudProvider) DetachDisk(ctx context.Context, project, deviceName, instanceZone, instanceName string) error {
	instance, ok := cloud.instances[instanceName]
	if !ok {
		return fmt.Errorf("Failed to get instance %v", instanceName)
	}
	found := -1
	for i, disk := range instance.Disks {
		if disk.DeviceName == deviceName {
			found = i
			break
		}
	}
	instance.Disks[found] = instance.Disks[len(instance.Disks)-1]
	instance.Disks = instance.Disks[:len(instance.Disks)-1]
	return nil
}

func (cloud *FakeCloudProvider) ConvertDiskType(ctx context.Context, project string, volKey *meta.Key, targetDiskType, requestID string, provisionedIops, provisionedThroughput *int64) (string, error) {
	// Conversions can be started from a background worker, so the record of
	// what was asked for is shared with whoever is checking it.
	cloud.pollLock.Lock()
	defer cloud.pollLock.Unlock()

	cloud.ConversionTestParams.TypeConversionCalled = true
	cloud.ConversionTestParams.TypeConversionCallCount++
	cloud.ConversionTestParams.TypeConversionTargetType = targetDiskType
	cloud.ConversionTestParams.TypeConversionIops = provisionedIops
	cloud.ConversionTestParams.TypeConversionThroughput = provisionedThroughput
	cloud.ConversionTestParams.TypeConversionRequestIDs = append(cloud.ConversionTestParams.TypeConversionRequestIDs, requestID)
	// A repeated request ID returns the original operation, matching
	// GCE's idempotent conversion retry behavior.
	if operation, ok := cloud.conversionOperationsByRequestID[requestID]; ok {
		return operation, nil
	}

	if cloud.ConversionTestParams.TypeConversionErr != nil {
		return "", NewConversionStatusError(common.CodeForError(cloud.ConversionTestParams.TypeConversionErr), cloud.ConversionTestParams.TypeConversionErr)
	}

	// The real API converts asynchronously, but the fake applies the new type
	// immediately so tests can observe the end state.
	disk, ok := cloud.disks[volKey.String()]
	if !ok {
		return "", notFoundError()
	}
	typeURI := cloud.GetDiskTypeURI(project, volKey, targetDiskType)
	if disk.disk != nil {
		disk.disk.Type = typeURI
	}
	if disk.betaDisk != nil {
		disk.betaDisk.Type = typeURI
	}
	operation := fmt.Sprintf("https://www.googleapis.com/compute/alpha/projects/%s/zones/%s/operations/operation-convert-%s", project, volKey.Zone, volKey.Name)
	cloud.conversionOperationsByRequestID[requestID] = operation
	return operation, nil
}

// IsConvertOperationDone reports the conversion as still running for the first
// ConversionTestParams.PollNotDoneTimes calls, so that a test can exercise a
// conversion that takes more than one check to finish.
func (cloud *FakeCloudProvider) IsConvertOperationDone(ctx context.Context, project, zone, operationName string) (bool, error) {
	cloud.pollLock.Lock()
	defer cloud.pollLock.Unlock()

	cloud.pollCallCount++
	cloud.pollOperationName = operationName

	if cloud.PollErr != nil {
		return false, NewConversionStatusError(common.CodeForError(cloud.PollErr), cloud.PollErr)
	}
	if cloud.pollCallCount <= cloud.PollNotDoneTimes {
		return false, nil
	}
	if cloud.PollOperationErr != nil {
		return true, NewConversionStatusError(common.CodeForError(cloud.PollOperationErr), cloud.PollOperationErr)
	}
	return true, nil
}

// ConversionCalled reports whether a disk type conversion was requested.
func (cloud *FakeCloudProvider) ConversionCalled() bool {
	cloud.pollLock.Lock()
	defer cloud.pollLock.Unlock()
	return cloud.ConversionTestParams.TypeConversionCalled
}

// PollCalls reports how many times the conversion operation has been checked.
func (cloud *FakeCloudProvider) PollCalls() int {
	cloud.pollLock.Lock()
	defer cloud.pollLock.Unlock()
	return cloud.pollCallCount
}

// PolledOperation reports the operation name that was last checked.
func (cloud *FakeCloudProvider) PolledOperation() string {
	cloud.pollLock.Lock()
	defer cloud.pollLock.Unlock()
	return cloud.pollOperationName
}

func (cloud *FakeCloudProvider) SetDiskAccessMode(ctx context.Context, project string, volKey *meta.Key, accessMode string) error {
	disk, ok := cloud.disks[volKey.String()]
	if !ok {
		return fmt.Errorf("disk %v not found", volKey)
	}

	if disk.disk != nil {
		disk.disk.AccessMode = accessMode
	}
	if disk.betaDisk != nil {
		disk.betaDisk.AccessMode = accessMode
	}

	return nil
}

func (cloud *FakeCloudProvider) SetDiskLabels(ctx context.Context, project string, volKey *meta.Key, disk *CloudDisk, labels map[string]string) error {
	if disk.disk != nil {
		disk.disk.Labels = labels
	}
	if disk.betaDisk != nil {
		disk.betaDisk.Labels = labels
	}

	return nil
}

func (cloud *FakeCloudProvider) SetDiskLabelsAsync(ctx context.Context, project string, volKey *meta.Key, disk *CloudDisk, labels map[string]string) error {
	cloud.SetDiskLabelsAsyncCalls++
	return cloud.SetDiskLabels(ctx, project, volKey, disk, labels)
}

func (cloud *FakeCloudProvider) GetDiskTypeURI(project string, volKey *meta.Key, diskType string) string {
	switch volKey.Type() {
	case meta.Zonal:
		return cloud.getZonalDiskTypeURI(project, volKey.Zone, diskType)
	case meta.Regional:
		return cloud.getRegionalDiskTypeURI(project, volKey.Region, diskType)
	default:
		return fmt.Sprintf("could not get disk type uri, key was neither zonal nor regional, instead got: %v", volKey.String())
	}
}

func (cloud *FakeCloudProvider) getZonalDiskTypeURI(project, zone, diskType string) string {
	return fmt.Sprintf(diskTypeURITemplateSingleZone, project, zone, diskType)
}

func (cloud *FakeCloudProvider) getRegionalDiskTypeURI(project, region, diskType string) string {
	return fmt.Sprintf(diskTypeURITemplateRegional, project, region, diskType)
}

func (cloud *FakeCloudProvider) WaitForAttach(ctx context.Context, project string, volKey *meta.Key, diskType, instanceZone, instanceName string) error {
	return nil
}

// Regional Disk Methods
func (cloud *FakeCloudProvider) GetReplicaZoneURI(project, zone string) string {
	return ""
}

// Instance Methods
func (cloud *FakeCloudProvider) InsertInstance(instance *computev1.Instance, instanceZone, instanceName string) {
	cloud.instances[instanceName] = instance
	return
}

func (cloud *FakeCloudProvider) GetInstanceOrError(ctx context.Context, project, instanceZone, instanceName string) (*computev1.Instance, error) {
	instance, ok := cloud.instances[instanceName]
	if !ok {
		return nil, notFoundError()
	}
	return instance, nil
}

// Snapshot Methods
func (cloud *FakeCloudProvider) GetSnapshot(ctx context.Context, project, snapshotName string) (*computev1.Snapshot, error) {
	if !isRFC1035(snapshotName) {
		return nil, fmt.Errorf("invalid snapshot name %v: %w", snapshotName, invalidError())
	}
	snapshot, ok := cloud.snapshots[snapshotName]
	if !ok {
		return nil, notFoundError()
	}
	snapshot.Status = "READY"
	return snapshot, nil
}

func (cloud *FakeCloudProvider) CreateSnapshot(ctx context.Context, project string, volKey *meta.Key, snapshotName string, snapshotParams parameters.SnapshotParameters) (*computev1.Snapshot, error) {
	if snapshot, ok := cloud.snapshots[snapshotName]; ok {
		return snapshot, nil
	}

	snapshotToCreate := &computev1.Snapshot{
		Name:              snapshotName,
		DiskSizeGb:        int64(DiskSizeGb),
		CreationTimestamp: Timestamp,
		Status:            "UPLOADING",
		SelfLink:          cloud.getGlobalSnapshotURI(project, snapshotName),
		StorageLocations:  snapshotParams.StorageLocations,
		Labels:            snapshotParams.Labels,
	}
	switch volKey.Type() {
	case meta.Zonal:
		snapshotToCreate.SourceDisk = cloud.getZonalDiskSourceURI(project, volKey.Name, volKey.Zone)
	case meta.Regional:
		snapshotToCreate.SourceDisk = cloud.getRegionalDiskSourceURI(project, volKey.Name, volKey.Region)
	default:
		return nil, fmt.Errorf("could not create snapshot, disk key was neither zonal nor regional, instead got: %v", volKey.String())
	}

	cloud.snapshots[snapshotName] = snapshotToCreate
	return snapshotToCreate, nil
}

func (cloud *FakeCloudProvider) ResizeDisk(ctx context.Context, project string, volKey *meta.Key, requestBytes int64) (int64, error) {
	disk, ok := cloud.disks[volKey.String()]
	if !ok {
		return -1, notFoundError()
	}

	requestSizGb := common.BytesToGbRoundUp(requestBytes)

	disk.setSizeGb(requestSizGb)

	return requestSizGb, nil

}

// Snapshot Methods
func (cloud *FakeCloudProvider) DeleteSnapshot(ctx context.Context, project, snapshotName string) error {
	delete(cloud.snapshots, snapshotName)
	return nil
}

func (cloud *FakeCloudProvider) ListImages(ctx context.Context, filter string) ([]*computev1.Image, string, error) {
	var sourceDisk string
	images := []*computev1.Image{}
	if len(filter) > 0 {
		filterSplits := strings.Fields(filter)
		if len(filterSplits) != 3 || filterSplits[0] != "sourceDisk" {
			return nil, "", invalidError()
		}
		sourceDisk = filterSplits[2]
	}
	for _, image := range cloud.images {
		if len(sourceDisk) > 0 {
			if image.SourceDisk == sourceDisk {
				continue
			}
		}
		images = append(images, image)
	}

	return images, "", nil
}

func (cloud *FakeCloudProvider) GetImage(ctx context.Context, project, imageName string) (*computev1.Image, error) {
	if !isRFC1035(imageName) {
		return nil, fmt.Errorf("invalid image name %v: %w", imageName, invalidError())
	}
	image, ok := cloud.images[imageName]
	if !ok {
		return nil, notFoundError()
	}
	image.Status = "READY"
	return image, nil
}

func (cloud *FakeCloudProvider) CreateImage(ctx context.Context, project string, volKey *meta.Key, imageName string, snapshotParams parameters.SnapshotParameters) (*computev1.Image, error) {
	if image, ok := cloud.images[imageName]; ok {
		return image, nil
	}

	imageToCreate := &computev1.Image{
		CreationTimestamp: Timestamp,
		DiskSizeGb:        int64(DiskSizeGb),
		Family:            snapshotParams.ImageFamily,
		Name:              imageName,
		SelfLink:          cloud.getGlobalImageURI(project, imageName),
		SourceType:        "RAW",
		Status:            "PENDING",
		StorageLocations:  snapshotParams.StorageLocations,
		Labels:            snapshotParams.Labels,
	}

	switch volKey.Type() {
	case meta.Zonal:
		imageToCreate.SourceDisk = cloud.getZonalDiskSourceURI(project, volKey.Name, volKey.Zone)
	case meta.Regional:
		imageToCreate.SourceDisk = cloud.getRegionalDiskSourceURI(project, volKey.Name, volKey.Region)
	default:
		return nil, fmt.Errorf("could not create image, disk key was neither zonal nor regional, instead got: %v", volKey.String())
	}

	cloud.images[imageName] = imageToCreate
	return imageToCreate, nil
}

func (cloud *FakeCloudProvider) DeleteImage(ctx context.Context, project, imageName string) error {
	delete(cloud.images, imageName)
	return nil
}

func (cloud *FakeCloudProvider) ValidateExistingSnapshot(resp *computev1.Snapshot, volKey *meta.Key) error {
	if resp == nil {
		return fmt.Errorf("disk does not exist")
	}

	diskSource := cloud.GetDiskSourceURI(cloud.project, volKey)
	if resp.SourceDisk != diskSource {
		return status.Error(codes.AlreadyExists, fmt.Sprintf("snapshot already exists with same name but with a different disk source %s, expected disk source %s", diskSource, resp.SourceDisk))
	}
	// Snapshot exists with matching source disk.
	klog.V(4).Infof("Compatible snapshot already exists. Reusing existing.")
	return nil
}

func (cloud *FakeCloudProvider) GetDiskSourceURI(project string, volKey *meta.Key) string {
	switch volKey.Type() {
	case meta.Zonal:
		return cloud.getZonalDiskSourceURI(project, volKey.Name, volKey.Zone)
	case meta.Regional:
		return cloud.getRegionalDiskSourceURI(project, volKey.Name, volKey.Region)
	default:
		return ""
	}
}

func (cloud *FakeCloudProvider) getZonalDiskSourceURI(project, diskName, zone string) string {
	return BasePath + fmt.Sprintf(
		diskSourceURITemplateSingleZone,
		project,
		zone,
		diskName)
}

func (cloud *FakeCloudProvider) getRegionalDiskSourceURI(project, diskName, region string) string {
	return BasePath + fmt.Sprintf(
		diskSourceURITemplateRegional,
		project,
		region,
		diskName)
}

func (cloud *FakeCloudProvider) getGlobalSnapshotURI(project, snapshotName string) string {
	return BasePath + fmt.Sprintf(
		snapshotURITemplateGlobal,
		project,
		snapshotName)
}

func (cloud *FakeCloudProvider) getGlobalImageURI(project, imageName string) string {
	return BasePath + fmt.Sprintf(
		imageURITemplateGlobal,
		project,
		imageName)
}

func (cloud *FakeCloudProvider) UpdateDiskStatus(s string) {
	cloud.mockDiskStatus = s
}

type FakeBlockingCloudProvider struct {
	*FakeCloudProvider
	ReadyToExecute chan chan Signal
}

// FakeBlockingCloudProvider's method adds functionality to finely control the order of execution of CreateSnapshot calls.
// Upon starting a CreateSnapshot, it passes a chan 'executeCreateSnapshot' into readyToExecute, then blocks on executeCreateSnapshot.
// The test calling this function can block on readyToExecute to ensure that the operation has started and
// allowed the CreateSnapshot to continue by passing a struct into executeCreateSnapshot.
func (cloud *FakeBlockingCloudProvider) CreateSnapshot(ctx context.Context, project string, volKey *meta.Key, snapshotName string, snapshotParams parameters.SnapshotParameters) (*computev1.Snapshot, error) {
	executeCreateSnapshot := make(chan Signal)
	cloud.ReadyToExecute <- executeCreateSnapshot
	<-executeCreateSnapshot
	return cloud.FakeCloudProvider.CreateSnapshot(ctx, project, volKey, snapshotName, snapshotParams)
}

func (cloud *FakeBlockingCloudProvider) CreateImage(ctx context.Context, project string, volKey *meta.Key, imageName string, snapshotParams parameters.SnapshotParameters) (*computev1.Image, error) {
	executeCreateSnapshot := make(chan Signal)
	cloud.ReadyToExecute <- executeCreateSnapshot
	<-executeCreateSnapshot
	return cloud.FakeCloudProvider.CreateImage(ctx, project, volKey, imageName, snapshotParams)
}

func (cloud *FakeBlockingCloudProvider) DetachDisk(ctx context.Context, project, deviceName, instanceZone, instanceName string) error {
	execute := make(chan Signal)
	cloud.ReadyToExecute <- execute
	val := <-execute
	if val.ReportError {
		return fmt.Errorf("force mock error for DetachDisk device %s", deviceName)
	}
	return cloud.FakeCloudProvider.DetachDisk(ctx, project, deviceName, instanceZone, instanceName)
}

func (cloud *FakeBlockingCloudProvider) AttachDisk(ctx context.Context, project string, volKey *meta.Key, readWrite, diskType, instanceZone, instanceName string, forceAttach bool) error {
	execute := make(chan Signal)
	cloud.ReadyToExecute <- execute
	val := <-execute
	if val.ReportError {
		return fmt.Errorf("force mock error for AttachDisk: volkey %s", volKey)
	}
	return cloud.FakeCloudProvider.AttachDisk(ctx, project, volKey, readWrite, diskType, instanceZone, instanceName, forceAttach)
}

func notFoundError() *googleapi.Error {
	return &googleapi.Error{
		Errors: []googleapi.ErrorItem{
			{
				Reason: "notFound",
			},
		},
	}
}

func invalidError() *googleapi.Error {
	return &googleapi.Error{
		Code: http.StatusBadRequest,
		Errors: []googleapi.ErrorItem{
			{
				Reason: "invalid",
			},
		},
	}
}

type Signal struct {
	ReportError   bool
	ReportRunning bool
}
