/*
Copyright 2025 The Kubernetes Authors.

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

package k8sclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	storagev1beta1 "k8s.io/api/storage/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
)

const testAnnotationKey = "pdcsi.gke.io/disk-type-conversion-operation"

// withFakeClient points GetClient at clientset for the duration of a test, and
// shortens the backoff so failure cases don't spend seconds sleeping.
//
// GetClient and backoff are package globals, so tests in this file must not
// call t.Parallel(): a parallel test would swap them out from under another.
func withFakeClient(t *testing.T, clientset kubernetes.Interface) {
	t.Helper()
	originalGetClient := GetClient
	originalBackoff := backoff
	GetClient = func() (kubernetes.Interface, error) { return clientset, nil }
	backoff = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 3}
	t.Cleanup(func() {
		GetClient = originalGetClient
		backoff = originalBackoff
	})
}

func newPV(name string, annotations map[string]string) *v1.PersistentVolume {
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
	}
}

func getAnnotations(ctx context.Context, t *testing.T, clientset kubernetes.Interface, pvName string) map[string]string {
	t.Helper()
	pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get PersistentVolume %s: %v", pvName, err)
	}
	return pv.Annotations
}

func TestSetPVAnnotation(t *testing.T) {
	testCases := []struct {
		name     string
		existing map[string]string
		value    string
		expected string
	}{
		{
			name:     "adds annotation when none exist",
			existing: nil,
			value:    "Pending",
			expected: "Pending",
		},
		{
			name:     "adds annotation alongside existing ones",
			existing: map[string]string{"unrelated": "keep-me"},
			value:    "Pending",
			expected: "Pending",
		},
		{
			name:     "overwrites an existing value",
			existing: map[string]string{testAnnotationKey: "Pending"},
			value:    "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
			expected: "https://www.googleapis.com/compute/alpha/projects/p/zones/z/operations/op-1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clientset := fake.NewSimpleClientset(newPV("test-pv", tc.existing))
			withFakeClient(t, clientset)

			if err := SetPVAnnotation(ctx, "test-pv", testAnnotationKey, tc.value); err != nil {
				t.Fatalf("SetPVAnnotation failed: %v", err)
			}

			annotations := getAnnotations(ctx, t, clientset, "test-pv")
			if got := annotations[testAnnotationKey]; got != tc.expected {
				t.Errorf("Got annotation %q; want %q", got, tc.expected)
			}
			for k, v := range tc.existing {
				if k == testAnnotationKey {
					continue
				}
				if annotations[k] != v {
					t.Errorf("Unrelated annotation %s = %q; want %q", k, annotations[k], v)
				}
			}
		})
	}
}

func TestRemovePVAnnotation(t *testing.T) {
	testCases := []struct {
		name     string
		existing map[string]string
	}{
		{
			name:     "removes an existing annotation",
			existing: map[string]string{testAnnotationKey: "Pending"},
		},
		{
			// A JSON patch "remove" would fail here with a 422, so this is the
			// case the merge patch exists for.
			name:     "removing an absent annotation succeeds",
			existing: map[string]string{"unrelated": "keep-me"},
		},
		{
			name:     "removing from a PV with no annotations succeeds",
			existing: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clientset := fake.NewSimpleClientset(newPV("test-pv", tc.existing))
			withFakeClient(t, clientset)

			if err := RemovePVAnnotation(ctx, "test-pv", testAnnotationKey); err != nil {
				t.Fatalf("RemovePVAnnotation failed: %v", err)
			}

			annotations := getAnnotations(ctx, t, clientset, "test-pv")
			if _, ok := annotations[testAnnotationKey]; ok {
				t.Errorf("Annotation %s is still present: %v", testAnnotationKey, annotations)
			}
			if v, ok := tc.existing["unrelated"]; ok && annotations["unrelated"] != v {
				t.Errorf("Unrelated annotation was dropped: %v", annotations)
			}
		})
	}
}

func TestUpdatePVAnnotationRemovalValues(t *testing.T) {
	// "" and "null" are the sentinels callers use to mean removal.
	for _, value := range []string{"", "null"} {
		t.Run("value "+value, func(t *testing.T) {
			ctx := context.Background()
			clientset := fake.NewSimpleClientset(newPV("test-pv", map[string]string{testAnnotationKey: "Pending"}))
			withFakeClient(t, clientset)

			if err := UpdatePVAnnotation(ctx, "test-pv", testAnnotationKey, value); err != nil {
				t.Fatalf("UpdatePVAnnotation failed: %v", err)
			}

			if _, ok := getAnnotations(ctx, t, clientset, "test-pv")[testAnnotationKey]; ok {
				t.Errorf("UpdatePVAnnotation with value %q did not remove the annotation", value)
			}
		})
	}
}

func TestPatchPVAnnotationInvalidInput(t *testing.T) {
	testCases := []struct {
		name  string
		pv    string
		key   string
		value string
	}{
		{name: "empty PV name", pv: "", key: testAnnotationKey, value: "Pending"},
		{name: "empty annotation key", pv: "test-pv", key: "", value: "Pending"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(newPV("test-pv", nil))
			withFakeClient(t, clientset)

			if err := SetPVAnnotation(context.Background(), tc.pv, tc.key, tc.value); err == nil {
				t.Errorf("SetPVAnnotation(%q, %q) = nil; want error", tc.pv, tc.key)
			}
		})
	}
}

// countingReactor fails every patch with err and records how many were made.
func countingReactor(clientset *fake.Clientset, err error) *int {
	var calls int
	clientset.PrependReactor("patch", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		return true, nil, err
	})
	return &calls
}

func TestPatchPVAnnotationRetryBehaviour(t *testing.T) {
	pvResource := schema.GroupResource{Resource: "persistentvolumes"}

	testCases := []struct {
		name          string
		patchErr      error
		isExpectedErr func(error) bool
		expectedCalls int
	}{
		{
			// The API server understood the request and refused it, so retrying
			// only delays the CSI call that is waiting on this.
			name:          "not found is not retried",
			patchErr:      apierrors.NewNotFound(pvResource, "test-pv"),
			isExpectedErr: apierrors.IsNotFound,
			expectedCalls: 1,
		},
		{
			name:          "forbidden is not retried",
			patchErr:      apierrors.NewForbidden(pvResource, "test-pv", nil),
			isExpectedErr: apierrors.IsForbidden,
			expectedCalls: 1,
		},
		{
			name:          "server timeout is retried",
			patchErr:      apierrors.NewServerTimeout(pvResource, "patch", 1),
			isExpectedErr: apierrors.IsServerTimeout,
			expectedCalls: 3,
		},
		{
			name:          "conflict is retried",
			patchErr:      apierrors.NewConflict(pvResource, "test-pv", nil),
			isExpectedErr: apierrors.IsConflict,
			expectedCalls: 3,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(newPV("test-pv", nil))
			calls := countingReactor(clientset, tc.patchErr)
			withFakeClient(t, clientset)

			err := SetPVAnnotation(context.Background(), "test-pv", testAnnotationKey, "Pending")
			if err == nil {
				t.Fatal("SetPVAnnotation = nil; want error")
			}
			// The backoff on its own reports only that it gave up, so check that
			// the cause survived.
			if !tc.isExpectedErr(err) {
				t.Errorf("SetPVAnnotation error %v does not wrap the %v API error", err, tc.patchErr)
			}
			if *calls != tc.expectedCalls {
				t.Errorf("Made %d patch calls; want %d", *calls, tc.expectedCalls)
			}
		})
	}
}

func TestEmitPVEvent(t *testing.T) {
	ctx := context.Background()
	pv := newPV("test-pv", nil)
	pv.UID = "b115f645-b9a5-44ea-82a4-80f92bc96535"
	clientset := fake.NewSimpleClientset(pv)
	withFakeClient(t, clientset)

	EmitPVEvent(ctx, "test-pv", v1.EventTypeNormal, "DiskTypeConversionStart", "ConvertDiskType",
		`Disk type conversion started for volume "test-pv"`)

	events, err := clientset.CoreV1().Events(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Failed to list events: %v", err)
	}
	if len(events.Items) != 1 {
		t.Fatalf("Got %d events; want 1", len(events.Items))
	}

	event := events.Items[0]
	if event.Reason != "DiskTypeConversionStart" {
		t.Errorf("Got reason %q; want DiskTypeConversionStart", event.Reason)
	}
	if event.Action != "ConvertDiskType" {
		t.Errorf("Got action %q; want ConvertDiskType", event.Action)
	}
	if event.Type != v1.EventTypeNormal {
		t.Errorf("Got type %q; want %q", event.Type, v1.EventTypeNormal)
	}
	if event.Source.Component != EventComponent {
		t.Errorf("Got source component %q; want %q", event.Source.Component, EventComponent)
	}
	// The event has to point at the PersistentVolume for kubectl describe pv to
	// show it.
	if event.InvolvedObject.Kind != "PersistentVolume" || event.InvolvedObject.Name != "test-pv" {
		t.Errorf("Got involved object %+v; want the test-pv PersistentVolume", event.InvolvedObject)
	}
	if event.InvolvedObject.UID != pv.UID {
		t.Errorf("Got involved object UID %q; want %q", event.InvolvedObject.UID, pv.UID)
	}
}

func TestEmitPVEventIsBestEffort(t *testing.T) {
	testCases := []struct {
		name    string
		objects []runtime.Object
	}{
		{
			// Events are a notification, not the record of what happened, so a
			// volume with no PersistentVolume must not take down the caller.
			name:    "no PersistentVolume to attach the event to",
			objects: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clientset := fake.NewSimpleClientset(tc.objects...)
			withFakeClient(t, clientset)

			EmitPVEvent(ctx, "test-pv", v1.EventTypeNormal, "DiskTypeConversionStart", "ConvertDiskType", "message")

			events, err := clientset.CoreV1().Events(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to list events: %v", err)
			}
			if len(events.Items) != 0 {
				t.Errorf("Got %d events; want none", len(events.Items))
			}
		})
	}
}

func TestGetVolumeAttributesClassForPV(t *testing.T) {
	boundPV := func(claimName string) *v1.PersistentVolume {
		pv := newPV("test-pv", nil)
		if claimName != "" {
			pv.Spec.ClaimRef = &v1.ObjectReference{Name: claimName, Namespace: "default"}
		}
		return pv
	}
	pvcWithClass := func(className *string) *v1.PersistentVolumeClaim {
		return &v1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
			Spec:       v1.PersistentVolumeClaimSpec{VolumeAttributesClassName: className},
		}
	}
	vac := &storagev1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: "vac-hyperdisk"},
		DriverName: "pd.csi.storage.gke.io",
		Parameters: map[string]string{"type": "hyperdisk-balanced", "iops": "3000"},
	}
	className := "vac-hyperdisk"
	emptyClassName := ""

	testCases := []struct {
		name      string
		objects   []runtime.Object
		expParams map[string]string
		expExists bool
		expectErr bool
	}{
		{
			name:      "returns the parameters of the class the claim names",
			objects:   []runtime.Object{boundPV("test-pvc"), pvcWithClass(&className), vac},
			expParams: map[string]string{"type": "hyperdisk-balanced", "iops": "3000"},
			expExists: true,
		},
		{
			// This is how a user cancels work the driver has queued.
			name:      "reports no class when the claim no longer names one",
			objects:   []runtime.Object{boundPV("test-pvc"), pvcWithClass(nil), vac},
			expExists: false,
		},
		{
			name:      "reports no class when the claim names an empty one",
			objects:   []runtime.Object{boundPV("test-pvc"), pvcWithClass(&emptyClassName), vac},
			expExists: false,
		},
		{
			name:      "reports no class when the volume is not bound to a claim",
			objects:   []runtime.Object{boundPV(""), vac},
			expExists: false,
		},
		{
			// A claim is namespaced, so a reference without a namespace
			// cannot be resolved to one.
			name: "reports no class when the claim reference has no namespace",
			objects: []runtime.Object{func() *v1.PersistentVolume {
				pv := boundPV("test-pvc")
				pv.Spec.ClaimRef.Namespace = ""
				return pv
			}(), pvcWithClass(&className), vac},
			expExists: false,
		},
		{
			name:      "reports no class when the claim is gone",
			objects:   []runtime.Object{boundPV("test-pvc"), vac},
			expExists: false,
		},
		{
			name:      "reports no class when the class is gone",
			objects:   []runtime.Object{boundPV("test-pvc"), pvcWithClass(&className)},
			expExists: false,
		},
		{
			name:      "reports no class when the volume has no PersistentVolume",
			objects:   nil,
			expExists: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			clientset := fake.NewSimpleClientset(tc.objects...)
			withFakeClient(t, clientset)

			params, exists, err := GetVolumeAttributesClassForPV(context.Background(), "test-pv")
			if tc.expectErr {
				if err == nil {
					t.Fatalf("GetVolumeAttributesClassForPV = %v, %v, nil; want error", params, exists)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetVolumeAttributesClassForPV failed: %v", err)
			}
			if exists != tc.expExists {
				t.Errorf("Got exists %v; want %v", exists, tc.expExists)
			}
			if !reflect.DeepEqual(params, tc.expParams) {
				t.Errorf("Got parameters %v; want %v", params, tc.expParams)
			}
		})
	}
}

// Transient PVC and VAC read errors must retry before reconciliation.
func TestGetVolumeAttributesClassForPVRetriesTransientReads(t *testing.T) {
	oldBackoff := backoff
	backoff = wait.Backoff{Duration: time.Millisecond, Factor: 1, Steps: 3}
	defer func() { backoff = oldBackoff }()

	className := "vac-hyperdisk"
	pv := newPV("test-pv", nil)
	pv.Spec.ClaimRef = &v1.ObjectReference{Name: "test-pvc", Namespace: "default"}
	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
		Spec:       v1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
	}
	vac := &storagev1.VolumeAttributesClass{
		ObjectMeta: metav1.ObjectMeta{Name: className},
		DriverName: "pd.csi.storage.gke.io",
		Parameters: map[string]string{"type": "hyperdisk-balanced"},
	}
	clientset := fake.NewSimpleClientset(pv, pvc, vac)
	pvcGets, vacGets, clientGets := 0, 0, 0
	clientset.PrependReactor("get", "persistentvolumeclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pvcGets++
		if pvcGets == 1 {
			return true, nil, apierrors.NewServiceUnavailable("temporary PVC read failure")
		}
		return false, nil, nil
	})
	clientset.PrependReactor("get", "volumeattributesclasses", func(action k8stesting.Action) (bool, runtime.Object, error) {
		vacGets++
		if vacGets == 1 {
			return true, nil, apierrors.NewServiceUnavailable("temporary VAC read failure")
		}
		return false, nil, nil
	})
	oldGetClient := GetClient
	GetClient = func() (kubernetes.Interface, error) {
		clientGets++
		return clientset, nil
	}
	defer func() { GetClient = oldGetClient }()

	params, exists, err := GetVolumeAttributesClassForPV(context.Background(), "test-pv")
	if err != nil {
		t.Fatalf("GetVolumeAttributesClassForPV failed after transient reads: %v", err)
	}
	if !exists || !reflect.DeepEqual(params, map[string]string{"type": "hyperdisk-balanced"}) {
		t.Fatalf("GetVolumeAttributesClassForPV = %v, %v; want the class parameters", params, exists)
	}
	if pvcGets != 2 || vacGets != 2 {
		t.Errorf("PVC gets = %d and VAC gets = %d; want two each", pvcGets, vacGets)
	}
	if clientGets != 1 {
		t.Errorf("Kubernetes clients fetched = %d; want one", clientGets)
	}
}

func TestGetVolumeAttributesClassForPVAPIVersions(t *testing.T) {
	boundPV := func() *v1.PersistentVolume {
		pv := newPV("test-pv", nil)
		pv.Spec.ClaimRef = &v1.ObjectReference{Name: "test-pvc", Namespace: "default"}
		return pv
	}
	className := "vac-hyperdisk"
	pvc := &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pvc", Namespace: "default"},
		Spec:       v1.PersistentVolumeClaimSpec{VolumeAttributesClassName: &className},
	}
	params := map[string]string{"type": "hyperdisk-balanced"}

	testCases := []struct {
		name      string
		vac       runtime.Object
		expParams map[string]string
		expExists bool
	}{
		{
			name: "reads the class from storage v1",
			vac: &storagev1.VolumeAttributesClass{
				ObjectMeta: metav1.ObjectMeta{Name: className},
				DriverName: "pd.csi.storage.gke.io",
				Parameters: params,
			},
			expParams: params,
			expExists: true,
		},
		{
			// Clusters before Kubernetes 1.34 serve the class at v1beta1 only.
			// Reading the unserved v1 as a missing class would cancel every
			// conversion on those clusters.
			name: "falls back to storage v1beta1",
			vac: &storagev1beta1.VolumeAttributesClass{
				ObjectMeta: metav1.ObjectMeta{Name: className},
				DriverName: "pd.csi.storage.gke.io",
				Parameters: params,
			},
			expParams: params,
			expExists: true,
		},
		{
			name:      "reports no class when neither version has it",
			vac:       nil,
			expExists: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := []runtime.Object{boundPV(), pvc}
			if tc.vac != nil {
				objects = append(objects, tc.vac)
			}
			clientset := fake.NewSimpleClientset(objects...)
			withFakeClient(t, clientset)

			gotParams, exists, err := GetVolumeAttributesClassForPV(context.Background(), "test-pv")
			if err != nil {
				t.Fatalf("GetVolumeAttributesClassForPV failed: %v", err)
			}
			if exists != tc.expExists {
				t.Errorf("Got exists %v; want %v", exists, tc.expExists)
			}
			if !reflect.DeepEqual(gotParams, tc.expParams) {
				t.Errorf("Got parameters %v; want %v", gotParams, tc.expParams)
			}
		})
	}
}

func TestUpdatePVAnnotations(t *testing.T) {
	pvResource := schema.GroupResource{Resource: "persistentvolumes"}

	t.Run("retries an update that lost a race with another writer", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(newPV("test-pv", map[string]string{testAnnotationKey: "Pending"}))
		updates := 0
		clientset.PrependReactor("update", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
			updates++
			if updates == 1 {
				return true, nil, apierrors.NewConflict(pvResource, "test-pv", nil)
			}
			return false, nil, nil
		})
		withFakeClient(t, clientset)

		err := UpdatePVAnnotations(context.Background(), "test-pv",
			map[string]PVAnnotationCondition{testAnnotationKey: {Value: "Pending", Exists: true}},
			map[string]string{testAnnotationKey: "operation"}, nil)
		if err != nil {
			t.Fatalf("UpdatePVAnnotations failed: %v", err)
		}
		if updates != 2 {
			t.Errorf("Made %d updates; want 2", updates)
		}
		if got := getAnnotations(context.Background(), t, clientset, "test-pv")[testAnnotationKey]; got != "operation" {
			t.Errorf("Annotation %s = %q; want %q", testAnnotationKey, got, "operation")
		}
	})

	t.Run("does not retry or write when a condition no longer holds", func(t *testing.T) {
		clientset := fake.NewSimpleClientset(newPV("test-pv", map[string]string{testAnnotationKey: "newer-operation"}))
		gets, updates := 0, 0
		clientset.PrependReactor("get", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
			gets++
			return false, nil, nil
		})
		clientset.PrependReactor("update", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
			updates++
			return false, nil, nil
		})
		withFakeClient(t, clientset)

		err := UpdatePVAnnotations(context.Background(), "test-pv",
			map[string]PVAnnotationCondition{testAnnotationKey: {Value: "Pending", Exists: true}},
			map[string]string{testAnnotationKey: "operation"}, nil)
		if !apierrors.IsConflict(err) {
			t.Fatalf("UpdatePVAnnotations error = %v; want a conflict", err)
		}
		if gets != 1 || updates != 0 {
			t.Errorf("Made %d gets and %d updates; want 1 get and no updates", gets, updates)
		}
		if got := getAnnotations(context.Background(), t, clientset, "test-pv")[testAnnotationKey]; got != "newer-operation" {
			t.Errorf("Annotation %s = %q; want it left as %q", testAnnotationKey, got, "newer-operation")
		}
	})
}

func setKubeconfigFlag(t *testing.T, value string) {
	t.Helper()
	f := flag.CommandLine.Lookup("kubeconfig")
	if f == nil {
		t.Fatal("expected --kubeconfig flag to be registered on flag.CommandLine")
	}
	orig := f.Value.String()
	if err := flag.CommandLine.Set("kubeconfig", value); err != nil {
		t.Fatalf("failed to set --kubeconfig flag to %q: %v", value, err)
	}
	t.Cleanup(func() {
		if err := flag.CommandLine.Set("kubeconfig", orig); err != nil {
			t.Errorf("failed to restore --kubeconfig flag to %q: %v", orig, err)
		}
	})
}

func clearKubernetesEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KUBECONFIG", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	emptyHome := t.TempDir()
	t.Setenv("HOME", emptyHome)
	origHomeFile := clientcmd.RecommendedHomeFile
	clientcmd.RecommendedHomeFile = filepath.Join(emptyHome, ".kube", "config")
	t.Cleanup(func() {
		clientcmd.RecommendedHomeFile = origHomeFile
	})
}

func writeTestKubeconfig(t *testing.T, srv *httptest.Server, token string) string {
	t.Helper()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caData := base64.StdEncoding.EncodeToString(caPEM)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	content := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test-cluster
  cluster:
    server: %s
    certificate-authority-data: %s
contexts:
- name: test-context
  context:
    cluster: test-cluster
    user: test-user
current-context: test-context
users:
- name: test-user
  user:
    token: %s
`, srv.URL, caData, token)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("failed to write kubeconfig %s: %v", path, err)
	}
	return path
}

func startFakePVServer(t *testing.T, expectedToken string, pv *v1.PersistentVolume) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer "+expectedToken {
			http.Error(w, fmt.Sprintf("unexpected Authorization header %q", got), http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/persistentvolumes/"+pv.Name {
			w.Header().Set("Content-Type", "application/json")
			resp := pv.DeepCopy()
			resp.APIVersion = "v1"
			resp.Kind = "PersistentVolume"
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestGetClient(t *testing.T) {
	pv := newPV("test-pv", map[string]string{testAnnotationKey: "Pending"})

	t.Run("loads config from --kubeconfig flag", func(t *testing.T) {
		clearKubernetesEnv(t)
		srv, hits := startFakePVServer(t, "flag-token", pv)
		setKubeconfigFlag(t, writeTestKubeconfig(t, srv, "flag-token"))

		val, exists, err := GetPVAnnotation(context.Background(), "test-pv", testAnnotationKey)
		if err != nil {
			t.Fatalf("GetPVAnnotation with --kubeconfig failed: %v", err)
		}
		if !exists || val != "Pending" {
			t.Fatalf("GetPVAnnotation = (%q, %v); want (\"Pending\", true)", val, exists)
		}
		if hits.Load() == 0 {
			t.Errorf("expected request to hit kubeconfig API server, got 0 hits")
		}
	})

	t.Run("prefers --kubeconfig flag over KUBECONFIG env var", func(t *testing.T) {
		clearKubernetesEnv(t)
		t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-env-kubeconfig"))
		srv, hits := startFakePVServer(t, "flag-token", pv)
		setKubeconfigFlag(t, writeTestKubeconfig(t, srv, "flag-token"))

		client, err := GetClient()
		if err != nil {
			t.Fatalf("GetClient with --kubeconfig failed: %v", err)
		}
		gotPV, err := client.CoreV1().PersistentVolumes().Get(context.Background(), "test-pv", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("PersistentVolumes().Get() failed: %v", err)
		}
		if gotPV.Name != "test-pv" {
			t.Errorf("got PV %q; want %q", gotPV.Name, "test-pv")
		}
		if hits.Load() == 0 {
			t.Errorf("expected request to hit kubeconfig API server, got 0 hits")
		}
	})

	t.Run("falls back to KUBECONFIG env var when --kubeconfig is unset", func(t *testing.T) {
		clearKubernetesEnv(t)
		setKubeconfigFlag(t, "")
		srv, hits := startFakePVServer(t, "env-token", pv)
		t.Setenv("KUBECONFIG", writeTestKubeconfig(t, srv, "env-token"))

		client, err := GetClient()
		if err != nil {
			t.Fatalf("GetClient with KUBECONFIG env failed: %v", err)
		}
		if _, err := client.CoreV1().PersistentVolumes().Get(context.Background(), "test-pv", metav1.GetOptions{}); err != nil {
			t.Fatalf("PersistentVolumes().Get() failed: %v", err)
		}
		if hits.Load() == 0 {
			t.Errorf("expected request to hit KUBECONFIG API server, got 0 hits")
		}
	})

	t.Run("returns NoKubernetesError when no kubernetes config is available", func(t *testing.T) {
		clearKubernetesEnv(t)
		setKubeconfigFlag(t, "")

		client, err := GetClient()
		if err == nil {
			t.Fatalf("GetClient() = %v, nil; want error wrapping NoKubernetesError", client)
		}
		if !errors.Is(err, NoKubernetesError) {
			t.Errorf("GetClient() error = %v; want error wrapping NoKubernetesError", err)
		}
	})

	t.Run("returns error without NoKubernetesError when --kubeconfig points to a missing file", func(t *testing.T) {
		clearKubernetesEnv(t)
		setKubeconfigFlag(t, filepath.Join(t.TempDir(), "missing-kubeconfig"))

		client, err := GetClient()
		if err == nil {
			t.Fatalf("GetClient() = %v, nil; want error", client)
		}
		if errors.Is(err, NoKubernetesError) {
			t.Errorf("GetClient() error = %v; want error NOT wrapping NoKubernetesError when --kubeconfig is explicitly set", err)
		}
	})

	t.Run("returns error without NoKubernetesError when KUBECONFIG points to a missing file", func(t *testing.T) {
		clearKubernetesEnv(t)
		setKubeconfigFlag(t, "")
		t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing-kubeconfig"))

		client, err := GetClient()
		if err == nil {
			t.Fatalf("GetClient() = %v, nil; want error", client)
		}
		if errors.Is(err, NoKubernetesError) {
			t.Errorf("GetClient() error = %v; want error NOT wrapping NoKubernetesError when KUBECONFIG is explicitly set", err)
		}
	})
}
