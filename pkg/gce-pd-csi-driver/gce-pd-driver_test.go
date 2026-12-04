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
	"math"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	csi "github.com/container-storage-interface/spec/lib/go/csi"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/common"
	gce "sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/k8sclient"
)

func initGCEDriver(t *testing.T, cloudDisks []*gce.CloudDisk, args *GCEControllerServerArgs) *GCEDriver {
	fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, cloudDisks)
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	return initGCEDriverWithCloudProvider(t, fakeCloudProvider, args)
}

func initBlockingGCEDriver(t *testing.T, cloudDisks []*gce.CloudDisk, readyToExecute chan chan gce.Signal) *GCEDriver {
	fakeCloudProvider, err := gce.CreateFakeCloudProvider(project, zone, cloudDisks)
	if err != nil {
		t.Fatalf("Failed to create fake cloud provider: %v", err)
	}
	fakeBlockingBlockProvider := &gce.FakeBlockingCloudProvider{
		FakeCloudProvider: fakeCloudProvider,
		ReadyToExecute:    readyToExecute,
	}
	return initGCEDriverWithCloudProvider(t, fakeBlockingBlockProvider, &GCEControllerServerArgs{})
}

func controllerServerForTest(cloudProvider gce.GCECompute, args *GCEControllerServerArgs) *GCEControllerServer {
	gceDriver := GetGCEDriver()
	errorBackoffInitialDuration := 200 * time.Millisecond
	errorBackoffMaxDuration := 5 * time.Minute
	fallbackRequisiteZones := []string{}
	enableStoragePools := false
	enableDataCache := false
	multiZoneVolumeHandleConfig := MultiZoneVolumeHandleConfig{}
	listVolumesConfig := ListVolumesConfig{}
	provisionableDisksConfig := ProvisionableDisksConfig{
		SupportsIopsChange:       []string{"hyperdisk-balanced", "hyperdisk-extreme"},
		SupportsThroughputChange: []string{"hyperdisk-balanced", "hyperdisk-throughput", "hyperdisk-ml"},
	}
	cs := NewControllerServer(gceDriver, cloudProvider, errorBackoffInitialDuration, errorBackoffMaxDuration, fallbackRequisiteZones, enableStoragePools, enableDataCache, multiZoneVolumeHandleConfig, listVolumesConfig, provisionableDisksConfig, true /* enableHdHA */, args)
	// The production conversion poll waits at least 10s before its first check,
	// which alone would exceed the package timeout in test/run-unit.sh once a few
	// tests start a watcher.
	cs.conversionPollBackoffOverride = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: math.MaxInt32}
	return cs
}

func initGCEDriverWithCloudProvider(t *testing.T, cloudProvider gce.GCECompute, args *GCEControllerServerArgs) *GCEDriver {
	vendorVersion := "test-vendor"
	gceDriver := GetGCEDriver()

	controllerServer := controllerServerForTest(cloudProvider, args)
	// As in main, the controller belongs to the driver it is set up with, so
	// that it sees the driver's name.
	controllerServer.Driver = gceDriver
	err := gceDriver.SetupGCEDriver(driver, vendorVersion, nil, nil, nil, controllerServer, nil)
	if err != nil {
		t.Fatalf("Failed to setup GCE Driver: %v", err)
	}
	return gceDriver
}

type stubGRPCServer struct{}

func (stubGRPCServer) Start(string, csi.IdentityServer, csi.ControllerServer, csi.NodeServer) {}
func (stubGRPCServer) Wait()                                                                  {}
func (stubGRPCServer) Stop()                                                                  {}
func (stubGRPCServer) ForceStop()                                                             {}

func TestDriverControllerOverrideAndShutdownHook(t *testing.T) {
	d := GetGCEDriver()
	if got := d.activeControllerServer(); got != nil {
		t.Fatalf("activeControllerServer = %v; want nil", got)
	}
	base := &GCEControllerServer{}
	d.cs = base
	if got := d.activeControllerServer(); got != base {
		t.Fatalf("activeControllerServer did not fall back to base")
	}
	override := &csi.UnimplementedControllerServer{}
	d.SetControllerServer(override)
	if got := d.activeControllerServer(); got != override {
		t.Fatalf("activeControllerServer did not return override")
	}
	called := false
	d.SetShutdownHook(func() { called = true })
	d.shutdown(stubGRPCServer{})
	if !called {
		t.Fatal("shutdownHook was not called")
	}
	if cs := NewControllerServer(d, nil, time.Millisecond, time.Second, nil, false, false, MultiZoneVolumeHandleConfig{}, ListVolumesConfig{}, ProvisionableDisksConfig{}, false, nil); cs.volumeLocks == nil {
		t.Fatal("NewControllerServer(nil args) should allocate volumeLocks")
	}

	customLocks := common.NewVolumeLocks()
	stubGetter := &stubNodeTopologyGetter{
		node: &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "node-1",
				Annotations: map[string]string{"pd-conversion.gke.io/slow-conversion-opt-in": "true"},
			},
		},
	}
	cs := NewControllerServer(d, nil, time.Millisecond, time.Second, nil, false, false, MultiZoneVolumeHandleConfig{}, ListVolumesConfig{}, ProvisionableDisksConfig{}, false, &GCEControllerServerArgs{
		VolumeLocks:        customLocks,
		NodeTopologyGetter: stubGetter,
	})
	if cs.volumeLocks != customLocks {
		t.Fatal("NewControllerServer did not preserve custom VolumeLocks")
	}

	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "test-disk"},
		Spec: v1.PersistentVolumeSpec{
			PersistentVolumeSource: v1.PersistentVolumeSource{
				CSI: &v1.CSIPersistentVolumeSource{
					VolumeHandle: "projects/test-project/zones/us-central1-a/disks/test-disk",
				},
			},
		},
	}
	kubeClient := fake.NewSimpleClientset(pv)
	oldGetClient := k8sclient.GetClient
	t.Cleanup(func() { k8sclient.GetClient = oldGetClient })
	k8sclient.GetClient = func() (kubernetes.Interface, error) { return kubeClient, nil }

	optedIn, err := cs.optedInForSlowConversion(context.Background(), "test-project", meta.ZonalKey("test-disk", "us-central1-a"), "node-1")
	if err != nil || !optedIn || !stubGetter.called {
		t.Fatalf("optedInForSlowConversion = (%v, %v), getter called=%v; want (true, nil), called=true", optedIn, err, stubGetter.called)
	}
}

type stubNodeTopologyGetter struct {
	node   *v1.Node
	called bool
}

func (s *stubNodeTopologyGetter) GetNode(context.Context, string) (*v1.Node, error) {
	s.called = true
	return s.node, nil
}

func (s *stubNodeTopologyGetter) ListNodes(context.Context) ([]*v1.Node, error) {
	return nil, nil
}
