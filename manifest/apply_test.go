package manifest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest/fake"
)

var demoGVK = schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Demo"}

const demoManifest = `
apiVersion: example.com/v1
kind: Demo
metadata:
  name: demo-item
  namespace: default
spec:
  files:
  - path: /etc/custom.conf
`

// apiServer stands in for the API server: answer decides what each request
// gets, and every request is kept for the test to look at.
type apiServer struct {
	requests []*http.Request
	answer   func(*http.Request) (int, interface{})
}

// demoInfo is the Demo of demoManifest as Helm builds it from a release
// manifest, with a client that talks to server.
func demoInfo(t *testing.T, server *apiServer) *resource.Info {
	t.Helper()

	client := &fake.RESTClient{
		GroupVersion:         demoGVK.GroupVersion(),
		NegotiatedSerializer: resource.UnstructuredPlusDefaultContentConfig().NegotiatedSerializer,
		Client: fake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
			server.requests = append(server.requests, req)
			code, body := server.answer(req)
			data, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			return &http.Response{
				StatusCode: code,
				Header:     http.Header{"Content-Type": []string{runtime.ContentTypeJSON}},
				Body:       io.NopCloser(bytes.NewReader(data)),
			}, nil
		}),
	}

	return &resource.Info{
		Client:    client,
		Object:    fromYAML(t, demoManifest),
		Namespace: "default",
		Name:      "demo-item",
		Mapping: &meta.RESTMapping{
			Resource:         demoGVK.GroupVersion().WithResource("demos"),
			GroupVersionKind: demoGVK,
			Scope:            meta.RESTScopeNamespace,
		},
	}
}

// conflict is the status the API server refuses a server-side apply with when
// other field managers own the given fields.
func conflict(fields ...string) *metav1.Status {
	causes := make([]metav1.StatusCause, 0, len(fields))
	for _, field := range fields {
		causes = append(causes, metav1.StatusCause{
			Type:    metav1.CauseTypeFieldManagerConflict,
			Message: `conflict with "kubectl-patch" using example.com/v1`,
			Field:   field,
		})
	}
	return &metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
		Status:   metav1.StatusFailure,
		Reason:   metav1.StatusReasonConflict,
		Code:     http.StatusConflict,
		Message:  "Apply failed with conflicts",
		Details:  &metav1.StatusDetails{Causes: causes},
	}
}

// The preview of a server-side upgrade is only as good as its request is the
// one helm upgrade sends: the whole manifest as an apply patch, under Helm's
// field manager, validated strictly, and not persisted.
func TestApplyDryRun_SendsTheRequestOfTheUpgrade(t *testing.T) {
	applied := fromYAML(t, demoManifest)
	server := &apiServer{answer: func(*http.Request) (int, interface{}) {
		return http.StatusOK, applied
	}}
	info := demoInfo(t, server)

	got, refused, err := (&applyDryRun{fieldManager: "helm"}).run(info)
	require.NoError(t, err)
	assert.Empty(t, refused)
	assert.Equal(t, applied, got)

	require.Len(t, server.requests, 1)
	req := server.requests[0]
	assert.Equal(t, http.MethodPatch, req.Method)
	assert.Equal(t, "/namespaces/default/demos/demo-item", req.URL.Path)
	assert.Equal(t, string(types.ApplyPatchType), req.Header.Get("Content-Type"))

	query := req.URL.Query()
	assert.Equal(t, []string{metav1.DryRunAll}, query["dryRun"], "nothing may be persisted")
	assert.Equal(t, "helm", query.Get("fieldManager"))
	assert.Equal(t, metav1.FieldValidationStrict, query.Get("fieldValidation"))
	assert.Equal(t, "false", query.Get("force"), "conflicts are only forced when the upgrade forces them")

	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	want, err := json.Marshal(info.Object)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(body), "the manifest is sent as it is, not as a patch against the live object")
}

// helm upgrade --force-conflicts overwrites what other managers own, and so
// does its preview.
func TestApplyDryRun_ForcesConflictsWhenTheUpgradeDoes(t *testing.T) {
	server := &apiServer{answer: func(*http.Request) (int, interface{}) {
		return http.StatusOK, fromYAML(t, demoManifest)
	}}

	_, refused, err := (&applyDryRun{fieldManager: "helm", forceConflicts: true}).run(demoInfo(t, server))
	require.NoError(t, err)
	assert.Empty(t, refused)

	require.Len(t, server.requests, 1)
	assert.Equal(t, "true", server.requests[0].URL.Query().Get("force"))
}

// An upgrade that would stop at a conflict still has something to show: the
// fields it would stop at, and what forcing them changes.
func TestApplyDryRun_ReportsConflictsAndShowsThemForced(t *testing.T) {
	forced := fromYAML(t, demoManifest)
	server := &apiServer{answer: func(req *http.Request) (int, interface{}) {
		if req.URL.Query().Get("force") == "true" {
			return http.StatusOK, forced
		}
		return http.StatusConflict, conflict(".spec.files", ".spec.mode")
	}}

	got, refused, err := (&applyDryRun{fieldManager: "helm"}).run(demoInfo(t, server))
	require.NoError(t, err)
	assert.Equal(t, forced, got)
	assert.Equal(t, fieldConflicts{
		{resource: "default, demo-item, Demo (example.com)", field: ".spec.files", owner: `conflict with "kubectl-patch" using example.com/v1`},
		{resource: "default, demo-item, Demo (example.com)", field: ".spec.mode", owner: `conflict with "kubectl-patch" using example.com/v1`},
	}, refused)

	require.Len(t, server.requests, 2)
	assert.Equal(t, "false", server.requests[0].URL.Query().Get("force"), "the upgrade's own request comes first")
	assert.Equal(t, "true", server.requests[1].URL.Query().Get("force"))
}

// Any other refusal is the upgrade's refusal too, and is not retried.
func TestApplyDryRun_LeavesOtherErrorsAlone(t *testing.T) {
	denied := apierrors.NewForbidden(schema.GroupResource{Group: "example.com", Resource: "demos"}, "demo-item", assert.AnError)
	server := &apiServer{answer: func(*http.Request) (int, interface{}) {
		return http.StatusForbidden, denied.Status()
	}}

	_, refused, err := (&applyDryRun{fieldManager: "helm"}).run(demoInfo(t, server))
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err), "the fallback of the auto mode has to recognize the refusal")
	assert.Empty(t, refused)
	assert.Len(t, server.requests, 1)
}

// A read-only account gets its diff from the local merge in the auto mode,
// whichever request it was that the API server would not take.
func TestApplyPatch_FallsBackToTheLocalMergeWhenTheApplyIsDenied(t *testing.T) {
	live := `
apiVersion: example.com/v1
kind: Demo
metadata:
  name: demo-item
  namespace: default
  labels:
    rev: "1"
spec:
  files:
  - path: /etc/custom.conf
`
	patch := crPatchFor(t, live, live, demoManifest, true)
	liveJSON, err := json.Marshal(fromYAML(t, live))
	require.NoError(t, err)

	denied := apierrors.NewForbidden(schema.GroupResource{Group: "example.com", Resource: "demos"}, "demo-item", assert.AnError)
	server := &apiServer{answer: func(*http.Request) (int, interface{}) {
		return http.StatusForbidden, denied.Status()
	}}
	info := demoInfo(t, server)
	dryRun := func() (runtime.Object, error) {
		applied, _, err := (&applyDryRun{fieldManager: "helm"}).run(info)
		return applied, err
	}

	var warnings bytes.Buffer
	fallback := &clientSideFallback{mode: ThreeWayMergeAuto, warn: &warnings}

	merged, err := applyPatch(info, patch, liveJSON, fallback.currentMode(), dryRun, fallback.patchDenied)
	require.NoError(t, err)
	_, found := nested(t, decodeJSON(t, merged), "metadata", "labels")
	assert.False(t, found, "the local merge must have applied the chart's change")
	assert.Equal(t, ThreeWayMergeClient, fallback.currentMode())
	assert.Contains(t, warnings.String(), "Falling back")

	_, err = applyPatch(info, patch, liveJSON, ThreeWayMergeServer, dryRun, fallback.patchDenied)
	require.Error(t, err, "the server mode makes a missing permission a hard error")
}

// A 409 is also what the API server answers a write that lost a race, and
// that names no fields.
func TestConflictsOf_OnlyReadsFieldManagerConflicts(t *testing.T) {
	info := demoInfo(t, &apiServer{})
	demos := schema.GroupResource{Group: "example.com", Resource: "demos"}

	assert.Empty(t, conflictsOf(info, nil))
	assert.Empty(t, conflictsOf(info, assert.AnError))
	assert.Empty(t, conflictsOf(info, apierrors.NewConflict(demos, "demo-item", assert.AnError)))
	assert.Empty(t, conflictsOf(info, apierrors.NewForbidden(demos, "demo-item", assert.AnError)))

	assert.Len(t, conflictsOf(info, &apierrors.StatusError{ErrStatus: *conflict(".spec.files")}), 1)
}

// A cluster-scoped object and one of the core group are named the way their
// diff headers name them.
func TestResourceName(t *testing.T) {
	info := &resource.Info{
		Name:    "demo",
		Mapping: &meta.RESTMapping{GroupVersionKind: schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}},
	}
	assert.Equal(t, ", demo, Namespace (v1)", resourceName(info))

	info = &resource.Info{
		Namespace: "default",
		Name:      "web",
		Mapping:   &meta.RESTMapping{GroupVersionKind: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}},
	}
	assert.Equal(t, "default, web, Deployment (apps)", resourceName(info))
}

func TestFieldConflictsWarning(t *testing.T) {
	one := fieldConflicts{
		{resource: "default, demo-item, Demo (example.com)", field: ".spec.files", owner: `conflict with "kubectl-patch" using example.com/v1`},
	}
	assert.Equal(t, `Warning: helm upgrade would fail on 1 conflict: the release sets a field that another field manager has set to a different value.

default, demo-item, Demo (example.com)
  .spec.files: conflict with "kubectl-patch" using example.com/v1

The diff shows what the upgrade does when it is run with --force-conflicts, which overwrites it.`, one.warning())

	several := append(one,
		fieldConflict{resource: "default, demo-item, Demo (example.com)", field: ".spec.mode", owner: `conflict with "other-controller"`},
		fieldConflict{resource: "default, web, Deployment (apps)", field: ".spec.replicas", owner: `conflict with "kube-controller-manager" using apps/v1`},
	)
	assert.Equal(t, `Warning: helm upgrade would fail on 3 conflicts: the release sets fields that another field manager has set to a different value.

default, demo-item, Demo (example.com)
  .spec.files: conflict with "kubectl-patch" using example.com/v1
  .spec.mode: conflict with "other-controller"

default, web, Deployment (apps)
  .spec.replicas: conflict with "kube-controller-manager" using apps/v1

The diff shows what the upgrade does when it is run with --force-conflicts, which overwrites them.`, several.warning())
}
