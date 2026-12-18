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
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/go-cmp/cmp"
	"github.com/kubernetes-csi/csi-lib-utils/protosanitizer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/constants"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/k8sclient"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/parameters"
)

var (
	stdVolCap = &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		},
	}
	stdVolCaps = []*csi.VolumeCapability{
		stdVolCap,
	}
)

func createVolumeCapabilities(am csi.VolumeCapability_AccessMode_Mode) []*csi.VolumeCapability {
	return []*csi.VolumeCapability{
		createVolumeCapability(am),
	}
}

func createVolumeCapability(am csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: am,
		},
	}
}

func createBlockVolumeCapabilities(am csi.VolumeCapability_AccessMode_Mode) []*csi.VolumeCapability {
	return []*csi.VolumeCapability{
		createBlockVolumeCapability(am),
	}
}

func createBlockVolumeCapability(am csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{
			Block: &csi.VolumeCapability_BlockVolume{},
		},
		AccessMode: &csi.VolumeCapability_AccessMode{
			Mode: am,
		},
	}
}

func TestValidateVolumeCapabilities(t *testing.T) {
	testCases := []struct {
		name   string
		vc     []*csi.VolumeCapability
		expErr bool
	}{
		{
			name: "success with empty capabilities",
			vc:   []*csi.VolumeCapability{},
		},
		{
			name: "fail with capabilities no access mode",
			vc: []*csi.VolumeCapability{
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
				},
			},
			expErr: true,
		},
		{
			name: "fail with capabilities no mode",
			vc: []*csi.VolumeCapability{
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
					AccessMode: &csi.VolumeCapability_AccessMode{},
				},
			},
			expErr: true,
		},
		{
			name: "fail with capabilities no access type",
			vc: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
			},
			expErr: true,
		},
		{
			name: "success with mount/SINGLE_NODE_WRITER capabilities",
			vc:   createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
		},
		{
			name: "success with mount/SINGLE_NODE_READER_ONLY capabilities",
			vc:   createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY),
		},
		{
			name: "success with mount/MULTI_NODE_READER_ONLY capabilities",
			vc:   createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
		},
		{
			name:   "fail with mount/MULTI_NODE_SINGLE_WRITER capabilities",
			vc:     createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER),
			expErr: true,
		},
		{
			name:   "fail with mount/MULTI_NODE_MULTI_WRITER capabilities",
			vc:     createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			expErr: true,
		},
		{
			name:   "fail with mount/UNKNOWN capabilities",
			vc:     createVolumeCapabilities(csi.VolumeCapability_AccessMode_UNKNOWN),
			expErr: true,
		},
		{
			name: "success with block capabilities",
			vc:   createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
		},
		{
			name: "success with block/MULTI_NODE_MULTI_WRITER capabilities",
			vc:   createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
		},
		{
			name:   "fail with block/MULTI_NODE_SINGLE_WRITER capabilities",
			vc:     createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER),
			expErr: true,
		},
		{
			name: "success with reader + writer capabilities",
			vc: []*csi.VolumeCapability{
				createVolumeCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY),
				createVolumeCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
		},
		{
			name: "success with different reader capabilities",
			vc: []*csi.VolumeCapability{
				createVolumeCapability(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
				createVolumeCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY),
			},
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		err := validateVolumeCapabilities(tc.vc)
		if tc.expErr && err == nil {
			t.Fatalf("Expected error but didn't get any")
		}
		if !tc.expErr && err != nil {
			t.Fatalf("Did not expect error but got: %v", err)
		}
	}
}

func TestGetMultiWriterFromCapabilities(t *testing.T) {
	testCases := []struct {
		name   string
		vc     []*csi.VolumeCapability
		expVal bool
		expErr bool
	}{
		{
			name:   "false with empty capabilities",
			vc:     []*csi.VolumeCapability{},
			expVal: false,
		},
		{
			name: "fail with capabilities no access mode",
			vc: []*csi.VolumeCapability{
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
				},
			},
			expErr: true,
		},
		{
			name:   "false with mount/SINGLE_NODE_WRITER capabilities",
			vc:     createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			expVal: false,
		},
		{
			name:   "true with block/MULTI_NODE_MULTI_WRITER capabilities",
			vc:     createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			expVal: true,
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		val, err := getMultiWriterFromCapabilities(tc.vc)
		if tc.expErr && err == nil {
			t.Fatalf("Expected error but didn't get any")
		}
		if !tc.expErr && err != nil {
			t.Fatalf("Did not expect error but got: %v", err)
		}
		if err != nil {
			if tc.expVal != val {
				t.Fatalf("Expected '%t' but got '%t'", tc.expVal, val)
			}
		}
	}
}

func TestGetReadOnlyFromCapabilities(t *testing.T) {
	testCases := []struct {
		name   string
		vc     []*csi.VolumeCapability
		expVal bool
		expErr bool
	}{
		{
			name:   "false with empty capabilities",
			vc:     []*csi.VolumeCapability{},
			expVal: false,
		},
		{
			name: "fail with capabilities no access mode",
			vc: []*csi.VolumeCapability{
				{
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{},
					},
				},
			},
			expErr: true,
		},
		{
			name:   "false with SINGLE_NODE_WRITER capabilities",
			vc:     createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			expVal: false,
		},
		{
			name:   "true with MULTI_NODE_READER_ONLY capabilities",
			vc:     createBlockVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			expVal: true,
		},
		{
			name:   "true with SINGLE_NODE_READER_ONLY capabilities",
			vc:     createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY),
			expVal: true,
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		val, err := getReadOnlyFromCapabilities(tc.vc)
		if tc.expErr && err == nil {
			t.Fatalf("Expected error but didn't get any")
		}
		if !tc.expErr && err != nil {
			t.Fatalf("Did not expect error but got: %v", err)
		}
		if err != nil {
			if tc.expVal != val {
				t.Fatalf("Expected '%t' but got '%t'", tc.expVal, val)
			}
		}
	}
}

func TestValidateStoragePools(t *testing.T) {
	testCases := []struct {
		name       string
		req        *csi.CreateVolumeRequest
		params     parameters.DiskParameters
		project    string
		expErr     error
		enableHdHA bool
	}{
		{
			name: "success with storage pools not enabled",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
			},
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
			},
			expErr: nil,
		},
		{
			name: "success with nil CreateVolumeReq",
			req:  nil,
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
			},
			expErr: nil,
		},
		{
			name: "fail storage pools with confidential storage",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
			},
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
				EnableConfidentialCompute: true,
			},
			project: "test-project",
			expErr:  fmt.Errorf("storage pools do not support confidential storage"),
		},
		{
			name: "fail storage pools with disk type other than HdB/HdT",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
			},
			params: parameters.DiskParameters{
				DiskType: "pd-balanced",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "test-project",
			expErr:  fmt.Errorf("invalid disk-type: \"pd-balanced\". storage pools only support hyperdisk-balanced or hyperdisk-throughput"),
		},
		{
			name: "fail storage pools with regional PD",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
			},
			params: parameters.DiskParameters{
				DiskType:        "hyperdisk-balanced",
				ReplicationType: "regional-pd",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "test-project",
			expErr:  fmt.Errorf("storage pools do not support regional disks"),
		},
		{
			name: "fail storage pools with HdHA, even when HdHA is allowed",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
			},
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced-high-availability",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project:    "test-project",
			expErr:     fmt.Errorf("invalid disk-type: \"hyperdisk-balanced-high-availability\". storage pools only support hyperdisk-balanced or hyperdisk-throughput"),
			enableHdHA: true,
		},
		{
			name: "fail storage pools with HdHA when HdHA is not allowed",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
			},
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced-high-availability",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "test-project",
			expErr:  fmt.Errorf("invalid disk-type: \"hyperdisk-balanced-high-availability\". storage pools only support hyperdisk-balanced or hyperdisk-throughput"),
		},
		{
			name: "fail storage pools with disk clones",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
				VolumeContentSource: &csi.VolumeContentSource{
					Type: &csi.VolumeContentSource_Volume{
						Volume: &csi.VolumeContentSource_VolumeSource{
							VolumeId: "projects/test-project/zones/us-central1-a/disks/disk-1",
						},
					},
				},
			},
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "test-project",
			expErr:  fmt.Errorf("storage pools do not support disk clones"),
		},
		{
			name: "success storage pools zones, requisite zones mismatch",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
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
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "test-project",
		},
		{
			name: "success storage pools cross-project usage when allowed",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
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
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "other-project",
			expErr:  nil,
		},
		{
			name: "success validateStoragePools",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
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
			params: parameters.DiskParameters{
				DiskType: "hyperdisk-balanced",
				StoragePools: []parameters.StoragePool{
					{
						Project:      "test-project",
						Zone:         "us-central1-a",
						Name:         "storagePool-1",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
					{
						Project:      "test-project",
						Zone:         "us-central1-b",
						Name:         "storagePool-2",
						ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
					},
				},
			},
			project: "test-project",
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		input := "validateStoragePools()"
		err := validateStoragePools(tc.req, tc.params, tc.project)
		if tc.expErr != nil && err == nil {
			t.Fatalf("%s didn't get any error, but expected error %v", input, tc.expErr)
		}
		if tc.expErr == nil && err != nil {
			t.Fatalf("%s got error %v, but didn't expect any error", input, err)
		}
		if err != nil && tc.expErr != nil {
			if diff := cmp.Diff(err.Error(), tc.expErr.Error()); diff != "" {
				t.Errorf("%s: -want, +got \n%s", input, diff)
			}
		}
	}
}

func TestValidateStoragePoolZones(t *testing.T) {
	testCases := []struct {
		name         string
		req          *csi.CreateVolumeRequest
		storagePools []parameters.StoragePool
		expErr       error
	}{
		{
			name: "fail with 2 storage pools in 1 zone",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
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
			storagePools: []parameters.StoragePool{
				{
					Project:      "test-project",
					Zone:         "us-central1-a",
					Name:         "storagePool-1",
					ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
				},
				{
					Project:      "test-project",
					Zone:         "us-central1-a",
					Name:         "storagePool-2",
					ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
				},
			},
			expErr: fmt.Errorf("found multiple storage pools in zone us-central1-a. Only one storage pool per zone is allowed"),
		},
		{
			name: "fail with requisite topology with no segments",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{{}},
					Preferred: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
					},
				},
			},
			storagePools: []parameters.StoragePool{
				{
					Project:      "test-project",
					Zone:         "us-central1-a",
					Name:         "storagePool-1",
					ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
				},
			},
			expErr: fmt.Errorf("topologies specified but no segments"),
		},
		{
			name: "fail with requisite zones does not match storage pools zones",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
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
			storagePools: []parameters.StoragePool{
				{
					Project:      "test-project",
					Zone:         "us-central1-b",
					Name:         "storagePool-1",
					ResourceName: "projects/test-project/zones/us-central1-b/storagePools/storagePool-1",
				},
			},
			expErr: fmt.Errorf("requisite topologies must be a subset of storage pools zones. requisite zones: [us-central1-a], storage pools zones: [us-central1-b]"),
		},
		{
			name: "success validateStoragePoolZones",
			req: &csi.CreateVolumeRequest{
				Name: "test-name",
				AccessibilityRequirements: &csi.TopologyRequirement{
					Requisite: []*csi.Topology{
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-a"},
						},
						{
							Segments: map[string]string{constants.TopologyKeyZone: "us-central1-b"},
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
			storagePools: []parameters.StoragePool{
				{
					Project:      "test-project",
					Zone:         "us-central1-a",
					Name:         "storagePool-1",
					ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
				},
				{
					Project:      "test-project",
					Zone:         "us-central1-b",
					Name:         "storagePool-2",
					ResourceName: "projects/test-project/zones/us-central1-a/storagePools/storagePool-1",
				},
			},
			expErr: nil,
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		err := validateStoragePoolZones(tc.req, tc.storagePools)
		input := "validateStoragePoolZones()"
		if tc.expErr != nil && err == nil {
			t.Fatalf("%s didn't get any error, but expected error %v", input, tc.expErr)
		}
		if tc.expErr == nil && err != nil {
			t.Fatalf("%s got error %v, but didn't expect any error", input, err)
		}
		if err != nil && tc.expErr != nil {
			if diff := cmp.Diff(err.Error(), tc.expErr.Error()); diff != "" {
				t.Errorf("%s: -want, +got \n%s", input, diff)
			}
		}
	}
}

func TestGetHyperdiskAccessModeFromCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name    string
		vcs     []*csi.VolumeCapability
		want    string
		wantErr bool
	}{
		{
			name:    "error with nil vcs",
			wantErr: true,
		},
		{
			name:    "error with no vcs",
			vcs:     []*csi.VolumeCapability{},
			wantErr: true,
		},
		{
			name: "error with nil access mode",
			vcs: []*csi.VolumeCapability{
				{},
			},
			wantErr: true,
		},
		{
			name: "error with unsupported CSI access mode",
			vcs: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_SINGLE_WRITER,
					},
				},
			},
			wantErr: true,
		},
		{
			name: "success getting ROX",
			vcs: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY,
					},
				},
			},
			want: constants.GCEReadOnlyManyAccessMode,
		},
		{
			name: "success getting RWO",
			vcs: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
					},
				},
			},
			want: constants.GCEReadWriteOnceAccessMode,
		},
		{
			name: "success getting RWX",
			vcs: []*csi.VolumeCapability{
				{
					AccessMode: &csi.VolumeCapability_AccessMode{
						Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
					},
				},
			},
			want: constants.GCEReadWriteManyAccessMode,
		},
	} {
		t.Logf("Running test: %v", tc.name)
		am, err := getHyperdiskAccessModeFromCapabilities(tc.vcs)
		if err != nil {
			if !tc.wantErr {
				t.Errorf("unexpected error: %v", err)
			}
			continue
		}
		if am != tc.want {
			t.Errorf("want %s, got %s", tc.want, am)
		}
	}
}

func TestIsDataCacheEnabledNodePool(t *testing.T) {
	oldGetClient := k8sclient.GetClient
	t.Cleanup(func() { k8sclient.GetClient = oldGetClient })
	k8sclient.GetClient = func() (kubernetes.Interface, error) {
		return nil, k8sclient.NoKubernetesError
	}

	for _, tc := range []struct {
		name                 string
		nodeName             string
		wantDataCacheEnabled bool
		dataCacheFlag        bool
		wantErr              bool
	}{
		{
			// Valid nod ename tries to fetch the data cache count from node labels resulting in an error
			name:                 "node name is provided",
			nodeName:             "gke-node-some-name",
			dataCacheFlag:        true,
			wantDataCacheEnabled: true,
			wantErr:              true,
		},
		{
			name:                 "no node name provided",
			nodeName:             "",
			dataCacheFlag:        true,
			wantDataCacheEnabled: false,
		},
		{
			name:                 "node name provided but data cache feature disabled",
			nodeName:             "",
			dataCacheFlag:        false,
			wantDataCacheEnabled: false,
		},
	} {
		t.Logf("Running test: %v", tc.name)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		gotDataCacheEnabled, err := IsDataCacheEnabledNodePool(ctx, tc.nodeName, tc.dataCacheFlag)
		if err != nil {
			if !tc.wantErr {
				t.Errorf("unexpected error, got %v", err)
			}
			continue
		}
		if gotDataCacheEnabled != tc.wantDataCacheEnabled {
			t.Errorf("want %t, got %t", tc.wantDataCacheEnabled, gotDataCacheEnabled)
		}
	}
}

func TestGetAccessMode(t *testing.T) {
	testCases := []struct {
		name        string
		req         *csi.CreateVolumeRequest
		diskType    string
		want        string
		wantErrCode codes.Code
	}{
		{
			name: "Hyperdisk Balanced RWO capability",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			diskType:    "hyperdisk-balanced",
			want:        constants.GCEReadWriteOnceAccessMode,
			wantErrCode: codes.OK,
		},
		{
			name: "Hyperdisk Balanced ROX capability",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			},
			diskType:    "hyperdisk-balanced",
			want:        constants.GCEReadOnlyManyAccessMode,
			wantErrCode: codes.OK,
		},
		{
			name: "Hyperdisk Balanced RWX capability",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			},
			diskType:    "hyperdisk-balanced",
			want:        constants.GCEReadWriteManyAccessMode,
			wantErrCode: codes.OK,
		},
		{
			name: "Hyperdisk Balanced unsupported capability SINGLE_NODE_READER_ONLY",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY),
			},
			diskType:    "hyperdisk-balanced",
			want:        "",
			wantErrCode: codes.Unknown,
		},
		{
			name: "Hyperdisk Extreme RWO capability",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			diskType:    "hyperdisk-extreme",
			want:        "",
			wantErrCode: codes.OK,
		},
		{
			name: "Hyperdisk Extreme ROX capability (unsupported multi-attach)",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			},
			diskType:    "hyperdisk-extreme",
			want:        "",
			wantErrCode: codes.InvalidArgument,
		},
		{
			name: "Hyperdisk Extreme RWX capability (unsupported multi-attach)",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER),
			},
			diskType:    "hyperdisk-extreme",
			want:        "",
			wantErrCode: codes.InvalidArgument,
		},
		{
			name: "Hyperdisk Throughput RWO capability",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			diskType:    "hyperdisk-throughput",
			want:        "",
			wantErrCode: codes.OK,
		},
		{
			name: "Hyperdisk Throughput ROX capability (unsupported multi-attach)",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			},
			diskType:    "hyperdisk-throughput",
			want:        "",
			wantErrCode: codes.InvalidArgument,
		},
		{
			name: "Non-Hyperdisk PD balanced RWO capability",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER),
			},
			diskType:    "pd-balanced",
			want:        "",
			wantErrCode: codes.OK,
		},
		{
			name: "Non-Hyperdisk PD balanced ROX capability (not in modifiable list)",
			req: &csi.CreateVolumeRequest{
				VolumeCapabilities: createVolumeCapabilities(csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY),
			},
			diskType:    "pd-balanced",
			want:        "",
			wantErrCode: codes.OK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := getAccessMode(tc.req, parameters.DiskParameters{DiskType: tc.diskType})
			if err != nil {
				if tc.wantErrCode == codes.OK {
					t.Fatalf("unexpected error: %v", err)
				}
				if status.Code(err) != tc.wantErrCode {
					t.Fatalf("expected error code %v, got %v (error: %v)", tc.wantErrCode, status.Code(err), err)
				}
				return
			}
			if tc.wantErrCode != codes.OK {
				t.Fatalf("expected error code %v, but got no error", tc.wantErrCode)
			}
			if got != tc.want {
				t.Fatalf("expected access mode %q, got %q", tc.want, got)
			}
		})
	}
}

// captureKlog makes klog write to out, at the given verbosity. The returned
// function restores the previous klog settings; klog does not write to out
// once it has returned.
func captureKlog(tb testing.TB, verbosity int, out io.Writer) (restore func()) {
	tb.Helper()
	state := klog.CaptureState()
	klog.LogToStderr(false)
	klog.SetOutput(out)
	var flags flag.FlagSet
	klog.InitFlags(&flags)
	if err := flags.Set("v", strconv.Itoa(verbosity)); err != nil {
		state.Restore()
		tb.Fatalf("Failed to set klog verbosity to %d: %v", verbosity, err)
	}
	return state.Restore
}

// logGRPCOutput returns what logGRPC logs for a call of method with req.
func logGRPCOutput(t *testing.T, verbosity int, method string, req interface{}) string {
	t.Helper()
	var out bytes.Buffer
	restore := captureKlog(t, verbosity, &out)
	handler := func(context.Context, interface{}) (interface{}, error) {
		return &csi.ProbeResponse{}, nil
	}
	_, err := logGRPC(context.Background(), req, &grpc.UnaryServerInfo{FullMethod: method}, handler)
	restore()
	if err != nil {
		t.Fatalf("logGRPC(%s) returned unexpected error: %v", method, err)
	}
	return out.String()
}

func TestLogGRPC(t *testing.T) {
	const (
		method     = "/csi.v1.Node/NodeExpandVolume"
		volumePath = "/test/volume/path"
	)
	req := &csi.NodeExpandVolumeRequest{
		VolumeId:   testVolumeID,
		VolumePath: volumePath,
	}
	reqWithSecrets := proto.Clone(req).(*csi.NodeExpandVolumeRequest)
	reqWithSecrets.Secrets = map[string]string{"username": "admin", "password": "t0p-Secret"}

	testCases := []struct {
		name      string
		verbosity int
		method    string
		req       interface{}
		// The strings that the log must and must not contain.
		want     []string
		dontWant []string
	}{
		{
			name:      "request without secrets is logged as JSON",
			verbosity: 4,
			method:    method,
			req:       req,
			want:      []string{fmt.Sprintf("%s called with request: %s", method, protosanitizer.StripSecrets(req)), testVolumeID, volumePath},
			dontWant:  []string{"***stripped***"},
		},
		{
			name:      "request with secrets is logged without them",
			verbosity: 4,
			method:    method,
			req:       reqWithSecrets,
			want:      []string{method + " called with request: ", testVolumeID, volumePath, `"secrets":"***stripped***"`},
			dontWant:  []string{"username", "admin", "password", "t0p-Secret"},
		},
		{
			name:      "request is not logged below verbosity 4",
			verbosity: 3,
			method:    method,
			req:       req,
			dontWant:  []string{"called with request"},
		},
		{
			name:      "probe is not logged",
			verbosity: 4,
			method:    ProbeCSIFullMethod,
			req:       &csi.ProbeRequest{},
			dontWant:  []string{"called with request"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := logGRPCOutput(t, tc.verbosity, tc.method, tc.req)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("logGRPC did not log %q, got:\n%s", want, got)
				}
			}
			for _, dontWant := range tc.dontWant {
				if strings.Contains(got, dontWant) {
					t.Errorf("logGRPC logged %q, got:\n%s", dontWant, got)
				}
			}
		})
	}
}

// csiMessages returns the descriptors of all messages in the CSI spec,
// including the nested ones.
func csiMessages() []protoreflect.MessageDescriptor {
	var all []protoreflect.MessageDescriptor
	var add func(protoreflect.MessageDescriptors)
	add = func(messages protoreflect.MessageDescriptors) {
		for i := 0; i < messages.Len(); i++ {
			all = append(all, messages.Get(i))
			add(messages.Get(i).Messages())
		}
	}
	add(csi.File_csi_proto.Messages())
	return all
}

// hasSecretField reports whether md or any message reachable from its fields
// contains a field marked with the csi_secret option.
func hasSecretField(md protoreflect.MessageDescriptor, withSecrets map[protoreflect.FullName]bool, visited map[protoreflect.FullName]bool) bool {
	if withSecrets[md.FullName()] {
		return true
	}
	if visited[md.FullName()] {
		return false
	}
	visited[md.FullName()] = true
	for i := 0; i < md.Fields().Len(); i++ {
		if child := md.Fields().Get(i).Message(); child != nil && hasSecretField(child, withSecrets, visited) {
			return true
		}
	}
	return false
}

// TestLogGRPCStripsSecrets checks that logGRPC does not log the secrets of any
// request in the CSI spec. The requests are built from the spec itself, so
// that the test also covers the secrets of future versions of the spec.
func TestLogGRPCStripsSecrets(t *testing.T) {
	const secretKey, secretValue = "secret-key", "secret-value"

	messages := csiMessages()
	withSecrets := map[protoreflect.FullName]bool{}
	for _, md := range messages {
		for i := 0; i < md.Fields().Len(); i++ {
			fd := md.Fields().Get(i)
			if !proto.GetExtension(fd.Options(), csi.E_CsiSecret).(bool) {
				continue
			}
			withSecrets[md.FullName()] = true

			t.Run(string(md.Name()), func(t *testing.T) {
				if !fd.IsMap() || fd.MapKey().Kind() != protoreflect.StringKind || fd.MapValue().Kind() != protoreflect.StringKind {
					t.Fatalf("%s is not a map<string, string>, update this test to set it", fd.FullName())
				}
				mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName())
				if err != nil {
					t.Fatalf("Failed to find the type of %s: %v", md.FullName(), err)
				}
				msg := mt.New()
				msg.Mutable(fd).Map().Set(protoreflect.ValueOfString(secretKey).MapKey(), protoreflect.ValueOfString(secretValue))

				got := logGRPCOutput(t, 4, "/csi.v1.Test/"+string(md.Name()), msg.Interface())
				if !strings.Contains(got, "called with request") {
					t.Errorf("logGRPC did not log the request, got:\n%s", got)
				}
				if !strings.Contains(got, "***stripped***") {
					t.Errorf("logGRPC did not mark %s as stripped, got:\n%s", fd.FullName(), got)
				}
				if strings.Contains(got, secretKey) || strings.Contains(got, secretValue) {
					t.Errorf("logGRPC logged the secrets in %s, got:\n%s", fd.FullName(), got)
				}
			})
		}
	}
	if len(withSecrets) == 0 {
		t.Fatal("Found no secrets in the CSI spec")
	}

	// logGRPC logs responses as they are, so a response must not contain any
	// secret fields directly or in nested messages.
	services := csi.File_csi_proto.Services()
	if services.Len() == 0 {
		t.Fatal("Found no services in the CSI spec")
	}
	for i := 0; i < services.Len(); i++ {
		methods := services.Get(i).Methods()
		for j := 0; j < methods.Len(); j++ {
			if method := methods.Get(j); hasSecretField(method.Output(), withSecrets, map[protoreflect.FullName]bool{}) {
				t.Errorf("The response of %s has secrets, which logGRPC does not strip", method.FullName())
			}
		}
	}
}

// BenchmarkLogGRPCRequest measures what it costs to log a request at the
// verbosity that enables request logging, comparing raw formatting against
// protosanitizer.StripSecrets.
func BenchmarkLogGRPCRequest(b *testing.B) {
	const (
		method   = "/csi.v1.Controller/CreateVolume"
		pvName   = "pvc-5b0e3b3c-3f4b-4d5e-9d8e-1a2b3c4d5e6f"
		volumeID = "projects/test-project/zones/us-central1-a/disks/" + pvName
		podDir   = "/var/lib/kubelet/pods/7f1e0d0c-58c9-4c6a-8f0e-0c1d2e3f4a5b/volumes/kubernetes.io~csi/" + pvName + "/mount"
	)
	zones := func(zones ...string) []*csi.Topology {
		var topologies []*csi.Topology
		for _, zone := range zones {
			topologies = append(topologies, &csi.Topology{Segments: map[string]string{constants.TopologyKeyZone: zone}})
		}
		return topologies
	}
	createVolume := &csi.CreateVolumeRequest{
		Name:               pvName,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 100 << 30},
		VolumeCapabilities: stdVolCaps,
		Parameters: map[string]string{
			parameters.ParameterKeyType:        "pd-balanced",
			"csi.storage.k8s.io/pv/name":       pvName,
			"csi.storage.k8s.io/pvc/name":      "data-test-0",
			"csi.storage.k8s.io/pvc/namespace": "default",
		},
		AccessibilityRequirements: &csi.TopologyRequirement{
			Requisite: zones("us-central1-a", "us-central1-b", "us-central1-c"),
			Preferred: zones("us-central1-b", "us-central1-c", "us-central1-a"),
		},
	}
	createVolumeWithSecrets := proto.Clone(createVolume).(*csi.CreateVolumeRequest)
	createVolumeWithSecrets.Secrets = map[string]string{"username": "admin", "password": "t0p-Secret"}

	requests := []struct {
		name string
		req  interface{}
	}{
		// NodeGetVolumeStatsRequest has no secrets field.
		{"NodeGetVolumeStats", &csi.NodeGetVolumeStatsRequest{VolumeId: volumeID, VolumePath: podDir}},
		{"NodePublishVolume", &csi.NodePublishVolumeRequest{
			VolumeId:          volumeID,
			PublishContext:    map[string]string{"devicePath": "/dev/disk/by-id/google-" + pvName},
			StagingTargetPath: "/var/lib/kubelet/plugins/kubernetes.io/csi/pd.csi.storage.gke.io/0b0a5be8b1e2d20b1e05a9f1f6d7b1ea36fcf6acfade1a9e448a088e20fe38bf/globalmount",
			TargetPath:        podDir,
			VolumeCapability:  stdVolCap,
			VolumeContext:     map[string]string{"storage.kubernetes.io/csiProvisionerIdentity": "1700000000000-1234-pd.csi.storage.gke.io"},
		}},
		{"CreateVolume", createVolume},
		{"CreateVolumeWithSecrets", createVolumeWithSecrets},
	}
	formats := []struct {
		name   string
		format func(req interface{}) interface{}
	}{
		{"raw", func(req interface{}) interface{} { return req }},
		{"stripSecrets", func(req interface{}) interface{} { return protosanitizer.StripSecrets(req) }},
	}

	defer captureKlog(b, 4, io.Discard)()
	for _, r := range requests {
		for _, f := range formats {
			b.Run("request="+r.name+"/format="+f.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					klog.V(4).Infof("%s called with request: %s", method, f.format(r.req))
				}
			})
		}
	}
}
