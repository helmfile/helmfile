package kubedog

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/restmapper"

	"github.com/helmfile/helmfile/pkg/resource"
)

const fakeNamespace = "default"

var (
	deploymentGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	eventGVR      = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "events"}
)

// newFakeMapper builds a discovery-style mapper over a static set of built-in
// kinds, so lookups follow the same rules as the mapper used in production.
func newFakeMapper() meta.ResettableRESTMapper {
	group := func(name string, resources ...metav1.APIResource) *restmapper.APIGroupResources {
		gv := metav1.GroupVersionForDiscovery{GroupVersion: name + "/v1", Version: "v1"}
		return &restmapper.APIGroupResources{
			Group:              metav1.APIGroup{Name: name, Versions: []metav1.GroupVersionForDiscovery{gv}, PreferredVersion: gv},
			VersionedResources: map[string][]metav1.APIResource{"v1": resources},
		}
	}
	return resettableMapper{restmapper.NewDiscoveryRESTMapper([]*restmapper.APIGroupResources{
		group("apps",
			metav1.APIResource{Name: "deployments", Kind: "Deployment", Namespaced: true},
			metav1.APIResource{Name: "daemonsets", Kind: "DaemonSet", Namespaced: true},
			metav1.APIResource{Name: "statefulsets", Kind: "StatefulSet", Namespaced: true},
		),
		group("batch", metav1.APIResource{Name: "jobs", Kind: "Job", Namespaced: true}),
	})}
}

type resettableMapper struct{ meta.RESTMapper }

func (resettableMapper) Reset() {}

func fakeDeployment(replicas int32, ready bool) *appsv1.Deployment {
	d := &appsv1.Deployment{
		Kind: "Deployment", APIVersion: "apps/v1",
		Name: "dep", Namespace: fakeNamespace, UID: "dep-uid", Generation: 1,
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "dep"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "dep"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:1"}}},
			},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1},
	}
	if ready {
		d.Status.Replicas = replicas
		d.Status.UpdatedReplicas = replicas
		d.Status.ReadyReplicas = replicas
		d.Status.AvailableReplicas = replicas
	}
	return d
}

func fakeDaemonSet() *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		Kind: "DaemonSet", APIVersion: "apps/v1",
		Name: "ds", Namespace: fakeNamespace, UID: "ds-uid", Generation: 1,
		Spec: appsv1.DaemonSetSpec{
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ds"}},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{Type: appsv1.RollingUpdateDaemonSetStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ds"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:1"}}},
			},
		},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 1, CurrentNumberScheduled: 1},
	}
}

func toUnstructured(t *testing.T, obj runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	return &unstructured.Unstructured{Object: m}
}

// newFakeTracker builds a Tracker over client-go fakes. Both fakes hold the
// objects because kubedog reads through the dynamic informers and the typed
// client.
func newFakeTracker(t *testing.T, timeout time.Duration, objs ...runtime.Object) (*Tracker, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClient(k8sscheme.Scheme, objs...)
	return &Tracker{
		logger:         zap.NewNop().Sugar(),
		clientSet:      k8sfake.NewSimpleClientset(objs...),
		dynamicClient:  dyn,
		mapper:         newFakeMapper(),
		trackOptions:   NewTrackOptions().WithTimeout(timeout),
		namespace:      fakeNamespace,
		upstreamDoneCh: make(chan struct{}),
		skipped:        newSkippedKeys(),
	}, dyn
}

func runTrackResources(tr *Tracker, ctx context.Context, resources []*resource.Resource) <-chan error {
	done := make(chan error, 1)
	go func() { done <- tr.TrackResources(ctx, resources) }()
	return done
}

// emitFailureEvents creates a Warning event for the object every 200ms until
// the returned stop function is called. Repeating covers the window before the
// tracker's event informer is attached, which ignores events that already exist.
func emitFailureEvents(dyn *dynamicfake.FakeDynamicClient, involved corev1.ObjectReference, reason string) (stop func()) {
	events := dyn.Resource(eventGVR).Namespace(fakeNamespace)
	stopCh := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			ev := &corev1.Event{
				Kind: "Event", APIVersion: "v1",
				Name: fmt.Sprintf("%s-evt-%d", involved.Name, i), Namespace: fakeNamespace, UID: types.UID(fmt.Sprintf("%s-evt-uid-%d", involved.Name, i)),
				InvolvedObject: involved,
				Reason:         reason,
				Type:           corev1.EventTypeWarning,
				Message:        "synthetic failure",
			}
			m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ev)
			if err != nil {
				return
			}
			if _, err := events.Create(context.Background(), &unstructured.Unstructured{Object: m}, metav1.CreateOptions{}); err != nil {
				return
			}
			select {
			case <-stopCh:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stopCh) }) }
}

// Only kubedog's specialized trackers fail a resource on a Failed* event. The
// generic tracker used for unrecognized kinds ignores events and reports the
// resource ready, so a built-in kind that falls through to it makes
// TrackResources return nil. The error prefix also names the tracker that
// handled the kind.
func TestTrackResources_BuiltInKindsUseSpecializedTrackers(t *testing.T) {
	one := int32(1)
	labels := map[string]string{"app": "x"}
	podTemplate := corev1.PodTemplateSpec{
		Labels: labels,
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:1"}}},
	}
	selector := &metav1.LabelSelector{MatchLabels: labels}

	tests := []struct {
		kind       string
		obj        runtime.Object
		apiVersion string
		wantErr    string
	}{
		{
			kind: "Deployment", apiVersion: "apps/v1", wantErr: "track deployment:",
			obj: fakeDeployment(1, false),
		},
		{
			kind: "DaemonSet", apiVersion: "apps/v1", wantErr: "track daemonset:",
			obj: fakeDaemonSet(),
		},
		{
			kind: "StatefulSet", apiVersion: "apps/v1", wantErr: "track statefulset:",
			obj: &appsv1.StatefulSet{
				Kind: "StatefulSet", APIVersion: "apps/v1",
				Name: "obj", Namespace: fakeNamespace, UID: "obj-uid", Generation: 1,
				Spec: appsv1.StatefulSetSpec{
					Replicas: &one, Selector: selector, Template: podTemplate,
					UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType},
				},
				Status: appsv1.StatefulSetStatus{ObservedGeneration: 1},
			},
		},
		{
			kind: "Job", apiVersion: "batch/v1", wantErr: "track job:",
			obj: &batchv1.Job{
				Kind: "Job", APIVersion: "batch/v1",
				Name: "obj", Namespace: fakeNamespace, UID: "obj-uid",
				Spec: batchv1.JobSpec{Template: podTemplate},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			name := tt.obj.(metav1.Object).GetName()
			uid := tt.obj.(metav1.Object).GetUID()

			tr, dyn := newFakeTracker(t, 5*time.Minute, tt.obj)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()

			done := runTrackResources(tr, ctx, []*resource.Resource{{Kind: tt.kind, Name: name, Namespace: fakeNamespace}})
			stop := emitFailureEvents(dyn, corev1.ObjectReference{
				Kind: tt.kind, Namespace: fakeNamespace, Name: name, UID: uid, APIVersion: tt.apiVersion,
			}, "FailedSynthetic")
			defer stop()

			select {
			case err := <-done:
				require.Error(t, err, "%s did not fail on a Failed event; it is likely tracked by the generic tracker", tt.kind)
				require.Contains(t, err.Error(), tt.wantErr)
			case <-time.After(20 * time.Second):
				t.Fatalf("%s tracking did not finish within 20s", tt.kind)
			}
		})
	}
}

// Regression test for a deadlock at kubedog ed58edf. A tracking error cancels
// the tracking context while the Deployment tracker is still in its
// start-up sleep and its informer handler is blocked on a full channel. The
// tracker's cleanup then waited on the informer's listener lock forever, so
// TrackResources never returned.
//
// Detection is probabilistic. Once the handler is blocked, the Deployment
// tracker's loop picks at random between the canceled context and the
// buffered update when it wakes from the setup sleep, so a single run can pass
// at the old pin. The scenario runs several times, each
// with a fresh tracker and fake clients, to make a miss very unlikely.
func TestTrackResources_ReturnsWhenTrackerFailsWhileDeploymentUpdatesPile(t *testing.T) {
	for i := range 3 {
		t.Run(fmt.Sprintf("run-%d", i), runDeploymentUpdatesPileScenario)
	}
}

func runDeploymentUpdatesPileScenario(t *testing.T) {
	const bound = 30 * time.Second

	tr, dyn := newFakeTracker(t, 10*time.Minute, fakeDeployment(1, false), fakeDaemonSet())

	ctx := t.Context()

	done := runTrackResources(tr, ctx, []*resource.Resource{
		{Kind: "DaemonSet", Name: "ds", Namespace: fakeNamespace},
		{Kind: "Deployment", Name: "dep", Namespace: fakeNamespace},
	})

	// The Deployment tracker sleeps while setting up. Updates delivered in
	// that window pile up behind its handler.
	time.Sleep(300 * time.Millisecond)
	deployments := dyn.Resource(deploymentGVR).Namespace(fakeNamespace)
	for i := range 4 {
		d := fakeDeployment(1, false)
		d.Status.Replicas = int32(i + 1)
		_, err := deployments.UpdateStatus(ctx, toUnstructured(t, d), metav1.UpdateOptions{})
		require.NoError(t, err)
	}

	// Keep emitting the DaemonSet controller's warning until the tracker has
	// attached its event informer and fails on it.
	stop := emitFailureEvents(dyn, corev1.ObjectReference{
		Kind: "DaemonSet", Namespace: fakeNamespace, Name: "ds", UID: "ds-uid", APIVersion: "apps/v1",
	}, "FailedDaemonPod")
	defer stop()

	select {
	case err := <-done:
		require.Error(t, err)
		require.Contains(t, err.Error(), "readiness failed")
	case <-time.After(bound):
		t.Fatalf("TrackResources did not return within %s after a tracker failure: tracker cleanup is deadlocked", bound)
	}
}
