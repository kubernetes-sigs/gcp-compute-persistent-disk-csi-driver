package k8sclient

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	storagev1beta1 "k8s.io/api/storage/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// EventComponent identifies the GCE PD CSI driver as the source of the events
// it emits.
const EventComponent = "pdcsi"

var (
	backoff = wait.Backoff{
		Duration: 1 * time.Second,
		Factor:   2.0,
		Steps:    5,
	}

	NoKubernetesError = errors.New("No k8s config found")

	// GetClient returns a Kubernetes clientset loaded via controller-runtime's
	// config.GetConfig(), which registers the --kubeconfig flag on flag.CommandLine
	// and resolves credentials in order: --kubeconfig (needed by out-of-cluster
	// control-plane static pods), KUBECONFIG, in-cluster service account config
	// (when neither is set), and $HOME/.kube/config. When neither --kubeconfig nor
	// KUBECONFIG is explicitly set, config errors are wrapped with NoKubernetesError
	// so non-Kubernetes fallback paths work without masking explicit misconfiguration.
	//
	// For testing purposes, this function can be overridden to return a fake client.
	GetClient = func() (kubernetes.Interface, error) {
		cfg, err := config.GetConfig()
		if err != nil {
			if hasExplicitKubeconfig() {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", NoKubernetesError, err)
		}
		return kubernetes.NewForConfig(cfg)
	}
)

func hasExplicitKubeconfig() bool {
	if f := flag.CommandLine.Lookup(config.KubeconfigFlagName); f != nil && f.Value.String() != "" {
		return true
	}
	return os.Getenv(clientcmd.RecommendedConfigPathEnvVar) != ""
}

func GetNodeWithRetry(ctx context.Context, nodeName string) (*v1.Node, error) {
	if nodeName == "" {
		return nil, fmt.Errorf("node name is empty")
	}
	kubeClient, err := GetClient()
	if err != nil {
		return nil, err
	}
	return getNodeWithRetry(ctx, kubeClient, nodeName)
}

func GetStorageClassWithRetry(ctx context.Context, scName string) (*storagev1.StorageClass, error) {
	kubeClient, err := GetClient()
	if err != nil {
		return nil, err
	}
	return getStorageClassWithRetry(ctx, kubeClient, scName)
}

func GetPersistentVolumeWithRetry(ctx context.Context, pvName string) (*v1.PersistentVolume, error) {
	kubeClient, err := GetClient()
	if err != nil {
		return nil, err
	}
	return getPersistentVolumeWithRetry(ctx, kubeClient, pvName)
}

func ListPodsInNamespace(ctx context.Context, namespace string) (*v1.PodList, error) {
	kubeClient, err := GetClient()
	if err != nil {
		return nil, err
	}
	return listPodsInNamespace(ctx, kubeClient, namespace)
}

func getNodeWithRetry(ctx context.Context, kubeClient kubernetes.Interface, nodeName string) (*v1.Node, error) {
	var nodeObj *v1.Node
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(_ context.Context) (bool, error) {
		node, err := kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			klog.Warningf("Error getting node %s: %v, retrying...\n", nodeName, err)
			return false, nil
		}
		nodeObj = node
		klog.V(4).Infof("Successfully retrieved node info %s\n", nodeName)
		return true, nil
	})

	if err != nil {
		klog.Errorf("Failed to get node %s after retries: %v\n", nodeName, err)
	}
	return nodeObj, err
}

func getStorageClassWithRetry(ctx context.Context, kubeClient kubernetes.Interface, scName string) (*storagev1.StorageClass, error) {
	var scObj *storagev1.StorageClass
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(_ context.Context) (bool, error) {
		sc, err := kubeClient.StorageV1().StorageClasses().Get(ctx, scName, metav1.GetOptions{})
		if err != nil {
			klog.Warningf("Error getting StorageClass %s: %v, retrying...\n", scName, err)
			return false, nil
		}
		scObj = sc
		klog.V(4).Infof("Successfully retrieved StorageClass info %s\n", scName)
		return true, nil
	})

	if err != nil {
		klog.Errorf("Failed to get StorageClass %s after retries: %v\n", scName, err)
	}
	return scObj, err
}

func getPersistentVolumeWithRetry(ctx context.Context, kubeClient kubernetes.Interface, pvName string) (*v1.PersistentVolume, error) {
	var pvObj *v1.PersistentVolume
	// A PersistentVolume that does not exist will not start existing during the
	// backoff, and callers need that answer promptly to tell it apart from an
	// API server they could not reach, so doWithRetry does not retry it.
	err := doWithRetry(ctx, fmt.Sprintf("getting PersistentVolume %s", pvName), func(ctx context.Context) error {
		pv, err := kubeClient.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		pvObj = pv
		return nil
	})
	if err != nil {
		klog.Errorf("Failed to get PersistentVolume %s: %v\n", pvName, err)
		return nil, err
	}
	klog.V(4).Infof("Successfully retrieved PersistentVolume info %s\n", pvName)
	return pvObj, nil
}

// FindPersistentVolumeName returns the name of the PersistentVolume that owns
// reports as backing a volume, and whether there is one.
//
// The names in candidates are tried first, in order, because a
// PersistentVolume is usually named after its disk, or was found before. When
// none of them is the right one, every PersistentVolume is listed: a statically
// provisioned or migrated PersistentVolume can have any name, and one that only
// shares the disk's name may belong to a different disk entirely. The list is
// served from the API server's watch cache, so it does not reach etcd.
//
// When more than one PersistentVolume claims the volume, a bound one is
// preferred, since that is the one a workload uses.
func FindPersistentVolumeName(ctx context.Context, candidates []string, owns func(*v1.PersistentVolume) bool) (string, bool, error) {
	kubeClient, err := GetClient()
	if err != nil {
		return "", false, fmt.Errorf("failed to get kubernetes client: %w", err)
	}

	for _, name := range candidates {
		if name == "" {
			continue
		}
		pv, err := getPersistentVolumeWithRetry(ctx, kubeClient, name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", false, err
		}
		if owns(pv) {
			return pv.Name, true, nil
		}
	}

	var pvs *v1.PersistentVolumeList
	err = doWithRetry(ctx, "listing PersistentVolumes", func(ctx context.Context) error {
		var listErr error
		pvs, listErr = kubeClient.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{ResourceVersion: "0"})
		return listErr
	})
	if err != nil {
		return "", false, fmt.Errorf("failed to list PersistentVolumes: %w", err)
	}
	found := ""
	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if !owns(pv) {
			continue
		}
		if pv.Status.Phase == v1.VolumeBound {
			return pv.Name, true, nil
		}
		if found == "" {
			found = pv.Name
		}
	}
	return found, found != "", nil
}

// doWithRetry calls fn until it succeeds, it fails with an error retrying
// cannot fix, or the backoff runs out.
//
// When the backoff runs out, or ctx ends, the backoff on its own reports only
// that it gave up, so the error fn last returned is surfaced in its place. An
// error fn returned that was not retried is returned as is.
func doWithRetry(ctx context.Context, description string, fn func(ctx context.Context) error) error {
	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		err := fn(ctx)
		if err == nil {
			return true, nil
		}
		lastErr = err
		if !isRetriableAPIError(err) {
			return false, err
		}
		klog.Warningf("Error %s: %v, retrying...\n", description, err)
		return false, nil
	})
	if wait.Interrupted(err) && lastErr != nil {
		return lastErr
	}
	return err
}

func listPodsInNamespace(ctx context.Context, kubeClient kubernetes.Interface, namespace string) (*v1.PodList, error) {
	var podList *v1.PodList
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(_ context.Context) (bool, error) {
		pods, err := kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			klog.Warningf("Error listing pods in namespace %s: %v, retrying...\n", namespace, err)
			return false, nil
		}
		podList = pods
		klog.V(4).Infof("Successfully listed pods in namespace %s\n", namespace)
		return true, nil
	})

	if err != nil {
		klog.Errorf("Failed to list pods in namespace %s after retries: %v\n", namespace, err)
	}
	return podList, err
}

// GetVolumeAttributesClassForPV returns the parameters of the
// VolumeAttributesClass currently named by the claim a PersistentVolume is bound
// to, and whether the claim names one at all.
//
// This reads the class the user asks for now rather than one recorded earlier,
// so that work the driver picks up later acts on the current intent. A user who
// clears the class on their claim cancels that work, which is the behaviour a
// recorded copy of the parameters could not offer.
//
// A volume with no PersistentVolume, no claim, or no class reports no class
// rather than failing, since none of those are errors: they all mean there is
// nothing the user is currently asking for.
func GetVolumeAttributesClassForPV(ctx context.Context, pvName string) (map[string]string, bool, error) {
	kubeClient, err := GetClient()
	if err != nil {
		return nil, false, fmt.Errorf("failed to get kubernetes client: %w", err)
	}

	pv, err := getPersistentVolumeWithRetry(ctx, kubeClient, pvName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !hasClaimRef(pv) {
		return nil, false, nil
	}

	// Retry transient PVC/VAC reads so API-server hiccups do not
	// incorrectly make a conversion look cancelled during reconciliation.
	var pvc *v1.PersistentVolumeClaim
	err = doWithRetry(ctx, fmt.Sprintf("getting PersistentVolumeClaim %s/%s", pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name), func(ctx context.Context) error {
		var getErr error
		pvc, getErr = kubeClient.CoreV1().PersistentVolumeClaims(pv.Spec.ClaimRef.Namespace).Get(ctx, pv.Spec.ClaimRef.Name, metav1.GetOptions{})
		return getErr
	})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("failed to get PersistentVolumeClaim %s/%s: %w", pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name, err)
	}
	if pvc.Spec.VolumeAttributesClassName == nil || *pvc.Spec.VolumeAttributesClassName == "" {
		return nil, false, nil
	}

	vacName := *pvc.Spec.VolumeAttributesClassName
	return getVolumeAttributesClassParameters(ctx, kubeClient, vacName)
}

// getVolumeAttributesClassParameters reads a VolumeAttributesClass, from
// whichever version of the API the cluster serves it at.
//
// VolumeAttributesClass reached storage.k8s.io/v1 in Kubernetes 1.34, and
// clusters before that serve it at v1beta1 only. Asking the unserved version
// returns the same not found as a class that does not exist, so both versions
// have to be tried before concluding there is no class: treating an unserved API
// as a missing class would silently withdraw every conversion on those clusters.
func getVolumeAttributesClassParameters(ctx context.Context, kubeClient kubernetes.Interface, vacName string) (map[string]string, bool, error) {
	var vac *storagev1.VolumeAttributesClass
	err := doWithRetry(ctx, fmt.Sprintf("getting VolumeAttributesClass %s from storage.k8s.io/v1", vacName), func(ctx context.Context) error {
		var getErr error
		vac, getErr = kubeClient.StorageV1().VolumeAttributesClasses().Get(ctx, vacName, metav1.GetOptions{})
		return getErr
	})
	if err == nil {
		return vac.Parameters, true, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, false, fmt.Errorf("failed to get VolumeAttributesClass %s: %w", vacName, err)
	}

	var betaVac *storagev1beta1.VolumeAttributesClass
	betaErr := doWithRetry(ctx, fmt.Sprintf("getting VolumeAttributesClass %s from storage.k8s.io/v1beta1", vacName), func(ctx context.Context) error {
		var getErr error
		betaVac, getErr = kubeClient.StorageV1beta1().VolumeAttributesClasses().Get(ctx, vacName, metav1.GetOptions{})
		return getErr
	})
	if betaErr == nil {
		return betaVac.Parameters, true, nil
	}
	if !apierrors.IsNotFound(betaErr) {
		return nil, false, fmt.Errorf("failed to get VolumeAttributesClass %s: %w", vacName, betaErr)
	}
	// Neither version has it, so the class really is gone.
	return nil, false, nil
}

// EmitPVEvent records an event against a PersistentVolume, so that the progress
// of work the driver does outside of a single call is visible to a user running
// kubectl describe or kubectl get events.
//
// The event is created directly rather than through an event broadcaster. The
// driver emits these one at a time on volume lifecycle events, so it has no use
// for the batching and deduplication a broadcaster adds, and creating the event
// inline avoids a background sender whose buffer can silently drop events when
// the driver shuts down.
//
// Events are a best effort notification, never the record of what happened:
// that is what the annotations are for. A volume with no PersistentVolume, or an
// event that could not be created, is logged and otherwise ignored.
func EmitPVEvent(ctx context.Context, pvName string, eventType, reason, action, message string) {
	kubeClient, err := GetClient()
	if err != nil {
		klog.Warningf("Could not emit %s event for PersistentVolume %s: %v\n", reason, pvName, err)
		return
	}

	pv, err := GetPersistentVolumeWithRetry(ctx, pvName)
	if err != nil {
		klog.Warningf("Could not emit %s event for PersistentVolume %s: %v\n", reason, pvName, err)
		return
	}

	now := metav1.Now()
	event := &v1.Event{
		ObjectMeta: metav1.ObjectMeta{
			// Event names have to be unique within a namespace, and this is the
			// naming the API server's own recorders use.
			Name:      fmt.Sprintf("%s.%x.%s", pvName, now.UnixNano(), uuid.NewUUID()),
			Namespace: metav1.NamespaceDefault,
		},
		InvolvedObject: v1.ObjectReference{
			APIVersion: "v1",
			Kind:       "PersistentVolume",
			Name:       pv.Name,
			UID:        pv.UID,
		},
		Reason:              reason,
		Message:             message,
		Action:              action,
		Type:                eventType,
		Source:              v1.EventSource{Component: EventComponent},
		ReportingController: EventComponent,
		FirstTimestamp:      now,
		LastTimestamp:       now,
		Count:               1,
	}

	// A PersistentVolume is not namespaced, so its events are recorded in the
	// default namespace, the same as the events other cluster scoped objects get.
	if _, err := kubeClient.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, event, metav1.CreateOptions{}); err != nil {
		klog.Warningf("Failed to emit %s event for PersistentVolume %s: %v\n", reason, pvName, err)
		return
	}
	klog.V(4).Infof("Emitted %s event for PersistentVolume %s\n", reason, pvName)
}

// GetPVAnnotation returns the value of a single annotation on a
// PersistentVolume, and whether the annotation is set at all.
//
// A PersistentVolume that does not exist reports the annotation as unset rather
// than failing, because a disk is not required to have a PersistentVolume named
// after it. Any other failure is returned, so callers that need to know the
// state for a safety decision can tell "there is no such annotation" apart from
// "the annotation could not be read".
func GetPVAnnotation(ctx context.Context, pvName string, annotationKey string) (string, bool, error) {
	pv, err := GetPersistentVolumeWithRetry(ctx, pvName)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	value, exists := pv.Annotations[annotationKey]
	return value, exists, nil
}

// PVAnnotationCondition describes the annotation state a caller expects before
// applying an atomic set of annotation changes to a PersistentVolume.
// These conditions prevent stale completion workers from releasing
// a volume whose conversion/reconciliation state has changed.
type PVAnnotationCondition struct {
	Value  string
	Exists bool
}

// UpdatePVAnnotations applies annotation changes with a resource-version check.
// Conditions prevent a stale conversion worker from overwriting state written
// by a newer operation between its read and update.
func UpdatePVAnnotations(ctx context.Context, pvName string, conditions map[string]PVAnnotationCondition, set map[string]string, remove []string) error {
	kubeClient, err := GetClient()
	if err != nil {
		return fmt.Errorf("failed to get kubernetes client: %w", err)
	}

	// A write that loses a race with an unrelated change to the PV, such as
	// the PV controller updating its status, is retried against a fresh read.
	// The conditions are checked again on every attempt, and a condition that
	// no longer holds is not retried: the state the caller acted on is gone.
	conditionFailed := false
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return !conditionFailed && apierrors.IsConflict(err)
	}, func() error {
		pv, err := getPersistentVolumeWithRetry(ctx, kubeClient, pvName)
		if err != nil {
			return fmt.Errorf("failed to get PersistentVolume %s before updating annotations: %w", pvName, err)
		}
		for key, expected := range conditions {
			actual, exists := pv.Annotations[key]
			if exists != expected.Exists || (exists && actual != expected.Value) {
				conditionFailed = true
				return apierrors.NewConflict(
					v1.Resource("persistentvolumes"),
					pvName,
					fmt.Errorf("annotation %s changed while updating PersistentVolume", key),
				)
			}
		}
		if pv.Annotations == nil && len(set) > 0 {
			pv.Annotations = map[string]string{}
		}
		for key, value := range set {
			pv.Annotations[key] = value
		}
		for _, key := range remove {
			delete(pv.Annotations, key)
		}
		if _, err := kubeClient.CoreV1().PersistentVolumes().Update(ctx, pv, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update annotations on PersistentVolume %s: %w", pvName, err)
		}
		return nil
	})
}

// SetPVAnnotation adds or updates an annotation on a PersistentVolume.
func SetPVAnnotation(ctx context.Context, pvName string, annotationKey string, annotationValue string) error {
	return patchPVAnnotation(ctx, pvName, annotationKey, &annotationValue)
}

// RemovePVAnnotation removes an annotation from a PersistentVolume. Removing an
// annotation that is not present succeeds without doing anything.
func RemovePVAnnotation(ctx context.Context, pvName string, annotationKey string) error {
	return patchPVAnnotation(ctx, pvName, annotationKey, nil)
}

// UpdatePVAnnotation adds, updates, or removes an annotation on a PersistentVolume.
// Pass "" or "null" as the annotationValue to remove the annotation.
//
// Prefer SetPVAnnotation and RemovePVAnnotation, which say which of the two is
// intended instead of overloading the value.
func UpdatePVAnnotation(ctx context.Context, pvName string, annotationKey string, annotationValue string) error {
	if annotationValue == "" || annotationValue == "null" {
		return RemovePVAnnotation(ctx, pvName, annotationKey)
	}
	return SetPVAnnotation(ctx, pvName, annotationKey, annotationValue)
}

// patchPVAnnotation sets annotationKey to annotationValue on a PersistentVolume,
// or removes it when annotationValue is nil.
//
// Both cases use a merge patch (RFC 7386), where a null value deletes the key.
// A JSON patch "remove" would be rejected with a 422 when the annotation is not
// present, so removal would burn the whole backoff on what should be a no-op.
func patchPVAnnotation(ctx context.Context, pvName string, annotationKey string, annotationValue *string) error {
	if pvName == "" {
		return fmt.Errorf("PersistentVolume name is empty")
	}
	if annotationKey == "" {
		return fmt.Errorf("annotation key is empty")
	}

	kubeClient, err := GetClient()
	if err != nil {
		return fmt.Errorf("failed to get kubernetes client: %w", err)
	}

	// A nil value marshals to null, which merge patch semantics treat as a
	// deletion of the key.
	var value interface{}
	if annotationValue != nil {
		value = *annotationValue
	}
	patchPayload, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{
				annotationKey: value,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to build annotation patch for PersistentVolume %s: %w", pvName, err)
	}

	// Retrying a request the API server has already rejected on its merits
	// only delays the caller, which for the conversion hooks runs inside a CSI
	// call, so doWithRetry does not retry it.
	err = doWithRetry(ctx, fmt.Sprintf("patching annotation %s on PersistentVolume %s", annotationKey, pvName), func(ctx context.Context) error {
		_, patchErr := kubeClient.CoreV1().PersistentVolumes().Patch(ctx, pvName, types.MergePatchType, patchPayload, metav1.PatchOptions{})
		return patchErr
	})
	if err != nil {
		klog.Errorf("Failed to patch annotation %s on PersistentVolume %s: %v\n", annotationKey, pvName, err)
		return fmt.Errorf("failed to patch annotation %s on PersistentVolume %s: %w", annotationKey, pvName, err)
	}
	klog.V(4).Infof("Successfully patched annotation %s on PersistentVolume %s\n", annotationKey, pvName)
	return nil
}

// hasClaimRef reports whether a PersistentVolume names the claim it is bound
// to. A PersistentVolumeClaim is namespaced, so a reference without a
// namespace cannot be resolved to one: reading it would look in the wrong
// place rather than finding the claim.
func hasClaimRef(pv *v1.PersistentVolume) bool {
	return pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.Name != "" && pv.Spec.ClaimRef.Namespace != ""
}

// isRetriableAPIError reports whether a failed request could succeed if tried
// again. Errors where the API server understood the request and refused it are
// not retried.
func isRetriableAPIError(err error) bool {
	switch {
	case apierrors.IsNotFound(err),
		apierrors.IsForbidden(err),
		apierrors.IsUnauthorized(err),
		apierrors.IsInvalid(err),
		apierrors.IsBadRequest(err),
		apierrors.IsMethodNotSupported(err),
		apierrors.IsRequestEntityTooLargeError(err):
		return false
	default:
		return true
	}
}
