package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/cli-runtime/pkg/resource"
	"sigs.k8s.io/yaml"
)

func infoFor(t *testing.T, obj runtime.Object, gvk schema.GroupVersionKind) *resource.Info {
	t.Helper()
	return &resource.Info{
		Object:    obj,
		Namespace: "default",
		Name:      "nginx",
		Mapping:   &meta.RESTMapping{GroupVersionKind: gvk},
	}
}

func deployment(replicas int32, image string, labels map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "nginx", Namespace: "default", Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "nginx", Image: image}},
				},
			},
		},
	}
}

// TestCreatePatchApplyLocally_Strategic asserts that applying the three-way
// merge patch locally yields the same object the API server would have returned
// from the dry-run patch: the change from the chart is applied, while the field
// only present in the cluster is preserved.
func TestCreatePatchApplyLocally_Strategic(t *testing.T) {
	gvk := appsv1.SchemeGroupVersion.WithKind("Deployment")

	original := deployment(1, "nginx:1.0", nil)
	target := deployment(2, "nginx:2.0", nil)

	// The live object carries a field nobody in the release manifests knows
	// about, e.g. set by a mutating webhook or another controller.
	live := deployment(1, "nginx:1.0", nil)
	live.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "INJECTED", Value: "yes"}}

	patch, err := createPatch(original, live, infoFor(t, target, gvk), false)
	require.NoError(t, err)
	require.Equal(t, types.StrategicMergePatchType, patch.patchType)
	require.NotNil(t, patch.patchMeta)

	liveData, err := yaml.Marshal(live)
	require.NoError(t, err)
	liveJSON, err := yaml.YAMLToJSON(liveData)
	require.NoError(t, err)

	merged, err := patch.apply(liveJSON)
	require.NoError(t, err)

	var got appsv1.Deployment
	require.NoError(t, yaml.Unmarshal(merged, &got))

	assert.Equal(t, int32(2), *got.Spec.Replicas)
	assert.Equal(t, "nginx:2.0", got.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t,
		[]corev1.EnvVar{{Name: "INJECTED", Value: "yes"}},
		got.Spec.Template.Spec.Containers[0].Env,
		"a field only present in the cluster must survive the local merge")
}

// TestCreatePatchApplyLocally_StrategicServerSideApply asserts that the
// server-side flag changes nothing for a built-in kind. It only shapes the
// desired state of a custom resource the chart left unchanged; a built-in kind
// gets the same strategic merge patch either way, and the local merge keeps
// copying back what the live list elements carry beyond the manifests.
func TestCreatePatchApplyLocally_StrategicServerSideApply(t *testing.T) {
	gvk := appsv1.SchemeGroupVersion.WithKind("Deployment")

	original := deployment(1, "nginx:1.0", nil)
	target := deployment(2, "nginx:2.0", nil)
	live := deployment(1, "nginx:1.0", nil)
	live.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "INJECTED", Value: "yes"}}

	patch, err := createPatch(original, live, infoFor(t, target, gvk), true)
	require.NoError(t, err)
	require.Equal(t, types.StrategicMergePatchType, patch.patchType)

	liveJSON, err := yaml.Marshal(live)
	require.NoError(t, err)
	liveJSON, err = yaml.YAMLToJSON(liveJSON)
	require.NoError(t, err)

	merged, err := patch.apply(liveJSON)
	require.NoError(t, err)

	var got appsv1.Deployment
	require.NoError(t, yaml.Unmarshal(merged, &got))

	assert.Equal(t, "nginx:2.0", got.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t,
		[]corev1.EnvVar{{Name: "INJECTED", Value: "yes"}},
		got.Spec.Template.Spec.Containers[0].Env,
		"a field only present in the cluster must survive the local merge")
}

// TestCreatePatchApplyLocally_StrategicRemoval asserts that a field dropped from
// the chart is removed by the local merge, which is what distinguishes the
// three-way merge from a plain two-way merge.
func TestCreatePatchApplyLocally_StrategicRemoval(t *testing.T) {
	gvk := appsv1.SchemeGroupVersion.WithKind("Deployment")

	original := deployment(1, "nginx:1.0", map[string]string{"keep": "me", "drop": "me"})
	target := deployment(1, "nginx:1.0", map[string]string{"keep": "me"})
	live := deployment(1, "nginx:1.0", map[string]string{"keep": "me", "drop": "me"})

	patch, err := createPatch(original, live, infoFor(t, target, gvk), false)
	require.NoError(t, err)

	liveJSON, err := yaml.Marshal(live)
	require.NoError(t, err)
	liveJSON, err = yaml.YAMLToJSON(liveJSON)
	require.NoError(t, err)

	merged, err := patch.apply(liveJSON)
	require.NoError(t, err)

	var got appsv1.Deployment
	require.NoError(t, yaml.Unmarshal(merged, &got))

	assert.Equal(t, map[string]string{"keep": "me"}, got.ObjectMeta.Labels)
}

// A chart that renders `annotations:` or `labels:` with nothing under it leaves
// the map null in both manifests. helm upgrade adds its ownership metadata to
// the object before it computes the patch, so the patch it sends does not null
// the map, and what was added to it outside the chart survives. The patch sent
// for the server-side dry-run must do the same.
func TestCreatePatch_KeepsMetadataAddedOutsideTheChartUnderANullMap(t *testing.T) {
	chart := `
apiVersion: v1
kind: ConfigMap
metadata:
  name: res
  namespace: default
  annotations:
  labels:
data: {foo: bar}
`
	live := fromYAML(t, `
apiVersion: v1
kind: ConfigMap
metadata:
  name: res
  namespace: default
  annotations:
    meta.helm.sh/release-name: rel
    meta.helm.sh/release-namespace: default
    example.com/added-outside: "yes"
  labels:
    app.kubernetes.io/managed-by: Helm
    example.com/added-outside: "yes"
data: {foo: bar}
`)

	target, err := withReleaseMetadata(fromYAML(t, chart), "rel", "default")
	require.NoError(t, err)

	patch, err := createPatch(fromYAML(t, chart), live, infoFor(t, target, corev1.SchemeGroupVersion.WithKind("ConfigMap")), false)
	require.NoError(t, err)

	liveJSON, err := live.MarshalJSON()
	require.NoError(t, err)
	// Apply the patch the way the API server does, without the post-processing
	// of the local merge.
	merged, err := strategicpatch.StrategicMergePatchUsingLookupPatchMeta(liveJSON, patch.data, patch.patchMeta)
	require.NoError(t, err)

	var got map[string]interface{}
	require.NoError(t, json.Unmarshal(merged, &got))
	for _, field := range []string{"annotations", "labels"} {
		value, found := nested(t, got, "metadata", field, "example.com/added-outside")
		assert.True(t, found, "the %s added outside the chart must survive", field)
		assert.Equal(t, "yes", value)
	}
}

// TestCreatePatchApplyLocally_Unstructured covers custom resources, which use a
// plain JSON merge patch instead of a strategic merge patch.
func TestCreatePatchApplyLocally_Unstructured(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}

	newWidget := func(size string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "example.com/v1",
			"kind":       "Widget",
			"metadata":   map[string]interface{}{"name": "nginx", "namespace": "default"},
			"spec":       map[string]interface{}{"size": size},
		}}
	}

	original := newWidget("small")
	target := newWidget("large")

	live := newWidget("small")
	require.NoError(t, unstructured.SetNestedField(live.Object, "set-by-the-cluster", "spec", "extra"))

	patch, err := createPatch(original, live, infoFor(t, target, gvk), false)
	require.NoError(t, err)
	require.Equal(t, types.MergePatchType, patch.patchType)

	liveJSON, err := live.MarshalJSON()
	require.NoError(t, err)

	merged, err := patch.apply(liveJSON)
	require.NoError(t, err)

	var got unstructured.Unstructured
	require.NoError(t, got.UnmarshalJSON(merged))

	size, _, _ := unstructured.NestedString(got.Object, "spec", "size")
	assert.Equal(t, "large", size)
	extra, _, _ := unstructured.NestedString(got.Object, "spec", "extra")
	assert.Equal(t, "set-by-the-cluster", extra, "a field only present in the cluster must survive the local merge")
}

func TestIsPatchNotAllowed(t *testing.T) {
	gr := schema.GroupResource{Group: "apps", Resource: "deployments"}

	assert.True(t, isPatchNotAllowed(apierrors.NewForbidden(gr, "nginx", assert.AnError)))
	assert.True(t, isPatchNotAllowed(apierrors.NewMethodNotSupported(gr, "patch")))
	assert.False(t, isPatchNotAllowed(apierrors.NewNotFound(gr, "nginx")))
	assert.False(t, isPatchNotAllowed(apierrors.NewInternalError(assert.AnError)))
	assert.False(t, isPatchNotAllowed(assert.AnError))
}

func TestResourcePatchApplyUnsupportedType(t *testing.T) {
	p := &resourcePatch{data: []byte("{}"), patchType: types.JSONPatchType}
	_, err := p.apply([]byte("{}"))
	assert.ErrorContains(t, err, "unsupported patch type")
}

// The cases below reproduce the differences that were reported between the
// client-side merge and the server-side dry-run.
//
// The manifests are decoded into unstructured objects because that is what
// helm's kube.Client.Build hands to Generate: they keep whatever the chart
// spelled out, including the zero values a typed object would omit. The live
// object is written the way the API server returns it, with the defaults filled
// in and the zero values gone.

func fromYAML(t *testing.T, manifest string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &obj.Object))
	return obj
}

// applyLocally is the client-side path of applyPatch: build the patch from the
// three inputs and merge it into the live object without the API server.
func applyLocally(t *testing.T, original, live, target string) map[string]interface{} {
	t.Helper()

	targetObj := fromYAML(t, target)
	liveObj := fromYAML(t, live)
	gvk := targetObj.GroupVersionKind()

	patch, err := createPatch(fromYAML(t, original), liveObj, infoFor(t, targetObj, gvk), false)
	require.NoError(t, err)

	liveJSON, err := liveObj.MarshalJSON()
	require.NoError(t, err)

	merged, err := patch.apply(liveJSON)
	require.NoError(t, err)

	var got map[string]interface{}
	require.NoError(t, json.Unmarshal(merged, &got))
	return got
}

func nested(t *testing.T, obj map[string]interface{}, fields ...string) (interface{}, bool) {
	t.Helper()
	value, found, err := unstructured.NestedFieldNoCopy(obj, fields...)
	require.NoError(t, err)
	return value, found
}

// The rolling update strategy is defaulted by the API server and pruned by the
// $retainKeys directive the patch carries for spec.strategy.
func TestLocalMerge_KeepsDefaultedRollingUpdate(t *testing.T) {
	chart := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx, namespace: default}
spec:
  strategy: {type: RollingUpdate}
  selector: {matchLabels: {app: nginx}}
  template:
    metadata: {labels: {app: nginx}}
    spec:
      containers: [{name: nginx, image: "%s"}]
`
	live := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx, namespace: default}
spec:
  replicas: 1
  strategy:
    type: RollingUpdate
    rollingUpdate: {maxSurge: 25%, maxUnavailable: 25%}
  selector: {matchLabels: {app: nginx}}
  template:
    metadata: {labels: {app: nginx}}
    spec:
      containers: [{name: nginx, image: "nginx:1.0"}]
`
	got := applyLocally(t, fmt.Sprintf(chart, "nginx:1.0"), live, fmt.Sprintf(chart, "nginx:2.0"))

	rollingUpdate, found := nested(t, got, "spec", "strategy", "rollingUpdate")
	require.True(t, found, "the defaulted rolling update strategy must not be dropped")
	assert.Equal(t, map[string]interface{}{"maxSurge": "25%", "maxUnavailable": "25%"}, rollingUpdate)

	replicas, found := nested(t, got, "spec", "replicas")
	require.True(t, found, "the defaulted replica count must not be dropped")
	assert.EqualValues(t, 1, replicas)

	containers, _ := nested(t, got, "spec", "template", "spec", "containers")
	assert.Equal(t, "nginx:2.0", containers.([]interface{})[0].(map[string]interface{})["image"],
		"the actual change must still be applied")
}

// Values the chart spells out but the Go type omits must not show up as
// additions: the API server drops them when it answers the patch.
func TestLocalMerge_DropsExplicitZeroValues(t *testing.T) {
	chart := `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: meilisearch, namespace: default}
spec:
  serviceName: meilisearch
  selector: {matchLabels: {app: meilisearch}}
  template:
    metadata: {labels: {app: meilisearch}}
    spec:
      hostIPC: false
      hostNetwork: false
      securityContext: {supplementalGroups: [], sysctls: []}
      containers:
        - name: meilisearch
          image: "%s"
          livenessProbe: {initialDelaySeconds: 0, exec: {command: [ok]}}
          readinessProbe: {initialDelaySeconds: 0, exec: {command: [ok]}}
`
	live := `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: meilisearch, namespace: default}
spec:
  serviceName: meilisearch
  selector: {matchLabels: {app: meilisearch}}
  template:
    metadata: {labels: {app: meilisearch}}
    spec:
      securityContext: {}
      containers:
        - name: meilisearch
          image: getmeili/meilisearch:v1.0
          livenessProbe: {exec: {command: [ok]}}
          readinessProbe: {exec: {command: [ok]}}
`
	got := applyLocally(t, fmt.Sprintf(chart, "getmeili/meilisearch:v1.0"), live, fmt.Sprintf(chart, "getmeili/meilisearch:v1.1"))

	podSpec, found := nested(t, got, "spec", "template", "spec")
	require.True(t, found)
	pod := podSpec.(map[string]interface{})

	assert.NotContains(t, pod, "hostIPC", "hostIPC: false must be normalized away")
	assert.NotContains(t, pod, "hostNetwork", "hostNetwork: false must be normalized away")
	assert.Equal(t, map[string]interface{}{}, pod["securityContext"],
		"supplementalGroups: [] and sysctls: [] must be normalized away")

	container := pod["containers"].([]interface{})[0].(map[string]interface{})
	assert.Equal(t, "getmeili/meilisearch:v1.1", container["image"], "the actual change must still be applied")
	for _, probe := range []string{"livenessProbe", "readinessProbe"} {
		assert.NotContains(t, container[probe], "initialDelaySeconds",
			"initialDelaySeconds: 0 must be normalized away in the %s", probe)
	}
}

// NetworkPolicy ports are an atomic list, so the patch replaces the whole list
// and drops the protocol the API server defaulted in.
func TestLocalMerge_KeepsDefaultedFieldsInAtomicLists(t *testing.T) {
	chart := `
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: mongodb, namespace: default}
spec:
  podSelector: {matchLabels: {app: "%s"}}
  ingress:
    - ports: [{port: 27017}]
`
	live := `
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: mongodb, namespace: default}
spec:
  podSelector: {matchLabels: {app: mongo}}
  policyTypes: [Ingress]
  ingress:
    - ports: [{port: 27017, protocol: TCP}]
`
	got := applyLocally(t, fmt.Sprintf(chart, "mongo"), live, fmt.Sprintf(chart, "mongodb"))

	ingress, found := nested(t, got, "spec", "ingress")
	require.True(t, found)
	port := ingress.([]interface{})[0].(map[string]interface{})["ports"].([]interface{})[0].(map[string]interface{})
	assert.Equal(t, "TCP", port["protocol"], "the defaulted protocol must not be dropped")
	assert.EqualValues(t, 27017, port["port"])

	app, _ := nested(t, got, "spec", "podSelector", "matchLabels", "app")
	assert.Equal(t, "mongodb", app, "the actual change must still be applied")
}

// Volume claim templates are an atomic list too, and the API server populates
// them with a type, a status and a volume mode.
func TestLocalMerge_KeepsServerPopulatedVolumeClaimTemplates(t *testing.T) {
	chart := `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: mongodb, namespace: default}
spec:
  serviceName: mongodb
  selector: {matchLabels: {app: mongodb}}
  template:
    metadata: {labels: {app: mongodb}}
    spec:
      containers: [{name: mongodb, image: "%s"}]
  volumeClaimTemplates:
    - metadata: {name: data}
      spec:
        accessModes: [ReadWriteOnce]
        resources: {requests: {storage: 8Gi}}
`
	live := `
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: mongodb, namespace: default}
spec:
  serviceName: mongodb
  selector: {matchLabels: {app: mongodb}}
  template:
    metadata: {labels: {app: mongodb}}
    spec:
      containers: [{name: mongodb, image: "mongo:6.0"}]
  volumeClaimTemplates:
    - apiVersion: v1
      kind: PersistentVolumeClaim
      metadata: {name: data}
      spec:
        accessModes: [ReadWriteOnce]
        resources: {requests: {storage: 8Gi}}
        volumeMode: Filesystem
      status: {phase: Pending}
`
	got := applyLocally(t, fmt.Sprintf(chart, "mongo:6.0"), live, fmt.Sprintf(chart, "mongo:7.0"))

	templates, found := nested(t, got, "spec", "volumeClaimTemplates")
	require.True(t, found)
	claim := templates.([]interface{})[0].(map[string]interface{})

	assert.Equal(t, "v1", claim["apiVersion"], "the server-populated apiVersion must not be dropped")
	assert.Equal(t, "PersistentVolumeClaim", claim["kind"], "the server-populated kind must not be dropped")
	assert.Equal(t, map[string]interface{}{"phase": "Pending"}, claim["status"], "the status must not be dropped")
	assert.Equal(t, "Filesystem", claim["spec"].(map[string]interface{})["volumeMode"],
		"the defaulted volumeMode must not be dropped")
}

// A field the chart itself stops setting is a real change and must stay
// visible, even where the API server would default it back.
func TestLocalMerge_ReportsFieldsTheChartRemoves(t *testing.T) {
	deploy := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx
  namespace: default
  labels: {%s}
spec:
  selector: {matchLabels: {app: nginx}}
  template:
    metadata: {labels: {app: nginx}}
    spec:
      containers: [{name: nginx, image: "nginx:1.0"}]
`
	withLabel := fmt.Sprintf(deploy, "drop: me")
	got := applyLocally(t, withLabel, withLabel, fmt.Sprintf(deploy, ""))

	labels, found := nested(t, got, "metadata", "labels")
	assert.False(t, found, "a label the chart no longer sets must be reported as removed, got %v", labels)
}

// Drift must survive the restoration pass: a value the cluster and the chart
// disagree about is not a defaulted field.
func TestLocalMerge_KeepsReportingDrift(t *testing.T) {
	chart := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx, namespace: default}
spec:
  replicas: 1
  selector: {matchLabels: {app: nginx}}
  template:
    metadata: {labels: {app: nginx}}
    spec:
      containers: [{name: nginx, image: nginx:1.0}]
`
	// Someone scaled and re-imaged the deployment by hand.
	live := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx, namespace: default}
spec:
  replicas: 5
  selector: {matchLabels: {app: nginx}}
  template:
    metadata: {labels: {app: nginx}}
    spec:
      containers: [{name: nginx, image: nginx:9.9}]
`
	got := applyLocally(t, chart, live, chart)

	replicas, _ := nested(t, got, "spec", "replicas")
	assert.EqualValues(t, 1, replicas, "drifted replicas must be reset to the chart value")
	containers, _ := nested(t, got, "spec", "template", "spec", "containers")
	assert.Equal(t, "nginx:1.0", containers.([]interface{})[0].(map[string]interface{})["image"],
		"a drifted image must be reset to the chart value")
}

// A chart that leaves a value unset renders the field as an explicit `null`
// (`replicas:` with nothing after it). The key is present in both manifests, so
// the patch carries it as a change rather than a deletion and wipes the value
// the API server had defaulted into the cluster - even though the chart itself
// did not change at all.
func TestLocalMerge_KeepsDefaultsUnderExplicitNulls(t *testing.T) {
	chart := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: librechat-librechat-rag-api
  namespace: librechat
  labels: {app.kubernetes.io/instance: librechat}
spec:
  replicas:
  selector:
    matchLabels: {app.kubernetes.io/name: rag}
  template:
    metadata:
      annotations:
      labels: {app.kubernetes.io/name: rag}
    spec:
      securityContext: {}
      containers:
        - name: rag
          image: "ghcr.io/danny-avila/librechat-rag-api-dev-lite:%s"
          imagePullPolicy: IfNotPresent
          ports: [{name: http, containerPort: 8000, protocol: TCP}]
          livenessProbe:
            null
          readinessProbe:
            null
          resources: {}
      volumes:
`
	live := `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: librechat-librechat-rag-api
  namespace: librechat
  labels: {app.kubernetes.io/instance: librechat}
spec:
  replicas: 1
  revisionHistoryLimit: 10
  progressDeadlineSeconds: 600
  selector:
    matchLabels: {app.kubernetes.io/name: rag}
  strategy:
    type: RollingUpdate
    rollingUpdate: {maxSurge: 25%, maxUnavailable: 25%}
  template:
    metadata:
      labels: {app.kubernetes.io/name: rag}
    spec:
      securityContext: {}
      dnsPolicy: ClusterFirst
      restartPolicy: Always
      containers:
        - name: rag
          image: "ghcr.io/danny-avila/librechat-rag-api-dev-lite:latest"
          imagePullPolicy: IfNotPresent
          ports: [{name: http, containerPort: 8000, protocol: TCP}]
          resources: {}
          terminationMessagePath: /dev/termination-log
`
	// The chart is byte-for-byte the same on both sides.
	unchanged := fmt.Sprintf(chart, "latest")
	got := applyLocally(t, unchanged, live, unchanged)

	replicas, found := nested(t, got, "spec", "replicas")
	require.True(t, found, "an unset `replicas:` must not wipe the replica count the API server defaulted in")
	assert.EqualValues(t, 1, replicas)

	rollingUpdate, found := nested(t, got, "spec", "strategy", "rollingUpdate")
	require.True(t, found, "the defaulted rolling update strategy must survive too")
	assert.Equal(t, map[string]interface{}{"maxSurge": "25%", "maxUnavailable": "25%"}, rollingUpdate)

	for _, field := range []string{"revisionHistoryLimit", "progressDeadlineSeconds"} {
		_, found = nested(t, got, "spec", field)
		assert.True(t, found, "the defaulted %s must survive too", field)
	}
}

// The same explicit `null`, but this time the chart really does change what it
// asks for. The removal is then a change and has to stay visible.
func TestLocalMerge_ReportsExplicitNullThatTheChartIntroduces(t *testing.T) {
	deploy := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: rag, namespace: default}
spec:
  replicas: %s
  selector: {matchLabels: {app: rag}}
  template:
    metadata: {labels: {app: rag}}
    spec:
      containers: [{name: rag, image: rag:1.0}]
`
	live := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: rag, namespace: default}
spec:
  replicas: 3
  selector: {matchLabels: {app: rag}}
  template:
    metadata: {labels: {app: rag}}
    spec:
      containers: [{name: rag, image: rag:1.0}]
`
	// The chart used to pin three replicas and now leaves the field unset.
	got := applyLocally(t, fmt.Sprintf(deploy, "3"), live, fmt.Sprintf(deploy, ""))

	_, found := nested(t, got, "spec", "replicas")
	assert.False(t, found, "a replica count the chart stops pinning is a real change and must be reported")
}

// A chart that renders an empty collection literally (`rules: []`, the branch
// grafana takes when no sidecar is enabled) disagrees with the cluster about how
// to write "nothing": the API server stores objects as protobuf, which cannot
// tell an empty list from an absent one, and answers with `rules: null`. The two
// are the same object and must not be reported as a change.
func TestLocalMerge_TreatsEmptyCollectionsAsEqual(t *testing.T) {
	role := func(rules string) string {
		return fmt.Sprintf(`
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: grafana, namespace: grafana}
rules: %s
`, rules)
	}

	t.Run("chart writes [], cluster answers null", func(t *testing.T) {
		got := applyLocally(t, role("[]"), role("null"), role("[]"))
		rules, _ := nested(t, got, "rules")
		assert.Nil(t, rules, "an empty list must not be reported as a change against a null")
	})

	t.Run("chart writes null, cluster answers []", func(t *testing.T) {
		got := applyLocally(t, role("null"), role("[]"), role("null"))
		rules, _ := nested(t, got, "rules")
		assert.Equal(t, []interface{}{}, rules, "a null must not be reported as a change against an empty list")
	})

	// Emptying a collection that actually had entries is a real change.
	t.Run("chart empties a populated list", func(t *testing.T) {
		populated := `
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: grafana, namespace: grafana}
rules:
  - apiGroups: [""]
    resources: [configmaps]
    verbs: [get]
`
		got := applyLocally(t, populated, populated, role("[]"))
		rules, _ := nested(t, got, "rules")
		assert.Empty(t, rules, "emptying a populated list is a real change and must be reported")
	})
}

// Once the API server has refused one dry-run patch it will refuse the rest, so
// the whole run switches to the local merge instead of collecting a denied
// request, and an audit log entry, per resource.
func TestClientSideFallbackAppliesToTheWholeRun(t *testing.T) {
	forbidden := apierrors.NewForbidden(
		schema.GroupResource{Group: "apps", Resource: "deployments"}, "nginx", assert.AnError)

	info := infoFor(t, deployment(1, "nginx:1.0", nil), appsv1.SchemeGroupVersion.WithKind("Deployment"))

	var warnings bytes.Buffer
	fallback := &clientSideFallback{mode: ThreeWayMergeAuto, warn: &warnings}
	require.Equal(t, ThreeWayMergeAuto, fallback.currentMode())

	assert.True(t, fallback.patchDenied(info, forbidden))
	assert.Equal(t, ThreeWayMergeClient, fallback.currentMode(),
		"the rest of the run must not retry a patch the API server already refused")

	firstWarning := warnings.String()
	assert.Contains(t, firstWarning, "Falling back to computing the three-way merge locally")

	assert.True(t, fallback.patchDenied(info, forbidden))
	assert.Equal(t, firstWarning, warnings.String(), "the fallback must be reported once per run")
	assert.Equal(t, ThreeWayMergeClient, fallback.currentMode())
}

// The explicit modes are never overridden by the fallback.
func TestClientSideFallbackLeavesExplicitModesAlone(t *testing.T) {
	var warnings bytes.Buffer
	fallback := &clientSideFallback{mode: ThreeWayMergeClient, warn: &warnings}

	assert.True(t, fallback.patchDenied(infoFor(t, deployment(1, "nginx:1.0", nil), appsv1.SchemeGroupVersion.WithKind("Deployment")), assert.AnError))
	assert.Equal(t, ThreeWayMergeClient, fallback.currentMode())
	assert.Empty(t, warnings.String(), "a run that never asks the server has nothing to report")
}

// Both manifests asking for the same value is not the same as neither asking for
// anything. normalize drops an explicit `hostNetwork: false` through omitempty,
// and restoring the live value there would undo the very correction the upgrade
// makes.
func TestLocalMerge_KeepsReportingDriftOnChartOwnedZeroValues(t *testing.T) {
	pod := func(hostNetwork string) string {
		return fmt.Sprintf(`
apiVersion: apps/v1
kind: Deployment
metadata: {name: nginx, namespace: default}
spec:
  selector: {matchLabels: {app: nginx}}
  template:
    metadata: {labels: {app: nginx}}
    spec:
      hostNetwork: %s
      containers: [{name: nginx, image: nginx:1.0}]
`, hostNetwork)
	}

	// The chart pins false on both sides; someone flipped the cluster to true.
	got := applyLocally(t, pod("false"), pod("true"), pod("false"))

	value, found := nested(t, got, "spec", "template", "spec", "hostNetwork")
	assert.False(t, found && value == true,
		"a chart-owned value must not be restored from the cluster, got hostNetwork=%v", value)
}

// A custom resource is stored as JSON, which keeps null, [] and {} apart, so
// the empty-value equivalence must not run over one: a chart turning one into
// another is a change the upgrade makes. The restoration pass still runs, and
// must leave the fields the merge patch never touched exactly as the cluster
// has them.
func TestLocalMerge_KeepsEmptyValuesApartOnCustomResources(t *testing.T) {
	widget := func(items string) string {
		return fmt.Sprintf(`
apiVersion: example.com/v1
kind: Widget
metadata: {name: w, namespace: default}
spec:
  items: %s
  size: large
`, items)
	}

	t.Run("null to empty list is a change the chart asked for", func(t *testing.T) {
		got := applyLocally(t, widget("null"), widget("null"), widget("[]"))
		items, _ := nested(t, got, "spec", "items")
		assert.Equal(t, []interface{}{}, items, "the chart changed null to [], which must survive")
	})

	t.Run("empty list to null is a change the chart asked for", func(t *testing.T) {
		got := applyLocally(t, widget("[]"), widget("[]"), widget("null"))
		items, found := nested(t, got, "spec", "items")
		assert.Nil(t, items, "the chart changed [] to null, which must survive (found=%v)", found)
	})

	t.Run("fields the chart never mentions are left alone by the merge patch", func(t *testing.T) {
		live := `
apiVersion: example.com/v1
kind: Widget
metadata: {name: w, namespace: default}
spec:
  items: null
  size: large
  status: {observed: 3}
`
		got := applyLocally(t, widget("null"), live, widget("null"))
		observed, found := nested(t, got, "spec", "status", "observed")
		require.True(t, found, "a JSON merge patch must not prune a field it never mentions")
		assert.EqualValues(t, 3, observed)
	})

	// A `null` the two manifests share is not a change: the upgrade sends no
	// patch for the field, so what the cluster carries - here a whole nested
	// object - is what the upgrade result keeps. The restoration pass is what
	// recovers it: applying the chart's null to the live object drops the
	// field, and the manifests agree it should say nothing.
	t.Run("a null both manifests share leaves the live value alone", func(t *testing.T) {
		unset := `
apiVersion: example.com/v1
kind: Widget
metadata: {name: w, namespace: default}
spec:
  items: null
  template: null
  size: large
`
		liveTemplate := `
apiVersion: example.com/v1
kind: Widget
metadata: {name: w, namespace: default}
spec:
  items: null
  template: {greeting: hi}
  size: large
`
		got := applyLocally(t, unset, liveTemplate, unset)
		template, found := nested(t, got, "spec", "template")
		require.True(t, found, "a field both manifests render as null keeps what the cluster carries")
		assert.Equal(t, map[string]interface{}{"greeting": "hi"}, template)
	})
}

// A JSON merge patch replaces a list as a whole, so the fields the CRD defaulted
// into its elements - `name: ""` on every watched resource below - are lost
// whenever the list reaches the patch, which it does on every run that renders
// the chart unchanged. The API server would default them straight back, so
// they must be restored the same way they are for an atomic list of a built-in
// kind.
func TestLocalMerge_KeepsDefaultedFieldsInCustomResourceLists(t *testing.T) {
	policy := func(resources string) string {
		return fmt.Sprintf(`
apiVersion: example.com/v1
kind: Policy
metadata: {name: p}
spec:
  watchedResources:
%s
`, resources)
	}
	chart := policy(`    - {group: apps, version: v1, resource: deployments}
    - {group: apps, version: v1, resource: statefulsets}`)
	live := policy(`    - {group: apps, version: v1, resource: deployments, name: "", namespace: ""}
    - {group: apps, version: v1, resource: statefulsets, name: "", namespace: ""}`)

	t.Run("defaults inside a list the chart leaves alone are restored", func(t *testing.T) {
		got := applyLocally(t, chart, live, chart)
		resources, _ := nested(t, got, "spec", "watchedResources")
		require.Len(t, resources, 2)
		for i, resource := range resources.([]interface{}) {
			element := resource.(map[string]interface{})
			name, found := element["name"]
			require.True(t, found, "element %d lost the defaulted name", i)
			assert.Empty(t, name)
			namespace, found := element["namespace"]
			require.True(t, found, "element %d lost the defaulted namespace", i)
			assert.Empty(t, namespace)
		}
	})

	t.Run("drift inside the list is still reported", func(t *testing.T) {
		drifted := policy(`    - {group: apps, version: v1, resource: deployments, name: "", namespace: ""}
    - {group: apps, version: v1, resource: daemonsets, name: "", namespace: ""}`)
		got := applyLocally(t, chart, drifted, chart)
		resources, _ := nested(t, got, "spec", "watchedResources")
		require.Len(t, resources, 2)
		second := resources.([]interface{})[1].(map[string]interface{})
		assert.Equal(t, "statefulsets", second["resource"], "the chart-owned value must win over the drifted one")
		name, found := second["name"]
		require.True(t, found, "a default next to a drifted value is still a default")
		assert.Empty(t, name)
	})

	t.Run("a list the chart changes is left to the patch", func(t *testing.T) {
		extended := policy(`    - {group: apps, version: v1, resource: deployments}
    - {group: apps, version: v1, resource: statefulsets}
    - {group: apps, version: v1, resource: daemonsets}`)
		got := applyLocally(t, chart, live, extended)
		resources, _ := nested(t, got, "spec", "watchedResources")
		require.Len(t, resources, 3, "the element the chart adds must be reported")
		for i, resource := range resources.([]interface{}) {
			_, found := resource.(map[string]interface{})["name"]
			assert.False(t, found, "element %d: positions cannot be paired once the chart changes the list", i)
		}
	})

	// Helm patches an unstructured object with a two-way merge patch from the
	// old to the new manifest, which is empty when they agree, so a value the
	// chart renders as `null` on both sides is left in the cluster untouched.
	t.Run("a null in both manifests leaves the live value alone", func(t *testing.T) {
		unset := policy(`    - {group: apps, version: v1, resource: deployments, namespace: null}
    - {group: apps, version: v1, resource: statefulsets}`)
		got := applyLocally(t, unset, live, unset)
		resources, _ := nested(t, got, "spec", "watchedResources")
		require.Len(t, resources, 2)
		namespace, found := resources.([]interface{})[0].(map[string]interface{})["namespace"]
		require.True(t, found, "the upgrade sends no patch for a field both manifests leave unset")
		ns, isString := namespace.(string)
		require.True(t, isString, "the value the cluster carries must survive, not the null the chart renders")
		assert.Empty(t, ns)
	})

	// The guard holds on the live side as well: an element somebody added to
	// the cluster breaks the pairing of positions even though the chart left
	// the list alone, so the list is left as the patch produced it and the
	// defaults go un-restored - the same trade-off an atomic list of a built-in
	// kind makes.
	t.Run("a list the cluster has drifted in length is left to the patch", func(t *testing.T) {
		drifted := policy(`    - {group: apps, version: v1, resource: deployments, name: ""}
    - {group: apps, version: v1, resource: statefulsets, name: ""}
    - {group: apps, version: v1, resource: daemonsets, name: ""}`)
		got := applyLocally(t, chart, drifted, chart)
		resources, _ := nested(t, got, "spec", "watchedResources")
		require.Len(t, resources, 2, "the element somebody added by hand is reported as removed")
		for i, resource := range resources.([]interface{}) {
			_, found := resource.(map[string]interface{})["name"]
			assert.False(t, found, "element %d: positions cannot be paired once the lengths drift", i)
		}
	})

	t.Run("a field the chart drops from an element is reported", func(t *testing.T) {
		pinned := policy(`    - {group: apps, version: v1, resource: deployments, namespace: kube-system}
    - {group: apps, version: v1, resource: statefulsets}`)
		livePinned := policy(`    - {group: apps, version: v1, resource: deployments, name: "", namespace: kube-system}
    - {group: apps, version: v1, resource: statefulsets, name: "", namespace: ""}`)
		got := applyLocally(t, pinned, livePinned, chart)
		resources, _ := nested(t, got, "spec", "watchedResources")
		require.Len(t, resources, 2)
		first := resources.([]interface{})[0].(map[string]interface{})
		_, found := first["namespace"]
		assert.False(t, found, "the chart stopped pinning the namespace, which is a change to report")
	})
}

// crPatchFor builds the three-way merge patch of a custom resource: the JSON
// merge patch the dry-run sends, or the local merge applies.
func crPatchFor(t *testing.T, original, live, target string, serverSideApply bool) *resourcePatch {
	t.Helper()

	targetObj := fromYAML(t, target)
	patch, err := createPatch(fromYAML(t, original), fromYAML(t, live), infoFor(t, targetObj, targetObj.GroupVersionKind()), serverSideApply)
	require.NoError(t, err)
	require.Equal(t, types.MergePatchType, patch.patchType)
	return patch
}

// decodeJSON decodes a JSON document into a generic object.
func decodeJSON(t *testing.T, data []byte) map[string]interface{} {
	t.Helper()

	var got map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &got))
	return got
}

// crPatch decodes the three-way merge patch of a custom resource. It returns
// nil when the patch is empty, i.e. when the dry-run sends the API server
// nothing to change.
func crPatch(t *testing.T, original, live, target string, serverSideApply bool) map[string]interface{} {
	t.Helper()

	patch := crPatchFor(t, original, live, target, serverSideApply)
	if isPatchEmpty(patch.data) {
		return nil
	}
	return decodeJSON(t, patch.data)
}

// crLocalMerge applies the three-way merge patch of a custom resource into the
// live object locally, the way --three-way-merge-mode client does, and decodes
// the result.
func crLocalMerge(t *testing.T, original, live, target string, serverSideApply bool) map[string]interface{} {
	t.Helper()

	patch := crPatchFor(t, original, live, target, serverSideApply)
	liveJSON, err := json.Marshal(fromYAML(t, live))
	require.NoError(t, err)
	merged, err := patch.apply(liveJSON)
	require.NoError(t, err)
	return decodeJSON(t, merged)
}

// A client-side upgrade sends a custom resource the chart did not change no
// patch, so it keeps every field its list elements carry beyond the manifest.
// The patch the three-way merge dry-runs against the API server must leave
// such a list alone too, or the server's answer drops those fields and the
// diff reports their removal on every run (#1117). The local merge restores
// them afterwards, but the server dry-run answer is used as it is.
func TestCreatePatch_KeepsLiveFieldsInCustomResourceListsTheChartLeavesAlone(t *testing.T) {
	externalSecret := func(remoteRefExtra, targetExtra, refreshInterval string) string {
		return fmt.Sprintf(`
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata: {name: api-server-secret, namespace: default}
spec:
  data:
  - {secretKey: username, remoteRef: {key: api.username%[1]s}}
  - {secretKey: password, remoteRef: {key: api.password%[1]s}}
  refreshInterval: %[3]s
  target: {name: api-server-secret%[2]s}
`, remoteRefExtra, targetExtra, refreshInterval)
	}
	// The fields the cluster carries and the chart never renders: inside the
	// list elements, and in the target map, where the merge patch keeps them.
	liveOnly := ", conversionStrategy: Default, decodingStrategy: None, metadataPolicy: None, nullBytePolicy: Ignore"
	liveTarget := ", creationPolicy: Owner, deletionPolicy: Retain"
	chart := externalSecret("", "", "300s")
	live := externalSecret(liveOnly, liveTarget, "300s")

	t.Run("live-only fields inside list elements are not a change", func(t *testing.T) {
		assert.Nil(t, crPatch(t, chart, live, chart, false))
	})

	t.Run("a scalar the cluster spells differently is still reported, and alone", func(t *testing.T) {
		got := crPatch(t, chart, externalSecret(liveOnly, liveTarget, "5m0s"), chart, false)
		assert.Equal(t, map[string]interface{}{"spec": map[string]interface{}{"refreshInterval": "300s"}}, got)
	})

	t.Run("drift on a field the chart sets inside a list element is still reported", func(t *testing.T) {
		drifted := strings.Replace(live, "key: api.username", "key: edited.username", 1)
		got := crPatch(t, chart, drifted, chart, false)
		data, found := nested(t, got, "spec", "data")
		require.True(t, found, "the edited key must be reported")
		first := data.([]interface{})[0].(map[string]interface{})["remoteRef"].(map[string]interface{})
		assert.Equal(t, "api.username", first["key"], "the chart-owned value must win over the drifted one")
		assert.Equal(t, "Default", first["conversionStrategy"], "a live-only field next to the drift is kept, so only the drift is reported")
	})

	t.Run("a null the chart renders inside a list element leaves the live value alone", func(t *testing.T) {
		unset := strings.Replace(chart, "remoteRef: {key: api.username}", "remoteRef: {key: api.username, metadataPolicy: null}", 1)
		assert.Nil(t, crPatch(t, unset, live, unset, false))
	})

	t.Run("a list the cluster has drifted in length is left to the patch", func(t *testing.T) {
		longer := strings.Replace(live, "  refreshInterval:", "  - {secretKey: token, remoteRef: {key: api.token}}\n  refreshInterval:", 1)
		got := crPatch(t, chart, longer, chart, false)
		data, found := nested(t, got, "spec", "data")
		require.True(t, found, "the element somebody added by hand is reported as removed")
		assert.Len(t, data, 2)
	})

	// A server-side upgrade applies the whole manifest, and server-side apply
	// sets an atomic list it owns to the applied value, so there the fields do
	// go away and their removal is the right prediction.
	t.Run("a server-side upgrade replaces the list, so the removal is reported", func(t *testing.T) {
		got := crPatch(t, chart, live, chart, true)
		data, found := nested(t, got, "spec", "data")
		require.True(t, found)
		first := data.([]interface{})[0].(map[string]interface{})["remoteRef"].(map[string]interface{})
		assert.Equal(t, map[string]interface{}{"key": "api.username"}, first)
	})

	// --three-way-merge-mode client merges the patch locally and then copies
	// live fields back; it must come to the same object as the dry-run.
	t.Run("the local merge of a client-side upgrade keeps them too", func(t *testing.T) {
		merged := crLocalMerge(t, chart, live, chart, false)
		data, found := nested(t, merged, "spec", "data")
		require.True(t, found)
		first := data.([]interface{})[0].(map[string]interface{})["remoteRef"].(map[string]interface{})
		assert.Equal(t, "Default", first["conversionStrategy"])
	})

	// The dry-run of a server-side upgrade gets these fields back from the API
	// server whenever the CRD still defaults them, and the local merge has no
	// way to ask: a default about to be re-applied and a field that is really
	// going away are both fields neither manifest mentions. It keeps them, as
	// it does for every other kind of release. Dropping them would report the
	// removal of every CRD default inside a list, on every diff, which is the
	// regression #1090 fixed. With the chart unchanged, the merged object is
	// therefore the live object itself.
	t.Run("the local merge of a server-side upgrade keeps them as well", func(t *testing.T) {
		liveJSON, err := json.Marshal(fromYAML(t, live))
		require.NoError(t, err)
		assert.Equal(t, decodeJSON(t, liveJSON), crLocalMerge(t, chart, live, chart, true))
	})
}

// A Forbidden that RBAC did not produce - an admission webhook or a quota
// controller refusing an authorized request - is the upgrade's own outcome and
// must not be worked around locally.
func TestClientSideFallbackDistinguishesAdmissionFromPermissions(t *testing.T) {
	info := infoFor(t, deployment(1, "nginx:1.0", nil), appsv1.SchemeGroupVersion.WithKind("Deployment"))
	info.Mapping.Resource = appsv1.SchemeGroupVersion.WithResource("deployments")

	denial := apierrors.NewForbidden(
		schema.GroupResource{Group: "apps", Resource: "deployments"}, "nginx", assert.AnError)

	t.Run("patching is allowed, so the refusal came from elsewhere", func(t *testing.T) {
		var warnings bytes.Buffer
		fallback := &clientSideFallback{
			mode:     ThreeWayMergeAuto,
			warn:     &warnings,
			canPatch: func(*resource.Info) (bool, error) { return true, nil },
		}

		assert.False(t, fallback.patchDenied(info, denial), "the caller must surface an admission refusal")
		assert.Equal(t, ThreeWayMergeAuto, fallback.currentMode(), "the run must not degrade")
		assert.Empty(t, warnings.String())
	})

	t.Run("patching is not allowed, so it is a permission problem", func(t *testing.T) {
		var warnings bytes.Buffer
		fallback := &clientSideFallback{
			mode:     ThreeWayMergeAuto,
			warn:     &warnings,
			canPatch: func(*resource.Info) (bool, error) { return false, nil },
		}

		assert.True(t, fallback.patchDenied(info, denial))
		assert.Equal(t, ThreeWayMergeClient, fallback.currentMode())
		assert.Contains(t, warnings.String(), "Falling back")
	})

	t.Run("the check itself fails, so the refusal is taken at face value", func(t *testing.T) {
		var warnings bytes.Buffer
		fallback := &clientSideFallback{
			mode:     ThreeWayMergeAuto,
			warn:     &warnings,
			canPatch: func(*resource.Info) (bool, error) { return false, assert.AnError },
		}

		assert.True(t, fallback.patchDenied(info, denial))
		assert.Equal(t, ThreeWayMergeClient, fallback.currentMode())
	})
}

// A 405 says the API server takes no patch for this resource whoever is asking,
// so being entitled to send one changes nothing: the run still has to fall back.
// Only a 403 is ambiguous enough to be worth an authorization review.
func TestClientSideFallbackAlwaysFallsBackOnMethodNotAllowed(t *testing.T) {
	info := infoFor(t, deployment(1, "nginx:1.0", nil), appsv1.SchemeGroupVersion.WithKind("Deployment"))
	notSupported := apierrors.NewMethodNotSupported(
		schema.GroupResource{Group: "apps", Resource: "deployments"}, "patch")

	reviewed := false
	var warnings bytes.Buffer
	fallback := &clientSideFallback{
		mode: ThreeWayMergeAuto,
		warn: &warnings,
		canPatch: func(*resource.Info) (bool, error) {
			reviewed = true
			return true, nil
		},
	}

	assert.True(t, fallback.patchDenied(info, notSupported),
		"a 405 must fall back even where the credentials may patch")
	assert.Equal(t, ThreeWayMergeClient, fallback.currentMode())
	assert.False(t, reviewed, "a 405 is unambiguous, so it is not worth an authorization review")
}

// TestCreatePatchForUnstructured tests the three-way merge implementation for
// unstructured objects (CRDs, CRs). This tests the fix for issue #917 where
// manual changes to CRs were not being detected.
func TestCreatePatchForUnstructured(t *testing.T) {
	tests := []struct {
		name           string
		original       runtime.Object
		current        runtime.Object
		target         *resource.Info
		expectedChange bool
		description    string
	}{
		{
			name: "CR with manual annotation in current (chart doesn't change anything)",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
						"annotations": map[string]interface{}{
							"manual-change": "true",
						},
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 10,
						},
					},
				},
			},
			expectedChange: false,
			description:    "Manual annotation not present in chart should be preserved; no effective change expected from three-way merge",
		},
		{
			name: "CR with no manual changes",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 10,
						},
					},
				},
			},
			expectedChange: false,
			description:    "No changes should result in empty patch",
		},
		{
			name: "CR with chart change and manual change on different fields",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
						"minReplicaCount": 1,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 30,
						"minReplicaCount": 2,
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 20,
							"minReplicaCount": 1,
						},
					},
				},
			},
			expectedChange: true,
			description:    "Chart changes maxReplicaCount, manual changes minReplicaCount - should merge",
		},
		{
			name: "CR with field unchanged in chart but modified in live state (issue #917)",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 30,
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 10,
						},
					},
				},
			},
			expectedChange: true,
			description:    "Field maxReplicaCount is 10 in both original and target, but 30 in current - should detect drift",
		},
		{
			name: "CR with chart overriding manual change",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 30,
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 20,
						},
					},
				},
			},
			expectedChange: true,
			description:    "Chart explicitly changes maxReplicaCount from 10 to 20, overriding manual value of 30",
		},
		{
			name: "CR whose chart renders explicit nulls the live object stores (chart doesn't change anything)",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
						"fallback":        nil,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
						"fallback":        nil,
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 10,
							"fallback":        nil,
						},
					},
				},
			},
			expectedChange: false,
			description:    "A null in both manifests, also stored live, is not drift",
		},
		{
			name: "CR whose chart renders a null where the live object has a value (chart doesn't change anything)",
			original: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
						"fallback":        nil,
					},
				},
			},
			current: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"apiVersion": "keda.sh/v1alpha1",
					"kind":       "ScaledObject",
					"metadata": map[string]interface{}{
						"name":      "test-so",
						"namespace": "default",
					},
					"spec": map[string]interface{}{
						"maxReplicaCount": 10,
						"fallback":        map[string]interface{}{"replicas": 2},
					},
				},
			},
			target: &resource.Info{
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{
						Group:   "keda.sh",
						Version: "v1alpha1",
						Kind:    "ScaledObject",
					},
				},
				Object: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"apiVersion": "keda.sh/v1alpha1",
						"kind":       "ScaledObject",
						"metadata": map[string]interface{}{
							"name":      "test-so",
							"namespace": "default",
						},
						"spec": map[string]interface{}{
							"maxReplicaCount": 10,
							"fallback":        nil,
						},
					},
				},
			},
			expectedChange: false,
			description:    "A null the chart renders leaves the field unset, so the upgrade keeps the live value and there is no drift",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A client-side upgrade: the server-side cases live in
			// TestCreatePatch_KeepsLiveFieldsInCustomResourceListsTheChartLeavesAlone.
			patch, err := createPatch(tt.original, tt.current, tt.target, false)
			require.NoError(t, err, "createPatch should not return an error")
			require.Equal(t, types.MergePatchType, patch.patchType, "patch type should be MergePatchType for unstructured objects")

			t.Logf("Patch result: %s", string(patch.data))

			if tt.expectedChange {
				require.NotEmpty(t, patch.data, tt.description+": expected patch to detect changes, got empty patch")
				require.NotEqual(t, []byte("{}"), patch.data, tt.description+": expected patch to detect changes, got empty patch")
				require.NotEqual(t, []byte("null"), patch.data, tt.description+": expected patch to detect changes, got null patch")
			} else {
				// No changes expected: patch must be empty or effectively empty ("{}" or "null")
				if len(patch.data) == 0 || string(patch.data) == "{}" || string(patch.data) == "null" {
					return
				}
				require.Failf(t, tt.description+": expected no changes, got unexpected patch", "unexpected patch: %s", string(patch.data))
			}
		})
	}
}

// TestCreatePatchForCRD tests the three-way merge implementation for CRD objects.
// This ensures the isCRD branch in createPatch is properly covered.
func TestCreatePatchForCRD(t *testing.T) {
	originalCRD := &apiextv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "crds.example.com",
		},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Names: apiextv1.CustomResourceDefinitionNames{
				Plural:   "crds",
				Singular: "crd",
				Kind:     "Crd",
			},
			Versions: []apiextv1.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Served:  true,
					Storage: true,
				},
			},
		},
	}

	currentCRD := &apiextv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "crds.example.com",
		},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Names: apiextv1.CustomResourceDefinitionNames{
				Plural:   "crds",
				Singular: "crd",
				Kind:     "Crd",
			},
			Versions: []apiextv1.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Served:  true,
					Storage: true,
				},
			},
		},
	}

	targetCRD := &apiextv1.CustomResourceDefinition{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apiextensions.k8s.io/v1",
			Kind:       "CustomResourceDefinition",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "crds.example.com",
		},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group: "example.com",
			Names: apiextv1.CustomResourceDefinitionNames{
				Plural:   "crds",
				Singular: "crd",
				Kind:     "Crd",
			},
			Versions: []apiextv1.CustomResourceDefinitionVersion{
				{
					Name:    "v1",
					Served:  true,
					Storage: true,
				},
			},
		},
	}

	target := &resource.Info{
		Mapping: &meta.RESTMapping{
			GroupVersionKind: schema.GroupVersionKind{
				Group:   "apiextensions.k8s.io",
				Version: "v1",
				Kind:    "CustomResourceDefinition",
			},
		},
		Object: targetCRD,
	}

	patch, err := createPatch(originalCRD, currentCRD, target, false)
	require.NoError(t, err, "createPatch should not return an error for CRD")
	require.Equal(t, types.MergePatchType, patch.patchType, "patch type should be MergePatchType for CRD objects")

	t.Logf("CRD Patch result: %s", string(patch.data))

	require.Equal(t, "{}", string(patch.data), "CRD with no changes should result in empty patch")
}
