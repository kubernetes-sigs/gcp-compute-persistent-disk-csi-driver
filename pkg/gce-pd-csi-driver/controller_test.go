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

package gceGCEDriver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	computebeta "google.golang.org/api/compute/v0.beta"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	storagev1beta1 "k8s.io/api/storage/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	storagev1client "k8s.io/client-go/kubernetes/typed/storage/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/klog/v2"
	clock "k8s.io/utils/clock/testing"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/common"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/constants"
	gce "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute"
	gcecloudprovider "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/k8sclient"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/parameters"
)

const (
	project                      = "test-project"
	zone                         = "country-region-zone"
	secondZone                   = "country-region-fakesecondzone"
	node                         = "test-node"
	driver                       = "test-driver"
	name                         = "test-name"
	parameterConfidentialCompute = "EnableConfidentialCompute"
	testDiskEncryptionKmsKey     = "projects/KMS_PROJECT_ID/locations/REGION/keyRings/KEY_RING/cryptoKeys/KEY"
	stdDiskType                  = "test-disk-type"
)

var (
	// Define "normal" parameters
	stdCapRange = &csi.CapacityRange{
		RequiredBytes: common.GbToBytes(20),
	}
	stdParams = map[string]string{
		parameters.ParameterKeyType: stdDiskType,
	}
	stdTopology = []*csi.Topology{
		{
			Segments: map[string]string{constants.TopologyKeyZone: zone},
		},
	}

	testVolumeID           = fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, name)
	underspecifiedVolumeID = fmt.Sprintf("projects/UNSPECIFIED/zones/UNSPECIFIED/disks/%s", name)
	multiZoneVolumeID      = fmt.Sprintf("projects/%s/zones/multi-zone/disks/%s", project, name)

	region, _      = common.GetRegionFromZones([]string{zone})
	testRegionalID = fmt.Sprintf("projects/%s/regions/%s/disks/%s", project, region, name)
	testSnapshotID = fmt.Sprintf("projects/%s/global/snapshots/%s", project, name)
	testImageID    = fmt.Sprintf("projects/%s/global/images/%s", project, name)
	testNodeID     = fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone, node)

	errorBackoffInitialDuration = 200 * time.Millisecond
	errorBackoffMaxDuration     = 5 * time.Minute
	defaultConfidentialStorage  = "false"
)

func TestCreateSnapshotArguments(t *testing.T) {
	thetime, _ := time.Parse(time.RFC3339, gce.Timestamp)
	tp := timestamppb.New(thetime)
	if err := tp.CheckValid(); err != nil {
		t.Fatalf("Unable to conver time to timestamp: %v", err)
	}

	testCases := []struct {
		name        string
		req         *csi.CreateSnapshotRequest
		seedDisks   []*gce.CloudDisk
		expSnapshot *csi.Snapshot
		expErrCode  codes.Code
	}{
		{
			name: "success default snapshot of zonal disk",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
				Parameters:     map[string]string{parameters.ParameterKeyStorageLocations: " US-WEST2"},
			},
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			expSnapshot: &csi.Snapshot{
				SnapshotId:     testSnapshotID,
				SourceVolumeId: testVolumeID,
				CreationTime:   tp,
				SizeBytes:      common.GbToBytes(gce.DiskSizeGb),
				ReadyToUse:     false,
			},
		},
		{
			name: "success disk image of zonal disk",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
				Parameters:     map[string]string{parameters.ParameterKeyStorageLocations: " US-WEST2", parameters.ParameterKeySnapshotType: "images"},
			},
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			expSnapshot: &csi.Snapshot{
				SnapshotId:     testImageID,
				SourceVolumeId: testVolumeID,
				CreationTime:   tp,
				SizeBytes:      common.GbToBytes(gce.DiskSizeGb),
				ReadyToUse:     false,
			},
		},
		{
			name: "fail no name",
			req: &csi.CreateSnapshotRequest{
				Name:           "",
				SourceVolumeId: testVolumeID,
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "fail no source volume name",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: "",
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "fail not found source volume",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: common.CreateZonalVolumeID(project, zone, "non-exist-vol-name"),
			},
			expErrCode: codes.NotFound,
		},
		{
			name: "fail invalid source volume",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: "/test/wrongname",
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "invalid snapshot parameter key",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
				Parameters:     map[string]string{"bad-key": ""},
			},
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "invalid snapshot locations",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
				Parameters:     map[string]string{parameters.ParameterKeyStorageLocations: "bad-region"},
			},
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with resource-tags parameter",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
				Parameters:     map[string]string{"resource-tags": "parent1/key1/value1,parent2/key2/value2"},
			},
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			expSnapshot: &csi.Snapshot{
				SnapshotId:     testSnapshotID,
				SourceVolumeId: testVolumeID,
				CreationTime:   tp,
				SizeBytes:      common.GbToBytes(gce.DiskSizeGb),
				ReadyToUse:     false,
			},
		},
		{
			name: "fail with malformed resource-tags parameter",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
				Parameters:     map[string]string{"resource-tags": "parent1/key1/value1,parent2/key2/"},
			},
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "fail to create image for HdHA",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testRegionalID,
				Parameters:     map[string]string{parameters.ParameterKeyStorageLocations: " US-WEST2", parameters.ParameterKeySnapshotType: "images"},
			},
			seedDisks: []*gce.CloudDisk{
				gce.CloudDiskFromV1(&compute.Disk{
					Name:     name,
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/project/regions/country-region/name/%s", name),
					Type:     parameters.DiskTypeHdHA,
					Region:   "country-region",
				}),
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with creating snapshot for HdHA",
			req: &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testRegionalID,
				Parameters:     map[string]string{parameters.ParameterKeyStorageLocations: " US-WEST2"},
			},
			seedDisks: []*gce.CloudDisk{
				gce.CloudDiskFromV1(&compute.Disk{
					Name:     name,
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/project/regions/country-region/name/%s", name),
					Type:     parameters.DiskTypeHdHA,
					Region:   "country-region",
				}),
			},
			expSnapshot: &csi.Snapshot{
				SnapshotId:     testSnapshotID,
				SourceVolumeId: testRegionalID,
				CreationTime:   tp,
				SizeBytes:      common.GbToBytes(gce.DiskSizeGb),
				ReadyToUse:     false,
			},
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		gceDriver := initGCEDriver(t, tc.seedDisks, &GCEControllerServerArgs{})

		// Start Test
		resp, err := gceDriver.cs.CreateSnapshot(context.Background(), tc.req)
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", serverError)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
			}
			continue
		}
		if tc.expErrCode != codes.OK {
			t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
		}

		// Make sure responses match
		snapshot := resp.GetSnapshot()
		if snapshot == nil {
			// If one is nil but not both
			t.Fatalf("Expected snapshot %v, got nil snapshot", tc.expSnapshot)
		}

		if !reflect.DeepEqual(snapshot, tc.expSnapshot) {
			t.Errorf("Expected snapshot: %#v\n to equal snapshot: %#v\n", snapshot, tc.expSnapshot)
		}
	}
}

func TestUnsupportedMultiZoneCreateSnapshot(t *testing.T) {
	testCase := struct {
		name       string
		req        *csi.CreateSnapshotRequest
		expErrCode codes.Code
	}{
		name: "failed create snapshot for multi-zone PV", // Example values
		req: &csi.CreateSnapshotRequest{
			Name:           name,
			SourceVolumeId: multiZoneVolumeID,
		},
		expErrCode: codes.InvalidArgument,
	}

	t.Logf("test case: %s", testCase.name)

	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})
	gceDriver.cs.multiZoneVolumeHandleConfig = MultiZoneVolumeHandleConfig{
		Enable: true,
	}

	// Start Test
	_, err := gceDriver.cs.CreateSnapshot(context.Background(), testCase.req)
	if err != nil {
		serverError, ok := status.FromError(err)
		if !ok {
			t.Fatalf("Could not get error status code from err: %v", serverError)
		}
		if serverError.Code() != testCase.expErrCode {
			t.Fatalf("Expected error code: %v, got: %v. err : %v", testCase.expErrCode, serverError.Code(), err)
		}
	} else {
		t.Fatalf("Expected error: %v, got no error", testCase.expErrCode)
	}
}

func TestUnsupportedMultiZoneControllerExpandVolume(t *testing.T) {
	testCase := struct {
		name       string
		req        *csi.ControllerExpandVolumeRequest
		expErrCode codes.Code
	}{
		name: "failed create snapshot for multi-zone PV", // Example values
		req: &csi.ControllerExpandVolumeRequest{
			VolumeId: multiZoneVolumeID,
		},
		expErrCode: codes.InvalidArgument,
	}

	t.Logf("test case: %s", testCase.name)

	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})
	gceDriver.cs.multiZoneVolumeHandleConfig = MultiZoneVolumeHandleConfig{
		Enable: true,
	}

	// Start Test
	_, err := gceDriver.cs.ControllerExpandVolume(context.Background(), testCase.req)
	if err != nil {
		serverError, ok := status.FromError(err)
		if !ok {
			t.Fatalf("Could not get error status code from err: %v", serverError)
		}
		if serverError.Code() != testCase.expErrCode {
			t.Fatalf("Expected error code: %v, got: %v. err : %v", testCase.expErrCode, serverError.Code(), err)
		}
	} else {
		t.Fatalf("Expected error: %v, got no error", testCase.expErrCode)
	}
}

func TestDeleteSnapshot(t *testing.T) {
	testCases := []struct {
		name       string
		req        *csi.DeleteSnapshotRequest
		expErrCode codes.Code
	}{
		{
			name: "valid snapshot delete",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: testSnapshotID,
			},
		},
		{
			name: "valid image delete",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: testImageID,
			},
		},
		{
			name: "invalid id",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: testSnapshotID + "/foo",
			},
		},
		{
			name: "empty id",
			req: &csi.DeleteSnapshotRequest{
				SnapshotId: "",
			},
			expErrCode: codes.InvalidArgument,
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})

		_, err := gceDriver.cs.DeleteSnapshot(context.Background(), tc.req)
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", serverError)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
			}
			continue
		}
		if tc.expErrCode != codes.OK {
			t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
		}
	}
}

func TestListSnapshotsArguments(t *testing.T) {
	testCases := []struct {
		name          string
		req           *csi.ListSnapshotsRequest
		numSnapshots  int
		numImages     int
		expectedCount int
		expErrCode    codes.Code
	}{
		{
			name: "valid",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: testSnapshotID + "0",
			},
			numSnapshots:  3,
			numImages:     2,
			expectedCount: 1,
		},
		{
			name: "valid image",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: testImageID + "0",
			},
			numSnapshots:  3,
			numImages:     2,
			expectedCount: 1,
		},
		{
			name: "invalid id",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: testSnapshotID + "/foo",
			},
			expectedCount: 0,
		},
		{
			name: "invalid image id",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: testImageID + "/foo",
			},
			expectedCount: 0,
		},
		{
			name: "invalid snapshot name",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: testSnapshotID + "-invalid-snapshot-",
			},
			expectedCount: 0,
			expErrCode:    codes.InvalidArgument,
		},
		{
			name: "invalid image name",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: testImageID + "-invalid-image-",
			},
			expectedCount: 0,
			expErrCode:    codes.InvalidArgument,
		},
		{
			name: "no id",
			req: &csi.ListSnapshotsRequest{
				SnapshotId: "",
			},
			numSnapshots:  2,
			numImages:     3,
			expectedCount: 5,
		},
		{
			name: "with invalid token",
			req: &csi.ListSnapshotsRequest{
				StartingToken: "invalid",
			},
			expectedCount: 0,
			expErrCode:    codes.Aborted,
		},
		{
			name: "negative entries",
			req: &csi.ListSnapshotsRequest{
				MaxEntries: -1,
			},

			expErrCode: codes.InvalidArgument,
		},
		{
			name: "max enries",
			req: &csi.ListSnapshotsRequest{
				MaxEntries: 4,
			},
			numSnapshots:  2,
			numImages:     3,
			expectedCount: 4,
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)

		disks := []*gce.CloudDisk{}
		for i := 0; i < tc.numSnapshots+tc.numImages; i++ {
			sname := fmt.Sprintf("%s%d", name, i)
			disks = append(disks, createZonalCloudDisk(sname))
		}

		// Setup new driver each time so no interference
		gceDriver := initGCEDriver(t, disks, &GCEControllerServerArgs{})

		for i := 0; i < tc.numSnapshots; i++ {
			volumeID := fmt.Sprintf("%s%d", testVolumeID, i)
			nameID := fmt.Sprintf("%s%d", name, i)
			createReq := &csi.CreateSnapshotRequest{
				Name:           nameID,
				SourceVolumeId: volumeID,
				Parameters:     map[string]string{parameters.ParameterKeySnapshotType: parameters.DiskSnapshotType},
			}
			_, err := gceDriver.cs.CreateSnapshot(context.Background(), createReq)
			if err != nil {
				t.Errorf("error %v", err)
			}
		}

		for i := 0; i < tc.numImages; i++ {
			volumeID := fmt.Sprintf("%s%d", testVolumeID, i)
			nameID := fmt.Sprintf("%s%d", name, i)
			createReq := &csi.CreateSnapshotRequest{
				Name:           nameID,
				SourceVolumeId: volumeID,
				Parameters:     map[string]string{parameters.ParameterKeySnapshotType: parameters.DiskImageType},
			}
			_, err := gceDriver.cs.CreateSnapshot(context.Background(), createReq)
			if err != nil {
				t.Errorf("error %v", err)
			}
		}

		// Start Test
		resp, err := gceDriver.cs.ListSnapshots(context.Background(), tc.req)
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", serverError)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
			}
			continue
		}
		if tc.expErrCode != codes.OK {
			t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
		}

		// Make sure responses match
		snapshots := resp.GetEntries()
		if (snapshots == nil || len(snapshots) == 0) && tc.numSnapshots == 0 {
			continue
		}

		if snapshots == nil || len(snapshots) == 0 {
			// If one is nil or empty but not both
			t.Fatalf("Expected snapshots number %v, got no snapshot", tc.numSnapshots)
		}
		if len(snapshots) != tc.expectedCount {
			t.Errorf("Expected snapshot number to equal: %v", tc.numSnapshots)
		}
	}
}

func TestCreateVolumeArguments(t *testing.T) {
	testCases := []struct {
		name                 string
		req                  *csi.CreateVolumeRequest
		enableStoragePools   bool
		expVol               *csi.Volume
		expErrCode           codes.Code
		enableDiskTopology   bool
		enableDynamicVolumes bool
	}{
		{
			name: "success default",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail with MULTI_NODE_READER_ONLY",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
				Parameters:         stdParams,
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "fail with mount/MULTI_NODE_MULTI_WRITER capabilities",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
				Parameters:         stdParams,
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with block/MULTI_NODE_MULTI_WRITER capabilities",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
				Parameters:         stdParams,
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail no name",
			req: &csi.CreateVolumeRequest{
				Name:               "",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success no capacity range",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expVol: &csi.Volume{
				CapacityBytes:      MinimumVolumeSizeInBytes,
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail no capabilities",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				Parameters:    stdParams,
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success no params",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "success with random secrets",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
				Secrets:            map[string]string{"key1": "this is a random", "crypto": "secret"},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "success with topology",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"type": stdDiskType},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone"},
						},
					},
				},
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      fmt.Sprintf("projects/%s/zones/topology-zone/disks/%s", project, name),
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone"},
					},
				},
			},
		},
		{
			name: "success with picking first preferred topology",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"type": stdDiskType},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
						},
					},
				},
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      fmt.Sprintf("projects/%s/zones/topology-zone2/disks/%s", project, name),
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
				},
			},
		},
		{
			name: "fail with missing topology zone",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{},
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		// RePD Tests
		{
			name: "success with topology with repd",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{parameters.ParameterKeyReplicationType: replicationTypeRegionalPD},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-b"},
						},
					},
				},
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testRegionalID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: region + "-b"},
					},
				},
			},
		},
		{
			name: "fail not enough topology with repd",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyReplicationType: replicationTypeRegionalPD,
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with no toplogy specified with repd",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyReplicationType: replicationTypeRegionalPD,
				},
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testRegionalID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: zone},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: secondZone},
					},
				},
			},
		},
		// HdHA tests
		{
			name: "success with topology with HdHA",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{parameters.ParameterKeyType: parameters.DiskTypeHdHA},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-b"},
						},
					},
				},
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testRegionalID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: region + "-b"},
					},
				},
			},
		},
		{
			name: "fail not enough topology with HdHA",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyType: parameters.DiskTypeHdHA,
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: region + "-c"},
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with no toplogy specified with HdHA",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyType: parameters.DiskTypeHdHA,
				},
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testRegionalID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: zone},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: secondZone},
					},
				},
			},
		},
		{
			name: "success with block volume capability",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail with both mount and block volume capability",
			req: &csi.CreateVolumeRequest{
				Name:          name,
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with disk encryption kms key",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyDiskEncryptionKmsKey: "projects/KMS_PROJECT_ID/locations/REGION/keyRings/KEY_RING/cryptoKeys/KEY",
				},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "success with labels parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"labels": "key1=value1,key2=value2"},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail with malformed labels parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"labels": "key1=value1,#=$;;"},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with provisionedIops parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"labels": "key1=value1,key2=value2", "provisioned-iops-on-create": "10000"},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail with malformed provisionedIops parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"labels": "key1=value1,key2=value2", "provisioned-iops-on-create": "dsfo3"},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with provisionedThroughput parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"labels": "key1=value1,key2=value2", "provisioned-throughput-on-create": "10000"},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail with malformed provisionedThroughput parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"labels": "key1=value1,key2=value2", "provisioned-throughput-on-create": "dsfo3"},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with storage pools parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"storage-pools": "projects/test-project/zones/us-central1-a/storagePools/storagePool-1", "type": "hyperdisk-balanced"},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			enableStoragePools: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      "projects/test-project/zones/us-central1-a/disks/test-name",
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
		},
		{
			name: "fail with storage pools parameter, enableStoragePools is false",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"storage-pools": "projects/test-project/zones/us-central1-a/storagePools/storagePool-1", "type": "hyperdisk-balanced"},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			enableStoragePools: false,
			expErrCode:         codes.InvalidArgument,
		},
		{
			name: "fail with invalid storage pools parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"storage-pools": "zones/us-central1-a/storagePools/storagePool-1", "type": "hyperdisk-balanced"},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			enableStoragePools: true,
			expErrCode:         codes.InvalidArgument,
		},
		{
			name: "success with resource-tags parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"resource-tags": "parent1/key1/value1,parent2/key2/value2"},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
		{
			name: "fail with malformed resource-tags parameter",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{"resource-tags": "parent1/key1/value1,parent2/key2/"},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "fail with invalid hyperdisk access mode ROO",
			req: &csi.CreateVolumeRequest{
				Name:       name,
				Parameters: map[string]string{"type": "hyperdisk-balanced"},
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success with hyperdisk access mode RWO",
			req: &csi.CreateVolumeRequest{
				Name:               name,
				Parameters:         map[string]string{"type": "hyperdisk-balanced"},
				VolumeCapabilities: stdVolCaps,
			},
			expVol: &csi.Volume{
				VolumeId:           "projects/test-project/zones/country-region-zone/disks/test-name",
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
				CapacityBytes:      MinimumVolumeSizeInBytes,
			},
		},
		{
			name: "fail with hyperdisk-throughput access mode ROX",
			req: &csi.CreateVolumeRequest{
				Name:       name,
				Parameters: map[string]string{"type": "hyperdisk-throughput"},
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "fail with hyperdisk-extreme access mode RWX",
			req: &csi.CreateVolumeRequest{
				Name:       name,
				Parameters: map[string]string{"type": "hyperdisk-extreme"},
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "err empty HdB ROX single-zone disk no content source",
			req: &csi.CreateVolumeRequest{
				Name:          name,
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "hyperdisk-balanced",
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "success empty HdML ROX single-zone disk no content source",
			req: &csi.CreateVolumeRequest{
				Name:          name,
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "hyperdisk-ml",
				},
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
			expErrCode: codes.OK,
		},
		// Disk Topology Enabled tests
		{
			name: "success with disk topology enabled and StorageClass useAllowedDiskTopology false",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: mergeParameters(
					stdParams,
					map[string]string{parameters.ParameterKeyUseAllowedDiskTopology: "false"},
				),
			},
			enableDiskTopology: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
							// Disk not type not included since useAllowedDiskTopology is false
						},
					},
				},
			},
		},
		{
			name: "success with disk topology enabled and StorageClass useAllowedDiskTopology true",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: mergeParameters(
					stdParams,
					map[string]string{parameters.ParameterKeyUseAllowedDiskTopology: "true"},
				),
			},
			enableDiskTopology: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
							// Disk type is added as topology segment.
							common.DiskTypeLabelKey(stdDiskType): "true",
						},
					},
				},
			},
		},
		{
			name: "success with dynamic volumes enabled but standard type",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
						},
					},
				},
			},
		},
		{
			name: "success with dynamic volumes selecting disk",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyType: parameters.DynamicVolumeType,
					parameters.ParameterPDType:  "pd-balanced",
					parameters.ParameterHDType:  "hyperdisk-balanced",
				},
			},
			enableDynamicVolumes: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
						},
					},
				},
			},
		},
		{
			name: "success defaulting pd-type",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyType: parameters.DynamicVolumeType,
					parameters.ParameterHDType:  "hyperdisk-balanced",
				},
			},
			enableDynamicVolumes: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
						},
					},
				},
			},
		},
		{
			name: "success defaulting hd-type",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyType: parameters.DynamicVolumeType,
					parameters.ParameterPDType:  "pd-balanced",
				},
			},
			enableDynamicVolumes: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
						},
					},
				},
			},
		},
		{
			name: "fail with dynamic volume missing dynamic type",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterHDType: "hyperdisk-balanced",
					parameters.ParameterPDType: "pd-balanced",
				},
			},
			enableDynamicVolumes: true,
			expErrCode:           codes.InvalidArgument,
		},
		{
			name: "success with dynamic volumes selecting disk override",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyType:        parameters.DynamicVolumeType,
					parameters.ParameterPDType:         "pd-balanced",
					parameters.ParameterHDType:         "hyperdisk-balanced",
					parameters.ParameterDiskPreference: parameters.ParameterPDType,
				},
			},
			enableDynamicVolumes: true,
			expVol: &csi.Volume{
				CapacityBytes: common.GbToBytes(20),
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							constants.TopologyKeyZone: zone,
						},
					},
				},
			},
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup new driver each time so no interference
			args := &GCEControllerServerArgs{
				EnableDiskTopology:   tc.enableDiskTopology,
				EnableDynamicVolumes: tc.enableDynamicVolumes,
			}
			gceDriver := initGCEDriver(t, nil, args)
			gceDriver.cs.enableStoragePools = tc.enableStoragePools

			// Start Test
			resp, err := gceDriver.cs.CreateVolume(context.Background(), tc.req)
			if err != nil {
				serverError, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from err: %v", serverError)
				}
				if serverError.Code() != tc.expErrCode {
					t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
				}
				return
			}

			t.Logf("ErrorCode: %v", err)
			if tc.expErrCode != codes.OK {
				t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
			}

			// Make sure responses match
			vol := resp.GetVolume()
			if vol == nil {
				// If one is nil but not both
				t.Fatalf("Expected volume %v, got nil volume", tc.expVol)
			}

			if diff := cmp.Diff(vol, tc.expVol, protocmp.Transform()); diff != "" {
				t.Errorf("unexpected diff (-vol, +expVol): \n%s", diff)
			}
		})
	}
}

func TestMultiZoneVolumeCreation(t *testing.T) {
	testCases := []struct {
		name               string
		req                *csi.CreateVolumeRequest
		enableStoragePools bool
		fallbackZones      []string
		expZones           []string
		expErrCode         codes.Code
	}{
		{
			name: "success single ROX multi-zone disk",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			expZones: []string{"us-central1-a"},
		},
		{
			name: "single ROX multi-zone disk empty topology fallback zones",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
				AccessibilityRequirements: &csi.TopologyRequirement{},
			},
			fallbackZones: []string{zone, secondZone},
			expZones:      []string{zone, secondZone},
		},
		{
			name: "success triple ROX multi-zone disk",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
						},
					},
				},
			},
			expZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			name: "success triple rwo multi-zone disk",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
						},
					},
				},
			},
			expZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			name: "success empty HdML ROX multi-zone disk no content source",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
						},
					},
				},
			},
			expZones: []string{"us-central1-a", "us-central1-b"},
		},
		{
			name: "error empty HdB ROX multi-zone disk no content source",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-balanced",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "err single ROX multi-zone no topology",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "err rwo access mode",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
		{
			name: "err cloning not supported",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
						},
					},
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{
							VolumeId: testVolumeID,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			expErrCode: codes.InvalidArgument,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		fcp, err := gce.CreateFakeCloudProvider(project, zone, nil)
		if err != nil {
			t.Fatalf("Failed to create fake cloud provider: %v", err)
		}
		// Setup new driver each time so no interference
		gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})
		gceDriver.cs.multiZoneVolumeHandleConfig.DiskTypes = []string{"hyperdisk-ml"}
		gceDriver.cs.multiZoneVolumeHandleConfig.Enable = true
		gceDriver.cs.fallbackRequisiteZones = tc.fallbackZones

		if tc.req.VolumeContentSource.GetType() != nil {
			snapshotParams, err := parameters.ExtractAndDefaultSnapshotParameters(nil, gceDriver.name, nil)
			if err != nil {
				t.Errorf("Got error extracting snapshot parameters: %v", err)
			}
			if snapshotParams.SnapshotType == parameters.DiskSnapshotType {
				fcp.CreateSnapshot(context.Background(), project, meta.ZonalKey(name, constants.MultiZoneValue), name, snapshotParams)
			} else {
				t.Fatalf("No volume source mentioned in snapshot parameters %v", snapshotParams)
			}
		}

		// Start Test
		resp, err := gceDriver.cs.CreateVolume(context.Background(), tc.req)
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", serverError)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
			}
			continue
		}
		if tc.expErrCode != codes.OK {
			t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
		}

		topologies := make([]*csi.Topology, 0, len(tc.expZones))
		for _, zone := range tc.expZones {
			topologies = append(topologies, &csi.Topology{
				Segments: map[string]string{constants.TopologyKeyZone: zone},
			})
		}

		expVol := &csi.Volume{
			CapacityBytes:      common.GbToBytes(20),
			VolumeId:           fmt.Sprintf("projects/%s/zones/multi-zone/disks/%s", project, name),
			VolumeContext:      nil,
			AccessibleTopology: topologies,
			ContentSource:      tc.req.VolumeContentSource,
		}

		// Make sure responses match
		vol := resp.GetVolume()
		if vol == nil {
			// If one is nil but not both
			t.Fatalf("Expected volume %v, got nil volume", expVol)
		}

		klog.Warningf("Got accessible topology: %v", vol.GetAccessibleTopology())

		sortTopologies := func(t1, t2 *csi.Topology) bool {
			return t1.Segments[constants.TopologyKeyZone] < t2.Segments[constants.TopologyKeyZone]
		}

		// Custom comparers to compare two volumes
		contentSourceComparer := cmp.Comparer(func(a, b *csi.VolumeContentSource) bool {
			if a == nil {
				return b == nil
			}
			if b == nil {
				return false
			}
			if vcsA, ok := a.Type.(*csi.VolumeContentSource_Snapshot); ok {
				if vcsB, valid := b.Type.(*csi.VolumeContentSource_Snapshot); valid {
					return vcsA.Snapshot.SnapshotId == vcsB.Snapshot.SnapshotId
				}
				return false
			}
			if vcsA, ok := a.Type.(*csi.VolumeContentSource_Volume); ok {
				if vcsB, valid := b.Type.(*csi.VolumeContentSource_Volume); valid {
					return vcsA.Volume.VolumeId == vcsB.Volume.VolumeId
				}
				return false
			}
			return false
		})
		topComparer := cmp.Comparer(func(a, b *csi.Topology) bool {
			return cmp.Diff(a.Segments, b.Segments) == ""
		})
		volComparer := cmp.Comparer(func(a, b *csi.Volume) bool {
			if a == nil {
				return b == nil
			}
			if b == nil {
				return false
			}
			topEqual := cmp.Diff(a.AccessibleTopology, b.AccessibleTopology, cmpopts.SortSlices(sortTopologies), topComparer) == ""
			vcEqual := cmp.Diff(a.VolumeContext, b.VolumeContext) == ""
			csEqual := cmp.Diff(a.ContentSource, b.ContentSource, contentSourceComparer) == ""
			return a.CapacityBytes == b.CapacityBytes && a.VolumeId == b.VolumeId && vcEqual && topEqual && csEqual
		})
		if diff := cmp.Diff(expVol, vol, volComparer); diff != "" {
			t.Errorf("Accessible topologies mismatch (-want +got):\n%s", diff)
		}

		for _, zone := range tc.expZones {
			volumeKey := meta.ZonalKey(name, zone)
			disk, err := fcp.GetDisk(context.Background(), project, volumeKey)
			if err != nil {
				t.Fatalf("Get Disk failed for created disk with error: %v", err)
			}
			if disk.GetLabels()[constants.MultiZoneLabel] != "true" {
				t.Fatalf("Expect %s disk to have %s label, got: %v", volumeKey, constants.MultiZoneLabel, disk.GetLabels())
			}
		}
	}
}
func TestCreateVolumeMultiWriterOrAccessMode(t *testing.T) {
	testCases := []struct {
		name           string
		req            *csi.CreateVolumeRequest
		existingDisk   *gce.CloudDisk
		expAccessMode  string
		expMultiWriter bool
		expErrCode     codes.Code
	}{
		{
			name: "success non-multi-writer PD",
			req: &csi.CreateVolumeRequest{
				Name: name,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "pd-balanced",
				},
			},
			expMultiWriter: false,
		},
		{
			name: "success multi-writer PD",
			req: &csi.CreateVolumeRequest{
				Name: name,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "pd-balanced",
				},
			},
			expMultiWriter: true,
		},
		{
			name: "success multi-writer Hyperdisk",
			req: &csi.CreateVolumeRequest{
				Name: name,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "hyperdisk-balanced",
				},
			},
			expAccessMode: constants.GCEReadWriteManyAccessMode,
		},
		{
			name: "success non-multi-writer Hyperdisk",
			req: &csi.CreateVolumeRequest{
				Name: name,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "hyperdisk-balanced",
				},
			},
			expAccessMode: constants.GCEReadWriteOnceAccessMode,
		},
		{
			name: "failure unsupported access mode for Hyperdisk",
			req: &csi.CreateVolumeRequest{
				Name: name,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Block{
							Block: &csi.VolumeCapability_BlockVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType: "hyperdisk-balanced",
				},
			},
			expErrCode: codes.InvalidArgument,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fcp, err := gce.CreateFakeCloudProvider(project, zone, nil)
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			// Setup new driver each time so no interference
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})

			// Start Test
			resp, err := gceDriver.cs.CreateVolume(context.Background(), tc.req)
			if err != nil {
				serverError, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from err: %v", serverError)
				}
				if serverError.Code() != tc.expErrCode {
					t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
				}
				return
			}
			if tc.expErrCode != codes.OK {
				t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
			}

			expVol := &csi.Volume{
				CapacityBytes: MinimumVolumeSizeInBytes,
				VolumeId:      testVolumeID,
				VolumeContext: nil,
				AccessibleTopology: []*csi.Topology{
					{
						Segments: map[string]string{
							"topology.gke.io/zone": zone,
						},
					},
				},
			}

			// Make sure responses match
			vol := resp.GetVolume()
			if diff := cmp.Diff(expVol, vol, protocmp.Transform()); diff != "" {
				t.Errorf("Accessible topologies mismatch (-want +got):\n%s", diff)
			}

			// Now check the fake "disk" for multi-writer or access mode, depending on disk type.
			_, volKey, err := common.VolumeIDToKey(vol.GetVolumeId())
			if err != nil {
				t.Fatalf("unexptected error while parsing volume id %v", vol.GetVolumeId())
			}
			disk, err := fcp.GetDisk(context.Background(), project, volKey)
			if err != nil {
				t.Fatalf("unexpected error while getting disk from fake cloud provider: %v", err)
			}
			if disk.GetAccessMode() != tc.expAccessMode {
				t.Errorf("want access mode %q, got access mode %q", tc.expAccessMode, disk.GetAccessMode())
			}
			if disk.GetMultiWriter() != tc.expMultiWriter {
				t.Errorf("want multi writer = %v, got multi writer = %v.", tc.expMultiWriter, disk.GetMultiWriter())
			}
		})
	}
}

type FakeCloudProviderInsertDiskErr struct {
	*gce.FakeCloudProvider
	insertDiskErrors map[string]error
}

func NewFakeCloudProviderInsertDiskErr(project, zone string) (*FakeCloudProviderInsertDiskErr, error) {
	provider, err := gce.CreateFakeCloudProvider(project, zone, nil)
	if err != nil {
		return nil, err
	}
	return &FakeCloudProviderInsertDiskErr{
		FakeCloudProvider: provider,
		insertDiskErrors:  map[string]error{},
	}, nil
}

func (cloud *FakeCloudProviderInsertDiskErr) AddDiskForErr(volKey *meta.Key, err error) {
	cloud.insertDiskErrors[volKey.String()] = err
}

func (cloud *FakeCloudProviderInsertDiskErr) InsertDisk(ctx context.Context, project string, volKey *meta.Key, params parameters.DiskParameters, capBytes int64, capacityRange *csi.CapacityRange, replicaZones []string, snapshotID string, volumeContentSourceVolumeID string, multiWriter bool, accessMode string) error {
	if err, ok := cloud.insertDiskErrors[volKey.String()]; ok {
		return err
	}

	return cloud.FakeCloudProvider.InsertDisk(ctx, project, volKey, params, capBytes, capacityRange, replicaZones, snapshotID, volumeContentSourceVolumeID, multiWriter, accessMode)
}

func TestMultiZoneVolumeCreationErrHandling(t *testing.T) {
	testCases := []struct {
		name           string
		req            *csi.CreateVolumeRequest
		insertDiskErrs map[*meta.Key]error
		expErrCode     codes.Code
		wantDisks      []*meta.Key
	}{
		{
			name: "ResourceExhausted errors",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			insertDiskErrs: map[*meta.Key]error{
				meta.ZonalKey(name, "us-central1-b"): &googleapi.Error{Code: http.StatusTooManyRequests, Message: "Resource Exhausted"},
			},
			expErrCode: codes.ResourceExhausted,
			wantDisks: []*meta.Key{
				meta.ZonalKey(name, "us-central1-a"),
				meta.ZonalKey(name, "us-central1-c"),
			},
		},
		{
			name: "Unavailable errors",
			req: &csi.CreateVolumeRequest{
				Name:          "test-name",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                        "hyperdisk-ml",
					parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			insertDiskErrs: map[*meta.Key]error{
				meta.ZonalKey(name, "us-central1-b"): &googleapi.Error{Code: http.StatusGatewayTimeout, Message: "connection reset by peer"},
				meta.ZonalKey(name, "us-central1-c"): &googleapi.Error{Code: http.StatusTooManyRequests, Message: "Resource Exhausted"},
			},
			expErrCode: codes.Unavailable,
			wantDisks: []*meta.Key{
				meta.ZonalKey(name, "us-central1-a"),
			},
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		fcp, err := NewFakeCloudProviderInsertDiskErr(project, zone)
		if err != nil {
			t.Fatalf("Failed to create fake cloud provider: %v", err)
		}
		// Setup new driver each time so no interference
		gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})
		gceDriver.cs.multiZoneVolumeHandleConfig.DiskTypes = []string{"hyperdisk-ml"}
		gceDriver.cs.multiZoneVolumeHandleConfig.Enable = true

		for volKey, err := range tc.insertDiskErrs {
			fcp.AddDiskForErr(volKey, err)
		}

		// Start Test
		_, err = gceDriver.cs.CreateVolume(context.Background(), tc.req)

		if err == nil {
			t.Errorf("Expected error: %v, got no error", tc.expErrCode)
		}

		serverError, ok := status.FromError(err)
		if !ok {
			t.Errorf("Could not get error status code from err: %v", serverError)
		}
		if serverError.Code() != tc.expErrCode {
			t.Errorf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
		}

		for _, volKey := range tc.wantDisks {
			disk, err := fcp.GetDisk(context.Background(), project, volKey)
			if err != nil {
				t.Errorf("Unexpected err fetching disk %v: %v", volKey, err)
			}
			if disk == nil {
				t.Errorf("Expected disk for %v but got nil", volKey)
			}
		}
	}
}

func TestCreateVolumeWithVolumeAttributeClassParameters(t *testing.T) {
	// When volume attribute class specifies iops / throughput they should take precedence over storage class parameters
	testCases := []struct {
		name          string
		req           *csi.CreateVolumeRequest
		expIops       int64
		expThroughput int64
		wantErr       bool
		expErrCode    codes.Code
	}{
		{
			name: "VolumeAttributesClass parameters should take precedence over storage class parameters",
			req: &csi.CreateVolumeRequest{
				Name:          name,
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                          "hyperdisk-balanced",
					parameters.ParameterKeyProvisionedIOPSOnCreate:       "10000",
					parameters.ParameterKeyProvisionedThroughputOnCreate: "500Mi",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
				MutableParameters: map[string]string{"iops": "20000", "throughput": "600Mi"},
			},
			expIops:       20000,
			expThroughput: 600,
			wantErr:       false,
		},
		{
			name: "VolumeAttributesClass parameters should throw an error for incompatible disk types",
			req: &csi.CreateVolumeRequest{
				Name:          "pd-ssd-vol",
				CapacityRange: stdCapRange,
				VolumeCapabilities: []*csi.VolumeCapability{
					{
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{},
						},
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
						},
					},
				},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                          "pd-ssd",
					parameters.ParameterKeyProvisionedIOPSOnCreate:       "10000",
					parameters.ParameterKeyProvisionedThroughputOnCreate: "500Mi",
				},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
				MutableParameters: map[string]string{"iops": "20000", "throughput": "600Mi"},
			},
			expIops:       0,
			expThroughput: 0,
			wantErr:       true,
			expErrCode:    codes.InvalidArgument,
		},
	}

	for _, tc := range testCases {
		var d []*gce.CloudDisk
		fcp, err := gce.CreateFakeCloudProvider(project, zone, d)
		gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})

		if err != nil {
			t.Fatalf("Failed to create fake cloud provider: %v", err)
		}

		createVolReq := tc.req

		resp, err := gceDriver.cs.CreateVolume(context.Background(), createVolReq)
		if tc.wantErr {
			if status.Code(err) != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, status.Code(err), err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Failed to create volume: %v", err)
		}

		volumeId := resp.GetVolume().VolumeId
		project, volumeKey, err := common.VolumeIDToKey(volumeId)
		if err != nil {
			t.Fatalf("Failed to convert volume id to key: %v", err)
		}

		disk, err := fcp.GetDisk(context.Background(), project, volumeKey)

		if err != nil {
			t.Fatalf("Failed to get disk: %v", err)
		}
		if disk != nil {
			if disk.GetProvisionedIops() != tc.expIops {
				t.Errorf("Expected IOPS to be %d, got: %v", tc.expIops, disk.GetProvisionedIops())
			}
			if disk.GetProvisionedThroughput() != tc.expThroughput {
				t.Errorf("Expected Throughput to be %d, got: %v", tc.expThroughput, disk.GetProvisionedThroughput())
			}
		}
	}

}

func TestVolumeModifyDiskTypeConversion(t *testing.T) {
	iops := int64(3000)
	throughput := int64(188)
	iopsAboveCurrentLimit := int64(100001)

	testCases := []struct {
		name string
		// disk is the disk the volume is backed by, inserted into the fake.
		disk                     *compute.Disk
		volumeID                 string
		mutableParameters        map[string]string
		enableDiskTypeConversion bool
		convertErr               error
		expConvertCalled         bool
		expTargetDiskType        string
		expIops                  *int64
		expThroughput            *int64
		expErrCode               codes.Code
		expErrMessageSubstr      string
		// pvAnnotations are the annotations the volume's PersistentVolume starts
		// with, and expPVAnnotations the ones it is expected to end with. A key
		// mapped to the empty string is expected to be absent.
		pvAnnotations    map[string]string
		expPVAnnotations map[string]string
	}{
		{
			name:                     "converts a detached pd disk to hyperdisk",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			expConvertCalled:         true,
			expTargetDiskType:        "hyperdisk-balanced",
			// The conversion runs asynchronously, so the modification is not
			// complete when the call returns.
			expErrCode:          codes.Unavailable,
			expErrMessageSubstr: "conversion of volume",
			// Starting a conversion records the operation to track it by, and the
			// type the disk is being converted away from.
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: fmt.Sprintf("https://www.googleapis.com/compute/alpha/projects/%s/zones/%s/operations/operation-convert-%s", project, zone, name),
				constants.DiskTypeConversionSourceKey:    "pd-standard",
				constants.DiskTypeConvertedToKey:         "",
			},
		},
		{
			name:                     "passes iops and throughput as the target configuration",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced", "iops": "3000", "throughput": "188Mi"},
			enableDiskTypeConversion: true,
			expConvertCalled:         true,
			expTargetDiskType:        "hyperdisk-balanced",
			expIops:                  &iops,
			expThroughput:            &throughput,
			expErrCode:               codes.Unavailable,
		},
		{
			// Mutable performance ceilings belong to GCE, which can change them
			// independently of the driver.
			name:                     "lets GCE validate the target IOPS limit",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced", "iops": "100001"},
			enableDiskTypeConversion: true,
			convertErr:               conversionAPIError(http.StatusBadRequest, "badRequest", "provisioned IOPS exceeds the maximum"),
			expConvertCalled:         true,
			expTargetDiskType:        "hyperdisk-balanced",
			expIops:                  &iopsAboveCurrentLimit,
			expErrCode:               codes.InvalidArgument,
			expErrMessageSubstr:      "provisioned IOPS exceeds the maximum",
		},
		{
			// hyperdisk-extreme supports IOPS but not throughput in the test's
			// ProvisionableDisksConfig; this asks for that to be enforced
			// client-side rather than sent and rejected by the API.
			name:                     "rejects conversion when the target type does not support throughput",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-extreme", "throughput": "188Mi"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.InvalidArgument,
			expErrMessageSubstr:      "cannot specify throughput",
		},
		{
			name:                     "rejects conversion while the disk is attached",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200, Users: []string{"instance-1"}},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.FailedPrecondition,
			expErrMessageSubstr:      "detach the volume",
		},
		{
			name:                     "rejects conversion of a regional disk",
			disk:                     &compute.Disk{Name: name, Region: region, SelfLink: testRegionalID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testRegionalID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.InvalidArgument,
			expErrMessageSubstr:      "not supported for regional disks",
		},
		{
			name:                     "rejects conversion when the feature is disabled",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: false,
			expConvertCalled:         false,
			expErrCode:               codes.InvalidArgument,
			expErrMessageSubstr:      "not enabled",
		},
		{
			name:                     "treats an unsupported conversion intent as terminal",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-throughput"},
			enableDiskTypeConversion: true,
			convertErr:               conversionAPIError(http.StatusBadRequest, "DISK_TYPE_CONVERSION_UNSUPPORTED", "Disk type hyperdisk-balanced does not support conversion to hyperdisk-throughput"),
			expConvertCalled:         true,
			expTargetDiskType:        "hyperdisk-throughput",
			expErrCode:               codes.InvalidArgument,
		},
		{
			// An already running conversion is reported with the same HTTP
			// status as an unsupported conversion, so it must be told apart by
			// reason or the modification is wrongly abandoned.
			name:                     "treats an in-progress conversion as retryable",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			convertErr:               conversionAPIError(http.StatusBadRequest, "resourceNotReady", "The resource is not ready"),
			expConvertCalled:         true,
			expTargetDiskType:        "hyperdisk-balanced",
			expErrCode:               codes.Unavailable,
			expErrMessageSubstr:      "is in progress",
		},
		{
			name:                     "treats an unmet precondition as retryable",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-standard", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			convertErr:               conversionAPIError(http.StatusTooManyRequests, "rateLimitExceeded", "too many concurrent conversion operations"),
			expConvertCalled:         true,
			expTargetDiskType:        "hyperdisk-balanced",
			expErrCode:               codes.Unavailable,
		},
		{
			// A disk reporting the target type is not enough to release it; GCE
			// must confirm the operation is done before reconciliation can finish.
			name:                     "waits for GCE completion when disk already has the target type",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.Unavailable,
			// A conversion was running, so the disk now reporting the target type
			// means it finished.
			pvAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "",
				constants.DiskTypeConvertedFromKey:       "pd-balanced",
				constants.DiskTypeConvertedToKey:         "hyperdisk-balanced",
			},
		},
		{
			// Switching to a class naming the type the disk already has is how a
			// user drops a queued conversion, since Kubernetes forbids clearing
			// the class. Nothing was converted, so nothing may claim it was.
			name:                     "a queued conversion that never ran is dropped, not recorded",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "pd-balanced"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.OK,
			pvAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: constants.ConversionStatePending,
			},
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "",
				constants.DiskTypeConvertedFromKey:       "",
				constants.DiskTypeConvertedToKey:         "",
			},
		},
		{
			// A disk more than one node can write to cannot be taken away and
			// rebuilt the way a conversion needs to, so this never succeeds.
			name: "rejects conversion of a multi-writer disk",
			disk: &compute.Disk{
				Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200,
				AccessMode: constants.GCEReadWriteManyAccessMode,
			},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.InvalidArgument,
			expErrMessageSubstr:      "multi-writer",
		},
		{
			name:                     "a matching disk type is not a conversion",
			disk:                     &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200},
			volumeID:                 testVolumeID,
			mutableParameters:        map[string]string{"type": "hyperdisk-balanced", "iops": "3000"},
			enableDiskTypeConversion: true,
			expConvertCalled:         false,
			expErrCode:               codes.OK,
			// Tuning IOPS on a disk that was created with the type its
			// VolumeAttributesClass names is not a migration, and must not leave
			// the volume claiming it was converted.
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "",
				constants.DiskTypeConvertedFromKey:       "",
				constants.DiskTypeConvertedToKey:         "",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(tc.disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			fcp.ConversionTestParams.TypeConversionErr = tc.convertErr

			// k8sclient.GetClient is a package global, so this test, like every
			// test in this file that swaps it out, must not call t.Parallel().
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: tc.pvAnnotations},
			})
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: tc.enableDiskTypeConversion})
			defer gceDriver.cs.WaitForConversionWorkers()

			_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
				VolumeId:          tc.volumeID,
				MutableParameters: tc.mutableParameters,
			})

			if gotCode := status.Code(err); gotCode != tc.expErrCode {
				t.Errorf("Expected error code %v, got %v (err: %v)", tc.expErrCode, gotCode, err)
			}
			if tc.expErrMessageSubstr != "" && (err == nil || !strings.Contains(err.Error(), tc.expErrMessageSubstr)) {
				t.Errorf("Expected error containing %q, got: %v", tc.expErrMessageSubstr, err)
			}
			if tc.name == "waits for GCE completion when disk already has the target type" {
				gceDriver.cs.WaitForConversionWorkers()
			}

			if tc.expPVAnnotations != nil {
				pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
				if getErr != nil {
					t.Fatalf("Failed to get PersistentVolume %s: %v", name, getErr)
				}
				for key, want := range tc.expPVAnnotations {
					got, exists := pv.Annotations[key]
					if want == "" {
						if exists {
							t.Errorf("Expected annotation %s to be absent, got %q", key, got)
						}
						continue
					}
					if got != want {
						t.Errorf("Expected annotation %s to be %q, got %q", key, want, got)
					}
				}
			}

			gotCalled := fcp.ConversionTestParams.TypeConversionCalled
			if gotCalled != tc.expConvertCalled {
				t.Errorf("Expected conversion called to be %v, got %v", tc.expConvertCalled, gotCalled)
			}
			if !tc.expConvertCalled {
				return
			}
			if got := fcp.ConversionTestParams.TypeConversionTargetType; got != tc.expTargetDiskType {
				t.Errorf("Expected conversion target type %q, got %q", tc.expTargetDiskType, got)
			}
			if got := fcp.ConversionTestParams.TypeConversionIops; !equalInt64Ptr(got, tc.expIops) {
				t.Errorf("Expected conversion IOPS %v, got %v", int64PtrStr(tc.expIops), int64PtrStr(got))
			}
			if got := fcp.ConversionTestParams.TypeConversionThroughput; !equalInt64Ptr(got, tc.expThroughput) {
				t.Errorf("Expected conversion throughput %v, got %v", int64PtrStr(tc.expThroughput), int64PtrStr(got))
			}
		})
	}
}

func TestControllerModifyVolumeSkipsUnchangedPerformanceValues(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	baseCloud, err := gce.CreateFakeCloudProvider(project, zone, nil)
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	if err := baseCloud.InsertDisk(context.Background(), project, volKey, parameters.DiskParameters{
		DiskType:                      "hyperdisk-balanced",
		ProvisionedIOPSOnCreate:       12000,
		ProvisionedThroughputOnCreate: 250,
	}, 200*1024*1024*1024, nil, nil, "", "", false, ""); err != nil {
		t.Fatalf("Failed to insert disk: %v", err)
	}
	cloud := &FakeCloudProviderUpdateDiskErr{FakeCloudProvider: baseCloud, updateDiskErrors: map[string]error{}}
	gceDriver := initGCEDriverWithCloudProvider(t, cloud, &GCEControllerServerArgs{EnableDiskTypeConversion: true})

	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId: testVolumeID,
		MutableParameters: map[string]string{
			"type": "hyperdisk-balanced", "iops": "12000", "throughput": "250Mi",
		},
	})
	if err != nil {
		t.Fatalf("ControllerModifyVolume returned an error for already-applied values: %v", err)
	}
	if cloud.updateDiskCalls != 0 {
		t.Fatalf("UpdateDisk calls = %d; want 0 for unchanged provisioned values", cloud.updateDiskCalls)
	}
	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId: testVolumeID,
		MutableParameters: map[string]string{
			"type": "hyperdisk-balanced", "iops": "12000", "throughput": "300Mi",
		},
	})
	if err != nil {
		t.Fatalf("ControllerModifyVolume failed when only throughput changed: %v", err)
	}
	if cloud.updateDiskCalls != 1 {
		t.Fatalf("UpdateDisk calls = %d; want 1 when throughput changed", cloud.updateDiskCalls)
	}
	if cloud.lastUpdateParams.IOPS != nil || cloud.lastUpdateParams.Throughput == nil || *cloud.lastUpdateParams.Throughput != 300 {
		t.Fatalf("UpdateDisk parameters = %+v; want throughput=300 only", cloud.lastUpdateParams)
	}
}

// Conversion must persist its intent before calling GCE.
func TestStartDiskTypeConversionRequiresDurableState(t *testing.T) {
	testCases := []struct {
		name               string
		initialAnnotations map[string]string
		failReadNumber     int
		failUpdate         bool
		conflictUpdate     bool
	}{
		{
			name: "fails when conversion state cannot be read",
			initialAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://compute.googleapis.com/operations/op-active",
			},
			failReadNumber: 1,
		},
		{
			name:           "fails when the PV cannot be read before recording state",
			failReadNumber: 1,
		},
		{
			name:           "fails when the state update keeps conflicting",
			conflictUpdate: true,
		},
		{
			name:       "fails when original type and pending marker cannot be recorded atomically",
			failUpdate: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()

			kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: tc.initialAnnotations},
			})
			readCount := 0
			kubeClient.PrependReactor("get", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				readCount++
				if readCount == tc.failReadNumber {
					return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumes"), name, fmt.Errorf("injected PV read failure"))
				}
				return false, nil, nil
			})
			kubeClient.PrependReactor("update", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if tc.failUpdate {
					return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumes"), name, fmt.Errorf("injected PV update failure"))
				}
				if tc.conflictUpdate {
					return true, nil, apierrors.NewConflict(corev1.Resource("persistentvolumes"), name, fmt.Errorf("injected PV update conflict"))
				}
				return false, nil, nil
			})
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})

			_, volKey, err := common.VolumeIDToKey(testVolumeID)
			if err != nil {
				t.Fatalf("Failed to convert volume ID: %v", err)
			}
			_, _, err = gceDriver.cs.startDiskTypeConversion(context.Background(), project, volKey, volKey.Name, "pd-balanced", "hyperdisk-balanced", 0, parameters.ModifyVolumeParameters{})
			if err == nil {
				t.Fatal("startDiskTypeConversion succeeded despite a required PV state failure")
			}
			if fcp.ConversionTestParams.TypeConversionCalled {
				t.Fatal("GCE conversion API was called before durable PV state was recorded")
			}
			if tc.failUpdate {
				obj, getErr := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("persistentvolumes"), "", name)
				if getErr != nil {
					t.Fatalf("Failed to inspect PV after failed state update: %v", getErr)
				}
				annotations := obj.(*corev1.PersistentVolume).Annotations
				if _, exists := annotations[constants.DiskTypeConversionSourceKey]; exists {
					t.Fatal("failed atomic update partially recorded the original disk type")
				}
				if _, exists := annotations[constants.DiskTypeConversionOperationKey]; exists {
					t.Fatal("failed atomic update partially recorded the pending marker")
				}
			}
		})
	}
}

// A write that loses a race with another writer to the PV, such as the PV
// controller updating its status, is decided again against the PV that writer
// left, rather than failing the conversion.
func TestStartDiskTypeConversionRetriesConflictingStateUpdate(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()

	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
	updates := 0
	kubeClient.PrependReactor("update", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updates++
		if updates == 1 {
			return true, nil, apierrors.NewConflict(corev1.Resource("persistentvolumes"), name, fmt.Errorf("injected PV update conflict"))
		}
		return false, nil, nil
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()
	defer gceDriver.cs.stopConversionWatcher(&meta.Key{Name: name, Zone: zone})

	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	operation, _, err := gceDriver.cs.startDiskTypeConversion(context.Background(), project, volKey, volKey.Name, "pd-balanced", "hyperdisk-balanced", 0, parameters.ModifyVolumeParameters{})
	if err != nil {
		t.Fatalf("startDiskTypeConversion failed after a single conflict: %v", err)
	}
	if !fcp.ConversionTestParams.TypeConversionCalled {
		t.Fatal("GCE conversion API was not called after the conflicting update was retried")
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != operation {
		t.Errorf("conversion operation = %q; want %q", got, operation)
	}
	if got := pv.Annotations[constants.DiskTypeConversionSourceKey]; got != "pd-balanced" {
		t.Errorf("conversion source = %q; want pd-balanced", got)
	}
}

func TestMarkConversionPendingDoesNotOverwriteOperationOnReadError(t *testing.T) {
	const operation = "https://compute.googleapis.com/operations/op-active"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()

	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			constants.DiskTypeConversionOperationKey: operation,
		}},
	})
	patchCount := 0
	kubeClient.PrependReactor("get", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumes"), name, fmt.Errorf("injected PV read failure"))
	})
	kubeClient.PrependReactor("patch", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchCount++
		return false, nil, nil
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	if err := gceDriver.cs.markConversionPending(context.Background(), volKey, volKey.Name, testVolumeID); err == nil {
		t.Fatal("markConversionPending succeeded despite failing to read the existing state")
	}
	if patchCount != 0 {
		t.Fatalf("markConversionPending issued %d patches after the PV read failed", patchCount)
	}
	obj, err := kubeClient.Tracker().Get(corev1.SchemeGroupVersion.WithResource("persistentvolumes"), "", name)
	if err != nil {
		t.Fatalf("Failed to read PV from fake tracker: %v", err)
	}
	if got := obj.(*corev1.PersistentVolume).Annotations[constants.DiskTypeConversionOperationKey]; got != operation {
		t.Fatalf("Active operation was overwritten: got %q, want %q", got, operation)
	}
}

// A retry after a lost operation-URL write must reuse the request ID.
func TestStartDiskTypeConversionReusesRequestIDWhenOperationWriteFails(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()

	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
	updateCount := 0
	kubeClient.PrependReactor("update", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		updateCount++
		if updateCount == 2 { // First update durably records Pending; second records the GCE operation URL.
			return true, nil, apierrors.NewServiceUnavailable("injected operation URL write failure")
		}
		return false, nil, nil
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	firstOperation, _, firstErr := gceDriver.cs.startDiskTypeConversion(context.Background(), project, volKey, volKey.Name, "pd-balanced", "hyperdisk-balanced", 0, parameters.ModifyVolumeParameters{})
	if firstErr == nil || firstOperation == "" {
		t.Fatalf("first conversion = %q, %v; want accepted operation plus PV write error", firstOperation, firstErr)
	}
	gceDriver.cs.stopConversionWatcher(volKey)

	secondOperation, _, err := gceDriver.cs.startDiskTypeConversion(context.Background(), project, volKey, volKey.Name, "pd-balanced", "hyperdisk-balanced", 0, parameters.ModifyVolumeParameters{})
	if err != nil {
		t.Fatalf("retrying conversion after operation URL write failure: %v", err)
	}
	if secondOperation != firstOperation {
		t.Fatalf("retry returned operation %q; want the original operation %q", secondOperation, firstOperation)
	}
	if fcp.ConversionTestParams.TypeConversionCallCount != 2 {
		t.Fatalf("GCE conversion API calls = %d; want retry with the same idempotency key", fcp.ConversionTestParams.TypeConversionCallCount)
	}
	requestIDs := fcp.ConversionTestParams.TypeConversionRequestIDs
	if len(requestIDs) != 2 || requestIDs[0] == "" || requestIDs[0] != requestIDs[1] {
		t.Fatalf("GCE request IDs = %v; want two equal, non-empty IDs", requestIDs)
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != firstOperation {
		t.Fatalf("operation annotation = %q; want %q", got, firstOperation)
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionRequestIDKey]; exists {
		t.Fatal("request ID remained after operation URL was durably recorded")
	}
	gceDriver.cs.stopConversionWatcher(volKey)
}

func TestCancelQueuedConversionPreservesPossiblyAcceptedRequest(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	annotations := map[string]string{
		constants.DiskTypeConversionOperationKey:         constants.ConversionStatePending,
		constants.DiskTypeConversionRequestIDKey:         "request-id",
		constants.DiskTypeConversionTargetKey:            "hyperdisk-balanced",
		constants.DiskTypeConversionRequestIopsKey:       "4000",
		constants.DiskTypeConversionRequestThroughputKey: "250",
	}
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }
	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	if err := gceDriver.cs.cancelQueuedConversion(context.Background(), volKey, volKey.Name, "VAC changed"); status.Code(err) != codes.Unavailable {
		t.Fatalf("cancel status = %v (err %v), want Unavailable", status.Code(err), err)
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PV: %v", err)
	}
	for key, want := range annotations {
		if got := pv.Annotations[key]; got != want {
			t.Errorf("annotation %q = %q; want preserved value %q", key, got, want)
		}
	}
}

// genericReasonForStatus is the generic reason GCE puts in the top level error
// item for an HTTP status.
var genericReasonForStatus = map[int]string{
	http.StatusBadRequest:         "badRequest",
	http.StatusForbidden:          "forbidden",
	http.StatusNotFound:           "notFound",
	http.StatusConflict:           "conflict",
	http.StatusPreconditionFailed: "conditionNotMet",
	http.StatusTooManyRequests:    "rateLimitExceeded",
	http.StatusServiceUnavailable: "backendError",
}

// conversionAPIError builds an error shaped like the one the convert API
// returns, where the machine readable reason is carried in an ErrorInfo detail
// rather than in the top level error item.
//
// The top level item carries the generic reason for the HTTP status, so that
// an error simulating a rate limit is not also read as a bad request by
// anything that looks at the top level item instead of the details.
func conversionAPIError(code int, reason, message string) *googleapi.Error {
	topLevelReason, ok := genericReasonForStatus[code]
	if !ok {
		topLevelReason = reason
	}
	return &googleapi.Error{
		Code:    code,
		Message: message,
		Errors:  []googleapi.ErrorItem{{Reason: topLevelReason, Message: message}},
		Details: []interface{}{
			map[string]interface{}{
				"@type":  "type.googleapis.com/google.rpc.ErrorInfo",
				"reason": reason,
				"domain": "compute.googleapis.com",
			},
		},
	}
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func int64PtrStr(v *int64) string {
	if v == nil {
		return "<nil>"
	}
	return strconv.FormatInt(*v, 10)
}

func TestVolumeModifyOperation(t *testing.T) {
	testCases := []struct {
		name          string
		req           *csi.ControllerModifyVolumeRequest
		diskType      string
		params        *parameters.DiskParameters
		expIops       int64
		expThroughput int64
		expErrMessage string
	}{
		{
			name: "Update volume with valid parameters",
			req: &csi.ControllerModifyVolumeRequest{
				VolumeId:          testVolumeID,
				MutableParameters: map[string]string{"iops": "20000", "throughput": "600Mi"},
			},
			diskType: "hyperdisk-balanced",
			params: &parameters.DiskParameters{
				DiskType:                      "hyperdisk-balanced",
				ProvisionedIOPSOnCreate:       10000,
				ProvisionedThroughputOnCreate: 500,
			},
			expIops:       20000,
			expThroughput: 600,
			expErrMessage: "",
		},
		{
			name: "Update volume with invalid parameters",
			req: &csi.ControllerModifyVolumeRequest{
				VolumeId:          testVolumeID,
				MutableParameters: map[string]string{"iops": "0", "throughput": "0Mi"},
			},
			diskType: "hyperdisk-balanced",
			params: &parameters.DiskParameters{
				DiskType:                      "hyperdisk-balanced",
				ProvisionedIOPSOnCreate:       10000,
				ProvisionedThroughputOnCreate: 500,
			},
			expIops:       10000,
			expThroughput: 500,
			expErrMessage: "no IOPS or Throughput specified for disk",
		},
		{
			name: "Update volume with valid parameters but invalid disk type",
			req: &csi.ControllerModifyVolumeRequest{
				VolumeId:          testVolumeID,
				MutableParameters: map[string]string{"iops": "20000", "throughput": "600Mi"},
			},
			diskType: "pd-ssd",
			params: &parameters.DiskParameters{
				DiskType: "pd-ssd",
			},
			expIops:       0,
			expThroughput: 0,
			expErrMessage: fmt.Sprintf("modifications not supported for disk type %s", "pd-ssd"),
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Arrange
		fcp, err := gce.CreateFakeCloudProvider(project, zone, nil)

		if err != nil {
			t.Fatalf("Failed to create mock cloud provider: %v", err)
		}

		gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})
		project, volKey, err := common.VolumeIDToKey(testVolumeID)
		if err != nil {
			t.Fatalf("Failed convert key: %v", err)
		}

		// Hyperdisk IOPS and throughput ceilings scale with disk size, so the
		// disk is large enough to accept the values these cases request.
		err = fcp.InsertDisk(context.Background(), project, volKey, *tc.params, 200*1024*1024*1024, nil, nil, "", "", false, "")
		if err != nil {
			t.Fatalf("Failed to insert disk: %v", err)
		}
		// Act
		_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), tc.req)

		// Assert
		if err != nil {
			msg := err.Error()
			if !strings.ContainsAny(msg, tc.expErrMessage) {
				t.Errorf("Failed to modify volume: %v", err)
			}
		}

		modifiedVol, err := fcp.GetDisk(context.Background(), project, volKey)

		if err != nil {
			t.Errorf("Failed to get volume: %v", err)
		}

		diskIops := modifiedVol.GetProvisionedIops()
		throughput := modifiedVol.GetProvisionedThroughput()

		if diskIops != tc.expIops && throughput != tc.expThroughput {
			t.Errorf("Failed to modify volume: %v", err)
		}
	}
}

type FakeCloudProviderUpdateDiskErr struct {
	*gce.FakeCloudProvider
	updateDiskErrors map[string]error
	updateDiskCalls  int
	lastUpdateParams parameters.ModifyVolumeParameters
}

func NewFakeCloudProviderUpdateDiskErr(project, zone string) (*FakeCloudProviderUpdateDiskErr, error) {
	provider, err := gce.CreateFakeCloudProvider(project, zone, nil)
	if err != nil {
		return nil, err
	}
	return &FakeCloudProviderUpdateDiskErr{
		FakeCloudProvider: provider,
		updateDiskErrors:  map[string]error{},
	}, nil
}

func (cloud *FakeCloudProviderUpdateDiskErr) AddDiskForErr(volKey *meta.Key, err error) {
	cloud.updateDiskErrors[volKey.String()] = err
}

func (cloud *FakeCloudProviderUpdateDiskErr) UpdateDisk(ctx context.Context, project string, volKey *meta.Key, existingDisk *gcecloudprovider.CloudDisk, params parameters.ModifyVolumeParameters) error {
	cloud.updateDiskCalls++
	cloud.lastUpdateParams = params
	if err, ok := cloud.updateDiskErrors[volKey.String()]; ok {
		return err
	}

	return cloud.FakeCloudProvider.UpdateDisk(ctx, project, volKey, existingDisk, params)
}

type modifyVolumeErrorTest struct {
	expErrCode int
	wantReason bool
	reason     string
}

func TestVolumeModifyErrorHandling(t *testing.T) {
	testCases := []struct {
		name               string
		modifyVolumeErrors map[*meta.Key]error
		createReq          *csi.CreateVolumeRequest
		modifyReq          *csi.ControllerModifyVolumeRequest
		expErr             *modifyVolumeErrorTest
	}{
		{
			name:      "disk notFound errors",
			modifyReq: &csi.ControllerModifyVolumeRequest{},
			expErr: &modifyVolumeErrorTest{
				wantReason: true,
				reason:     "notFound",
			},
		},
		{
			name: "Too Many Requests errors",
			createReq: &csi.CreateVolumeRequest{
				Name:          name,
				CapacityRange: &csi.CapacityRange{RequiredBytes: 200 * 1024 * 1024 * 1024},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                          "hyperdisk-balanced",
					parameters.ParameterKeyProvisionedIOPSOnCreate:       "3000",
					parameters.ParameterKeyProvisionedThroughputOnCreate: "150Mi",
				},
				VolumeCapabilities: stdVolCaps,
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			modifyReq: &csi.ControllerModifyVolumeRequest{
				MutableParameters: map[string]string{"iops": "3001", "throughput": "151Mi"},
			},
			modifyVolumeErrors: map[*meta.Key]error{
				meta.ZonalKey(name, "us-central1-a"): &googleapi.Error{
					Code:    http.StatusTooManyRequests,
					Message: "too many IOPS/Throughput modifications in a 6 hour window",
				},
			},
			expErr: &modifyVolumeErrorTest{
				expErrCode: http.StatusTooManyRequests,
			},
		},
		{
			name: "InvalidArgument errors",
			createReq: &csi.CreateVolumeRequest{
				Name:          name,
				CapacityRange: &csi.CapacityRange{RequiredBytes: 200 * 1024 * 1024 * 1024},
				Parameters: map[string]string{
					parameters.ParameterKeyType:                          "hyperdisk-balanced",
					parameters.ParameterKeyProvisionedIOPSOnCreate:       "3000",
					parameters.ParameterKeyProvisionedThroughputOnCreate: "150Mi",
				},
				VolumeCapabilities: stdVolCaps,
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			modifyReq: &csi.ControllerModifyVolumeRequest{
				MutableParameters: map[string]string{"iops": "10000", "throughput": "2400Mi"},
			},
			modifyVolumeErrors: map[*meta.Key]error{
				meta.ZonalKey(name, "us-central1-a"): &googleapi.Error{Code: int(codes.InvalidArgument), Message: "InvalidArgument"},
			},
			expErr: &modifyVolumeErrorTest{
				expErrCode: int(codes.InvalidArgument),
			},
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		fcp, err := NewFakeCloudProviderUpdateDiskErr(project, zone)
		if err != nil {
			t.Fatalf("Failed to create mock cloud provider")
		}
		gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})

		for volKey, err := range tc.modifyVolumeErrors {
			fcp.AddDiskForErr(volKey, err)
		}

		volId := testVolumeID
		if tc.createReq != nil {
			fmt.Printf("Creating volume")
			resp, err := gceDriver.cs.CreateVolume(context.Background(), tc.createReq)
			if err != nil {
				t.Errorf("Expected no error, got %v", err)
			} else {
				volId = resp.GetVolume().VolumeId
			}
		}

		tc.modifyReq.VolumeId = volId
		_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), tc.modifyReq)
		if err == nil {
			t.Errorf("Expected err: %v, got no error", tc.expErr.expErrCode)
		}

		var e *googleapi.Error
		if ok := errors.As(err, &e); ok {
			if e.Code != tc.expErr.expErrCode {
				t.Errorf("Expected error: %v, got: %v", tc.expErr.expErrCode, e.Code)
			}
			if tc.expErr.wantReason && !googleapiErrContainsReason(e, tc.expErr.reason) {
				t.Errorf("Expected error to contain reason %s", tc.expErr.reason)
			}
		} else {
			t.Errorf("Expected error %v to be a googleapi error", err)
		}
	}
}

func TestListVolumePagination(t *testing.T) {
	testCases := []struct {
		name            string
		diskCount       int
		maxEntries      int32
		expectedEntries []int
	}{
		{
			name:            "no pagination (implicit)",
			diskCount:       325,
			expectedEntries: []int{325},
		},
		{
			name:            "no pagination (explicit)",
			diskCount:       2500,
			maxEntries:      2500,
			expectedEntries: []int{2500},
		},
		{
			name:            "pagination (implicit)",
			diskCount:       1327,
			expectedEntries: []int{500, 500, 327},
		},
		{
			name:            "pagination (explicit)",
			diskCount:       723,
			maxEntries:      200,
			expectedEntries: []int{200, 200, 200, 123},
		},
		{
			name:            "pagination (explicit)",
			diskCount:       3253,
			maxEntries:      1000,
			expectedEntries: []int{1000, 1000, 1000, 253},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup new driver each time so no interference
			var d []*gce.CloudDisk
			for i := 0; i < tc.diskCount; i++ {
				// Create diskCount dummy disks
				name := fmt.Sprintf("disk-%v", i)
				d = append(d, gce.CloudDiskFromV1(&compute.Disk{
					Name:     name,
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/project/zones/zone/disk/%s", name),
				}))
			}
			gceDriver := initGCEDriver(t, d, &GCEControllerServerArgs{})
			tok := ""
			for i, expectedEntry := range tc.expectedEntries {
				lvr := &csi.ListVolumesRequest{
					MaxEntries:    tc.maxEntries,
					StartingToken: tok,
				}
				resp, err := gceDriver.cs.ListVolumes(context.TODO(), lvr)
				if err != nil {
					t.Fatalf("Got error %v", err)
					return
				}

				if len(resp.Entries) != expectedEntry {
					t.Fatalf("Got %v entries, expected %v on call # %d", len(resp.Entries), expectedEntry, i+1)
				}

				tok = resp.NextToken
			}
			if len(tok) != 0 {
				t.Fatalf("Expected no more entries, but got NextToken in response: %s", tok)
			}
		})
	}
}

func TestListAttachedVolumePagination(t *testing.T) {
	testCases := []struct {
		name            string
		diskCount       int
		maxEntries      int32
		expectedEntries []int
	}{
		{
			name:            "no pagination (implicit)",
			diskCount:       325,
			expectedEntries: []int{325},
		},
		{
			name:            "no pagination (explicit)",
			diskCount:       2500,
			maxEntries:      2500,
			expectedEntries: []int{2500},
		},
		{
			name:            "pagination (implicit)",
			diskCount:       1327,
			expectedEntries: []int{500, 500, 327},
		},
		{
			name:            "pagination (explicit)",
			diskCount:       723,
			maxEntries:      200,
			expectedEntries: []int{200, 200, 200, 123},
		},
		{
			name:            "pagination (explicit)",
			diskCount:       3253,
			maxEntries:      1000,
			expectedEntries: []int{1000, 1000, 1000, 253},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup new driver each time so no interference
			var d []*gce.CloudDisk
			fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, d)
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			for i := 0; i < tc.diskCount; i++ {
				// Create diskCount dummy instances, each with a dynamically attached disk
				instanceName := fmt.Sprintf("instance-%v", i)
				diskName := fmt.Sprintf("pvc-%v", i)
				instance := compute.Instance{
					Name:     name,
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone, instanceName),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: diskName,
							Source:     fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, diskName),
						},
					},
				}
				fakeCloudProvider.InsertInstance(&instance, zone, instanceName)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fakeCloudProvider, &GCEControllerServerArgs{})
			// Use attached disks (instances.list) API
			gceDriver.cs.listVolumesConfig.UseInstancesAPIForPublishedNodes = true

			tok := ""
			for i, expectedEntry := range tc.expectedEntries {
				lvr := &csi.ListVolumesRequest{
					MaxEntries:    tc.maxEntries,
					StartingToken: tok,
				}
				resp, err := gceDriver.cs.ListVolumes(context.TODO(), lvr)
				if err != nil {
					t.Fatalf("Got error %v", err)
					return
				}

				if len(resp.Entries) != expectedEntry {
					t.Fatalf("Got %v entries, expected %v on call # %d", len(resp.Entries), expectedEntry, i+1)
				}

				tok = resp.NextToken
			}
			if len(tok) != 0 {
				t.Fatalf("Expected no more entries, but got NextToken in response: %s", tok)
			}
		})
	}
}

func TestListVolumeArgs(t *testing.T) {
	diskCount := 500
	testCases := []struct {
		name            string
		maxEntries      int32
		expectedEntries int
		expectedErr     bool
	}{
		{
			name:            "normal",
			expectedEntries: diskCount,
		},
		{
			name:            "fine amount of entries",
			maxEntries:      420,
			expectedEntries: 420,
		},
		{
			name:        "negative entries",
			maxEntries:  -1,
			expectedErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Setup new driver each time so no interference
			var d []*gce.CloudDisk
			for i := 0; i < diskCount; i++ {
				// Create 600 dummy disks
				name := fmt.Sprintf("disk-%v", i)
				d = append(d, gce.CloudDiskFromV1(&compute.Disk{
					Name:     name,
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/project/zones/zone/disk/%s", name),
				}))
			}
			gceDriver := initGCEDriver(t, d, &GCEControllerServerArgs{})
			lvr := &csi.ListVolumesRequest{
				MaxEntries: tc.maxEntries,
			}
			resp, err := gceDriver.cs.ListVolumes(context.TODO(), lvr)
			if tc.expectedErr && err == nil {
				t.Fatalf("Got no error when expecting an error")
			}
			if err != nil {
				if !tc.expectedErr {
					t.Fatalf("Got error %v, expecting none", err)
				}
				return
			}

			if len(resp.Entries) != tc.expectedEntries {
				t.Fatalf("Got %v entries, expected %v", len(resp.Entries), tc.expectedEntries)
			}
		})
	}
}

func TestListVolumeResponse(t *testing.T) {
	zone1 := "us-central1-a"
	zone2 := "us-central1-b"
	testCases := []struct {
		name            string
		disks           []compute.Disk
		instances       []compute.Instance
		expectedEntries []*csi.ListVolumesResponse_Entry
	}{
		{
			name: "unattached disk",
			disks: []compute.Disk{
				{
					Name:     "pv-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
				},
			},
			expectedEntries: []*csi.ListVolumesResponse_Entry{
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{},
					},
				},
			},
		},
		{
			name: "attached disk",
			disks: []compute.Disk{
				{
					Name:     "pv-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
				},
			},
			instances: []compute.Instance{
				{
					Name:     "node-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone, "node-1"),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: "pv-1",
							Source:     fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
						},
					},
				},
			},
			expectedEntries: []*csi.ListVolumesResponse_Entry{
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone, "node-1")},
					},
				},
			},
		},
		{
			name: "attached regional disk",
			disks: []compute.Disk{
				{
					Name:     "pv-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/disks/%s", project, region, "pv-1"),
				},
			},
			instances: []compute.Instance{
				{
					Name:     "node-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone, "node-1"),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: "pv-1",
							Source:     fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/regions/%s/disks/%s", project, region, "pv-1"),
						},
					},
				},
			},
			expectedEntries: []*csi.ListVolumesResponse_Entry{
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/regions/%s/disks/%s", project, region, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone, "node-1")},
					},
				},
			},
		},
		{
			name: "multi-zone attached disk",
			disks: []compute.Disk{
				{
					Name:     fmt.Sprintf("%s-pv-1", zone1),
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone1, "pv-1"),
					Labels:   map[string]string{constants.MultiZoneLabel: "true"},
				},
				{
					Name:     fmt.Sprintf("%s-pv-1", zone2),
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone2, "pv-1"),
					Labels:   map[string]string{constants.MultiZoneLabel: "true"},
				},
			},
			instances: []compute.Instance{
				{
					Name:     "node-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone1, "node-1"),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: "pv-1",
							Source:     fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone1, "pv-1"),
						},
					},
					Zone: zone1,
				},
				{
					Name:     "node-2",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone2, "node-2"),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: "pv-1",
							Source:     fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone2, "pv-1"),
						},
					},
					Zone: zone2,
				},
			},
			expectedEntries: []*csi.ListVolumesResponse_Entry{
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone1, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone1, "node-1")},
					},
				},
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone2, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone2, "node-2")},
					},
				},
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/zones/multi-zone/disks/%s", project, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{
							fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone1, "node-1"),
							fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone2, "node-2"),
						},
					},
				},
			},
		},
		{
			name: "attached disk with empty source",
			disks: []compute.Disk{
				{
					Name:     "pv-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
				},
			},
			instances: []compute.Instance{
				{
					Name:     "node-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone, "node-1"),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: "pv-1",
							Source:     fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
						},
						{
							DeviceName: "local-ssd-0",
							Source:     "", // Empty source link representing a scratch disk or confidential node disk
						},
					},
				},
			},
			expectedEntries: []*csi.ListVolumesResponse_Entry{
				{
					Volume: &csi.Volume{
						VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, "pv-1"),
					},
					Status: &csi.ListVolumesResponse_VolumeStatus{
						PublishedNodeIds: []string{fmt.Sprintf("projects/%s/zones/%s/instances/%s", project, zone, "node-1")},
					},
				},
			},
		},
		{
			name:  "only attached disk with empty source",
			disks: []compute.Disk{},
			instances: []compute.Instance{
				{
					Name:     "node-1",
					SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/instances/%s", project, zone, "node-1"),
					Disks: []*compute.AttachedDisk{
						{
							DeviceName: "local-ssd-0",
							Source:     "",
						},
					},
				},
			},
			expectedEntries: []*csi.ListVolumesResponse_Entry{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var d []*gce.CloudDisk
			for _, disk := range tc.disks {
				d = append(d, gce.CloudDiskFromV1(&disk))
			}
			fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, d)
			if err != nil {
			}
			for _, instance := range tc.instances {
				fakeCloudProvider.InsertInstance(&instance, instance.Zone, instance.Name)
			}
			// Setup new driver each time so no interference
			gceDriver := initGCEDriverWithCloudProvider(t, fakeCloudProvider, &GCEControllerServerArgs{})
			gceDriver.cs.multiZoneVolumeHandleConfig = MultiZoneVolumeHandleConfig{
				Enable: true,
			}

			resp, err := gceDriver.cs.ListVolumes(context.TODO(), &csi.ListVolumesRequest{})
			if err != nil {
				t.Fatalf("ListVolumes unexpected error: %v", err)
			}

			if diff := cmp.Diff(tc.expectedEntries, resp.Entries, cmp.Transformer("EntryToVolumeId", entryToVolumeId), cmpopts.SortSlices(less)); diff != "" {
				t.Errorf("ListVolumes: -want err, +got err\n%s", diff)
			}
		})
	}
}

func entryToVolumeId(e *csi.ListVolumesResponse_Entry) string {
	return e.Volume.VolumeId
}

func less(a, b fmt.Stringer) bool {
	return a.String() < b.String()
}

func TestCreateVolumeWithVolumeSourceFromSnapshot(t *testing.T) {
	testCases := []struct {
		name            string
		project         string
		volKey          *meta.Key
		snapshotType    string
		snapshotOnCloud bool
		expErrCode      codes.Code
	}{
		{
			name:            "success with data source of snapshot type",
			project:         "test-project",
			volKey:          meta.ZonalKey("my-disk", zone),
			snapshotType:    parameters.DiskSnapshotType,
			snapshotOnCloud: true,
		},
		{
			name:            "fail with data source of snapshot type that doesn't exist",
			project:         "test-project",
			volKey:          meta.ZonalKey("my-disk", zone),
			snapshotType:    parameters.DiskSnapshotType,
			snapshotOnCloud: false,
			expErrCode:      codes.NotFound,
		},
		{
			name:            "success with data source of snapshot type",
			project:         "test-project",
			volKey:          meta.ZonalKey("my-disk", zone),
			snapshotType:    parameters.DiskImageType,
			snapshotOnCloud: true,
		},
		{
			name:            "fail with data source of snapshot type that doesn't exist",
			project:         "test-project",
			volKey:          meta.ZonalKey("my-disk", zone),
			snapshotType:    parameters.DiskImageType,
			snapshotOnCloud: false,
			expErrCode:      codes.NotFound,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})

		snapshotParams, err := parameters.ExtractAndDefaultSnapshotParameters(nil, gceDriver.name, nil)
		if err != nil {
			t.Errorf("Got error extracting snapshot parameters: %v", err)
		}

		// Start Test
		var snapshotID string
		switch tc.snapshotType {
		case parameters.DiskSnapshotType:
			snapshotID = testSnapshotID
			if tc.snapshotOnCloud {
				gceDriver.cs.CloudProvider.CreateSnapshot(context.Background(), tc.project, tc.volKey, name, snapshotParams)
			}
		case parameters.DiskImageType:
			snapshotID = testImageID
			if tc.snapshotOnCloud {
				gceDriver.cs.CloudProvider.CreateImage(context.Background(), tc.project, tc.volKey, name, snapshotParams)
			}
		default:
			t.Errorf("Unknown snapshot type: %v", tc.snapshotType)
		}

		req := &csi.CreateVolumeRequest{
			Name:               "test-name",
			CapacityRange:      stdCapRange,
			VolumeCapabilities: stdVolCaps,
			VolumeContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{
						SnapshotId: snapshotID,
					},
				},
			},
		}

		resp, err := gceDriver.cs.CreateVolume(context.Background(), req)
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", serverError)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
			}
			continue
		}
		if tc.expErrCode != codes.OK {
			t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
		}

		// Make sure response has snapshot
		vol := resp.GetVolume()
		if vol.ContentSource == nil || vol.ContentSource.Type == nil || vol.ContentSource.GetSnapshot() == nil || vol.ContentSource.GetSnapshot().SnapshotId == "" {
			t.Fatalf("Expected volume content source to have snapshot ID, got none")
		}

	}
}

func TestCloningLocationRequirements(t *testing.T) {
	testSourceVolumeName := "test-volume-source-name"
	testZonalVolumeSourceID := fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, testSourceVolumeName)
	testRegionalVolumeSourceID := fmt.Sprintf("projects/%s/regions/%s/disks/%s", project, region, testSourceVolumeName)

	testCases := []struct {
		name                         string
		sourceVolumeID               string
		nilVolumeContentSource       bool
		reqParameters                map[string]string
		requestCapacityRange         *csi.CapacityRange
		cloneIsRegional              bool
		expectedLocationRequirements *locationRequirements
		expectedErr                  bool
	}{
		{
			name:                 "success zonal disk clone of zonal source disk",
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			reqParameters: map[string]string{
				parameters.ParameterKeyReplicationType: replicationTypeNone,
			},
			cloneIsRegional:              false,
			expectedLocationRequirements: &locationRequirements{srcVolRegion: region, srcVolZone: zone, srcIsRegional: false, cloneIsRegional: false},
			expectedErr:                  false,
		},
		{
			name:                 "success regional disk clone of regional source disk",
			sourceVolumeID:       testRegionalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			reqParameters: map[string]string{
				parameters.ParameterKeyReplicationType: replicationTypeRegionalPD,
			},
			cloneIsRegional:              true,
			expectedLocationRequirements: &locationRequirements{srcVolRegion: region, srcVolZone: "", srcIsRegional: true, cloneIsRegional: true},
			expectedErr:                  false,
		},
		{
			name:                 "success regional disk clone of zonal data source",
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			reqParameters: map[string]string{
				parameters.ParameterKeyType: parameters.DiskTypeHdHA,
			},
			cloneIsRegional:              true,
			expectedLocationRequirements: &locationRequirements{srcVolRegion: region, srcVolZone: zone, srcIsRegional: false, cloneIsRegional: true},
			expectedErr:                  false,
		},
		{
			name:                   "non-cloning CreateVolumeRequest",
			nilVolumeContentSource: true,
			requestCapacityRange:   stdCapRange,
			reqParameters: map[string]string{
				parameters.ParameterKeyReplicationType: replicationTypeRegionalPD,
			},
			cloneIsRegional:              true,
			expectedLocationRequirements: nil,
			expectedErr:                  false,
		},
		{
			name:                 "failure invalid volumeID",
			sourceVolumeID:       fmt.Sprintf("projects/%s/disks/%s", project, testSourceVolumeName),
			requestCapacityRange: stdCapRange,
			reqParameters: map[string]string{
				parameters.ParameterKeyReplicationType: replicationTypeNone,
			},
			cloneIsRegional:              false,
			expectedLocationRequirements: nil,
			expectedErr:                  true,
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		req := &csi.CreateVolumeRequest{
			Name:               name,
			CapacityRange:      tc.requestCapacityRange,
			VolumeCapabilities: stdVolCaps,
			Parameters:         tc.reqParameters,
			VolumeContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Volume{
					Volume: &csi.VolumeContentSource_VolumeSource{
						VolumeId: tc.sourceVolumeID,
					},
				},
			},
		}
		if tc.nilVolumeContentSource {
			req.VolumeContentSource = nil
		}

		locationRequirements, err := cloningLocationRequirements(req, tc.cloneIsRegional)

		if err != nil != tc.expectedErr {
			t.Fatalf("Got error %v, expected error %t", err, tc.expectedErr)
		}
		input := fmt.Sprintf("cloningLocationRequirements(%v, %v)", req, tc.cloneIsRegional)
		if fmt.Sprintf("%v", tc.expectedLocationRequirements) != fmt.Sprintf("%v", locationRequirements) {
			t.Fatalf("%s returned unexpected diff got: %v, want %v", input, locationRequirements, tc.expectedLocationRequirements)
		}
	}
}

func TestCreateVolumeWithVolumeSourceFromVolume(t *testing.T) {
	testSourceVolumeName := "test-volume-source-name"
	testCloneVolumeName := "test-volume-clone"
	testZonalVolumeSourceID := fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, testSourceVolumeName)
	testRegionalVolumeSourceID := fmt.Sprintf("projects/%s/regions/%s/disks/%s", project, region, testSourceVolumeName)
	testSecondZonalVolumeSourceID := fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, "different-zone1", testSourceVolumeName)
	zonalParams := map[string]string{
		parameters.ParameterKeyType: stdDiskType, parameters.ParameterKeyReplicationType: replicationTypeNone,
		parameters.ParameterKeyDiskEncryptionKmsKey: "encryption-key",
	}
	regionalParams := map[string]string{
		parameters.ParameterKeyType: stdDiskType, parameters.ParameterKeyReplicationType: replicationTypeRegionalPD,
		parameters.ParameterKeyDiskEncryptionKmsKey: "encryption-key",
	}
	requisiteTopology := []*csi.Topology{
		{
			Segments: map[string]string{constants.TopologyKeyZone: zone},
		},
		{
			Segments: map[string]string{constants.TopologyKeyZone: secondZone},
		},
	}

	requisiteAllRegionZonesTopology := []*csi.Topology{
		{
			Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakethirdzone"},
		},
		{
			Segments: map[string]string{constants.TopologyKeyZone: zone},
		},
		{
			Segments: map[string]string{constants.TopologyKeyZone: secondZone},
		},
	}

	prefTopology := []*csi.Topology{
		{
			Segments: map[string]string{constants.TopologyKeyZone: zone},
		},
		{
			Segments: map[string]string{constants.TopologyKeyZone: secondZone},
		},
	}

	testCases := []struct {
		name                 string
		volumeOnCloud        bool
		expErrCode           codes.Code
		expErrMsg            string
		sourceVolumeID       string
		reqParameters        map[string]string
		sourceReqParameters  map[string]string
		sourceCapacityRange  *csi.CapacityRange
		requestCapacityRange *csi.CapacityRange
		sourceTopology       *csi.TopologyRequirement
		requestTopology      *csi.TopologyRequirement
		enableStoragePools   bool
		expCloneKey          *meta.Key
		// Accessible topologies validates that the replica zones are valid for regional disk clones.
		expAccessibleTop []*csi.Topology
	}{

		{
			name:                 "success zonal -> zonal cloning, nil topology: immediate binding w/ no allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters:  zonalParams,
			// Source volume will be in the zone that is the first element of preferred topologies (country-region-zone)
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: nil,
			expCloneKey:     &meta.Key{Name: testCloneVolumeName, Zone: zone, Region: ""},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
			},
		},
		{
			name:                 "success zonal -> zonal cloning, req = allowedTopologies, pref = req w/ randomly selected zone as first element: immediate binding w/ allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters:  zonalParams,
			// Source volume will be in the zone that is the first element of preferred topologies (country-region-zone)
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: secondZone},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: zone},
					},
				},
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: zone, Region: ""},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
			},
		},
		{
			name:                 "success zonal -> zonal cloning, req = allowedTopologies, pref = req w/ src zone as first element: delayed binding w/ allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters:  zonalParams,
			// Source volume will be in the zone that is the first element of preferred topologies (country-region-zone)
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: zone, Region: ""},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
			},
		},
		{
			name:                 "fail cloning with storage pools",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			enableStoragePools:   true,
			reqParameters: map[string]string{
				parameters.ParameterKeyType:                 "hyperdisk-balanced",
				parameters.ParameterKeyReplicationType:      replicationTypeNone,
				parameters.ParameterKeyDiskEncryptionKmsKey: "encryption-key",
				parameters.ParameterKeyStoragePools:         "projects/test-project/zones/country-region-zone/storagePools/storagePool-1",
			},
			sourceReqParameters: zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			expErrCode: codes.InvalidArgument,
			expErrMsg:  "storage pools do not support disk clones",
		},
		{
			name:                 "success zonal -> zonal cloning, req = all zones in region, pref = req w/ src zone as first element: delayed binding without allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters:  zonalParams,
			// Source volume will be in the zone that is the first element of preferred topologies (country-region-zone)
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteAllRegionZonesTopology,
				Preferred: prefTopology,
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: zone, Region: ""},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
			},
		},
		{
			name:                 "success zonal -> regional cloning, nil topology: immediate binding w/ no allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: nil,
			expCloneKey:     &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success zonal -> regional cloning, req = allowedTopologies, pref = req w/ randomly selected zone as first element: immediate binding w/ allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: secondZone},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: zone},
					},
				},
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success zonal -> regional cloning, req = allowedTopologies, pref = req w/ src zone as first element: delayed binding w/ allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success zonal -> regional cloning, req = all zones in region, pref = req w/ src zone as first element: delayed binding without allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteAllRegionZonesTopology,
				Preferred: prefTopology,
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success regional -> regional cloning, nil topology: immediate binding w/ no allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testRegionalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  regionalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: nil,
			expCloneKey:     &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success regional -> regional cloning, req = allowedTopologies, pref = req w/ randomly selected zone as first element: immediate binding w/ allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testRegionalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  regionalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: secondZone},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: zone},
					},
				},
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success regional -> regional cloning, req = allowedTopologies, pref = req w/ src zone as first element: delayed binding w/ allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testRegionalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  regionalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "success regional -> regional cloning, req = all zones in region, pref = req w/ src zone as first element: delayed binding without allowedTopologies",
			volumeOnCloud:        true,
			sourceVolumeID:       testRegionalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  regionalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			expCloneKey: &meta.Key{Name: testCloneVolumeName, Zone: "", Region: "country-region"},
			expAccessibleTop: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "country-region-fakesecondzone"},
				},
			},
		},
		{
			name:                 "fail regional disk clone with no matching replica zone of zonal data source",
			volumeOnCloud:        true,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        regionalParams,
			sourceReqParameters:  zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "different-zone1"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "different-zone2"},
					},
				},
			},
		},
		{
			name:                 "fail zonal disk clone with different disk type",
			volumeOnCloud:        true,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters: map[string]string{
				parameters.ParameterKeyType: "different-type",
			},
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},
		{
			name:                 "fail zonal disk clone with different DiskEncryptionKMSKey",
			volumeOnCloud:        true,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters: map[string]string{
				parameters.ParameterKeyType: stdDiskType, parameters.ParameterKeyReplicationType: replicationTypeNone,
				parameters.ParameterKeyDiskEncryptionKmsKey: "different-encryption-key",
			},
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},
		{
			name:                 "fail zonal disk clone with different zone",
			volumeOnCloud:        true,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testSecondZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters:  zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "different-zone1"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "different-zone2"},
					},
				},
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},
		{
			name:                 "fail zonal disk clone of regional data source",
			volumeOnCloud:        true,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testRegionalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        zonalParams,
			sourceReqParameters:  regionalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},

		{
			name:                 "fail zonal source disk does not exist",
			volumeOnCloud:        false,
			expErrCode:           codes.NotFound,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        stdParams,
			sourceReqParameters:  stdParams,
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},
		{
			name:                 "fail invalid source disk volume id format",
			volumeOnCloud:        false,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testZonalVolumeSourceID + "/invalid/format",
			requestCapacityRange: stdCapRange,
			sourceCapacityRange:  stdCapRange,
			reqParameters:        stdParams,
			sourceReqParameters:  stdParams,
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},
		{
			name:                 "fail zonal disk clone with smaller disk capacity",
			volumeOnCloud:        true,
			expErrCode:           codes.InvalidArgument,
			sourceVolumeID:       testZonalVolumeSourceID,
			requestCapacityRange: stdCapRange,
			sourceCapacityRange: &csi.CapacityRange{
				RequiredBytes: common.GbToBytes(40),
			},
			reqParameters:       zonalParams,
			sourceReqParameters: zonalParams,
			sourceTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
			requestTopology: &csi.TopologyRequirement{
				Requisite: requisiteTopology,
				Preferred: prefTopology,
			},
		},
	}

	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})
		gceDriver.cs.enableStoragePools = tc.enableStoragePools

		req := &csi.CreateVolumeRequest{
			Name:               testCloneVolumeName,
			CapacityRange:      tc.requestCapacityRange,
			VolumeCapabilities: stdVolCaps,
			Parameters:         tc.reqParameters,
			VolumeContentSource: &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Volume{
					Volume: &csi.VolumeContentSource_VolumeSource{
						VolumeId: tc.sourceVolumeID,
					},
				},
			},
			AccessibilityRequirements: tc.requestTopology,
		}

		sourceVolumeRequest := &csi.CreateVolumeRequest{
			Name:                      testSourceVolumeName,
			CapacityRange:             tc.sourceCapacityRange,
			VolumeCapabilities:        stdVolCaps,
			Parameters:                tc.sourceReqParameters,
			AccessibilityRequirements: tc.sourceTopology,
		}

		if tc.volumeOnCloud {
			// Create the source volume.
			sourceVolume, _ := gceDriver.cs.CreateVolume(context.Background(), sourceVolumeRequest)
			req.VolumeContentSource = &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Volume{
					Volume: &csi.VolumeContentSource_VolumeSource{
						VolumeId: sourceVolume.GetVolume().VolumeId,
					},
				},
			}
		}

		resp, err := gceDriver.cs.CreateVolume(context.Background(), req)
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", serverError)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
			}
			if tc.expErrMsg != "" && !strings.Contains(err.Error(), tc.expErrMsg) {
				t.Fatalf("Got error: %v, expected error: %v", err.Error(), tc.expErrMsg)
			}
			continue
		}
		if tc.expErrCode != codes.OK {
			t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
		}

		// Make sure the response has the source volume.
		respVolume := resp.GetVolume()
		if respVolume.ContentSource == nil || respVolume.ContentSource.Type == nil ||
			respVolume.ContentSource.GetVolume() == nil || respVolume.ContentSource.GetVolume().VolumeId == "" {
			t.Fatalf("Expected volume content source to have volume ID, got none")
		}
		// Validate that the cloned volume is in the region/zone that we expect
		cloneVolID := respVolume.VolumeId
		_, cloneVolKey, err := common.VolumeIDToKey(cloneVolID)
		if err != nil {
			t.Fatalf("failed to get key from volume id %q: %v", cloneVolID, err)
		}
		if cloneVolKey.String() != tc.expCloneKey.String() {
			t.Fatalf("got clone volume key: %q, expected clone volume key: %q", cloneVolKey.String(), tc.expCloneKey.String())
		}
		if !accessibleTopologiesEqual(respVolume.AccessibleTopology, tc.expAccessibleTop) {
			t.Fatalf("got accessible topology: %q, expected accessible topology: %q", fmt.Sprintf("%+v", respVolume.AccessibleTopology), fmt.Sprintf("%+v", tc.expAccessibleTop))

		}
	}
}

func sortTopologies(in []*csi.Topology) {
	sort.Slice(in, func(i, j int) bool {
		return in[i].Segments[constants.TopologyKeyZone] < in[j].Segments[constants.TopologyKeyZone]
	})
}

func accessibleTopologiesEqual(got []*csi.Topology, expected []*csi.Topology) bool {
	sortTopologies(got)
	sortTopologies(expected)
	return fmt.Sprintf("%+v", got) == fmt.Sprintf("%+v", expected)
}

func TestCreateVolumeRandomRequisiteTopology(t *testing.T) {
	req := &csi.CreateVolumeRequest{
		Name:               "test-name",
		CapacityRange:      stdCapRange,
		VolumeCapabilities: stdVolCaps,
		Parameters:         map[string]string{"type": stdDiskType},
		AccessibilityRequirements: &csi.TopologyRequirement{
			Requisite: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
				},
			},
		},
	}

	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})

	tZones := map[string]bool{}
	// Start Test
	for i := 0; i < 25; i++ {
		resp, err := gceDriver.cs.CreateVolume(context.Background(), req)
		if err != nil {
			t.Fatalf("CreateVolume did not expect error, but got %v", err)
		}
		tZone, ok := resp.GetVolume().GetAccessibleTopology()[0].GetSegments()[constants.TopologyKeyZone]
		if !ok {
			t.Fatalf("Could not find topology zone in response")
		}
		tZones[tZone] = true
	}
	// We expect that we should have picked all 3 topology zones here
	if len(tZones) != 3 {
		t.Fatalf("Expected all 3 topology zones to be rotated through, got only: %v", tZones)
	}
}

func createZonalCloudDisk(name string) *gce.CloudDisk {
	return gce.CloudDiskFromV1(&compute.Disk{
		Name:     name,
		SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/project/zones/zone/name/%s", name),
	})
}

func createZonalCloudDiskWithZone(name, zone string) *gce.CloudDisk {
	return gce.CloudDiskFromV1(&compute.Disk{
		Name:     name,
		SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/project/zones/zone/name/%s", name),
		Zone:     zone,
	})
}

func TestDeleteVolume(t *testing.T) {
	testCases := []struct {
		name      string
		seedDisks []*gce.CloudDisk
		req       *csi.DeleteVolumeRequest
		expErr    bool
	}{
		{
			name: "valid",
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			req: &csi.DeleteVolumeRequest{
				VolumeId: testVolumeID,
			},
		},
		{
			name: "invalid id",
			req: &csi.DeleteVolumeRequest{
				VolumeId: testVolumeID + "/foo",
			},
			expErr: false,
		},
		{
			name: "repairable ID",
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk(name),
			},
			req: &csi.DeleteVolumeRequest{
				VolumeId: common.GenerateUnderspecifiedVolumeID(name, true /* isZonal */),
			},
			expErr: false,
		},
		{
			name: "non-repairable ID (invalid)",
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDisk("nottherightname"),
			},
			req: &csi.DeleteVolumeRequest{
				VolumeId: common.GenerateUnderspecifiedVolumeID(name, true /* isZonal */),
			},
			expErr: false,
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		gceDriver := initGCEDriver(t, tc.seedDisks, &GCEControllerServerArgs{})

		_, err := gceDriver.cs.DeleteVolume(context.Background(), tc.req)
		if err == nil && tc.expErr {
			t.Errorf("Expected error but got none")
		}
		if err != nil && !tc.expErr {
			t.Errorf("Did not expect error but got: %v", err)
		}

		if err != nil {
			continue
		}

	}
}

func TestMultiZoneDeleteVolume(t *testing.T) {
	testCases := []struct {
		name      string
		seedDisks []*gce.CloudDisk
		req       *csi.DeleteVolumeRequest
		expErr    bool
	}{
		{
			name: "single-zone",
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDiskWithZone(name, zone),
			},
			req: &csi.DeleteVolumeRequest{
				VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, constants.MultiZoneValue, name),
			},
		},
		{
			name: "multi-zone",
			seedDisks: []*gce.CloudDisk{
				createZonalCloudDiskWithZone(name, zone),
				createZonalCloudDiskWithZone(name, secondZone),
			},
			req: &csi.DeleteVolumeRequest{
				VolumeId: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, constants.MultiZoneValue, name),
			},
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		// Setup new driver each time so no interference
		fcp, err := gce.CreateFakeCloudProvider(project, zone, tc.seedDisks)
		if err != nil {
			t.Fatalf("Failed to create fake cloud provider: %v", err)
		}
		// Setup new driver each time so no interference
		gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})
		gceDriver.cs.multiZoneVolumeHandleConfig.DiskTypes = []string{"hyperdisk-ml"}
		gceDriver.cs.multiZoneVolumeHandleConfig.Enable = true
		_, err = gceDriver.cs.DeleteVolume(context.Background(), tc.req)
		if err == nil && tc.expErr {
			t.Errorf("Expected error but got none")
		}
		if err != nil && !tc.expErr {
			t.Errorf("Did not expect error but got: %v", err)
		}

		disks, _, _ := fcp.ListDisks(context.TODO(), []googleapi.Field{})
		if len(disks) > 0 {
			t.Errorf("Expected all disks to be deleted. Got: %v", disks)
		}

		if err != nil {
			continue
		}
	}
}

func TestGetRequestCapacity(t *testing.T) {
	testCases := []struct {
		name     string
		capRange *csi.CapacityRange
		expCap   int64
		expErr   bool
	}{
		{
			name:     "nil cap range",
			capRange: nil,
			expCap:   MinimumVolumeSizeInBytes,
		},
		{
			name: "success: required below min",
			capRange: &csi.CapacityRange{
				RequiredBytes: MinimumVolumeSizeInBytes - 1,
			},
			expCap: MinimumVolumeSizeInBytes,
		},
		{
			name: "success: required equals min",
			capRange: &csi.CapacityRange{
				RequiredBytes: MinimumVolumeSizeInBytes,
			},
			expCap: MinimumVolumeSizeInBytes,
		},
		{
			name: "success: required above min",
			capRange: &csi.CapacityRange{
				RequiredBytes: MinimumVolumeSizeInBytes + 1,
			},
			expCap: MinimumVolumeSizeInBytes + 1,
		},
		{
			name: "fail: limit below min",
			capRange: &csi.CapacityRange{
				LimitBytes: MinimumVolumeSizeInBytes - 1,
			},
			expErr: true,
		},
		{
			name: "success: limit equal min",
			capRange: &csi.CapacityRange{
				LimitBytes: MinimumVolumeSizeInBytes,
			},
			expCap: MinimumVolumeSizeInBytes,
		},
		{
			name: "success: limit above min",
			capRange: &csi.CapacityRange{
				LimitBytes: MinimumVolumeSizeInBytes + 1,
			},
			expCap: MinimumVolumeSizeInBytes,
		},
		{
			name: "success: fully specified both above min",
			capRange: &csi.CapacityRange{
				RequiredBytes: common.GbToBytes(20),
				LimitBytes:    common.GbToBytes(50),
			},
			expCap: common.GbToBytes(20),
		},
		{
			name: "success: fully specified required below min",
			capRange: &csi.CapacityRange{
				RequiredBytes: MinimumVolumeSizeInBytes - 1,
				LimitBytes:    common.GbToBytes(50),
			},
			expCap: MinimumVolumeSizeInBytes,
		},
		{
			name: "success: fully specified both below min",
			capRange: &csi.CapacityRange{
				RequiredBytes: MinimumVolumeSizeInBytes - 2,
				LimitBytes:    MinimumVolumeSizeInBytes - 1,
			},
			expErr: true,
		},
		{
			name: "fail: limit less than required",
			capRange: &csi.CapacityRange{
				RequiredBytes: common.GbToBytes(50),
				LimitBytes:    common.GbToBytes(20),
			},
			expErr: true,
		},
		{
			name: "fail: limit less than required below min",
			capRange: &csi.CapacityRange{
				RequiredBytes: MinimumVolumeSizeInBytes - 2,
				LimitBytes:    MinimumVolumeSizeInBytes - 3,
			},
			expErr: true,
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)

		gotCap, err := getRequestCapacity(tc.capRange)
		if err == nil && tc.expErr {
			t.Fatalf("Expected error but got none")
		}
		if err != nil && !tc.expErr {
			t.Fatalf("Did not expect error but got: %v", err)
		}

		if err != nil {
			continue
		}

		if gotCap != tc.expCap {
			t.Fatalf("Got capacity: %v, expected: %v", gotCap, tc.expCap)
		}
	}
}

func TestDiskIsAttached(t *testing.T) {
	testCases := []struct {
		name        string
		deviceName  string
		instance    *compute.Instance
		expAttached bool
	}{
		{
			name:       "normal-attached",
			deviceName: "test-disk",
			instance: &compute.Instance{
				Disks: []*compute.AttachedDisk{
					{
						DeviceName: "test-disk",
					},
				},
			},
			expAttached: true,
		},
		{
			name:       "normal-not-attached",
			deviceName: "test-disk",
			instance: &compute.Instance{
				Disks: []*compute.AttachedDisk{
					{
						DeviceName: "not-the-test-disk",
					},
				},
			},
			expAttached: false,
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		if attached := diskIsAttached(tc.deviceName, tc.instance); attached != tc.expAttached {
			t.Errorf("Expected disk attached to be %v, but got %v", tc.expAttached, attached)
		}
	}
}

func TestDiskIsAttachedAndCompatible(t *testing.T) {
	testCases := []struct {
		name        string
		deviceName  string
		instance    *compute.Instance
		mode        string
		expAttached bool
		expErr      bool
	}{
		{
			name:       "normal-attached",
			deviceName: "test-disk",
			instance: &compute.Instance{
				Disks: []*compute.AttachedDisk{
					{
						DeviceName: "test-disk",
						Mode:       "test-mode",
					},
				},
			},
			mode:        "test-mode",
			expAttached: true,
		},
		{
			name:       "normal-not-attached",
			deviceName: "test-disk",
			instance: &compute.Instance{
				Disks: []*compute.AttachedDisk{
					{
						DeviceName: "not-the-test-disk",
						Mode:       "test-mode",
					},
				},
			},
			mode:        "test-mode",
			expAttached: false,
		},
		{
			name:       "incompatible mode",
			deviceName: "test-disk",
			instance: &compute.Instance{
				Disks: []*compute.AttachedDisk{
					{
						DeviceName: "test-disk",
						Mode:       "test-mode",
					},
				},
			},
			mode:        "random-mode",
			expAttached: true,
			expErr:      true,
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		attached, err := diskIsAttachedAndCompatible(tc.deviceName, tc.instance, nil, tc.mode)
		if err != nil && !tc.expErr {
			t.Errorf("Did not expect error but got: %v", err)
		}
		if err == nil && tc.expErr {
			t.Errorf("Expected error but got none")
		}
		if attached != tc.expAttached {
			t.Errorf("Expected disk attached to be %v, but got %v", tc.expAttached, attached)
		}
	}
}

func TestGetZonesFromTopology(t *testing.T) {
	testCases := []struct {
		name     string
		topology []*csi.Topology
		expZones sets.String
		expErr   bool
	}{
		{
			name: "success: normal",
			topology: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone"},
				},
			},
			expZones: sets.NewString([]string{"test-zone"}...),
		},
		{
			name: "success: multiple topologies",
			topology: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone2"},
				},
			},
			expZones: sets.NewString([]string{"test-zone", "test-zone2"}...),
		},
		{
			name: "fail: wrong key",
			topology: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone2"},
				},
				{
					Segments: map[string]string{"fake-key": "fake-value"},
				},
			},
			expErr: true,
		},
		{
			name: "success: duplicate",
			topology: []*csi.Topology{
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone"},
				},
				{
					Segments: map[string]string{constants.TopologyKeyZone: "test-zone"},
				},
			},
			expZones: sets.NewString([]string{"test-zone"}...),
		},
		{
			name:     "success: empty",
			topology: []*csi.Topology{},
			expZones: sets.NewString(),
		},
		{
			name:     "success: no topology",
			expZones: sets.NewString(),
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		gotZones, err := getZonesFromTopology(tc.topology)
		if err != nil && !tc.expErr {
			t.Errorf("Did not expect error but got: %v", err)
		}
		if err == nil && tc.expErr {
			t.Errorf("Expected error but got none")
		}

		gotZonesSet := sets.NewString(gotZones...)
		if !gotZonesSet.Equal(tc.expZones) {
			t.Errorf("Expected zones: %v, instead got: %v", tc.expZones, gotZonesSet)
		}
	}
}

func TestPickZonesInRegion(t *testing.T) {
	testCases := []struct {
		name     string
		region   string
		zones    []string
		expZones []string
	}{
		{
			name:     "all zones in region",
			region:   "us-central1",
			zones:    []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			expZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			name:     "removes zones not in region",
			region:   "us-central1",
			zones:    []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-east1-a, us-west1-a"},
			expZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			name:     "region not in zones",
			region:   "us-west1",
			zones:    []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			expZones: []string{},
		},
		{
			name:     "empty zones",
			region:   "us-central1",
			zones:    []string{},
			expZones: []string{},
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		gotZones := pickZonesInRegion(tc.region, tc.zones)
		if !sets.NewString(gotZones...).Equal(sets.NewString(tc.expZones...)) {
			t.Errorf("Got zones: %v, expected: %v", gotZones, tc.expZones)
		}
	}
}

func TestPrependZone(t *testing.T) {
	testCases := []struct {
		name     string
		zone     string
		zones    []string
		expZones []string
	}{
		{
			name:     "zone already at index 0",
			zone:     "us-central1-a",
			zones:    []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			expZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			name:     "zone at index 1",
			zone:     "us-central1-b",
			zones:    []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			expZones: []string{"us-central1-b", "us-central1-a", "us-central1-c"},
		},
		{
			name:     "zone not in zones",
			zone:     "us-central1-f",
			zones:    []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			expZones: []string{"us-central1-f", "us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			name:     "empty zones",
			zone:     "us-central1-a",
			zones:    []string{},
			expZones: []string{"us-central1-a"},
		},
	}
	for _, tc := range testCases {
		t.Logf("test case: %s", tc.name)
		gotZones := prependZone(tc.zone, tc.zones)
		if !zonesEqual(gotZones, tc.expZones) {
			t.Errorf("Got zones: %v, expected: %v", gotZones, tc.expZones)
		}
	}
}

func TestPickZonesFromTopology(t *testing.T) {
	testCases := []struct {
		name                   string
		top                    *csi.TopologyRequirement
		locReq                 *locationRequirements
		numZones               int
		fallbackRequisiteZones []string
		expZones               []string
		expErr                 bool
	}{
		{
			name: "success: preferred",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
				},
			},
			numZones: 2,
			expZones: []string{"topology-zone2", "topology-zone3"},
		},
		{
			name: "success: preferred, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:none]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-a", srcIsRegional: false, cloneIsRegional: false},
			numZones: 1,
			expZones: []string{"us-central1-a"},
		},
		{
			name: "success: requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:regional-pd]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-f"},
					},
				},
				Preferred: []*csi.Topology{},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-c", srcIsRegional: false, cloneIsRegional: true},
			numZones: 2,
			expZones: []string{"us-central1-c", "us-central1-f"},
		},
		{
			name: "success: preferred and requisite",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone5"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone6"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
				},
			},
			numZones: 5,
			expZones: []string{"topology-zone2", "topology-zone3", "topology-zone1", "topology-zone5", "topology-zone6"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:regional-pd, cloneReplicationType:regional-pd]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-d"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-f"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-west1-a"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-east1-a"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-a", srcIsRegional: true, cloneIsRegional: true},
			numZones: 5,
			expZones: []string{"us-central1-b", "us-central1-a", "us-central1-c", "us-central1-d", "us-central1-f"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:regional-pd]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-d"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-f"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-west1-a"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-east1-a"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-a", srcIsRegional: false, cloneIsRegional: true},
			numZones: 5,
			expZones: []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-d", "us-central1-f"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:regional-pd], 3 zones {a, b, c}",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-f"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-a", srcIsRegional: false, cloneIsRegional: true},
			numZones: 3,
			expZones: []string{"us-central1-a", "us-central1-c", "us-central1-b"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:regional-pd], 3 zones {b, c, f}",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-f"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-b", srcIsRegional: false, cloneIsRegional: true},
			numZones: 3,
			expZones: []string{"us-central1-b", "us-central1-c", "us-central1-f"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:regional-pd], fallback topologies specified but unused",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
			fallbackRequisiteZones: []string{"us-central1-a", "us-central1-f", "us-central1-g"},
			locReq:                 &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-a", srcIsRegional: false, cloneIsRegional: true},
			numZones:               2,
			expZones:               []string{"us-central1-a", "us-central1-b"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:none, cloneReplicationType:regional-pd], fallback topologies specified",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-west1-b"},
					},
				},
			},
			fallbackRequisiteZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			locReq:                 &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-b", srcIsRegional: false, cloneIsRegional: true},
			numZones:               2,
			expZones:               []string{"us-central1-b", "us-central1-c"},
		},
		{
			name: "success: preferred and requisite, locationRequirements[region:us-central1, zone:us-central1-a, srcReplicationType:regional-pd, cloneReplicationType:regional-pd], fallback topologies specified",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{},
				Preferred: []*csi.Topology{
					// This is a bit contrived, a real regional PD should have two zones
					// This only has one, so we can test that a second is pulled from
					// fallbackRequisiteZones.
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
			},
			fallbackRequisiteZones: []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f"},
			locReq:                 &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-b", srcIsRegional: true, cloneIsRegional: true},
			numZones:               2,
			expZones:               []string{"us-central1-b", "us-central1-c"},
		},
		{
			name: "success: preferred and requisite, fallback topologies specified",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
			},
			fallbackRequisiteZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			numZones:               2,
			expZones:               []string{"us-central1-b", "us-central1-c"},
		},
		{
			name: "fail: not enough topologies",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
				},
			},
			numZones: 4,
			expErr:   true,
		},
		{
			name: "fail: not enough topologies, fallback topologies specified",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
			fallbackRequisiteZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
			numZones:               4,
			expErr:                 true,
		},
		{
			name: "fail: no topologies that match locationRequirment, locationRequirements[region:us-east1, zone:us-east1-a, replicationType:none]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-east1", srcVolZone: "us-east1-a", cloneIsRegional: false},
			numZones: 1,
			expErr:   true,
		},
		{
			name: "fail: no topologies that match locationRequirment, locationRequirements[region:us-east1, zone:us-east1-a, replicationType:regional-pd]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-east1", srcVolZone: "us-east1-a", cloneIsRegional: true},
			numZones: 2,
			expErr:   true,
		},
		{
			name: "fail: not enough topologies, locationRequirements[region:us-central1, zone:us-central1-a, replicationType:regional-pd]",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
				Preferred: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
				},
			},
			locReq:   &locationRequirements{srcVolRegion: "us-central1", srcVolZone: "us-central1-a", cloneIsRegional: true},
			numZones: 4,
			expErr:   true,
		},
		{
			name: "success: only requisite, all zones",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-c"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
					},
				},
			},
			numZones: 3,
			expZones: []string{"us-central1-b", "us-central1-c", "us-central1-a"},
		},
		{
			name: "success: only requisite",
			top: &csi.TopologyRequirement{
				Requisite: []*csi.Topology{
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone3"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone1"},
					},
					{
						Segments: map[string]string{constants.TopologyKeyZone: "topology-zone2"},
					},
				},
			},
			numZones: 3,
			expZones: []string{"topology-zone2", "topology-zone3", "topology-zone1"},
		},
	}
	for _, tc := range testCases {
		// Apply a deterministic seed to make the test that calls rand.Intn stable.
		rand.Seed(8)
		t.Logf("test case: %s", tc.name)
		gotZones, err := pickZonesFromTopology(tc.top, tc.numZones, tc.locReq, tc.fallbackRequisiteZones)
		if err != nil && !tc.expErr {
			t.Errorf("got error: %v, but did not expect error", err)
		}
		if err == nil && tc.expErr {
			t.Errorf("got no error, but expected error")
		}
		if !zonesEqual(gotZones, tc.expZones) {
			t.Errorf("Expected zones: %v, but got: %v", tc.expZones, gotZones)
		}
	}
}

func zonesEqual(gotZones, expectedZones []string) bool {
	if len(gotZones) != len(expectedZones) {
		return false
	}
	gotSet := make(map[string]bool)
	for _, zone := range gotZones {
		gotSet[zone] = true
	}
	for _, zone := range expectedZones {
		if !gotSet[zone] {
			return false
		}
	}
	return true
}

func TestVolumeOperationConcurrency(t *testing.T) {
	readyToExecute := make(chan chan gce.Signal, 1)
	gceDriver := initBlockingGCEDriver(t, []*gce.CloudDisk{
		createZonalCloudDisk(name + "1"),
		createZonalCloudDisk(name + "2"),
	}, readyToExecute)
	cs := gceDriver.cs

	vol1CreateSnapshotAReq := &csi.CreateSnapshotRequest{
		Name:           name + "1A",
		SourceVolumeId: testVolumeID + "1",
	}
	vol1CreateSnapshotBReq := &csi.CreateSnapshotRequest{
		Name:           name + "1B",
		SourceVolumeId: testVolumeID + "1",
	}
	vol2CreateSnapshotReq := &csi.CreateSnapshotRequest{
		Name:           name + "2",
		SourceVolumeId: testVolumeID + "2",
	}

	runRequest := func(req *csi.CreateSnapshotRequest) <-chan error {
		response := make(chan error)
		go func() {
			_, err := cs.CreateSnapshot(context.Background(), req)
			t.Log(err)
			response <- err
		}()
		return response
	}

	// Start first valid request vol1CreateSnapshotA and block until it reaches the CreateSnapshot
	vol1CreateSnapshotAResp := runRequest(vol1CreateSnapshotAReq)
	execVol1CreateSnapshotA := <-readyToExecute

	// Start vol1CreateSnapshotB and allow it to execute to completion. Then check for Aborted error.
	// If a non Abort error is received or if the operation was started, then there is a problem
	// with volume locking
	vol1CreateSnapshotBResp := runRequest(vol1CreateSnapshotBReq)
	select {
	case err := <-vol1CreateSnapshotBResp:
		if err != nil {
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from err: %v", err)
			}
			if serverError.Code() != codes.Aborted {
				t.Errorf("Expected error code: %v, got: %v. err : %v", codes.Aborted, serverError.Code(), err)
			}
		} else {
			t.Errorf("Expected error: %v, got no error", codes.Aborted)
		}
	case <-readyToExecute:
		t.Errorf("The operation for vol1CreateSnapshotB should have been aborted, but was started")
	}

	// Start vol2CreateSnapshot and allow it to execute to completion. Then check for success.
	vol2CreateSnapshotResp := runRequest(vol2CreateSnapshotReq)
	execVol2CreateSnapshot := <-readyToExecute
	execVol2CreateSnapshot <- gce.Signal{}
	if err := <-vol2CreateSnapshotResp; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}

	// To clean up, allow the vol1CreateSnapshotA to complete
	execVol1CreateSnapshotA <- gce.Signal{}
	if err := <-vol1CreateSnapshotAResp; err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestCreateVolumeDiskReady(t *testing.T) {
	// Define test cases
	testCases := []struct {
		name       string
		diskStatus string
		req        *csi.CreateVolumeRequest
		expVol     *csi.Volume
		expErrCode codes.Code
	}{
		{
			name:       "disk status RESTORING",
			diskStatus: "RESTORING",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expErrCode: codes.Internal,
		},
		{
			name:       "disk status CREATING",
			diskStatus: "CREATING",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expErrCode: codes.Internal,
		},
		{
			name:       "disk status DELETING",
			diskStatus: "DELETING",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expErrCode: codes.Internal,
		},
		{
			name:       "disk status FAILED",
			diskStatus: "FAILED",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expErrCode: codes.Internal,
		},
		{
			name:       "success default",
			diskStatus: "READY",
			req: &csi.CreateVolumeRequest{
				Name:               "test-name",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         stdParams,
			},
			expVol: &csi.Volume{
				CapacityBytes:      common.GbToBytes(20),
				VolumeId:           testVolumeID,
				VolumeContext:      nil,
				AccessibleTopology: stdTopology,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fcp, err := gce.CreateFakeCloudProvider(project, zone, nil)
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}

			// Setup hook to create new disks with given status.
			fcp.UpdateDiskStatus(tc.diskStatus)
			// Setup new driver each time so no interference
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})

			// Start Test
			resp, err := gceDriver.cs.CreateVolume(context.Background(), tc.req)
			if err != nil {
				serverError, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from err: %v", serverError)
				}
				if serverError.Code() != tc.expErrCode {
					t.Fatalf("Expected error code: %v, got: %v. err : %v", tc.expErrCode, serverError.Code(), err)
				}
				return
			}
			if tc.expErrCode != codes.OK {
				t.Fatalf("Expected error: %v, got no error", tc.expErrCode)
			}

			vol := resp.GetVolume()
			if diff := cmp.Diff(vol, tc.expVol, protocmp.Transform()); diff != "" {
				t.Errorf("unexpected diff (-vol, +expVol): \n%s", diff)
			}
		})
	}
}

type backoffDriverConfig struct {
	mockMissingInstance bool
	mockMissingDisk     bool

	clock          *clock.FakeClock
	attachedDisks  []*compute.AttachedDisk
	readyToExecute chan chan gce.Signal
}

func newFakeCSIErrorBackoff(tc *clock.FakeClock) *csiErrorBackoff {
	backoff := flowcontrol.NewFakeBackOff(errorBackoffInitialDuration, errorBackoffMaxDuration, tc)
	return &csiErrorBackoff{
		backoff:    backoff,
		errorCodes: make(map[csiErrorBackoffId]codes.Code),
	}
}

func TestControllerUnpublishBackoff(t *testing.T) {
	for desc, tc := range map[string]struct {
		config *backoffDriverConfig
	}{
		"success": {},
		"missing instance": {
			config: &backoffDriverConfig{
				mockMissingInstance: true,
			},
		},
	} {
		t.Run(desc, func(t *testing.T) {
			if tc.config == nil {
				tc.config = &backoffDriverConfig{}
			}
			tc.config.clock = clock.NewFakeClock(time.Now())
			tc.config.attachedDisks = []*compute.AttachedDisk{{DeviceName: name}}
			tc.config.readyToExecute = make(chan chan gce.Signal)
			driver := backoffDriver(t, tc.config)

			backoffId := driver.cs.errorBackoff.backoffId(testNodeID, testVolumeID)
			step := 1 * time.Millisecond

			runUnpublishRequest := func(req *csi.ControllerUnpublishVolumeRequest, reportError bool) error {
				response := make(chan error)
				go func() {
					_, err := driver.cs.ControllerUnpublishVolume(context.Background(), req)
					response <- err
				}()
				go func() {
					executeChan := <-tc.config.readyToExecute
					executeChan <- gce.Signal{ReportError: reportError}
				}()
				return <-response
			}

			// Mock an active backoff condition on the node.
			driver.cs.errorBackoff.next(backoffId, codes.Unavailable)

			tc.config.clock.Step(step)
			// A requst for a a different volume should succeed. This volume is not
			// mounted on the node, so no GCE call will be made (ie, runUnpublishRequest
			// doesn't need to be called, the request can be called directly).
			differentUnpubReq := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: testVolumeID + "-different",
				NodeId:   testNodeID,
			}
			if _, err := driver.cs.ControllerUnpublishVolume(context.Background(), differentUnpubReq); err != nil {
				t.Errorf("expected no error on different unpublish, got %v", err)
			}

			unpubreq := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: testVolumeID,
				NodeId:   testNodeID,
			}
			// For the first 199 ms, the backoff condition is true. All controller publish
			// request will be denied with the same unavailable error code as was set on
			// the original error.
			for i := 0; i < 199; i++ {
				var err error
				_, err = driver.cs.ControllerUnpublishVolume(context.Background(), unpubreq)
				if !isUnavailableError(err) {
					t.Errorf("unexpected error %v", err)
				}
				tc.config.clock.Step(step)
			}

			// At the 200th millisecond, the backoff condition is no longer true. The driver should return a success code, and the backoff condition should be cleared.
			if tc.config.mockMissingInstance {
				_, err := driver.cs.ControllerUnpublishVolume(context.Background(), unpubreq)
				if err != nil {
					t.Errorf("unexpected error %v", err)
				}
				// Driver is expected to remove the node key from the backoff map.
				t1 := driver.cs.errorBackoff.backoff.Get(string(backoffId))
				if t1 != 0 {
					t.Error("unexpected delay")
				}
				return
			}

			// Mock an error. This will produce an Internal error, which is different from
			// the default error and what's used in the failure above, so that the correct
			// error code can be confirmed.
			if err := runUnpublishRequest(unpubreq, true); err == nil {
				t.Errorf("expected error")
			}

			// The above failure should cause driver to call backoff.next() again and a
			// backoff duration of 400 ms duration is set starting at the 200th
			// millisecond.  For the 200-599 ms, the backoff condition is true, with an
			// internal error this time, and new controller publish requests will be
			// denied.
			for i := 0; i < 399; i++ {
				tc.config.clock.Step(step)
				var err error
				_, err = driver.cs.ControllerUnpublishVolume(context.Background(), unpubreq)
				if !isInternalError(err) {
					t.Errorf("unexpected error %v", err)
				}
			}

			// Mock clock tick for the 600th millisecond. So backoff condition is no longer true.
			tc.config.clock.Step(step)
			// Now mock a successful ControllerUnpublish request, where DetachDisk call succeeds.
			if err := runUnpublishRequest(unpubreq, false); err != nil {
				t.Errorf("unexpected error")
			}

			// Driver is expected to remove the node key from the backoff map.
			t1 := driver.cs.errorBackoff.backoff.Get(string(backoffId))
			if t1 != 0 {
				t.Error("unexpected delay")
			}
		})
	}
}

func TestControllerUnpublishSucceedsIfNotFound(t *testing.T) {
	for desc, tc := range map[string]struct {
		volumeID string
	}{
		"full volume ID": {
			volumeID: testVolumeID,
		},
		"underspecified volume ID": {
			volumeID: underspecifiedVolumeID,
		},
	} {
		t.Run(desc, func(t *testing.T) {
			driver := backoffDriver(t, &backoffDriverConfig{
				mockMissingDisk: true,
				clock:           clock.NewFakeClock(time.Now()),
				attachedDisks:   []*compute.AttachedDisk{{DeviceName: name}},
			})

			req := &csi.ControllerUnpublishVolumeRequest{
				VolumeId: tc.volumeID,
				NodeId:   testNodeID,
			}

			_, err := driver.cs.ControllerUnpublishVolume(context.Background(), req)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestControllerPublishBackoff(t *testing.T) {
	for desc, tc := range map[string]struct {
		config      *backoffDriverConfig
		forceAttach bool
	}{
		"success":      {},
		"force attach": {forceAttach: true},
		"missing instance": {
			config: &backoffDriverConfig{
				mockMissingInstance: true,
			},
		},
	} {
		t.Run(desc, func(t *testing.T) {
			if tc.config == nil {
				tc.config = &backoffDriverConfig{}
			}
			tc.config.clock = clock.NewFakeClock(time.Now())
			tc.config.readyToExecute = make(chan chan gce.Signal)
			driver := backoffDriver(t, tc.config)

			backoffId := driver.cs.errorBackoff.backoffId(testNodeID, testVolumeID)
			step := 1 * time.Millisecond

			// Mock an active bakcoff condition on the node.
			driver.cs.errorBackoff.next(backoffId, codes.Unavailable)

			// A detach request for a different disk should succeed. As this disk is not
			// on the instance, the detach will succeed without calling the gce detach
			// disk api so we don't have to go through the blocking cloud provider and
			// and make the request directly.
			if _, err := driver.cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{VolumeId: testVolumeID + "different", NodeId: testNodeID}); err != nil {
				t.Errorf("expected no error on different unpublish, got %v", err)
			}

			var volumeContext map[string]string
			if tc.forceAttach {
				volumeContext = map[string]string{
					contextForceAttach: "true",
				}
			}
			pubreq := &csi.ControllerPublishVolumeRequest{
				VolumeId: testVolumeID,
				NodeId:   testNodeID,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
				VolumeContext: volumeContext,
			}
			// For the first 199 ms, the backoff condition is true. All controller publish request will be denied with 'Unavailable' error code.
			for i := 0; i < 199; i++ {
				tc.config.clock.Step(step)
				var err error
				_, err = driver.cs.ControllerPublishVolume(context.Background(), pubreq)
				if !isUnavailableError(err) {
					t.Errorf("unexpected error %v", err)
				}
			}

			// Mock clock tick for the 200th millisecond. So backoff condition is no longer true.
			tc.config.clock.Step(step)
			runPublishRequest := func(req *csi.ControllerPublishVolumeRequest, reportError bool) error {
				response := make(chan error)
				go func() {
					_, err := driver.cs.ControllerPublishVolume(context.Background(), req)
					response <- err
				}()
				go func() {
					executeChan := <-tc.config.readyToExecute
					executeChan <- gce.Signal{ReportError: reportError}
				}()
				return <-response
			}

			// For a missing instance the driver should return error code, and the backoff condition should be set.
			if tc.config.mockMissingInstance {
				_, err := driver.cs.ControllerPublishVolume(context.Background(), pubreq)
				if err == nil {
					t.Errorf("unexpected error %v", err)
				}

				t1 := driver.cs.errorBackoff.backoff.Get(string(backoffId))
				if t1 == 0 {
					t.Error("expected delay, got none")
				}
				return
			}

			// Mock an error
			if err := runPublishRequest(pubreq, true); err == nil {
				t.Errorf("expected error")
			}

			// The above failure should cause driver to call backoff.next() again and a
			// backoff duration of 400 ms duration is set starting at the 200th
			// millisecond.  For the 200-599 ms, the backoff condition is true, with an
			// internal error this time, and new controller publish requests will be
			// denied.
			for i := 0; i < 399; i++ {
				tc.config.clock.Step(step)
				var err error
				_, err = driver.cs.ControllerPublishVolume(context.Background(), pubreq)
				if !isInternalError(err) {
					t.Errorf("unexpected error %v", err)
				}
			}

			// Mock clock tick for the 600th millisecond. So backoff condition is no longer true.
			tc.config.clock.Step(step)
			// Now mock a successful ControllerUnpublish request, where DetachDisk call succeeds.
			if err := runPublishRequest(pubreq, false); err != nil {
				t.Errorf("unexpected error")
			}

			if tc.forceAttach {
				instance, err := driver.cs.CloudProvider.GetInstanceOrError(context.Background(), project, zone, node)
				if err != nil {
					t.Fatalf("%s instance not found: %v", node, err)
				}
				for _, disk := range instance.Disks {
					if !disk.ForceAttach {
						t.Errorf("Expected %s to be force attached", disk.DeviceName)
					}
				}
			}

			// Driver is expected to remove the node key from the backoff map.
			t1 := driver.cs.errorBackoff.backoff.Get(string(backoffId))
			if t1 != 0 {
				t.Error("unexpected delay")
			}
		})
	}
}

func TestControllerPublishVolumeWithGCEDiskStatus(t *testing.T) {
	testCases := []struct {
		name                string
		enableGCEDiskStatus bool
		want                map[string]string
	}{
		{
			name:                "disk status disabled",
			enableGCEDiskStatus: false,
			want:                nil,
		},
		{
			name:                "disk status enabled",
			enableGCEDiskStatus: true,
			want: map[string]string{
				constants.VolumePublishStatus: constants.AttachedStatus,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			seedDisk := createZonalCloudDiskWithZone(name, zone)
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{seedDisk})
			if err != nil {
				t.Fatalf("Failed to created fake cloud provider: %v", err)
			}
			instance := &compute.Instance{
				Name: node,
				Zone: zone,
			}
			fcp.InsertInstance(instance, zone, node)

			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{
				EnableGCEDiskStatus: tc.enableGCEDiskStatus,
			})

			req := &csi.ControllerPublishVolumeRequest{
				VolumeId: testVolumeID,
				NodeId:   testNodeID,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
			}
			if _, err := gceDriver.cs.ControllerPublishVolume(context.Background(), req); err != nil {
				t.Fatalf("Failed to publish volume: %v", err)
			}

			disk, err := gceDriver.cs.CloudProvider.GetDisk(context.Background(), project, meta.ZonalKey(name, zone))
			if err != nil {
				t.Fatalf("Failed to get disk: %v", err)
			}

			got := disk.GetLabels()
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("Unexpected result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestControllerPublishVolume_PDConversion(t *testing.T) {
	const pdConversionAnnotation = "pd-conversion.gke.io/slow-conversion-opt-in"

	basePVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
	}
	basePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				{
					Name: "test-volume",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "test-pvc",
						},
					},
				},
			},
		},
	}
	baseSC := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "test-sc"},
		Provisioner: "pd.csi.storage.gke.io",
	}
	baseNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: node},
	}
	basePV := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       driver,
					VolumeHandle: testVolumeID,
				},
			},
			ClaimRef: &corev1.ObjectReference{
				Name:      "test-pvc",
				Namespace: "default",
			},
			StorageClassName: "test-sc",
		},
	}
	// staticPV backs the disk under a name of its own, as a statically
	// provisioned PersistentVolume may.
	staticPV := func(optIn string) *corev1.PersistentVolume {
		pv := basePV.DeepCopy()
		pv.Name = "static-pv"
		pv.Annotations = map[string]string{pdConversionAnnotation: optIn}
		return pv
	}

	testCases := []struct {
		name                 string
		k8sObjects           []runtime.Object
		conversionTestParams gcecloudprovider.ConversionTestParams
		expectSlowConversion bool
		expectAttachSuccess  bool
		expErrCode           codes.Code
	}{
		{
			name: "should opt-out by default with no annotations",
			k8sObjects: []runtime.Object{
				baseSC.DeepCopy(),
				baseNode.DeepCopy(),
				basePV.DeepCopy(),
				basePod.DeepCopy(),
				basePVC.DeepCopy(),
			},
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: true,
			},
			expectSlowConversion: false,
			expectAttachSuccess:  false,
			expErrCode:           codes.FailedPrecondition,
		},
		{
			name: "should opt-in with StorageClass annotation",
			k8sObjects: func() []runtime.Object {
				sc := baseSC.DeepCopy()
				sc.Annotations = map[string]string{pdConversionAnnotation: "true"}
				return []runtime.Object{sc, baseNode.DeepCopy(), basePV.DeepCopy(), basePod.DeepCopy(), basePVC.DeepCopy()}
			}(),
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: true,
			},
			expectSlowConversion: true,
			expectAttachSuccess:  true,
			expErrCode:           codes.OK,
		},
		{
			name: "should opt-out with explicit opt-out on Node",
			k8sObjects: func() []runtime.Object {
				sc := baseSC.DeepCopy()
				sc.Annotations = map[string]string{pdConversionAnnotation: "true"}
				nodeObj := baseNode.DeepCopy()
				nodeObj.Annotations = map[string]string{pdConversionAnnotation: "false"}
				return []runtime.Object{sc, nodeObj, basePV.DeepCopy(), basePod.DeepCopy(), basePVC.DeepCopy()}
			}(),
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: true,
			},
			expectSlowConversion: false,
			expectAttachSuccess:  false,
			expErrCode:           codes.FailedPrecondition,
		},
		{
			name:       "should succeed on fast conversion",
			k8sObjects: []runtime.Object{baseSC.DeepCopy(), baseNode.DeepCopy(), basePV.DeepCopy(), basePod.DeepCopy(), basePVC.DeepCopy()},
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: false,
			},
			expectSlowConversion: false,
			expectAttachSuccess:  true,
			expErrCode:           codes.OK,
		},
		{
			name: "should read opt-in from a PV found by its volume handle",
			k8sObjects: []runtime.Object{
				baseSC.DeepCopy(),
				baseNode.DeepCopy(),
				staticPV("true"),
				basePod.DeepCopy(),
				basePVC.DeepCopy(),
			},
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: true,
			},
			expectSlowConversion: true,
			expectAttachSuccess:  true,
			expErrCode:           codes.OK,
		},
		{
			name: "should ignore a PV that only shares the disk's name",
			k8sObjects: func() []runtime.Object {
				// A PV named after the disk, but backing a disk in another
				// zone, opts in. The disk's own PV opts out, and wins.
				decoy := basePV.DeepCopy()
				decoy.Annotations = map[string]string{pdConversionAnnotation: "true"}
				decoy.Spec.CSI.VolumeHandle = fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, "other-zone", name)
				decoy.Spec.ClaimRef = &corev1.ObjectReference{Name: "other-pvc", Namespace: "default"}
				return []runtime.Object{baseSC.DeepCopy(), baseNode.DeepCopy(), decoy, staticPV("false"), basePod.DeepCopy(), basePVC.DeepCopy()}
			}(),
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: true,
			},
			expectSlowConversion: false,
			expectAttachSuccess:  false,
			expErrCode:           codes.FailedPrecondition,
		},
		{
			name: "should fail if slow conversion fails",
			k8sObjects: func() []runtime.Object {
				sc := baseSC.DeepCopy()
				sc.Annotations = map[string]string{pdConversionAnnotation: "true"}
				return []runtime.Object{sc, baseNode.DeepCopy(), basePV.DeepCopy(), basePod.DeepCopy(), basePVC.DeepCopy()}
			}(),
			conversionTestParams: gcecloudprovider.ConversionTestParams{
				InitialAttachFails:  true,
				FastConversionFails: true,
				SlowConversionFails: true,
			},
			expectSlowConversion: true,
			expectAttachSuccess:  false,
			expErrCode:           codes.Internal,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Override the kubeclient getter for this test
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			k8sclient.GetClient = func() (kubernetes.Interface, error) {
				return newConversionKubeClient(tc.k8sObjects...), nil
			}

			// Create fake cloud provider
			fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
			if err != nil {
				t.Fatalf("failed to create fake cloud provider: %v", err)
			}
			fakeCloudProvider.ConversionTestParams = tc.conversionTestParams
			instance := &compute.Instance{
				Name: node,
			}
			fakeCloudProvider.InsertInstance(instance, zone, node)

			// Create gce driver
			gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnablePdConversion: true})
			gceDriver.cs.CloudProvider = fakeCloudProvider

			// Create publish request
			req := &csi.ControllerPublishVolumeRequest{
				VolumeId: testVolumeID,
				NodeId:   testNodeID,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
				Readonly: false,
			}

			// Call ControllerPublishVolume
			_, err, _ = gceDriver.cs.executeControllerPublishVolume(context.Background(), req)

			// Assert results
			if tc.expectAttachSuccess {
				if err != nil {
					t.Errorf("Expected attach to succeed, but got error: %v", err)
				}
			} else {
				if err == nil {
					t.Errorf("Expected attach to fail, but it succeeded")
				} else if status.Code(err) != tc.expErrCode {
					t.Errorf("Expected error code %v, but got %v, got err: %v", tc.expErrCode, status.Code(err), err)
				}
			}

			if fakeCloudProvider.ConversionTestParams.SlowConversionCalled != tc.expectSlowConversion {
				t.Errorf("Expected slow conversion to be %v, but was %v", tc.expectSlowConversion, fakeCloudProvider.ConversionTestParams.SlowConversionCalled)
			}
		})
	}
}

func TestGetResource(t *testing.T) {
	testCases := []struct {
		name  string
		in    string
		want  string
		error bool
	}{
		{
			name: "v1 full standard w/ endpoint prefix",
			in:   "https://www.googleapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "beta full standard w/ endpoint prefix",
			in:   "https://www.googleapis.com/compute/beta/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "alpha full standard w/ endpoint prefix",
			in:   "https://www.googleapis.com/compute/alpha/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name:  "no prefix",
			in:    "projects/project/zones/zone/disks/disk",
			error: true,
		},
		{
			name:  "no prefix + project omitted",
			in:    "zones/zone/disks/disk",
			error: true,
		},
		{
			name: "Compute prefix, www google api",
			in:   "https://www.compute.googleapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "Compute prefix, partner api",
			in:   "https://www.compute.partnerapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "Compute, alternate googleapis host",
			in:   "https://content-compute.googleapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "Compute, partner host",
			in:   "https://compute.blahapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "Alternate partner host with mtls domain",
			in:   "https://content-compute.us-central1.rep.mtls.googleapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "Partner beta api",
			in:   "https://www.PARTNERapis.com/compute/beta/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "Partner alpha api",
			in:   "https://www.partnerapis.com/compute/alpha/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name: "alpha project",
			in:   "https://www.googleapis.com/compute/alpha/projects/alphaproject/zones/zone/disks/disk",
			want: "projects/alphaproject/zones/zone/disks/disk",
		},
		{
			name: "beta project",
			in:   "https://www.googleapis.com/compute/alpha/projects/betabeta/zones/zone/disks/disk",
			want: "projects/betabeta/zones/zone/disks/disk",
		},
		{
			name: "v1 project",
			in:   "https://www.googleapis.com/compute/alpha/projects/projectv1/zones/zone/disks/disk",
			want: "projects/projectv1/zones/zone/disks/disk",
		},
		{
			name: "random host",
			in:   "https://npr.org/compute/v1/projects/project/zones/zone/disks/disk",
			want: "projects/project/zones/zone/disks/disk",
		},
		{
			name:  "no prefix",
			in:    "projects/project/zones/zone/disks/disk",
			error: true,
		},
		{
			name:  "bad scheme",
			in:    "ftp://www.googleapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			error: true,
		},
		{
			name:  "insecure scheme",
			in:    "http://www.googleapis.com/compute/v1/projects/project/zones/zone/disks/disk",
			error: true,
		},
		{
			name:  "bad service",
			in:    "https://www.googleapis.com/computers/v1/projects/project/zones/zone/disks/disk",
			error: true,
		},
		{
			name:  "bad version",
			in:    "https://www..googleapis.com/compute/zeta/projects/project/zones/zone/disks/disk",
			error: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := getResourceId(tc.in)
			if tc.error {
				if err == nil {
					t.Errorf("Expected error, but got none")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error %v", err)
				} else if got != tc.want {
					t.Errorf("Expected cleaned self link: %v, got: %v", tc.want, got)
				}
			}
		})
	}
}

func TestCreateConfidentialVolume(t *testing.T) {
	// Define test cases
	testCases := []struct {
		name       string
		volKey     *meta.Key
		req        *csi.CreateVolumeRequest
		diskStatus string
		expErrCode codes.Code
	}{
		{
			name:       "create confidential volume from snapshot",
			volKey:     meta.ZonalKey("my-disk", zone),
			diskStatus: "READY",
			req: &csi.CreateVolumeRequest{
				Name:               "test-volume",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyEnableConfidentialCompute: "true",
					parameters.ParameterKeyDiskEncryptionKmsKey:      testDiskEncryptionKmsKey,
					parameters.ParameterKeyType:                      "hyperdisk-balanced",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
			},
		},
		{
			name:       "create volume from snapshot with confidential-compute disabled",
			volKey:     meta.ZonalKey("my-disk", zone),
			diskStatus: "READY",
			req: &csi.CreateVolumeRequest{
				Name:               "test-volume",
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters: map[string]string{
					parameters.ParameterKeyEnableConfidentialCompute: "false",
					parameters.ParameterKeyType:                      "hyperdisk-balanced",
				},
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{
							SnapshotId: testSnapshotID,
						},
					},
				},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fcp, err := gce.CreateFakeCloudProvider(project, zone, nil)
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			// Setup new driver each time so no interference
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})

			if tc.req.VolumeContentSource.GetType() != nil {
				snapshotParams, err := parameters.ExtractAndDefaultSnapshotParameters(nil, gceDriver.name, nil)
				if err != nil {
					t.Errorf("Got error extracting snapshot parameters: %v", err)
				}
				if snapshotParams.SnapshotType == parameters.DiskSnapshotType {
					fcp.CreateSnapshot(context.Background(), project, tc.volKey, name, snapshotParams)
				} else {
					t.Fatalf("No volume source mentioned in snapshot parameters %v", snapshotParams)
				}
			}

			// Start Test
			resp, err := gceDriver.cs.CreateVolume(context.Background(), tc.req)
			if err != nil {
				serverError, ok := status.FromError(err)
				if !ok {
					t.Fatalf("Could not get error status code from err: %v", serverError)
				}
				t.Errorf("Received error %v", serverError)
			}

			volumeId := resp.GetVolume().VolumeId
			project, volumeKey, err := common.VolumeIDToKey(volumeId)
			createdDisk, err := fcp.GetDisk(context.Background(), project, volumeKey)
			if err != nil {
				t.Fatalf("Get Disk failed for created disk with error: %v", err)
			}
			val, ok := tc.req.Parameters[parameters.ParameterKeyEnableConfidentialCompute]
			if ok && val != strconv.FormatBool(createdDisk.GetEnableConfidentialCompute()) {
				t.Fatalf("Confidential disk parameter does not match with created disk: %v Got error %v", createdDisk.GetEnableConfidentialCompute(), err)
			}
			t.Logf("Created disk for confidentialCompute %v with parametrs, %v", createdDisk.GetEnableConfidentialCompute(), tc.req.Parameters)
		})
	}
}

func backoffDriver(t *testing.T, config *backoffDriverConfig) *GCEDriver {
	var cloudDisks []*gce.CloudDisk
	if !config.mockMissingDisk {
		cloudDisks = append(cloudDisks, createZonalCloudDisk(name))
	}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, cloudDisks)
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	instance := &compute.Instance{
		Name:  node,
		Disks: config.attachedDisks,
	}
	if !config.mockMissingInstance {
		fcp.InsertInstance(instance, zone, node)
	}

	driver := GetGCEDriver()
	driver.cs = &GCEControllerServer{
		Driver:            driver,
		volumeEntriesSeen: map[string]int{},
		volumeLocks:       common.NewVolumeLocks(),
		errorBackoff:      newFakeCSIErrorBackoff(config.clock),
	}

	driver.cs.CloudProvider = fcp
	if config.readyToExecute != nil {
		driver.cs.CloudProvider = &gce.FakeBlockingCloudProvider{
			FakeCloudProvider: fcp,
			ReadyToExecute:    config.readyToExecute,
		}
	}
	return driver
}

func isUnavailableError(err error) bool {
	if err == nil {
		return false
	}

	st, ok := status.FromError(err)
	if !ok {
		return false
	}

	return st.Code().String() == "Unavailable"
}

func isInternalError(err error) bool {
	if err == nil {
		return false
	}

	st, ok := status.FromError(err)
	if !ok {
		return false
	}

	return st.Code().String() == "Internal"
}

func googleapiErrContainsReason(err *googleapi.Error, reason string) bool {
	for _, errItem := range err.Errors {
		if strings.Contains(errItem.Reason, reason) {
			return true
		}
	}
	return false
}

func mergeParameters(a map[string]string, b map[string]string) map[string]string {
	merged := make(map[string]string)
	for k, v := range a {
		merged[k] = v
	}
	for k, v := range b {
		merged[k] = v
	}
	return merged
}

func TestListVolumes_Concurrent(t *testing.T) {
	var d []*gce.CloudDisk
	for i := 0; i < 50; i++ {
		name := fmt.Sprintf("disk-%v", i)
		d = append(d, gce.CloudDiskFromV1(&compute.Disk{
			Name:     name,
			SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, name),
		}))
	}
	fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, d)
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}

	gceDriver := initGCEDriverWithCloudProvider(t, fakeCloudProvider, &GCEControllerServerArgs{})

	concurrency := 20
	var wg sync.WaitGroup
	wg.Add(concurrency)

	for i := 0; i < concurrency; i++ {
		go func(id int) {
			defer wg.Done()
			req := &csi.ListVolumesRequest{
				MaxEntries: 10,
			}
			resp, err := gceDriver.cs.ListVolumes(context.TODO(), req)
			if err != nil {
				t.Errorf("worker %d: unexpected error: %v", id, err)
				return
			}
			if resp.NextToken != "" {
				req2 := &csi.ListVolumesRequest{
					MaxEntries:    10,
					StartingToken: resp.NextToken,
				}
				_, err2 := gceDriver.cs.ListVolumes(context.TODO(), req2)
				if err2 != nil {
					if !strings.Contains(err2.Error(), "invalid startingToken") {
						t.Errorf("worker %d: unexpected error on page 2: %v", id, err2)
					}
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestListSnapshots_Concurrent(t *testing.T) {
	// Create source disks in mock provider
	var d []*gce.CloudDisk
	for i := 0; i < 50; i++ {
		name := fmt.Sprintf("disk-%v", i)
		d = append(d, gce.CloudDiskFromV1(&compute.Disk{
			Name:     name,
			SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, name),
		}))
	}
	fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, d)
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}

	gceDriver := initGCEDriverWithCloudProvider(t, fakeCloudProvider, &GCEControllerServerArgs{})

	for i := 0; i < 50; i++ {
		name := fmt.Sprintf("snapshot-%v", i)
		volumeID := fmt.Sprintf("projects/%s/zones/%s/disks/disk-%d", project, zone, i)
		createReq := &csi.CreateSnapshotRequest{
			Name:           name,
			SourceVolumeId: volumeID,
			Parameters:     map[string]string{parameters.ParameterKeySnapshotType: parameters.DiskSnapshotType},
		}
		_, err := gceDriver.cs.CreateSnapshot(context.Background(), createReq)
		if err != nil {
			t.Fatalf("failed to create snapshot: %v", err)
		}
	}

	concurrency := 20
	var wg sync.WaitGroup
	wg.Add(concurrency)

	for i := 0; i < concurrency; i++ {
		go func(id int) {
			defer wg.Done()
			req := &csi.ListSnapshotsRequest{
				MaxEntries: 10,
			}
			resp, err := gceDriver.cs.ListSnapshots(context.TODO(), req)
			if err != nil {
				t.Errorf("worker %d: unexpected error: %v", id, err)
				return
			}
			if resp.NextToken != "" {
				req2 := &csi.ListSnapshotsRequest{
					MaxEntries:    10,
					StartingToken: resp.NextToken,
				}
				_, err2 := gceDriver.cs.ListSnapshots(context.TODO(), req2)
				if err2 != nil {
					if !strings.Contains(err2.Error(), "invalid startingToken") {
						t.Errorf("worker %d: unexpected error on page 2: %v", id, err2)
					}
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestControllerPublishVolume_ConversionGuard(t *testing.T) {
	className := "vac-hyperdisk"
	conversionPV := func(annotations map[string]string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       driver,
						VolumeHandle: testVolumeID,
					},
				},
			},
		}
	}
	// conversionPVWithClaim is conversionPV plus a claimRef, for cases that need
	// a VAC to still be resolvable from the PV.
	conversionPVWithClaim := func(annotations map[string]string) *corev1.PersistentVolume {
		pv := conversionPV(annotations)
		pv.Spec.ClaimRef = &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"}
		return pv
	}
	requestsHyperdisk := &storagev1beta1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		DriverName: "pd.csi.storage.gke.io",
		Parameters: map[string]string{"type": "hyperdisk-balanced"},
	}
	pvcWithClass := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
	}
	// hyperdisk-throughput takes no IOPS, so this class describes a conversion
	// that can never run.
	requestsUnsupported := &storagev1beta1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		DriverName: "pd.csi.storage.gke.io",
		Parameters: map[string]string{"type": "hyperdisk-throughput", "iops": "3000"},
	}

	testCases := []struct {
		name                     string
		enableDiskTypeConversion bool
		pv                       *corev1.PersistentVolume
		pvc                      *corev1.PersistentVolumeClaim
		vac                      *storagev1beta1.VolumeAttributesClass
		// getClientErr makes the conversion state unreadable, standing in for an
		// unreachable API server or missing RBAC.
		getClientErr   error
		pvUpdateErr    error
		expErrCode     codes.Code
		expInfeasible  bool
		expPVOperation string
	}{
		{
			name:                     "attaches when no conversion annotation is set",
			enableDiskTypeConversion: true,
			pv:                       conversionPV(nil),
			expErrCode:               codes.OK,
		},
		{
			name:                     "attaches when the conversion annotation was cleared",
			enableDiskTypeConversion: true,
			pv:                       conversionPV(map[string]string{constants.DiskTypeConversionOperationKey: ""}),
			expErrCode:               codes.OK,
		},
		{
			name:                     "blocks attach while a conversion is queued and still requested",
			enableDiskTypeConversion: true,
			pv:                       conversionPVWithClaim(map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending}),
			pvc:                      pvcWithClass,
			vac:                      requestsHyperdisk,
			expErrCode:               codes.Unavailable,
		},
		{
			// The VAC was removed while the conversion was still queued and the
			// volume never detached to reconcile it there, so this is the only
			// place left that notices the conversion is no longer wanted.
			name:                     "unblocks attach when a queued conversion's VolumeAttributesClass was removed",
			enableDiskTypeConversion: true,
			pv:                       conversionPV(map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending}),
			expErrCode:               codes.OK,
		},
		{
			// A conversion that can never run must not keep the volume waiting,
			// so the queued state is dropped and the attach goes ahead.
			name:                     "unblocks attach when the queued conversion can never run",
			enableDiskTypeConversion: true,
			pv:                       conversionPVWithClaim(map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending}),
			pvc:                      pvcWithClass,
			vac:                      requestsUnsupported,
			expErrCode:               codes.OK,
			expInfeasible:            true,
		},
		{
			name:                     "blocks attach when infeasible conversion state cannot be cleared",
			enableDiskTypeConversion: true,
			pv:                       conversionPVWithClaim(map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending}),
			pvc:                      pvcWithClass,
			vac:                      requestsUnsupported,
			pvUpdateErr:              fmt.Errorf("API server unavailable"),
			expErrCode:               codes.Unavailable,
			expPVOperation:           constants.ConversionStatePending,
		},
		{
			name:                     "blocks attach while a conversion is running",
			enableDiskTypeConversion: true,
			pv: conversionPV(map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
			}),
			expErrCode: codes.Unavailable,
		},
		{
			// Failing closed: an attach that cannot be shown to be safe is
			// refused, because attaching mid-conversion can corrupt the disk.
			name:                     "blocks attach when the conversion state cannot be read",
			enableDiskTypeConversion: true,
			pv:                       conversionPV(nil),
			getClientErr:             fmt.Errorf("connection refused"),
			expErrCode:               codes.Unavailable,
		},
		{
			// A disk is not required to have a PersistentVolume named after it,
			// so a missing PV means there is no conversion, not an unknown state.
			name:                     "attaches when the volume has no PersistentVolume",
			enableDiskTypeConversion: true,
			expErrCode:               codes.OK,
		},
		{
			name:                     "does not consult the PV when conversion is disabled",
			enableDiskTypeConversion: false,
			pv:                       conversionPV(map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending}),
			getClientErr:             fmt.Errorf("connection refused"),
			expErrCode:               codes.OK,
		},
		{
			name:                     "reattaches with a stale operation URL when conversion is disabled",
			enableDiskTypeConversion: false,
			pv: conversionPV(map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/stale-op",
			}),
			expErrCode: codes.OK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			var kubeClient *fake.Clientset
			k8sclient.GetClient = func() (kubernetes.Interface, error) {
				if tc.getClientErr != nil {
					return nil, tc.getClientErr
				}
				var objects []runtime.Object
				if tc.pv != nil {
					objects = append(objects, tc.pv)
				}
				if tc.pvc != nil {
					objects = append(objects, tc.pvc)
				}
				if tc.vac != nil {
					objects = append(objects, tc.vac)
				}
				if kubeClient == nil {
					kubeClient = newConversionKubeClient(objects...)
					if tc.pvUpdateErr != nil {
						kubeClient.PrependReactor("update", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
							return true, nil, tc.pvUpdateErr
						})
					}
				}
				return kubeClient, nil
			}

			fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
			if err != nil {
				t.Fatalf("failed to create fake cloud provider: %v", err)
			}
			fakeCloudProvider.InsertInstance(&compute.Instance{Name: node}, zone, node)

			gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnableDiskTypeConversion: tc.enableDiskTypeConversion})
			gceDriver.cs.CloudProvider = fakeCloudProvider
			// A refused attach starts a watcher; it must finish against this
			// test's client, not the one the next test installs.
			defer gceDriver.cs.WaitForConversionWorkers()

			req := &csi.ControllerPublishVolumeRequest{
				VolumeId: testVolumeID,
				NodeId:   testNodeID,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
			}
			_, err, _ = gceDriver.cs.executeControllerPublishVolume(context.Background(), req)

			if tc.expErrCode == codes.OK {
				if err != nil {
					t.Fatalf("Expected attach to succeed, got error: %v", err)
				}
				if tc.expInfeasible {
					pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
					if getErr != nil {
						t.Fatalf("Failed to read PV after infeasible queued conversion: %v", getErr)
					}
					if got := pv.Annotations[constants.DiskTypeConversionInfeasibleIntentKey]; got != "type=hyperdisk-throughput,iops=3000" {
						t.Errorf("infeasible intent = %q; want type=hyperdisk-throughput,iops=3000", got)
					}
					if got := pv.Annotations[constants.DiskTypeConversionInfeasibleKey]; !strings.Contains(got, "IOPS cannot be specified") {
						t.Errorf("infeasible reason = %q; want IOPS incompatibility", got)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("Expected error code %v, got no error", tc.expErrCode)
			}
			serverError, ok := status.FromError(err)
			if !ok {
				t.Fatalf("Could not get error status code from error: %v", err)
			}
			if serverError.Code() != tc.expErrCode {
				t.Fatalf("Expected error code %v, got %v: %v", tc.expErrCode, serverError.Code(), err)
			}
			if tc.expPVOperation != "" {
				pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
				if getErr != nil {
					t.Fatalf("Failed to read PV after failed cancellation: %v", getErr)
				}
				if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != tc.expPVOperation {
					t.Errorf("operation state after failed cancellation = %q; want %q", got, tc.expPVOperation)
				}
			}
		})
	}
}

func TestControllerModifyVolumePerformanceUpdateIgnoresStaleConversionWhenDisabled(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/stale-op"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{constants.DiskTypeConversionOperationKey: operation},
		},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: false})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}

	if _, err := gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"iops": "12000"},
	}); err != nil {
		t.Fatalf("performance-only ControllerModifyVolume failed with conversion disabled: %v", err)
	}
	updatedDisk, err := fcp.GetDisk(context.Background(), project, volKey)
	if err != nil {
		t.Fatalf("Failed to read updated disk: %v", err)
	}
	if got := updatedDisk.GetProvisionedIops(); got != 12000 {
		t.Fatalf("disk IOPS = %d; want 12000", got)
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to read PV: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != operation {
		t.Fatalf("stale conversion annotation = %q; want it preserved as %q", got, operation)
	}
}

// A restarted controller restores completion tracking from the PV URL.
func TestControllerPublishVolume_ConversionCompletionFallback(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1"
	className := "vac-hyperdisk-extreme"

	testCases := []struct {
		name string
		// diskType is the type the disk reports in GCE now.
		diskType      string
		pvAnnotations map[string]string
		// withVACRequesting, if set, gives the PV a claimRef to a PVC whose
		// VolumeAttributesClass still requests this type, so a queued
		// conversion is still wanted rather than reconciled away.
		withVACRequesting    string
		expErrCode           codes.Code
		retryAfterCompletion bool
		// expPVAnnotations are the annotations the PersistentVolume is expected
		// to end with. A key mapped to the empty string is expected to be absent.
		expPVAnnotations map[string]string
	}{
		{
			// The conversion finished while nothing was watching it, which is
			// what happens when the driver restarts mid-conversion. Without this
			// the volume would stay unattachable for good.
			name:     "records a conversion that finished unobserved and attaches",
			diskType: "hyperdisk-balanced",
			pvAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			expErrCode:           codes.Unavailable,
			retryAfterCompletion: true,
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "",
				constants.DiskTypeConvertedFromKey:       "pd-balanced",
				constants.DiskTypeConvertedToKey:         "hyperdisk-balanced",
			},
		},
		{
			// The disk still reports the type it is being converted away from,
			// so the conversion is still running and attaching is unsafe.
			name:     "blocks the attach while the disk still has its original type",
			diskType: "pd-balanced",
			pvAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			expErrCode: codes.Unavailable,
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
				constants.DiskTypeConvertedToKey:         "",
			},
		},
		{
			// A conversion waiting for a detach has not started, so a changed
			// type cannot be attributed to it. The class still asks for a type
			// other than what the disk already reports, so the conversion also
			// stays genuinely queued rather than being reconciled away.
			name:     "does not complete a conversion that is only queued",
			diskType: "hyperdisk-balanced",
			pvAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: constants.ConversionStatePending,
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			withVACRequesting: "hyperdisk-extreme",
			expErrCode:        codes.Unavailable,
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: constants.ConversionStatePending,
				constants.DiskTypeConvertedToKey:         "",
			},
		},
		{
			// Nothing records what the disk was before, so completion cannot be
			// told apart from a conversion still in flight.
			name:     "blocks the attach when the original type was not recorded",
			diskType: "hyperdisk-balanced",
			pvAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
			},
			expErrCode: codes.Unavailable,
			expPVAnnotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
				constants.DiskTypeConvertedToKey:         "",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: tc.pvAnnotations},
			}
			objects := []runtime.Object{pv}
			if tc.withVACRequesting != "" {
				pv.Spec.ClaimRef = &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"}
				objects = append(objects,
					&corev1.PersistentVolumeClaim{
						ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
						Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
					},
					&storagev1beta1.VolumeAttributesClass{
						ObjectMeta: metav1.ObjectMeta{Name: className},
						DriverName: "pd.csi.storage.gke.io",
						Parameters: map[string]string{"type": tc.withVACRequesting},
					},
				)
			}
			kubeClient := newConversionKubeClient(objects...)
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: tc.diskType, SizeGb: 200}
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			fcp.InsertInstance(&compute.Instance{Name: node}, zone, node)

			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
			defer gceDriver.cs.WaitForConversionWorkers()
			if tc.retryAfterCompletion {
				// The normal polling interval is minutes; this fake reports GCE
				// completion on its first poll, so keep the asynchronous recovery
				// deterministic and quick.
				gceDriver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: math.MaxInt32}
			}

			publishRequest := &csi.ControllerPublishVolumeRequest{
				VolumeId: testVolumeID,
				NodeId:   testNodeID,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
			}
			_, err, _ = gceDriver.cs.executeControllerPublishVolume(context.Background(), publishRequest)

			if gotCode := status.Code(err); gotCode != tc.expErrCode {
				t.Errorf("Expected error code %v, got %v (err: %v)", tc.expErrCode, gotCode, err)
			}
			if tc.retryAfterCompletion {
				// An operation URL remains authoritative until GCE reports it done
				// and post-conversion VAC reconciliation clears the durable marker.
				if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 5*time.Second, true, func(ctx context.Context) (bool, error) {
					pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
					if getErr != nil {
						return false, nil
					}
					return pv.Annotations[constants.DiskTypeConversionOperationKey] == "" &&
						pv.Annotations[constants.DiskTypeConvertedToKey] == "hyperdisk-balanced", nil
				}); err != nil {
					t.Errorf("Timed out waiting for conversion completion and reconciliation before retrying attach: %v", err)
				}
				gceDriver.cs.WaitForConversionWorkers()
				_, retryErr, _ := gceDriver.cs.executeControllerPublishVolume(context.Background(), publishRequest)
				if retryErr != nil {
					t.Fatalf("Expected attach retry to succeed after conversion reconciliation, got: %v", retryErr)
				}
			}

			pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
			if getErr != nil {
				t.Fatalf("Failed to get PersistentVolume %s: %v", name, getErr)
			}
			for key, want := range tc.expPVAnnotations {
				got, exists := pv.Annotations[key]
				if want == "" {
					if exists {
						t.Errorf("Expected annotation %s to be absent, got %q", key, got)
					}
					continue
				}
				if got != want {
					t.Errorf("Expected annotation %s to be %q, got %q", key, want, got)
				}
			}
		})
	}
}

// Queued work follows the latest VAC, so removing its type cancels it.
func TestRunQueuedConversion(t *testing.T) {
	className := "vac-hyperdisk"
	emptyClassName := ""

	pv := func() *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
			},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"},
			},
		}
	}
	pvc := func(class *string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: class},
		}
	}
	vac := func(params map[string]string) *storagev1.VolumeAttributesClass {
		return &storagev1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{Name: className},
			DriverName: "pd.csi.storage.gke.io",
			Parameters: params,
		}
	}

	testCases := []struct {
		name       string
		disk       *compute.Disk
		objects    []runtime.Object
		convertErr error
		// expConvertCalled is whether the conversion was started in GCE.
		expConvertCalled bool
		// expStillQueued is whether the volume is left waiting for another try.
		expStillQueued      bool
		expConvertedTo      bool
		expInfeasibleIntent string
		// retryParams is the class the infeasible conversion is retried with.
		retryParams         map[string]string
		expInfeasibleReason string
	}{
		{
			name:             "starts the conversion the class asks for",
			disk:             &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:          []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-balanced"})},
			expConvertCalled: true,
			// The operation annotation replaces the queued marker.
			expStillQueued: false,
		},
		{
			// Clearing the class on the claim is how a user cancels a conversion
			// that has not started yet.
			name:             "cancels the conversion when the class was removed",
			disk:             &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:          []runtime.Object{pv(), pvc(nil), vac(map[string]string{"type": "hyperdisk-balanced"})},
			expConvertCalled: false,
			expStillQueued:   false,
		},
		{
			name:             "cancels the conversion when the class names an empty value",
			disk:             &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:          []runtime.Object{pv(), pvc(&emptyClassName), vac(map[string]string{"type": "hyperdisk-balanced"})},
			expConvertCalled: false,
			expStillQueued:   false,
		},
		{
			// A class that only tunes IOPS is not a conversion request.
			name:             "cancels the conversion when the class no longer names a type",
			disk:             &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:          []runtime.Object{pv(), pvc(&className), vac(map[string]string{"iops": "3000"})},
			expConvertCalled: false,
			expStillQueued:   false,
		},
		{
			name:             "cancels the conversion when the disk already has the target type",
			disk:             &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200},
			objects:          []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-balanced"})},
			expConvertCalled: false,
			expStillQueued:   false,
		},
		{
			// Nothing about a multi-writer disk will change, so leaving it queued
			// would block the volume on a conversion that can never run.
			name: "cancels the conversion for a multi-writer disk",
			disk: &compute.Disk{
				Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200,
				AccessMode: constants.GCEReadWriteManyAccessMode,
			},
			objects:          []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-balanced"})},
			expConvertCalled: false,
			expStillQueued:   false,
		},
		{
			// Something attached the disk again before the conversion could run.
			name: "leaves the conversion queued when the disk is attached again",
			disk: &compute.Disk{
				Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200,
				Users: []string{"projects/test-project/zones/country-region-zone/instances/test-node"},
			},
			objects:          []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-balanced"})},
			expConvertCalled: false,
			expStillQueued:   true,
		},
		{
			name:             "leaves the conversion queued after a retriable failure",
			disk:             &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:          []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-balanced"})},
			convertErr:       conversionAPIError(429, "rateLimitExceeded", "too many conversions"),
			expConvertCalled: true,
			expStillQueued:   true,
		},
		{
			name:                "records an infeasible latest VAC without calling GCE",
			disk:                &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:             []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-throughput", "iops": "3000"})},
			expConvertCalled:    false,
			expStillQueued:      false,
			expInfeasibleIntent: "type=hyperdisk-throughput,sizeGb=200,iops=3000",
			retryParams:         map[string]string{"type": "hyperdisk-throughput", "iops": "3000"},
			expInfeasibleReason: "IOPS cannot be specified",
		},
		{
			// Retrying cannot help, so the volume must not stay blocked.
			name:                "records a terminal conversion failure",
			disk:                &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200},
			objects:             []runtime.Object{pv(), pvc(&className), vac(map[string]string{"type": "hyperdisk-throughput"})},
			convertErr:          conversionAPIError(400, "DISK_TYPE_CONVERSION_UNSUPPORTED", "unsupported conversion"),
			expConvertCalled:    true,
			expStillQueued:      false,
			expInfeasibleIntent: "type=hyperdisk-throughput,sizeGb=200",
			retryParams:         map[string]string{"type": "hyperdisk-throughput"},
			expInfeasibleReason: "unsupported conversion",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			kubeClient := newConversionKubeClient(tc.objects...)
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			// The fake applies the new type to the disk, so the type it started
			// with has to be kept to check what was recorded.
			originalDiskType := tc.disk.Type

			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(tc.disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			fcp.ConversionTestParams.TypeConversionErr = tc.convertErr

			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
			defer gceDriver.cs.WaitForConversionWorkers()
			_, volKey, err := common.VolumeIDToKey(testVolumeID)
			if err != nil {
				t.Fatalf("Failed to convert volume id to key: %v", err)
			}

			gceDriver.cs.runQueuedConversion(context.Background(), project, volKey, volKey.Name)

			if got := fcp.ConversionTestParams.TypeConversionCalled; got != tc.expConvertCalled {
				t.Errorf("Expected conversion called to be %v, got %v", tc.expConvertCalled, got)
			}

			pvObj, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
			if getErr != nil {
				t.Fatalf("Failed to get PersistentVolume %s: %v", name, getErr)
			}
			operation := pvObj.Annotations[constants.DiskTypeConversionOperationKey]
			if tc.expStillQueued {
				if operation != constants.ConversionStatePending {
					t.Errorf("Expected the conversion to stay queued, got annotation %q", operation)
				}
			} else if operation == constants.ConversionStatePending {
				t.Errorf("Expected the conversion to no longer be queued, got annotation %q", operation)
			}
			// A conversion that started replaces the queued marker with the
			// operation to track it by.
			if tc.expConvertCalled && tc.convertErr == nil {
				if operation == "" || operation == constants.ConversionStatePending {
					t.Errorf("Expected the conversion operation to be recorded, got annotation %q", operation)
				}
				if got := pvObj.Annotations[constants.DiskTypeConversionSourceKey]; got != originalDiskType {
					t.Errorf("Expected converted-from annotation %q, got %q", originalDiskType, got)
				}
			}
			if tc.expInfeasibleIntent != "" {
				if got := pvObj.Annotations[constants.DiskTypeConversionInfeasibleIntentKey]; got != tc.expInfeasibleIntent {
					t.Errorf("infeasible intent = %q; want %q", got, tc.expInfeasibleIntent)
				}
				if got := pvObj.Annotations[constants.DiskTypeConversionInfeasibleKey]; !strings.Contains(got, tc.expInfeasibleReason) {
					t.Errorf("infeasible reason = %q; want it to contain %q", got, tc.expInfeasibleReason)
				}
				events, eventErr := kubeClient.CoreV1().Events(metav1.NamespaceDefault).List(context.Background(), metav1.ListOptions{})
				if eventErr != nil {
					t.Fatalf("Failed to list conversion events: %v", eventErr)
				}
				foundFailureEvent := false
				for _, event := range events.Items {
					if event.Reason == constants.DiskTypeConversionFailedReason {
						foundFailureEvent = true
						break
					}
				}
				if !foundFailureEvent {
					t.Errorf("no %s event was emitted", constants.DiskTypeConversionFailedReason)
				}
				_, retryErr := gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
					VolumeId:          testVolumeID,
					MutableParameters: tc.retryParams,
				})
				if status.Code(retryErr) != codes.InvalidArgument {
					t.Errorf("retry status = %v (err %v); want InvalidArgument", status.Code(retryErr), retryErr)
				}
				if got := fcp.ConversionTestParams.TypeConversionCallCount; got > 1 {
					t.Errorf("conversion API calls = %d; want no retry for an infeasible target", got)
				}
			}
		})
	}
}

// pollInterval is how often tests check for the outcome of background work,
// so that they do not depend on how quickly a watcher runs.
const pollInterval = 5 * time.Millisecond

// Completion read/write failures keep the watcher retryable.
func TestConversionWatcher(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-convert-1"

	testCases := []struct {
		name string
		// notDoneTimes is how many checks report the conversion as running.
		notDoneTimes int
		// pollErr fails the check itself, which must not be mistaken for the
		// conversion failing.
		pollErr error
		// operationErr is the conversion's own failure.
		operationErr error
		// diskTypeAfter is the type the disk reports once the conversion ends.
		diskTypeAfter    string
		expConvertedTo   string
		expConvertedFrom string
		// expOperation is the operation annotation the volume ends up with, or
		// the empty string when the volume ends up unblocked.
		expOperation string
		// expLastError is whether the failure is kept to be reported on the
		// claim at the next attempt.
		expLastError bool
		// expEvent is the event reason the watcher must report for the outcome.
		expEvent string
	}{
		{
			name:             "records the conversion when the operation finishes",
			diskTypeAfter:    "hyperdisk-balanced",
			expConvertedTo:   "hyperdisk-balanced",
			expConvertedFrom: "pd-balanced",
			expEvent:         constants.DiskTypeConversionCompleteReason,
		},
		{
			// The watcher has to keep checking rather than treating the first
			// unfinished answer as the end of the conversion.
			name:             "keeps checking while the operation is running",
			notDoneTimes:     3,
			diskTypeAfter:    "hyperdisk-balanced",
			expConvertedTo:   "hyperdisk-balanced",
			expConvertedFrom: "pd-balanced",
			expEvent:         constants.DiskTypeConversionCompleteReason,
		},
		{
			// A failure with no recognised reason is retriable, so the volume
			// goes back to waiting for a conversion and stays blocked.
			name:          "requeues the conversion when it fails for an unclassified reason",
			operationErr:  &googleapi.Error{Code: 500, Message: "conversion failed", Errors: []googleapi.ErrorItem{{Reason: "INTERNAL_ERROR"}}},
			diskTypeAfter: "pd-balanced",
			expOperation:  constants.ConversionStatePending,
			expLastError:  true,
			expEvent:      constants.DiskTypeConversionRetryReason,
		},
		{
			// A failure the target configuration can never recover from is
			// terminal, so the volume is released and not converted.
			name:          "clears the state when the conversion fails terminally",
			operationErr:  &googleapi.Error{Code: 400, Message: "unsupported", Errors: []googleapi.ErrorItem{{Reason: "badRequest"}}},
			diskTypeAfter: "pd-balanced",
			expEvent:      constants.DiskTypeConversionFailedReason,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{
					Name: name,
					Annotations: map[string]string{
						constants.DiskTypeConversionOperationKey: operation,
						constants.DiskTypeConversionSourceKey:    "pd-balanced",
					},
				},
			})
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: tc.diskTypeAfter, SizeGb: 200}
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			fcp.PollNotDoneTimes = tc.notDoneTimes
			fcp.PollErr = tc.pollErr
			fcp.PollOperationErr = tc.operationErr

			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
			defer waitForNoConversionWatchers(gceDriver.cs)
			_, volKey, err := common.VolumeIDToKey(testVolumeID)
			if err != nil {
				t.Fatalf("Failed to convert volume id to key: %v", err)
			}

			// Keep the test quick; the real interval is minutes.
			gceDriver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: math.MaxInt32}

			gceDriver.cs.watchConversion(project, volKey, volKey.Name, operation)

			if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 5*time.Second, true, func(ctx context.Context) (bool, error) {
				pv, err := kubeClient.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return false, nil
				}
				return pv.Annotations[constants.DiskTypeConversionOperationKey] == tc.expOperation, nil
			}); err != nil {
				t.Errorf("Timed out waiting for the conversion state to settle: %v", err)
			}

			pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get PersistentVolume: %v", err)
			}
			if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != tc.expOperation {
				t.Errorf("Got operation annotation %q; want %q", got, tc.expOperation)
			}
			if _, ok := pv.Annotations[constants.DiskTypeConversionLastErrorKey]; ok != tc.expLastError {
				t.Errorf("Recorded failure present=%v; want %v", ok, tc.expLastError)
			}
			if got := pv.Annotations[constants.DiskTypeConvertedToKey]; got != tc.expConvertedTo {
				t.Errorf("Got converted-to %q; want %q", got, tc.expConvertedTo)
			}
			if got := pv.Annotations[constants.DiskTypeConvertedFromKey]; got != tc.expConvertedFrom {
				t.Errorf("Got converted-from %q; want %q", got, tc.expConvertedFrom)
			}
			// The watcher records the outcome on the volume and reports it, so a
			// user watching the volume sees what happened to the conversion.
			if tc.expEvent != "" {
				events, evErr := kubeClient.CoreV1().Events(metav1.NamespaceDefault).List(context.Background(), metav1.ListOptions{})
				if evErr != nil {
					t.Fatalf("Failed to list events: %v", evErr)
				}
				found := 0
				for _, ev := range events.Items {
					if ev.Reason == tc.expEvent {
						found++
					}
				}
				if found != 1 {
					t.Errorf("Got %d %s events; want exactly 1", found, tc.expEvent)
				}
			}

			// The watcher must only poll the operation, not the self link.
			if got := fcp.PolledOperation(); got != "op-convert-1" {
				t.Errorf("Polled operation %q; want op-convert-1", got)
			}
			if tc.notDoneTimes > 0 && fcp.PollCalls() <= tc.notDoneTimes {
				t.Errorf("Made %d checks; want more than %d", fcp.PollCalls(), tc.notDoneTimes)
			}
			// The watcher must not outlive the conversion it was following.
			if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 2*time.Second, true, func(context.Context) (bool, error) {
				gceDriver.cs.conversionWatchersLock.Lock()
				defer gceDriver.cs.conversionWatchersLock.Unlock()
				return len(gceDriver.cs.conversionWatchers) == 0, nil
			}); err != nil {
				t.Errorf("Timed out waiting for the watcher to deregister: %v", err)
			}
		})
	}
}

func TestConversionWatcherStopsOnVolumeDelete(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-convert-2"

	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{constants.DiskTypeConversionOperationKey: operation},
		},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	// The conversion never finishes, so only a cancellation can end the watcher.
	fcp.PollNotDoneTimes = math.MaxInt32

	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer waitForNoConversionWatchers(gceDriver.cs)
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume id to key: %v", err)
	}

	gceDriver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: math.MaxInt32}

	gceDriver.cs.watchConversion(project, volKey, volKey.Name, operation)
	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 5*time.Second, true, func(context.Context) (bool, error) {
		return fcp.PollCalls() > 0, nil
	}); err != nil {
		t.Errorf("Timed out waiting for the watcher to start polling: %v", err)
	}

	// A conversion rebuilds the disk through a temporary snapshot, so the delete
	// is refused while one is running and the watcher keeps following it.
	if _, err := gceDriver.cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: testVolumeID}); status.Code(err) != codes.Unavailable {
		t.Fatalf("DeleteVolume during a conversion: got %v; want Unavailable", err)
	}
	gceDriver.cs.conversionWatchersLock.Lock()
	stillWatching := len(gceDriver.cs.conversionWatchers)
	gceDriver.cs.conversionWatchersLock.Unlock()
	if stillWatching != 1 {
		t.Fatalf("Watchers after a refused delete = %d; want 1", stillWatching)
	}

	// Once the conversion is no longer recorded the delete proceeds, and it must
	// stop the watcher, or it polls an operation for a disk that no longer
	// exists for as long as the driver runs.
	if err := k8sclient.RemovePVAnnotation(context.Background(), name, constants.DiskTypeConversionOperationKey); err != nil {
		t.Fatalf("Failed to clear the conversion annotation: %v", err)
	}
	if _, err := gceDriver.cs.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: testVolumeID}); err != nil {
		t.Fatalf("DeleteVolume failed: %v", err)
	}

	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 5*time.Second, true, func(context.Context) (bool, error) {
		gceDriver.cs.conversionWatchersLock.Lock()
		defer gceDriver.cs.conversionWatchersLock.Unlock()
		return len(gceDriver.cs.conversionWatchers) == 0, nil
	}); err != nil {
		t.Errorf("Timed out waiting for the watcher to deregister: %v", err)
		return
	}

	// Once cancelled the watcher must stop making calls entirely.
	settled := fcp.PollCalls()
	time.Sleep(100 * time.Millisecond)
	if after := fcp.PollCalls(); after != settled {
		t.Errorf("Watcher kept polling after the volume was deleted: %d then %d checks", settled, after)
	}
}

func TestConversionWatcherReplacesExisting(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fcp.PollNotDoneTimes = math.MaxInt32

	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer waitForNoConversionWatchers(gceDriver.cs)
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume id to key: %v", err)
	}

	gceDriver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: math.MaxInt32}

	// Retries can start a second conversion for the same volume. Only one
	// watcher may survive, or each retry leaks another goroutine.
	for i := 0; i < 5; i++ {
		gceDriver.cs.watchConversion(project, volKey, volKey.Name, fmt.Sprintf("https://example.com/operations/op-%d", i))
	}
	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 5*time.Second, true, func(context.Context) (bool, error) {
		return fcp.PollCalls() > 0, nil
	}); err != nil {
		t.Errorf("Timed out waiting for the watcher to start polling: %v", err)
	}

	gceDriver.cs.conversionWatchersLock.Lock()
	watchers := len(gceDriver.cs.conversionWatchers)
	gceDriver.cs.conversionWatchersLock.Unlock()
	if watchers != 1 {
		t.Errorf("Got %d watchers for one volume; want 1", watchers)
	}

	gceDriver.cs.stopConversionWatcher(volKey)
	if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 2*time.Second, true, func(context.Context) (bool, error) {
		gceDriver.cs.conversionWatchersLock.Lock()
		defer gceDriver.cs.conversionWatchersLock.Unlock()
		return len(gceDriver.cs.conversionWatchers) == 0, nil
	}); err != nil {
		t.Errorf("Timed out waiting for the watcher to deregister: %v", err)
	}
}

func TestConversionOperationName(t *testing.T) {
	testCases := []struct {
		name      string
		operation string
		expected  string
	}{
		{
			// What the annotation holds while a conversion runs.
			name:      "self link yields the operation name",
			operation: "https://www.googleapis.com/compute/alpha/projects/p/zones/us-central1-b/operations/operation-1785623095260-658404f80mm8e",
			expected:  "operation-1785623095260-658404f80mm8e",
		},
		{
			name:      "a bare operation name is returned unchanged",
			operation: "operation-1785623095260",
			expected:  "operation-1785623095260",
		},
		{
			// A queued conversion has no operation to poll.
			name:      "pending is not an operation",
			operation: constants.ConversionStatePending,
			expected:  "",
		},
		{
			name:      "empty is not an operation",
			operation: "",
			expected:  "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := conversionOperationName(tc.operation); got != tc.expected {
				t.Errorf("conversionOperationName(%q) = %q; want %q", tc.operation, got, tc.expected)
			}
		})
	}
}

func TestUnsupportedConversionReason(t *testing.T) {
	zonalKey := meta.ZonalKey(name, zone)
	regionalKey := meta.RegionalKey(name, region)

	testCases := []struct {
		name           string
		volKey         *meta.Key
		disk           *gce.CloudDisk
		expUnsupported bool
		expSubstr      string
	}{
		{
			name:   "a zonal single writer disk can be converted",
			volKey: zonalKey,
			disk:   gce.CloudDiskFromV1(&compute.Disk{Name: name, Type: "pd-balanced"}),
		},
		{
			// There is no conversion API for regional disks.
			name:           "regional disks cannot be converted",
			volKey:         regionalKey,
			disk:           gce.CloudDiskFromV1(&compute.Disk{Name: name, Type: "pd-balanced"}),
			expUnsupported: true,
			expSubstr:      "regional",
		},
		{
			// The access mode is how a v1 disk reports shared write access.
			name:           "disks with many writers cannot be converted",
			volKey:         zonalKey,
			disk:           gce.CloudDiskFromV1(&compute.Disk{Name: name, Type: "pd-balanced", AccessMode: constants.GCEReadWriteManyAccessMode}),
			expUnsupported: true,
			expSubstr:      "multi-writer",
		},
		{
			// A beta disk reports the same thing through multiWriter instead.
			name:           "multi writer beta disks cannot be converted",
			volKey:         zonalKey,
			disk:           gce.CloudDiskFromBeta(&computebeta.Disk{Name: name, Type: "pd-balanced", MultiWriter: true}),
			expUnsupported: true,
			expSubstr:      "multi-writer",
		},
		{
			// The zone check must not depend on having read the disk.
			name:           "regional is rejected even without a disk",
			volKey:         regionalKey,
			disk:           nil,
			expUnsupported: true,
			expSubstr:      "regional",
		},
		{
			name:   "a missing disk is not itself a reason to refuse",
			volKey: zonalKey,
			disk:   nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := unsupportedConversionReason(tc.volKey, tc.disk)
			if tc.expUnsupported {
				if got == "" {
					t.Fatalf("unsupportedConversionReason = \"\"; want a reason")
				}
				if !strings.Contains(got, tc.expSubstr) {
					t.Errorf("Got reason %q; want it to mention %q", got, tc.expSubstr)
				}
				return
			}
			if got != "" {
				t.Errorf("unsupportedConversionReason = %q; want \"\"", got)
			}
		})
	}
}

func TestConversionErrorClassification(t *testing.T) {
	testCases := []struct {
		name           string
		err            error
		expTerminal    bool
		expInProgress  bool
		expRetrySubstr string
	}{
		{
			// The only reason that means the conversion can never succeed.
			name:        "unsupported conversion intent is terminal",
			err:         conversionAPIError(400, "DISK_TYPE_CONVERSION_UNSUPPORTED", "unsupported"),
			expTerminal: true,
		},
		{
			// Shares its status with the terminal case, so the reason decides.
			name:           "a busy disk means a conversion is already running",
			err:            conversionAPIError(400, "resourceNotReady", "disk is busy"),
			expInProgress:  true,
			expRetrySubstr: "not ready",
		},
		{
			name:           "a rate limit is explained and retried",
			err:            conversionAPIError(429, "rateLimitExceeded", "too many requests"),
			expRetrySubstr: "limit on disk conversion calls",
		},
		{
			name:           "a snapshot still holding the disk is explained and retried",
			err:            conversionAPIError(400, "RESOURCE_IN_USE_BY_ANOTHER_RESOURCE", "in use"),
			expRetrySubstr: "a snapshot of the disk is still in use",
		},
		{
			// Returned when more than the allowed number of disk conversions run
			// at once in a project and region. Observed as the ErrorInfo reason
			// alongside an outer rateLimitExceeded.
			name:           "the concurrent operations limit is explained and retried",
			err:            conversionAPIError(429, "CONCURRENT_OPERATIONS_QUOTA_EXCEEDED", "quota on concurrent operations exceeded"),
			expRetrySubstr: "limit on concurrent operations",
		},
		{
			name:           "a stockout is explained and retried",
			err:            conversionAPIError(503, "ZONE_RESOURCE_POOL_EXHAUSTED", "no capacity"),
			expRetrySubstr: "capacity",
		},
		{
			// The 412 seen when the project is not allowed to convert disks. It
			// has no specific explanation but must not be treated as terminal,
			// or the volume would give up on a conversion that can still happen.
			name: "an unrecognised reason is retried without an explanation",
			err:  conversionAPIError(412, "conditionNotMet", "feature is not available for this project"),
		},
		{
			name: "an error that is not from the API is retried",
			err:  fmt.Errorf("connection refused"),
		},
		{
			name: "no error is not a failure",
			err:  nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnsupportedConversionIntentError(tc.err); got != tc.expTerminal {
				t.Errorf("isUnsupportedConversionIntentError = %v; want %v", got, tc.expTerminal)
			}
			if got := isConversionInProgressError(tc.err); got != tc.expInProgress {
				t.Errorf("isConversionInProgressError = %v; want %v", got, tc.expInProgress)
			}
			got := conversionRetryReason(tc.err)
			if tc.expRetrySubstr == "" {
				if got != "" {
					t.Errorf("conversionRetryReason = %q; want \"\"", got)
				}
				return
			}
			if !strings.Contains(got, tc.expRetrySubstr) {
				t.Errorf("Got retry reason %q; want it to mention %q", got, tc.expRetrySubstr)
			}
		})
	}
}

func TestConversionErrorReasonPrefersErrorInfo(t *testing.T) {
	// The top level error item carries only a generic reason, so the machine
	// readable one in the details has to win.
	err := conversionAPIError(400, "DISK_TYPE_CONVERSION_UNSUPPORTED", "unsupported")
	if got := gce.GCEErrorReason(err); got != "DISK_TYPE_CONVERSION_UNSUPPORTED" {
		t.Errorf("Got reason %q; want the ErrorInfo reason", got)
	}

	// With no details the top level reason is all there is.
	onlyTopLevel := &googleapi.Error{
		Code:   400,
		Errors: []googleapi.ErrorItem{{Reason: "badRequest", Message: "bad"}},
	}
	if got := gce.GCEErrorReason(onlyTopLevel); got != "badRequest" {
		t.Errorf("Got reason %q; want badRequest", got)
	}

	// A simulated rate limit must not fall back to a bad request reason, which
	// would classify a retriable failure as terminal.
	rateLimited := conversionAPIError(http.StatusTooManyRequests, "rateLimitExceeded", "slow down")
	rateLimited.Details = nil
	if got := gce.GCEErrorReason(rateLimited); got != "rateLimitExceeded" {
		t.Errorf("Got reason %q; want rateLimitExceeded", got)
	}
	if isUnsupportedConversionIntentError(rateLimited) {
		t.Error("A rate limit was classified as an unsupported conversion")
	}

	// The cloud provider returns convert API errors as gRPC status errors,
	// which must still carry the reason GCE gave.
	statusErr := gce.NewConversionStatusError(codes.InvalidArgument, err)
	if got := status.Code(statusErr); got != codes.InvalidArgument {
		t.Errorf("Got status code %v; want InvalidArgument", got)
	}
	if got := gce.GCEErrorReason(statusErr); got != "DISK_TYPE_CONVERSION_UNSUPPORTED" {
		t.Errorf("Got reason %q from a status error; want the ErrorInfo reason", got)
	}

	if got := gce.GCEErrorReason(fmt.Errorf("not an api error")); got != "" {
		t.Errorf("Got reason %q; want \"\" for a non API error", got)
	}
}

func TestControllerExpandVolume_ConversionGuard(t *testing.T) {
	className := "vac-hyperdisk"
	requestsHyperdisk := &storagev1beta1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		DriverName: "pd.csi.storage.gke.io",
		Parameters: map[string]string{"type": "hyperdisk-balanced"},
	}

	testCases := []struct {
		name                     string
		enableDiskTypeConversion bool
		annotations              map[string]string
		// pvc is the PVC the PV's claimRef points at, or nil if the PV should
		// have no claimRef, as if the PVC or its VAC reference were removed.
		pvc                  *corev1.PersistentVolumeClaim
		vac                  *storagev1beta1.VolumeAttributesClass
		diskType             string
		retryAfterCompletion bool
		expErrCode           codes.Code
	}{
		{
			name:                     "expands when no conversion is recorded",
			enableDiskTypeConversion: true,
			expErrCode:               codes.OK,
		},
		{
			// Resizing mid conversion races the copy the conversion is making.
			name:                     "blocks expand while a conversion is queued and still requested",
			enableDiskTypeConversion: true,
			annotations:              map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
			},
			vac:        requestsHyperdisk,
			expErrCode: codes.Unavailable,
		},
		{
			// The VAC was deleted (or the PVC no longer references one) while
			// the conversion was still queued, and the volume never detached
			// to run startQueuedConversionOnDetach. Without this reconciling
			// here too, the volume would stay blocked forever.
			name:                     "unblocks expand when a queued conversion's VolumeAttributesClass was removed",
			enableDiskTypeConversion: true,
			annotations:              map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
			expErrCode:               codes.OK,
		},
		{
			// The VAC still exists but no longer asks for a different type,
			// e.g. it was edited back to the disk's current type.
			name:                     "unblocks expand when a queued conversion's VolumeAttributesClass no longer requests a different type",
			enableDiskTypeConversion: true,
			annotations:              map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
			pvc: &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
				Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
			},
			vac: &storagev1beta1.VolumeAttributesClass{
				ObjectMeta: metav1.ObjectMeta{Name: className},
				DriverName: "pd.csi.storage.gke.io",
				Parameters: map[string]string{"type": "pd-balanced"},
			},
			expErrCode: codes.OK,
		},
		{
			name:                     "blocks expand while a conversion is running",
			enableDiskTypeConversion: true,
			annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			expErrCode: codes.Unavailable,
		},
		{
			// The URL identifies an operation that still needs to be polled. The
			// first expand must wait for the watcher to record completion and
			// reconcile the PV before retrying the resize.
			name:                     "expands after the conversion watcher reconciles completion",
			enableDiskTypeConversion: true,
			annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			diskType:             "hyperdisk-balanced",
			retryAfterCompletion: true,
			expErrCode:           codes.Unavailable,
		},
		{
			name:                     "does not consult the PV when conversion is disabled",
			enableDiskTypeConversion: false,
			annotations:              map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
			expErrCode:               codes.OK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()

			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: tc.annotations},
			}
			objects := []runtime.Object{pv}
			if tc.pvc != nil {
				pv.Spec.ClaimRef = &corev1.ObjectReference{Name: tc.pvc.Name, Namespace: tc.pvc.Namespace}
				objects = append(objects, tc.pvc)
			}
			if tc.vac != nil {
				objects = append(objects, tc.vac)
			}
			kubeClient := newConversionKubeClient(objects...)
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			diskType := tc.diskType
			if diskType == "" {
				diskType = "pd-balanced"
			}
			disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: diskType, SizeGb: 20}
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: tc.enableDiskTypeConversion})
			defer gceDriver.cs.WaitForConversionWorkers()
			if tc.retryAfterCompletion {
				// Keep the background poll deterministic; the fake reports the LRO
				// complete on its first check.
				gceDriver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: math.MaxInt32}
			}

			expandRequest := &csi.ControllerExpandVolumeRequest{
				VolumeId:      testVolumeID,
				CapacityRange: &csi.CapacityRange{RequiredBytes: common.GbToBytes(30)},
			}
			_, err = gceDriver.cs.ControllerExpandVolume(context.Background(), expandRequest)

			if gotCode := status.Code(err); gotCode != tc.expErrCode {
				t.Errorf("Expected error code %v, got %v (err: %v)", tc.expErrCode, gotCode, err)
			}
			if tc.retryAfterCompletion {
				if err := wait.PollUntilContextTimeout(context.Background(), pollInterval, 5*time.Second, true, func(ctx context.Context) (bool, error) {
					pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
					if getErr != nil {
						return false, nil
					}
					return pv.Annotations[constants.DiskTypeConversionOperationKey] == "" &&
						pv.Annotations[constants.DiskTypeConvertedToKey] == "hyperdisk-balanced", nil
				}); err != nil {
					t.Errorf("Timed out waiting for conversion completion and reconciliation before retrying expand: %v", err)
				}
				gceDriver.cs.WaitForConversionWorkers()
				_, retryErr := gceDriver.cs.ControllerExpandVolume(context.Background(), expandRequest)
				if retryErr != nil {
					t.Fatalf("Expected expand retry to succeed after conversion reconciliation, got: %v", retryErr)
				}
			}
		})
	}
}

func TestCreateSnapshot_ConversionGuard(t *testing.T) {
	testCases := []struct {
		name                     string
		enableDiskTypeConversion bool
		annotations              map[string]string
		expErrCode               codes.Code
	}{
		{
			name:                     "creates a snapshot when no conversion is recorded",
			enableDiskTypeConversion: true,
			expErrCode:               codes.OK,
		},
		{
			// The conversion snapshots the disk behind the scenes, so a
			// concurrent snapshot request races it for the same resource.
			name:                     "blocks snapshot while a conversion is running",
			enableDiskTypeConversion: true,
			annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			expErrCode: codes.Unavailable,
		},
		{
			name:                     "does not consult the PV when conversion is disabled",
			enableDiskTypeConversion: false,
			annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
			expErrCode: codes.OK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()

			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: tc.annotations},
			}
			kubeClient := newConversionKubeClient(pv)
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 20}
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: tc.enableDiskTypeConversion})
			defer gceDriver.cs.WaitForConversionWorkers()

			_, err = gceDriver.cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{
				Name:           name,
				SourceVolumeId: testVolumeID,
			})

			if gotCode := status.Code(err); gotCode != tc.expErrCode {
				t.Errorf("Expected error code %v, got %v (err: %v)", tc.expErrCode, gotCode, err)
			}
		})
	}
}

func TestStartQueuedConversionOnDetach(t *testing.T) {
	testCases := []struct {
		name                     string
		enableDiskTypeConversion bool
		annotations              map[string]string
		// expStarted is whether the queued conversion should be acted on.
		expStarted bool
	}{
		{
			name:                     "starts a queued conversion",
			enableDiskTypeConversion: true,
			annotations:              map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
			expStarted:               true,
		},
		{
			name:                     "does nothing when no conversion is queued",
			enableDiskTypeConversion: true,
			annotations:              nil,
		},
		{
			// A self link means a conversion is already running, so starting
			// another would convert the disk twice.
			name:                     "does not restart a conversion that is already running",
			enableDiskTypeConversion: true,
			annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
			},
		},
		{
			name:                     "does nothing when conversion is disabled",
			enableDiskTypeConversion: false,
			annotations:              map[string]string{constants.DiskTypeConversionOperationKey: constants.ConversionStatePending},
		},
	}

	className := "vac-hyperdisk"
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			kubeClient := newConversionKubeClient(
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: tc.annotations},
					Spec: corev1.PersistentVolumeSpec{
						ClaimRef: &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"},
					},
				},
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
					Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
				},
				&storagev1beta1.VolumeAttributesClass{
					ObjectMeta: metav1.ObjectMeta{Name: className},
					DriverName: "pd.csi.storage.gke.io",
					Parameters: map[string]string{"type": "hyperdisk-balanced"},
				},
			)
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: tc.enableDiskTypeConversion})
			defer gceDriver.cs.WaitForConversionWorkers()
			_, volKey, err := common.VolumeIDToKey(testVolumeID)
			if err != nil {
				t.Fatalf("Failed to convert volume id to key: %v", err)
			}

			gceDriver.cs.startQueuedConversionOnDetach(context.Background(), project, volKey)
			// The conversion runs in the background, so wait for it rather than
			// guessing how long it needs.
			gceDriver.cs.WaitForConversionWorkers()
			defer gceDriver.cs.stopConversionWatcher(volKey)

			if started := fcp.ConversionCalled(); started != tc.expStarted {
				t.Errorf("Conversion started = %v; want %v", started, tc.expStarted)
			}
		})
	}
}

func TestMarkConversionPendingKeepsRunningOperation(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-running"

	testCases := []struct {
		name string
		// existing is the conversion annotation the volume starts with.
		existing string
		expected string
	}{
		{
			// Losing the operation would leave nothing to track or poll, and the
			// completion checks would treat the finished conversion as one that
			// never ran.
			name:     "a running conversion keeps its operation",
			existing: operation,
			expected: operation,
		},
		{
			name:     "a queued conversion stays queued",
			existing: constants.ConversionStatePending,
			expected: constants.ConversionStatePending,
		},
		{
			name:     "a volume with no conversion is marked pending",
			existing: "",
			expected: constants.ConversionStatePending,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			annotations := map[string]string{}
			if tc.existing != "" {
				annotations[constants.DiskTypeConversionOperationKey] = tc.existing
			}
			kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
			})
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
			defer gceDriver.cs.WaitForConversionWorkers()
			_, volKey, err := common.VolumeIDToKey(testVolumeID)
			if err != nil {
				t.Fatalf("Failed to convert volume id to key: %v", err)
			}

			gceDriver.cs.markConversionPending(context.Background(), volKey, volKey.Name, testVolumeID)

			pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get PersistentVolume: %v", err)
			}
			if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != tc.expected {
				t.Errorf("Got conversion annotation %q; want %q", got, tc.expected)
			}
		})
	}
}

func TestConversionInProgressKeepsOperation(t *testing.T) {
	// A retry that races a conversion the driver already started gets
	// resourceNotReady back. The operation already recorded must survive it.
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-running"

	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
		},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fcp.ConversionTestParams.TypeConversionErr = conversionAPIError(400, "resourceNotReady", "disk is busy")

	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()

	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced"},
	})
	if gotCode := status.Code(err); gotCode != codes.Unavailable {
		t.Errorf("Expected Unavailable, got %v (err: %v)", gotCode, err)
	}

	pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", getErr)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != operation {
		t.Errorf("Got conversion annotation %q; want the running operation %q", got, operation)
	}
}

func TestConversionClassificationIsByReasonNotStatus(t *testing.T) {
	// Every case here is an HTTP 400 or 403, so classifying on the status alone
	// cannot tell them apart. Only the first can never succeed.
	testCases := []struct {
		name        string
		err         error
		expTerminal bool
		reason      string
	}{
		{
			name:        "a rejected parameter value is terminal",
			err:         conversionAPIError(400, "badRequest", "Requested provisioned IOPS cannot be smaller than 3000."),
			expTerminal: true,
			reason:      "retrying sends the same rejected value again",
		},
		{
			name:        "a conversion already running is not terminal",
			err:         conversionAPIError(400, "resourceNotReady", "disk is busy"),
			expTerminal: false,
			reason:      "the disk is being rebuilt and the volume must stay blocked",
		},
		{
			name:        "a snapshot still holding the disk is not terminal",
			err:         conversionAPIError(400, "RESOURCE_IN_USE_BY_ANOTHER_RESOURCE", "in use"),
			expTerminal: false,
			reason:      "the user can delete the snapshot and the conversion then proceeds",
		},
		{
			name:        "a quota denial is not terminal",
			err:         conversionAPIError(403, "quotaExceeded", "Quota exceeded"),
			expTerminal: false,
			reason:      "the PRD requires retrying until the limit clears",
		},
		{
			name:        "a rate limit is not terminal",
			err:         conversionAPIError(403, "rateLimitExceeded", "too many requests"),
			expTerminal: false,
			reason:      "the PRD requires retrying until the limit clears",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnsupportedConversionIntentError(tc.err); got != tc.expTerminal {
				t.Errorf("isUnsupportedConversionIntentError = %v; want %v because %s", got, tc.expTerminal, tc.reason)
			}
		})
	}
}

func TestInProgressIsCheckedBeforeTerminal(t *testing.T) {
	// resourceNotReady shares its status with the terminal cases, so if the
	// terminal check ran first the volume would be released while GCE was still
	// rebuilding its disk.
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fcp.ConversionTestParams.TypeConversionErr = conversionAPIError(400, "resourceNotReady", "disk is busy")

	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()
	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced"},
	})

	// Unavailable means "still going, ask again"; InvalidArgument would mean the
	// modification had been abandoned.
	if gotCode := status.Code(err); gotCode != codes.Unavailable {
		t.Errorf("Expected Unavailable for a conversion already running, got %v (err: %v)", gotCode, err)
	}

	pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", getErr)
	}
	// The volume has to stay blocked while the disk is being rebuilt.
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got == "" {
		t.Errorf("Volume was left unblocked while a conversion was running")
	}
}

// waitForNoConversionWatchers blocks until no conversion watcher is running, so
// that a test does not restore package globals while a watcher is still using
// them. A watcher deregisters only after it has finished, including the event it
// emits after clearing the annotation.
func waitForNoConversionWatchers(cs *GCEControllerServer) {
	cs.WaitForConversionWorkers()
}

// Terminal failures are recorded so later retries do not repeat them.
func TestConversionFailureIsReportedOnRetry(t *testing.T) {
	// A conversion that ran and failed for a retriable reason is reported when
	// the next conversion starts, so that the reason reaches the claim rather
	// than being visible only as an event.
	const lastError = "operation op-1 failed: ZONE_RESOURCE_POOL_EXHAUSTED: no capacity"

	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: constants.ConversionStatePending,
				constants.DiskTypeConversionLastErrorKey: lastError,
			},
		},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}

	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()

	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced"},
	})
	if gotCode := status.Code(err); gotCode != codes.Unavailable {
		t.Fatalf("Expected Unavailable, got %v (err: %v)", gotCode, err)
	}
	if !strings.Contains(err.Error(), lastError) {
		t.Errorf("Error %q does not report the failure of the previous conversion", err)
	}

	pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", getErr)
	}
	if _, ok := pv.Annotations[constants.DiskTypeConversionLastErrorKey]; ok {
		t.Errorf("The failure was reported but not cleared, so it will be reported again")
	}
	_, volKey, keyErr := common.VolumeIDToKey(testVolumeID)
	if keyErr != nil {
		t.Fatalf("Failed to convert volume id to key: %v", keyErr)
	}
	gceDriver.cs.stopConversionWatcher(volKey)
}

func TestTerminalConversionFailurePreventsRetryForSameTarget(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-terminal"
	const target = "hyperdisk-balanced"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
				constants.DiskTypeConversionTargetKey:    target,
			},
		},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }
	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	failure := conversionAPIError(400, "DISK_TYPE_CONVERSION_UNSUPPORTED", "unsupported conversion")
	if err := gceDriver.cs.recordFailedConversion(context.Background(), project, volKey, volKey.Name, operation, failure); err != nil {
		t.Fatalf("recordFailedConversion returned an error: %v", err)
	}

	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PV after terminal failure: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionInfeasibleIntentKey]; got != "type="+target+",sizeGb=200" {
		t.Fatalf("infeasible intent = %q; want %q", got, "type="+target+",sizeGb=200")
	}
	if got := pv.Annotations[constants.DiskTypeConversionInfeasibleKey]; !strings.Contains(got, failure.Error()) {
		t.Fatalf("infeasible reason = %q; want it to contain %q", got, failure)
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Fatalf("terminal operation annotation was not cleared: %q", pv.Annotations[constants.DiskTypeConversionOperationKey])
	}

	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": target},
	})
	if got := status.Code(err); got != codes.InvalidArgument {
		t.Fatalf("retry status = %v (err %v); want InvalidArgument", got, err)
	}
	if fcp.ConversionTestParams.TypeConversionCalled {
		t.Fatal("GCE conversion API was called again for the known-infeasible target")
	}
}

// ModifyVolume shares the per-volume exclusion used by other operations.
func TestControllerModifyVolumeSerializesWithOtherVolumeOperations(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	if !gceDriver.cs.volumeLocks.TryAcquire(testVolumeID) {
		t.Fatal("failed to acquire test volume lock")
	}
	defer gceDriver.cs.volumeLocks.Release(testVolumeID)

	_, err := gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced"},
	})
	if got := status.Code(err); got != codes.Aborted {
		t.Fatalf("ControllerModifyVolume status = %v (err %v), want %v", got, err, codes.Aborted)
	}
}

func TestStaleWatcherDoesNotClearNewerConversion(t *testing.T) {
	// A conversion that has been superseded must not write its outcome: doing so
	// would release a volume whose newer conversion is still running.
	const oldOp = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-old"
	const newOp = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-new"

	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: newOp,
				constants.DiskTypeConversionSourceKey:    "pd-balanced",
			},
		},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume id to key: %v", err)
	}

	// The superseded conversion reports its outcome and must be ignored.
	if err := gceDriver.cs.requeueFailedConversion(context.Background(), volKey, volKey.Name, oldOp, errors.New("stale conversion failure")); err != nil {
		t.Fatalf("requeueFailedConversion returned an error: %v", err)
	}
	pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume after stale requeue: %v", getErr)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != newOp {
		t.Errorf("The newer conversion was overwritten by a stale requeue: got %q; want %q", got, newOp)
	}
	if got := pv.Annotations[constants.DiskTypeConversionLastErrorKey]; got != "" {
		t.Errorf("A stale failure was recorded for the newer conversion: %q", got)
	}

	if err := gceDriver.cs.recordCompletedConversion(context.Background(), volKey, volKey.Name, oldOp, "hyperdisk-balanced"); err != nil {
		t.Fatalf("recordCompletedConversion returned an error: %v", err)
	}

	pv, getErr = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", getErr)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != newOp {
		t.Errorf("The running conversion was cleared by a superseded one: got %q; want %q", got, newOp)
	}
	if _, ok := pv.Annotations[constants.DiskTypeConvertedToKey]; ok {
		t.Errorf("A superseded conversion recorded converted-to")
	}

	// The conversion the volume is actually on still records normally.
	if err := gceDriver.cs.recordCompletedConversion(context.Background(), volKey, volKey.Name, newOp, "hyperdisk-balanced"); err != nil {
		t.Fatalf("recordCompletedConversion returned an error: %v", err)
	}
	pv, getErr = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", getErr)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != constants.ConversionStateReconciling {
		t.Errorf("The current conversion state = %q; want %q until VAC reconciliation", got, constants.ConversionStateReconciling)
	}
	if got := pv.Annotations[constants.DiskTypeConvertedToKey]; got != "hyperdisk-balanced" {
		t.Errorf("Got converted-to %q; want hyperdisk-balanced", got)
	}
	// The PRD requires both annotations after a conversion, so the record of
	// what the disk was converted from has to survive.
	if got := pv.Annotations[constants.DiskTypeConvertedFromKey]; got != "pd-balanced" {
		t.Errorf("Got converted-from %q; want pd-balanced", got)
	}
	if err := gceDriver.cs.clearConversionReconciliation(context.Background(), volKey, volKey.Name, "hyperdisk-balanced", newOp); err != nil {
		t.Fatalf("Failed to clear reconciled state: %v", err)
	}
	pv, getErr = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("Failed to get PersistentVolume after reconciliation: %v", getErr)
	}
	if _, ok := pv.Annotations[constants.DiskTypeConversionOperationKey]; ok {
		t.Errorf("Reconciled conversion marker was not cleared")
	}
}

// A stale worker cannot clear a newer reconciliation for the same type.
func TestStaleReconcilerCannotClearNewerReconciliationForSameDiskType(t *testing.T) {
	const oldOp = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-old-reconcile"
	const newOp = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-new-reconcile"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			constants.DiskTypeConversionOperationKey: oldOp,
		}},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }
	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID to key: %v", err)
	}

	// The older reconciliation is delayed while a newer conversion completes
	// back to the same disk type. Disk type alone cannot distinguish the two.
	if err := gceDriver.cs.recordCompletedConversion(context.Background(), volKey, volKey.Name, oldOp, "hyperdisk-balanced"); err != nil {
		t.Fatalf("recordCompletedConversion(old) returned an error: %v", err)
	}
	if err := k8sclient.SetPVAnnotation(context.Background(), name, constants.DiskTypeConversionOperationKey, newOp); err != nil {
		t.Fatalf("Failed to stage newer operation URL: %v", err)
	}
	if err := gceDriver.cs.recordCompletedConversion(context.Background(), volKey, volKey.Name, newOp, "hyperdisk-balanced"); err != nil {
		t.Fatalf("recordCompletedConversion(new) returned an error: %v", err)
	}

	if err := gceDriver.cs.clearConversionReconciliation(context.Background(), volKey, volKey.Name, "hyperdisk-balanced", oldOp); err != nil {
		t.Fatalf("stale clear returned an error: %v", err)
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != constants.ConversionStateReconciling {
		t.Fatalf("newer reconciliation state = %q, want %q", got, constants.ConversionStateReconciling)
	}
	if got := pv.Annotations[constants.DiskTypeConversionReconciliationIDKey]; got != newOp {
		t.Fatalf("newer reconciliation identity = %q, want %q", got, newOp)
	}
	if err := gceDriver.cs.clearConversionReconciliation(context.Background(), volKey, volKey.Name, "hyperdisk-balanced", newOp); err != nil {
		t.Fatalf("current reconciliation clear returned an error: %v", err)
	}
	pv, err = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume after current clear: %v", err)
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Fatal("current reconciliation marker was not cleared")
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionReconciliationIDKey]; exists {
		t.Fatal("current reconciliation identity was not cleared")
	}
}

// beforeVACGetClient calls beforeGet ahead of every storage.k8s.io/v1
// VolumeAttributesClass get, outside the wrapped fake's lock.
type beforeVACGetClient struct {
	kubernetes.Interface
	beforeGet func()
}

func (c *beforeVACGetClient) StorageV1() storagev1client.StorageV1Interface {
	return &beforeVACGetStorageV1{StorageV1Interface: c.Interface.StorageV1(), beforeGet: c.beforeGet}
}

type beforeVACGetStorageV1 struct {
	storagev1client.StorageV1Interface
	beforeGet func()
}

func (s *beforeVACGetStorageV1) VolumeAttributesClasses() storagev1client.VolumeAttributesClassInterface {
	return &beforeVACGet{VolumeAttributesClassInterface: s.StorageV1Interface.VolumeAttributesClasses(), beforeGet: s.beforeGet}
}

type beforeVACGet struct {
	storagev1client.VolumeAttributesClassInterface
	beforeGet func()
}

func (v *beforeVACGet) Get(ctx context.Context, name string, opts metav1.GetOptions) (*storagev1.VolumeAttributesClass, error) {
	v.beforeGet()
	return v.VolumeAttributesClassInterface.Get(ctx, name, opts)
}

// A completed conversion clears the marker that blocks the volume before it
// applies the latest VolumeAttributesClass, so that a failure applying the class
// cannot leave the volume unattachable. Attach is still kept out until the class
// has been acted on, by the exclusive volume lock the reconciliation holds.
func TestConversionCompletionClearsMarkerBeforeApplyingLatestClass(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-complete"
	className := "vac-completion-race"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
			}},
			Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: "pvc", Namespace: "default"}},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		},
		&storagev1beta1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{Name: className},
			DriverName: "pd.csi.storage.gke.io",
			Parameters: map[string]string{"type": "hyperdisk-balanced"},
		},
	)
	enteredVACRead := make(chan struct{})
	releaseVACRead := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseVACRead) }) }
	defer release()
	var blockOnce sync.Once
	// The read is held before it reaches the fake: a reactor runs under the
	// fake's lock, which would also block the second controller's PV reads.
	blockingClient := &beforeVACGetClient{Interface: kubeClient, beforeGet: func() {
		blockOnce.Do(func() {
			close(enteredVACRead)
			<-releaseVACRead
		})
	}}
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return blockingClient, nil }
	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	first := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer first.cs.WaitForConversionWorkers()
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}

	finishDone := make(chan bool, 1)
	go func() {
		finishDone <- first.cs.finishWatchedConversion(context.Background(), project, volKey, volKey.Name, operation, "")
	}()
	select {
	case <-enteredVACRead:
	case <-time.After(5 * time.Second):
		t.Fatal("completion did not reach the blocked VAC read")
	}

	if first.cs.volumeLocks.TryAcquireShared(testVolumeID) {
		first.cs.volumeLocks.ReleaseShared(testVolumeID)
		t.Fatal("an attach could take the volume lock while the latest class was still being applied")
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PV during reconciliation: %v", err)
	}
	if got, exists := pv.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Fatalf("conversion state while applying the latest class = %q, want it cleared first", got)
	}
	if got := pv.Annotations[constants.DiskTypeConvertedToKey]; got != "hyperdisk-balanced" {
		t.Fatalf("converted-to = %q, want hyperdisk-balanced", got)
	}
	release()
	select {
	case finished := <-finishDone:
		if !finished {
			t.Fatal("completion watcher did not finish reconciliation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("completion watcher did not finish reconciliation")
	}
	first.cs.WaitForConversionWorkers()
	if !first.cs.volumeLocks.TryAcquireShared(testVolumeID) {
		t.Fatal("the volume lock was still held after reconciliation finished")
	}
	first.cs.volumeLocks.ReleaseShared(testVolumeID)
	pv, err = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PV after reconciliation: %v", err)
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Fatalf("conversion state remained after successful reconciliation: %q", pv.Annotations[constants.DiskTypeConversionOperationKey])
	}
}

func TestInfeasibleVACDuringConversionCompletionIsRecordedBeforeUnblocking(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-complete-infeasible"
	className := "vac-infeasible-after-conversion"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
			}},
			Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: "pvc", Namespace: "default"}},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		},
		&storagev1beta1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{Name: className},
			DriverName: "pd.csi.storage.gke.io",
			Parameters: map[string]string{"type": "hyperdisk-throughput", "iops": "3000"},
		},
	)
	kubeClient.PrependReactor("patch", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInvalid(
			corev1.SchemeGroupVersion.WithKind("PersistentVolumeClaim").GroupKind(), "pvc", nil)
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}

	if finished := gceDriver.cs.finishWatchedConversion(context.Background(), project, volKey, volKey.Name, operation, ""); !finished {
		t.Fatal("completion watcher did not finish reconciliation")
	}
	gceDriver.cs.WaitForConversionWorkers()

	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to read PV after reconciliation: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionInfeasibleIntentKey]; got != "type=hyperdisk-throughput,sizeGb=200,iops=3000" {
		t.Fatalf("infeasible intent = %q; want type=hyperdisk-throughput,sizeGb=200,iops=3000", got)
	}
	if got := pv.Annotations[constants.DiskTypeConversionInfeasibleKey]; !strings.Contains(got, "IOPS cannot be specified") {
		t.Fatalf("infeasible reason = %q; want an IOPS incompatibility", got)
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Fatalf("reconciliation marker was not cleared after recording infeasibility: %q", pv.Annotations[constants.DiskTypeConversionOperationKey])
	}
	if fcp.ConversionTestParams.TypeConversionCalled {
		t.Fatal("infeasible VAC started a follow-up conversion")
	}
	events, err := kubeClient.CoreV1().Events(metav1.NamespaceDefault).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Failed to list events: %v", err)
	}
	var failureEventFound bool
	for _, event := range events.Items {
		if event.Reason == constants.DiskTypeConversionFailedReason {
			failureEventFound = true
			break
		}
	}
	if !failureEventFound {
		t.Fatalf("no %s event was emitted during reconciliation", constants.DiskTypeConversionFailedReason)
	}
}

func TestVACChangeWhileConversionCompletionIsReconcilingStartsNextOperation(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-complete"
	className := "vac-change-during-completion"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: operation,
			}},
			Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: "pvc", Namespace: "default"}},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		},
		&storagev1beta1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{Name: className},
			DriverName: "pd.csi.storage.gke.io",
			Parameters: map[string]string{"type": "hyperdisk-balanced"},
		},
	)
	enteredVACRead := make(chan struct{})
	releaseVACRead := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseVACRead) }) }
	defer release()
	var blockOnce sync.Once
	kubeClient.PrependReactor("get", "volumeattributesclasses", func(k8stesting.Action) (bool, runtime.Object, error) {
		blockOnce.Do(func() {
			close(enteredVACRead)
			<-releaseVACRead
		})
		return false, nil, nil
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }
	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}

	finishDone := make(chan bool, 1)
	go func() {
		finishDone <- gceDriver.cs.finishWatchedConversion(context.Background(), project, volKey, volKey.Name, operation, "")
	}()
	select {
	case <-enteredVACRead:
	case <-time.After(5 * time.Second):
		t.Fatal("completion did not reach the blocked VAC read")
	}
	obj, err := kubeClient.Tracker().Get(storagev1beta1.SchemeGroupVersion.WithResource("volumeattributesclasses"), "", className)
	if err != nil {
		t.Fatalf("Failed to get VAC during the blocked reconciliation: %v", err)
	}
	vac := obj.(*storagev1beta1.VolumeAttributesClass)
	vac.Parameters["type"] = "hyperdisk-extreme"
	if err := kubeClient.Tracker().Update(storagev1beta1.SchemeGroupVersion.WithResource("volumeattributesclasses"), vac, ""); err != nil {
		t.Fatalf("Failed to update VAC during conversion completion: %v", err)
	}
	release()
	select {
	case finished := <-finishDone:
		if !finished {
			t.Fatal("completion watcher did not finish reconciliation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("completion watcher did not finish reconciliation")
	}
	if !fcp.ConversionTestParams.TypeConversionCalled || fcp.ConversionTestParams.TypeConversionTargetType != "hyperdisk-extreme" {
		t.Fatalf("next conversion call=%v target=%q; want true and hyperdisk-extreme", fcp.ConversionTestParams.TypeConversionCalled, fcp.ConversionTestParams.TypeConversionTargetType)
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PV after reconciliation: %v", err)
	}
	if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got == "" || got == constants.ConversionStateReconciling {
		t.Fatalf("new conversion state = %q; want the next GCE operation to remain recorded", got)
	}
	gceDriver.cs.stopConversionWatcher(volKey)
}

func TestVACChangedDuringConversionStartsAnother(t *testing.T) {
	// The class can be changed while a conversion is running, so what it asks
	// for when the conversion ends decides whether another one follows.
	className := "vac-hd-extreme"
	testCases := []struct {
		name string
		// vacType is what the class asks for once the first conversion ends.
		vacType string
		// diskTypeAfter is what the disk is after the first conversion.
		diskTypeAfter  string
		expectSecond   bool
		expectedTarget string
	}{
		{
			name:           "a class asking for a different type starts another conversion",
			vacType:        "hyperdisk-extreme",
			diskTypeAfter:  "hyperdisk-balanced",
			expectSecond:   true,
			expectedTarget: "hyperdisk-extreme",
		},
		{
			name:          "a class matching the disk starts nothing",
			vacType:       "hyperdisk-balanced",
			diskTypeAfter: "hyperdisk-balanced",
			expectSecond:  false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			oldGetKubeClient := k8sclient.GetClient
			defer func() { k8sclient.GetClient = oldGetKubeClient }()
			kubeClient := newConversionKubeClient(
				&corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: name},
					Spec: corev1.PersistentVolumeSpec{
						ClaimRef: &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"},
					},
				},
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
					Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
				},
				&storagev1beta1.VolumeAttributesClass{
					ObjectMeta: metav1.ObjectMeta{Name: className},
					DriverName: "pd.csi.storage.gke.io",
					Parameters: map[string]string{"type": tc.vacType},
				},
			)
			k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

			disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: tc.diskTypeAfter, SizeGb: 200}
			fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}

			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
			defer gceDriver.cs.WaitForConversionWorkers()
			_, volKey, err := common.VolumeIDToKey(testVolumeID)
			if err != nil {
				t.Fatalf("Failed to convert volume id to key: %v", err)
			}

			if err := gceDriver.cs.reconcileLatestVACAfterConversion(context.Background(), project, volKey, volKey.Name, gce.CloudDiskFromV1(disk)); err != nil {
				t.Fatalf("reconcileLatestVACAfterConversion returned an error: %v", err)
			}

			if got := fcp.ConversionTestParams.TypeConversionCalled; got != tc.expectSecond {
				t.Errorf("Second conversion started=%v; want %v", got, tc.expectSecond)
			}
			if tc.expectSecond {
				if got := fcp.ConversionTestParams.TypeConversionTargetType; got != tc.expectedTarget {
					t.Errorf("Second conversion targeted %q; want %q", got, tc.expectedTarget)
				}
			}
			gceDriver.cs.stopConversionWatcher(volKey)
		})
	}
}

func TestReconcileAfterConversionSurvivesWatcherCancellation(t *testing.T) {
	// Recording a completion stops the watcher, which cancels the context the
	// poll was using. The work that follows has to run on a context that
	// outlives it, or it fails before it reads the class.
	className := "vac-hd-extreme-reconcile"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"},
			},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		},
		&storagev1beta1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{Name: className},
			DriverName: "pd.csi.storage.gke.io",
			Parameters: map[string]string{"type": "hyperdisk-extreme"},
		},
	)
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "hyperdisk-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}

	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume id to key: %v", err)
	}

	// A context in the state the watcher's own context is left in.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := gceDriver.cs.reconcileLatestVACAfterConversion(cancelledCtx, project, volKey, volKey.Name, gce.CloudDiskFromV1(disk)); err == nil {
		t.Log("reconcile on a cancelled context returned no error")
	}
	if fcp.ConversionTestParams.TypeConversionCalled {
		t.Errorf("A cancelled context started a conversion")
	}

	// The same call on a live context must reach the class and act on it.
	if err := gceDriver.cs.reconcileLatestVACAfterConversion(context.Background(), project, volKey, volKey.Name, gce.CloudDiskFromV1(disk)); err != nil {
		t.Fatalf("reconcile on a live context failed: %v", err)
	}
	if !fcp.ConversionTestParams.TypeConversionCalled {
		t.Errorf("The class asked for hyperdisk-extreme but no conversion was started")
	}
	if got := fcp.ConversionTestParams.TypeConversionTargetType; got != "hyperdisk-extreme" {
		t.Errorf("Conversion targeted %q; want hyperdisk-extreme", got)
	}
	gceDriver.cs.stopConversionWatcher(volKey)
}

// An infeasible conversion follows KEP-3751: the driver returns InvalidArgument,
// which the external-resizer records as Infeasible on the claim's
// modifyVolumeStatus, and the driver itself never writes to the claim. The
// volume must not stay blocked by the conversion it was queued for, retries of
// the same request must not reach GCE again, and a corrected class must.
func TestInfeasibleConversionIsReportedWithoutChangingTheClaim(t *testing.T) {
	className := "vac-infeasible"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()

	kubeClient := newConversionKubeClient(
		&corev1.PersistentVolume{
			// Queued while the disk was attached; it has since been detached.
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
				constants.DiskTypeConversionOperationKey: constants.ConversionStatePending,
				constants.DiskTypeConversionTargetKey:    "hyperdisk-balanced",
			}},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Name: "test-pvc", Namespace: "default"},
			},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		},
		&storagev1beta1.VolumeAttributesClass{
			ObjectMeta: metav1.ObjectMeta{Name: className},
			DriverName: "pd.csi.storage.gke.io",
			Parameters: map[string]string{"type": "hyperdisk-balanced", "iops": "999999"},
		},
	)
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fcp.ConversionTestParams.TypeConversionErr = conversionAPIError(400, "invalid", "provisioned IOPS exceeds the maximum")
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	defer gceDriver.cs.stopConversionWatcher(volKey)

	infeasible := map[string]string{"type": "hyperdisk-balanced", "iops": "999999"}
	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{VolumeId: testVolumeID, MutableParameters: infeasible})
	if gotCode := status.Code(err); gotCode != codes.InvalidArgument {
		t.Fatalf("ModifyVolume status = %v (err: %v); want InvalidArgument, which the external-resizer records as Infeasible", gotCode, err)
	}

	for _, action := range kubeClient.Actions() {
		if action.GetResource().Resource == "persistentvolumeclaims" && action.GetVerb() != "get" && action.GetVerb() != "list" && action.GetVerb() != "watch" {
			t.Errorf("driver wrote to the claim with %s; the claim is the external-resizer's to update", action.GetVerb())
		}
	}
	pvc, err := kubeClient.CoreV1().PersistentVolumeClaims("default").Get(context.Background(), "test-pvc", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolumeClaim: %v", err)
	}
	if pvc.Spec.VolumeAttributesClassName == nil || *pvc.Spec.VolumeAttributesClassName != className {
		t.Errorf("claim class = %v; want it left as %q", pvc.Spec.VolumeAttributesClassName, className)
	}

	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", err)
	}
	if got, exists := pv.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Errorf("conversion state = %q; want the queued conversion cleared", got)
	}
	if got := pv.Annotations[constants.DiskTypeConversionInfeasibleIntentKey]; got != "type=hyperdisk-balanced,sizeGb=200,iops=999999" {
		t.Errorf("infeasible intent = %q; want type=hyperdisk-balanced,sizeGb=200,iops=999999", got)
	}
	if err := gceDriver.cs.checkNoConversionInProgress(context.Background(), project, volKey, gce.CloudDiskFromV1(disk), "attach"); err != nil {
		t.Errorf("attach is still blocked after the conversion was found infeasible: %v", err)
	}

	// The external-resizer keeps retrying an Infeasible modification on a slow
	// interval. Those retries are answered from the record.
	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{VolumeId: testVolumeID, MutableParameters: infeasible})
	if gotCode := status.Code(err); gotCode != codes.InvalidArgument {
		t.Errorf("retry status = %v (err: %v); want InvalidArgument", gotCode, err)
	}
	if got := fcp.ConversionTestParams.TypeConversionCallCount; got != 1 {
		t.Errorf("conversion API calls after a retry of the same request = %d; want 1", got)
	}

	// A class that corrects the IOPS is a different request, so it is sent.
	fcp.ConversionTestParams.TypeConversionErr = nil
	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced", "iops": "3000"},
	})
	if gotCode := status.Code(err); gotCode != codes.Unavailable || !strings.Contains(err.Error(), "is in progress") {
		t.Errorf("corrected class status = %v (err: %v); want the conversion to start", gotCode, err)
	}
	if got := fcp.ConversionTestParams.TypeConversionCallCount; got != 2 {
		t.Errorf("conversion API calls after a corrected class = %d; want 2", got)
	}
	if got := fcp.ConversionTestParams.TypeConversionIops; got == nil || *got != 3000 {
		t.Errorf("conversion IOPS = %v; want 3000", got)
	}
	pv, err = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", err)
	}
	if _, exists := pv.Annotations[constants.DiskTypeConversionInfeasibleKey]; exists {
		t.Errorf("the record of the earlier infeasible request survived a conversion that started")
	}
}

// newConversionKubeClient returns a fake Kubernetes client holding objects.
// Conversion state is found on a PersistentVolume by its volume handle, so a
// PersistentVolume given without a volume source gets the CSI source a
// dynamically provisioned PersistentVolume for the zonal disk of the same name
// would have. One that already has a source is kept as it is.
func newConversionKubeClient(objects ...runtime.Object) *fake.Clientset {
	for _, object := range objects {
		pv, ok := object.(*corev1.PersistentVolume)
		if !ok || pv.Spec.CSI != nil || pv.Spec.GCEPersistentDisk != nil {
			continue
		}
		pv.Spec.CSI = &corev1.CSIPersistentVolumeSource{
			Driver:       driver,
			VolumeHandle: fmt.Sprintf("projects/%s/zones/%s/disks/%s", project, zone, pv.Name),
		}
	}
	return fake.NewSimpleClientset(objects...)
}

// Conversion state lives on the PersistentVolume found by its volume handle,
// not on whichever PersistentVolume happens to share the disk's name.
func TestConversionStateIsRecordedOnThePVFoundByVolumeHandle(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()

	const staticPVName = "static-pv"
	kubeClient := newConversionKubeClient(
		// Statically provisioned: named by the admin, not after the disk.
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: staticPVName},
			Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: testVolumeID},
			}},
		},
		// Shares the disk's name but is backed by a disk in another zone.
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: fmt.Sprintf("projects/%s/zones/other-zone/disks/%s", project, name)},
			}},
		},
	)
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200, Users: []string{"node-1"}}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()

	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced"},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ModifyVolume of an attached disk = %v (err %v); want FailedPrecondition while it is queued", status.Code(err), err)
	}

	static, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), staticPVName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get the static PersistentVolume: %v", err)
	}
	if got := static.Annotations[constants.DiskTypeConversionOperationKey]; got != constants.ConversionStatePending {
		t.Errorf("conversion state on the PV backing the disk = %q; want %q", got, constants.ConversionStatePending)
	}
	namesake, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get the namesake PersistentVolume: %v", err)
	}
	if len(namesake.Annotations) != 0 {
		t.Errorf("the PV that only shares the disk's name was written to: %v", namesake.Annotations)
	}

	// Attach reads the same PV. With no claim asking for the conversion any
	// more, it cancels the queued conversion there and lets the attach through.
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}
	if err := gceDriver.cs.checkNoConversionInProgress(context.Background(), project, volKey, nil, "attach"); err != nil {
		t.Errorf("attach after the conversion is no longer requested = %v; want it allowed", err)
	}
	static, err = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), staticPVName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get the static PersistentVolume: %v", err)
	}
	if got, exists := static.Annotations[constants.DiskTypeConversionOperationKey]; exists {
		t.Errorf("conversion state on the PV backing the disk = %q; want the queued conversion cancelled", got)
	}
}

func TestPVBacksDisk(t *testing.T) {
	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})
	zonalKey := meta.ZonalKey(name, zone)
	regionalKey := meta.RegionalKey(name, region)
	csiPV := func(driverName, handle string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: handle},
		}}}
	}
	inTreePV := func(pdName, zones string) *corev1.PersistentVolume {
		pv := &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			GCEPersistentDisk: &corev1.GCEPersistentDiskVolumeSource{PDName: pdName},
		}}}
		if zones != "" {
			pv.Labels = map[string]string{corev1.LabelTopologyZone: zones}
		}
		return pv
	}
	testCases := []struct {
		name   string
		pv     *corev1.PersistentVolume
		volKey *meta.Key
		want   bool
	}{
		{name: "same handle", pv: csiPV(driver, testVolumeID), volKey: zonalKey, want: true},
		{name: "unspecified project", pv: csiPV(driver, underspecifiedVolumeID), volKey: zonalKey, want: false},
		{name: "unspecified project in the handle", pv: csiPV(driver, fmt.Sprintf("projects/%s/zones/%s/disks/%s", constants.UnspecifiedValue, zone, name)), volKey: zonalKey, want: true},
		{name: "another project", pv: csiPV(driver, fmt.Sprintf("projects/other/zones/%s/disks/%s", zone, name)), volKey: zonalKey, want: false},
		{name: "another zone", pv: csiPV(driver, fmt.Sprintf("projects/%s/zones/other-zone/disks/%s", project, name)), volKey: zonalKey, want: false},
		{name: "another disk", pv: csiPV(driver, fmt.Sprintf("projects/%s/zones/%s/disks/other", project, zone)), volKey: zonalKey, want: false},
		{name: "another driver", pv: csiPV("other.csi.example.com", testVolumeID), volKey: zonalKey, want: false},
		{name: "regional handle", pv: csiPV(driver, testRegionalID), volKey: regionalKey, want: true},
		{name: "multi-zone handle", pv: csiPV(driver, multiZoneVolumeID), volKey: zonalKey, want: true},
		{name: "migrated in-tree PV", pv: inTreePV(name, zone), volKey: zonalKey, want: true},
		{name: "migrated in-tree PV without a zone label", pv: inTreePV(name, ""), volKey: zonalKey, want: true},
		{name: "migrated in-tree PV in another zone", pv: inTreePV(name, "other-zone"), volKey: zonalKey, want: false},
		{name: "migrated regional in-tree PV", pv: inTreePV(name, region+"-a__"+region+"-b"), volKey: regionalKey, want: true},
		{name: "migrated in-tree PV for another disk", pv: inTreePV("other", zone), volKey: zonalKey, want: false},
		{name: "no volume source", pv: &corev1.PersistentVolume{}, volKey: zonalKey, want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := gceDriver.cs.pvBacksDisk(tc.pv, project, tc.volKey); got != tc.want {
				t.Errorf("pvBacksDisk = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestTerminalConversionReasons(t *testing.T) {
	operationError := func(code string) error {
		return &googleapi.Error{Code: 400, Errors: []googleapi.ErrorItem{{Reason: code}}}
	}
	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "unsupported conversion", err: conversionAPIError(400, "DISK_TYPE_CONVERSION_UNSUPPORTED", "unsupported"), want: true},
		{name: "invalid value", err: conversionAPIError(400, "invalid", "IOPS too high"), want: true},
		{name: "generic bad request with nothing more specific", err: operationError("badRequest"), want: true},
		{name: "failed operation: unsupported operation", err: operationError("UNSUPPORTED_OPERATION"), want: true},
		{name: "failed operation: invalid usage", err: operationError("INVALID_USAGE"), want: true},
		{name: "conversion already running", err: conversionAPIError(400, "resourceNotReady", "busy"), want: false},
		{name: "rate limit behind a generic bad request", err: conversionAPIError(400, "RESOURCE_OPERATION_RATE_EXCEEDED", "slow down"), want: false},
		{name: "snapshot in use", err: operationError("RESOURCE_IN_USE_BY_ANOTHER_RESOURCE"), want: false},
		{name: "unrecognised reason", err: operationError("SOMETHING_NEW"), want: false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnsupportedConversionIntentError(tc.err); got != tc.want {
				t.Errorf("isUnsupportedConversionIntentError(%v) = %v; want %v", tc.err, got, tc.want)
			}
		})
	}
}

// The converted-from record only ever describes a conversion that happened. A
// request GCE rejects must not leave one behind, nor overwrite the record of an
// earlier conversion that did happen.
func TestRejectedConversionLeavesNoConversionRecord(t *testing.T) {
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()

	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			// An earlier conversion that completed.
			constants.DiskTypeConvertedFromKey: "pd-standard",
			constants.DiskTypeConvertedToKey:   "pd-balanced",
		}},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fcp.ConversionTestParams.TypeConversionErr = conversionAPIError(400, "DISK_TYPE_CONVERSION_UNSUPPORTED", "unsupported conversion")
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	defer gceDriver.cs.WaitForConversionWorkers()

	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-throughput"},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("ModifyVolume = %v (err %v); want InvalidArgument", status.Code(err), err)
	}
	pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume: %v", err)
	}
	for _, key := range []string{
		constants.DiskTypeConversionOperationKey,
		constants.DiskTypeConversionSourceKey,
		constants.DiskTypeConversionRequestIDKey,
		constants.DiskTypeConversionRequestIopsKey,
		constants.DiskTypeConversionRequestThroughputKey,
	} {
		if got, exists := pv.Annotations[key]; exists {
			t.Errorf("annotation %s = %q left behind by a rejected request", key, got)
		}
	}
	if got := pv.Annotations[constants.DiskTypeConvertedFromKey]; got != "pd-standard" {
		t.Errorf("converted-from = %q; want the earlier conversion's pd-standard kept", got)
	}
	if got := pv.Annotations[constants.DiskTypeConvertedToKey]; got != "pd-balanced" {
		t.Errorf("converted-to = %q; want the earlier conversion's pd-balanced kept", got)
	}
}

// A detach takes the shared volume lock, so it cannot overlap background
// conversion work, which holds the exclusive one.
func TestControllerUnpublishVolumeWaitsForConversionWork(t *testing.T) {
	gceDriver := initGCEDriver(t, []*gce.CloudDisk{createZonalCloudDisk(name)}, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	if !gceDriver.cs.volumeLocks.TryAcquire(testVolumeID) {
		t.Fatal("could not take the exclusive volume lock")
	}
	_, err := gceDriver.cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		VolumeId: testVolumeID,
		NodeId:   testNodeID,
	})
	if status.Code(err) != codes.Aborted {
		t.Errorf("unpublish while conversion work holds the volume = %v (err %v); want Aborted", status.Code(err), err)
	}
	gceDriver.cs.volumeLocks.Release(testVolumeID)

	// Detaches from different nodes still run concurrently. A fresh driver is
	// used because the refusal above backs off further unpublishes to the node.
	gceDriver = initGCEDriver(t, []*gce.CloudDisk{createZonalCloudDisk(name)}, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	if !gceDriver.cs.volumeLocks.TryAcquireShared(testVolumeID) {
		t.Fatal("could not take a shared volume lock")
	}
	defer gceDriver.cs.volumeLocks.ReleaseShared(testVolumeID)
	if _, err := gceDriver.cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		VolumeId: testVolumeID,
		NodeId:   testNodeID,
	}); status.Code(err) == codes.Aborted {
		t.Errorf("unpublish alongside another shared holder was refused: %v", err)
	}
}

// Shutdown stops a watcher that would otherwise poll for hours, and no new
// background work starts once it has.
func TestStopConversionWorkers(t *testing.T) {
	const operation = "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-long"
	oldGetKubeClient := k8sclient.GetClient
	defer func() { k8sclient.GetClient = oldGetKubeClient }()
	kubeClient := newConversionKubeClient(&corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{constants.DiskTypeConversionOperationKey: operation}},
	})
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{createZonalCloudDisk(name)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fcp.PollNotDoneTimes = math.MaxInt32
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
	_, volKey, err := common.VolumeIDToKey(testVolumeID)
	if err != nil {
		t.Fatalf("Failed to convert volume ID: %v", err)
	}

	gceDriver.cs.watchConversion(project, volKey, volKey.Name, operation)
	if !gceDriver.cs.StopConversionWorkers(5 * time.Second) {
		t.Fatal("StopConversionWorkers did not stop a running watcher")
	}

	gceDriver.cs.watchConversion(project, volKey, volKey.Name, operation)
	gceDriver.cs.startConversionReconciliation(project, volKey, volKey.Name)
	gceDriver.cs.conversionWatchersLock.Lock()
	watchers := len(gceDriver.cs.conversionWatchers) + len(gceDriver.cs.conversionReconciliationWorkers)
	gceDriver.cs.conversionWatchersLock.Unlock()
	if watchers != 0 {
		t.Errorf("%d background workers started after shutdown; want none", watchers)
	}
	gceDriver.cs.WaitForConversionWorkers()
}

// --enable-pd-conversion governs converting a disk to attach it to a new
// machine family; it must not turn on disk type conversion.
func TestPdConversionFlagDoesNotEnableDiskTypeConversion(t *testing.T) {
	disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 200}
	fcp, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{EnablePdConversion: true})
	_, err = gceDriver.cs.ControllerModifyVolume(context.Background(), &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced"},
	})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "not enabled") {
		t.Errorf("ModifyVolume with only --enable-pd-conversion = %v (err %v); want InvalidArgument for a disabled feature", status.Code(err), err)
	}
	if fcp.ConversionTestParams.TypeConversionCalled {
		t.Error("disk type conversion ran with only --enable-pd-conversion set")
	}
}

// A claim created with a VolumeAttributesClass that names a type is provisioned
// with that type, rather than with the StorageClass type and then converted.
func TestCreateVolumeUsesMutableDiskType(t *testing.T) {
	testCases := []struct {
		name         string
		scType       string
		mutable      map[string]string
		expDiskType  string
		expIops      int64
		expErrorCode codes.Code
	}{
		{
			name:        "type only, from a PD StorageClass",
			scType:      "pd-balanced",
			mutable:     map[string]string{"type": "hyperdisk-balanced"},
			expDiskType: "hyperdisk-balanced",
		},
		{
			name:        "type with IOPS the StorageClass type could not take",
			scType:      "pd-balanced",
			mutable:     map[string]string{"type": "hyperdisk-balanced", "iops": "4000"},
			expDiskType: "hyperdisk-balanced",
			expIops:     4000,
		},
		{
			name:         "IOPS for a type that cannot take them is still rejected",
			scType:       "hyperdisk-balanced",
			mutable:      map[string]string{"type": "pd-balanced", "iops": "4000"},
			expErrorCode: codes.InvalidArgument,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fcp, err := gce.CreateFakeCloudProvider(project, zone, nil)
			if err != nil {
				t.Fatalf("Failed to create fake cloud provider: %v", err)
			}
			gceDriver := initGCEDriverWithCloudProvider(t, fcp, &GCEControllerServerArgs{})
			_, err = gceDriver.cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
				Name:               name,
				CapacityRange:      stdCapRange,
				VolumeCapabilities: stdVolCaps,
				Parameters:         map[string]string{parameters.ParameterKeyType: tc.scType},
				AccessibilityRequirements: &csi.TopologyRequirement{
					Preferred: []*csi.Topology{{Segments: map[string]string{constants.TopologyKeyZone: zone}}},
				},
				MutableParameters: tc.mutable,
			})
			if tc.expErrorCode != codes.OK {
				if status.Code(err) != tc.expErrorCode {
					t.Fatalf("CreateVolume = %v (err %v); want %v", status.Code(err), err, tc.expErrorCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateVolume failed: %v", err)
			}
			disk, err := fcp.GetDisk(context.Background(), project, meta.ZonalKey(name, zone))
			if err != nil {
				t.Fatalf("Failed to get created disk: %v", err)
			}
			if got := disk.GetPDType(); got != tc.expDiskType {
				t.Errorf("created disk type = %q; want %q", got, tc.expDiskType)
			}
			if tc.expIops != 0 && disk.GetProvisionedIops() != tc.expIops {
				t.Errorf("created disk IOPS = %d; want %d", disk.GetProvisionedIops(), tc.expIops)
			}
		})
	}
}

func TestValidateVolumeCapabilitiesDoesNotReturnSecrets(t *testing.T) {
	disk := gce.CloudDiskFromV1(&compute.Disk{
		Name:     name,
		SelfLink: fmt.Sprintf("https://www.googleapis.com/compute/v1/projects/%s/zones/%s/disks/%s", project, zone, name),
		Type:     stdDiskType,
		Zone:     zone,
	})
	gceDriver := initGCEDriver(t, []*gce.CloudDisk{disk}, &GCEControllerServerArgs{})
	req := &csi.ValidateVolumeCapabilitiesRequest{
		VolumeId:           testVolumeID,
		VolumeCapabilities: stdVolCaps,
		Parameters:         stdParams,
	}

	// The request is valid without secrets, so that the validation below can
	// only fail because of them.
	resp, err := gceDriver.cs.ValidateVolumeCapabilities(context.Background(), req)
	if err != nil {
		t.Fatalf("ValidateVolumeCapabilities returned unexpected error: %v", err)
	}
	if resp.GetConfirmed() == nil {
		t.Fatalf("ValidateVolumeCapabilities did not confirm a request without secrets: %s", resp.GetMessage())
	}

	req.Secrets = map[string]string{"password": "t0p-Secret"}
	resp, err = gceDriver.cs.ValidateVolumeCapabilities(context.Background(), req)
	if err != nil {
		t.Fatalf("ValidateVolumeCapabilities returned unexpected error: %v", err)
	}
	if resp.GetConfirmed() != nil {
		t.Errorf("ValidateVolumeCapabilities confirmed a request with secrets")
	}
	for _, secret := range []string{"password", "t0p-Secret"} {
		if strings.Contains(resp.GetMessage(), secret) {
			t.Errorf("ValidateVolumeCapabilities returned %q in its message: %s", secret, resp.GetMessage())
		}
	}
}

func TestMultiZoneVolumeCreationErrDoesNotContainSecrets(t *testing.T) {
	gceDriver := initGCEDriver(t, nil, &GCEControllerServerArgs{})
	gceDriver.cs.multiZoneVolumeHandleConfig.DiskTypes = []string{"hyperdisk-ml"}
	gceDriver.cs.multiZoneVolumeHandleConfig.Enable = true

	req := &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      stdCapRange,
		VolumeCapabilities: stdVolCaps,
		Parameters: map[string]string{
			parameters.ParameterKeyType:                        "hyperdisk-ml",
			parameters.ParameterKeyEnableMultiZoneProvisioning: "true",
		},
		// There are no zones in the topology and no fallback zones, so there is
		// no zone to create a disk in.
		AccessibilityRequirements: &csi.TopologyRequirement{},
		Secrets:                   map[string]string{"password": "t0p-Secret"},
	}
	_, err := gceDriver.cs.CreateVolume(context.Background(), req)
	if status.Code(err) != codes.Internal {
		t.Fatalf("CreateVolume returned error %v, want an error with code %v", err, codes.Internal)
	}
	if !strings.Contains(err.Error(), name) {
		t.Errorf("CreateVolume error does not contain the volume name %q: %v", name, err)
	}
	for _, secret := range []string{"password", "t0p-Secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("CreateVolume error contains %q: %v", secret, err)
		}
	}
}

// sizeAwareConversionCloudProvider enforces GCE's real hyperdisk-balanced
// IOPS-per-GiB ceiling (500 IOPS/GiB) based on the disk's current size at the
// moment ConvertDiskType is called.
type sizeAwareConversionCloudProvider struct {
	*gce.FakeCloudProvider
	convertCalls int
}

func (p *sizeAwareConversionCloudProvider) ConvertDiskType(
	ctx context.Context,
	proj string,
	volKey *meta.Key,
	targetDiskType, requestID string,
	provisionedIops, provisionedThroughput *int64,
) (string, error) {
	p.convertCalls++
	disk, err := p.GetDisk(ctx, proj, volKey)
	if err != nil {
		return "", err
	}
	if targetDiskType == "hyperdisk-balanced" && provisionedIops != nil && *provisionedIops > disk.GetSizeGb()*500 {
		apiErr := conversionAPIError(400, "invalidParameter",
			fmt.Sprintf("provisionedIops %d exceeds max %d for %dGiB hyperdisk-balanced",
				*provisionedIops, disk.GetSizeGb()*500, disk.GetSizeGb()))
		return "", gce.NewConversionStatusError(codes.InvalidArgument, apiErr)
	}
	return p.FakeCloudProvider.ConvertDiskType(ctx, proj, volKey, targetDiskType, requestID, provisionedIops, provisionedThroughput)
}

// TestSimultaneousResizeAndConversion_SizeGatedTargetConvergesInEitherOrder
// verifies that patching PVC storage (50Gi -> 200Gi) and VAC
// (type=hyperdisk-balanced, iops=50000) in a single update converges regardless
// of which CSI RPC arrives first:
//   - Order A (ExpandVolume first, ModifyVolume second): converges cleanly.
//   - Order B (ModifyVolume first, ExpandVolume second, ModifyVolume retried):
//     invalidates the 50Gi infeasible intent once the disk grows to 200Gi and
//     converges cleanly.
func TestSimultaneousResizeAndConversion_SizeGatedTargetConvergesInEitherOrder(t *testing.T) {
	className := "vac-hdb-50k"
	vac := &storagev1beta1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		DriverName: driver,
		Parameters: map[string]string{"type": "hyperdisk-balanced", "iops": "50000"},
	}
	modifyReq := &csi.ControllerModifyVolumeRequest{
		VolumeId: testVolumeID,
		MutableParameters: map[string]string{
			"type": "hyperdisk-balanced",
			"iops": "50000",
		},
	}
	expandReq := &csi.ControllerExpandVolumeRequest{
		VolumeId:      testVolumeID,
		CapacityRange: &csi.CapacityRange{RequiredBytes: common.GbToBytes(200)},
	}

	setupEnv := func(t *testing.T) (*GCEDriver, kubernetes.Interface, *sizeAwareConversionCloudProvider, func()) {
		t.Helper()
		oldGetKubeClient := k8sclient.GetClient
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		}
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace},
			},
		}
		kubeClient := newConversionKubeClient(pv, pvc, vac)
		k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

		disk := &compute.Disk{Name: name, Zone: zone, SelfLink: testVolumeID, Type: "pd-balanced", SizeGb: 50}
		baseFCP, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(disk)})
		if err != nil {
			t.Fatalf("CreateFakeCloudProvider failed: %v", err)
		}
		cp := &sizeAwareConversionCloudProvider{FakeCloudProvider: baseFCP}
		driver := initGCEDriverWithCloudProvider(t, cp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
		driver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 1000}

		cleanup := func() {
			driver.cs.WaitForConversionWorkers()
			k8sclient.GetClient = oldGetKubeClient
		}
		return driver, kubeClient, cp, cleanup
	}

	waitForConversionDone := func(t *testing.T, kubeClient kubernetes.Interface) {
		t.Helper()
		err := wait.PollUntilContextTimeout(context.Background(), 5*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
			pv, getErr := kubeClient.CoreV1().PersistentVolumes().Get(ctx, name, metav1.GetOptions{})
			if getErr != nil {
				return false, nil
			}
			return pv.Annotations[constants.DiskTypeConversionOperationKey] == "" &&
				pv.Annotations[constants.DiskTypeConvertedToKey] == "hyperdisk-balanced", nil
		})
		if err != nil {
			t.Fatalf("conversion did not finish: %v", err)
		}
	}

	t.Run("OrderA_ExpandFirst_ThenModify_Converges", func(t *testing.T) {
		driver, kubeClient, _, cleanup := setupEnv(t)
		defer cleanup()

		// 1. ExpandVolume (50Gi -> 200Gi) runs first.
		if _, err := driver.cs.ControllerExpandVolume(context.Background(), expandReq); err != nil {
			t.Fatalf("ExpandVolume failed: %v", err)
		}

		// 2. ModifyVolume arrives second on the 200Gi disk -> conversion starts (Unavailable while in progress).
		_, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq)
		if got := status.Code(err); got != codes.Unavailable {
			t.Fatalf("ModifyVolume after expand: got %v (%v), want Unavailable (conversion started)", got, err)
		}

		waitForConversionDone(t, kubeClient)

		// 3. Subsequent ModifyVolume retry succeeds with OK.
		if _, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq); err != nil {
			t.Fatalf("final ModifyVolume retry in Order A failed: %v", err)
		}
	})

	t.Run("OrderB_ModifyFirst_ThenExpand_ThenModifyRetry_Converges", func(t *testing.T) {
		driver, kubeClient, cp, cleanup := setupEnv(t)
		defer cleanup()

		// 1. ModifyVolume arrives FIRST while disk is still 50Gi -> GCE rejects 50k IOPS on 50Gi.
		_, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq)
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Fatalf("initial ModifyVolume on 50Gi disk: got %v (%v), want InvalidArgument", got, err)
		}
		if cp.convertCalls != 1 {
			t.Fatalf("convertCalls = %d, want 1", cp.convertCalls)
		}

		// Verify infeasible intent is scoped to sizeGb=50.
		pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get PV: %v", err)
		}
		if got := pv.Annotations[constants.DiskTypeConversionInfeasibleIntentKey]; got != "type=hyperdisk-balanced,sizeGb=50,iops=50000" {
			t.Fatalf("infeasible intent = %q, want type=hyperdisk-balanced,sizeGb=50,iops=50000", got)
		}

		// A retry while STILL 50Gi is answered from cache without calling GCE again.
		_, err = driver.cs.ControllerModifyVolume(context.Background(), modifyReq)
		if got := status.Code(err); got != codes.InvalidArgument {
			t.Fatalf("cached ModifyVolume retry on 50Gi disk: got %v (%v), want InvalidArgument", got, err)
		}
		if cp.convertCalls != 1 {
			t.Fatalf("convertCalls after cached retry = %d, want 1", cp.convertCalls)
		}

		// 2. ExpandVolume (50Gi -> 200Gi) arrives SECOND and succeeds.
		if _, err := driver.cs.ControllerExpandVolume(context.Background(), expandReq); err != nil {
			t.Fatalf("ExpandVolume after rejected ModifyVolume failed: %v", err)
		}

		// 3. external-resizer retries ModifyVolume now that disk is 200Gi (where 50k IOPS IS valid).
		// The 50Gi infeasible intent is invalidated, GCE is called, and conversion starts.
		_, retryErr := driver.cs.ControllerModifyVolume(context.Background(), modifyReq)
		if got := status.Code(retryErr); got != codes.Unavailable {
			t.Fatalf("ModifyVolume retry on resized 200Gi disk: got %v (%v), want Unavailable (conversion started)", got, retryErr)
		}
		if cp.convertCalls != 2 {
			t.Fatalf("convertCalls after resize = %d, want 2", cp.convertCalls)
		}

		waitForConversionDone(t, kubeClient)
		driver.cs.WaitForConversionWorkers()

		// Verify stale infeasible annotations were cleared.
		pv, err = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get PV after conversion: %v", err)
		}
		for _, key := range []string{
			constants.DiskTypeConversionInfeasibleKey,
			constants.DiskTypeConversionInfeasibleIntentKey,
		} {
			if got, exists := pv.Annotations[key]; exists {
				t.Errorf("annotation %s = %q left behind after conversion completed", key, got)
			}
		}

		// 4. Final ModifyVolume retry succeeds with OK.
		if _, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq); err != nil {
			t.Fatalf("final ModifyVolume retry in Order B failed: %v", err)
		}
	})
}

// TestSimultaneousResizeAndConversion_OnlineExpandAllowedWhileConversionPending
// verifies that on an attached (online) volume, patching storage + conversion
// VAC together lets online expansion succeed in either RPC order, while still
// blocking expansion if an accepted conversion request (with request-id) is
// awaiting recovery.
func TestSimultaneousResizeAndConversion_OnlineExpandAllowedWhileConversionPending(t *testing.T) {
	className := "vac-hdb-50k"
	vac := &storagev1beta1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		DriverName: driver,
		Parameters: map[string]string{"type": "hyperdisk-balanced", "iops": "50000"},
	}
	modifyReq := &csi.ControllerModifyVolumeRequest{
		VolumeId:          testVolumeID,
		MutableParameters: map[string]string{"type": "hyperdisk-balanced", "iops": "50000"},
	}
	expandReq := &csi.ControllerExpandVolumeRequest{
		VolumeId:      testVolumeID,
		CapacityRange: &csi.CapacityRange{RequiredBytes: common.GbToBytes(200)},
	}

	setupAttachedEnv := func(t *testing.T, extraPVAnnotations map[string]string) (*GCEDriver, kubernetes.Interface, *compute.Disk, func()) {
		t.Helper()
		oldGetKubeClient := k8sclient.GetClient
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
		}
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: extraPVAnnotations},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace},
			},
		}
		kubeClient := newConversionKubeClient(pv, pvc, vac)
		k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

		attachedDisk := &compute.Disk{
			Name:     name,
			Zone:     zone,
			SelfLink: testVolumeID,
			Type:     "pd-balanced",
			SizeGb:   50,
			Users:    []string{fmt.Sprintf("projects/%s/zones/%s/instances/test-node", project, zone)},
		}
		baseFCP, err := gce.CreateFakeCloudProvider(project, zone, []*gce.CloudDisk{gce.CloudDiskFromV1(attachedDisk)})
		if err != nil {
			t.Fatalf("CreateFakeCloudProvider failed: %v", err)
		}
		cp := &sizeAwareConversionCloudProvider{FakeCloudProvider: baseFCP}
		driver := initGCEDriverWithCloudProvider(t, cp, &GCEControllerServerArgs{EnableDiskTypeConversion: true})
		driver.cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 1000}
		cleanup := func() {
			driver.cs.WaitForConversionWorkers()
			k8sclient.GetClient = oldGetKubeClient
		}
		return driver, kubeClient, attachedDisk, cleanup
	}

	t.Run("OrderA_ExpandFirst_ThenModify_OnlineResizeSucceeds", func(t *testing.T) {
		driver, _, _, cleanup := setupAttachedEnv(t, nil)
		defer cleanup()

		// 1. ExpandVolume arrives first -> online resize succeeds while attached.
		if _, err := driver.cs.ControllerExpandVolume(context.Background(), expandReq); err != nil {
			t.Fatalf("online ExpandVolume failed in Order A: %v", err)
		}

		// 2. ModifyVolume arrives second -> queues conversion as Pending for future detach.
		_, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq)
		if got := status.Code(err); got != codes.FailedPrecondition {
			t.Fatalf("ModifyVolume on attached disk: got %v (%v), want FailedPrecondition", got, err)
		}
	})

	t.Run("OrderB_ModifyFirst_ThenExpand_ThenDetach_Converges", func(t *testing.T) {
		driver, kubeClient, attachedDisk, cleanup := setupAttachedEnv(t, nil)
		defer cleanup()

		// 1. ModifyVolume arrives first -> writes Pending annotation on PV (no GCE op started).
		_, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq)
		if got := status.Code(err); got != codes.FailedPrecondition {
			t.Fatalf("ModifyVolume on attached disk: got %v (%v), want FailedPrecondition", got, err)
		}

		// 2. ExpandVolume arrives second -> online resize succeeds to 200Gi while keeping Pending intact.
		resp, expandErr := driver.cs.ControllerExpandVolume(context.Background(), expandReq)
		if expandErr != nil {
			t.Fatalf("online ExpandVolume while Pending failed: %v", expandErr)
		}
		if got, want := resp.GetCapacityBytes(), common.GbToBytes(200); got != want {
			t.Fatalf("expanded capacity = %d, want %d", got, want)
		}

		pv, err := kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get PV after online expand: %v", err)
		}
		if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != constants.ConversionStatePending {
			t.Fatalf("conversion operation after online expand = %q, want %q", got, constants.ConversionStatePending)
		}

		// 3. Workload detaches later -> queued conversion runs on the already-resized 200Gi disk and succeeds!
		_, volKey, err := common.VolumeIDToKey(testVolumeID)
		if err != nil {
			t.Fatalf("VolumeIDToKey failed: %v", err)
		}
		attachedDisk.Users = nil

		driver.cs.runQueuedConversion(context.Background(), project, volKey, name)
		driver.cs.WaitForConversionWorkers()

		pv, err = kubeClient.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get PV after queued conversion: %v", err)
		}
		if got := pv.Annotations[constants.DiskTypeConvertedToKey]; got != "hyperdisk-balanced" {
			t.Fatalf("converted-to = %q, want hyperdisk-balanced", got)
		}
		if got := pv.Annotations[constants.DiskTypeConversionOperationKey]; got != "" {
			t.Fatalf("conversion operation = %q, want empty after completion", got)
		}

		// 4. Final ModifyVolume retry succeeds with OK.
		if _, err := driver.cs.ControllerModifyVolume(context.Background(), modifyReq); err != nil {
			t.Fatalf("final ModifyVolume retry after detach conversion failed: %v", err)
		}
	})

	t.Run("PendingWithRequestID_StillBlocksOnlineExpand", func(t *testing.T) {
		driver, _, _, cleanup := setupAttachedEnv(t, map[string]string{
			constants.DiskTypeConversionOperationKey: constants.ConversionStatePending,
			constants.DiskTypeConversionRequestIDKey: "req-in-flight",
			constants.DiskTypeConversionTargetKey:    "hyperdisk-balanced",
		})
		defer cleanup()

		// Pending + request-id means GCE may have already accepted a conversion request,
		// so expand must stay blocked until recovery settles it.
		_, err := driver.cs.ControllerExpandVolume(context.Background(), expandReq)
		if got := status.Code(err); got != codes.Unavailable {
			t.Fatalf("ExpandVolume with Pending+requestID: got %v (%v), want Unavailable", got, err)
		}
	})
}
