package manifest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"

	jsonpatch "github.com/evanphx/json-patch/v5"
	jsoniter "github.com/json-iterator/go"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/cli-runtime/pkg/resource"
	"sigs.k8s.io/yaml"
)

const (
	Helm2TestSuccessHook = "test-success"
	Helm3TestHook        = "test"
)

// ThreeWayMergeMode selects how the three-way merge patch is turned into the
// object that the diff is computed against.
type ThreeWayMergeMode string

const (
	// ThreeWayMergeAuto sends the patch to the API server as a dry-run and
	// falls back to merging locally when the server refuses the request because
	// the user has no permission to patch the resource.
	ThreeWayMergeAuto ThreeWayMergeMode = "auto"
	// ThreeWayMergeServer always sends the patch to the API server as a dry-run
	// and fails when that is not permitted.
	ThreeWayMergeServer ThreeWayMergeMode = "server"
	// ThreeWayMergeClient always merges locally and never sends a patch to the
	// API server, so that only read permissions are required.
	ThreeWayMergeClient ThreeWayMergeMode = "client"
)

// ValidThreeWayMergeModes lists every accepted ThreeWayMergeMode value.
var ValidThreeWayMergeModes = []string{
	string(ThreeWayMergeAuto),
	string(ThreeWayMergeServer),
	string(ThreeWayMergeClient),
}

type generateOptions struct {
	mergeMode        ThreeWayMergeMode
	release          string
	releaseNamespace string
	serverSideApply  bool
	applyDryRun      *applyDryRun
}

// GenerateOption customizes the behavior of Generate.
type GenerateOption func(*generateOptions)

// WithThreeWayMergeMode selects how the three-way merge patch is applied.
// It defaults to ThreeWayMergeAuto.
func WithThreeWayMergeMode(mode ThreeWayMergeMode) GenerateOption {
	return func(o *generateOptions) {
		o.mergeMode = mode
	}
}

// WithRelease names the release the manifests belong to. The three-way merge
// then adds the release's ownership metadata to the new manifest, the way helm
// upgrade does, so that the computed patch matches the one the upgrade sends.
func WithRelease(name, namespace string) GenerateOption {
	return func(o *generateOptions) {
		o.release = name
		o.releaseNamespace = namespace
	}
}

// WithServerSideApply tells the three-way merge whether the upgrade applies
// the release with server-side apply rather than with a client-side patch. The
// two leave a custom resource the chart did not change in different states: a
// client-side upgrade sends it no patch at all, while a server-side apply sets
// every atomic list Helm owns to the manifest's value. The option only shapes
// the patch that is dry-run against the API server; the local merge is the
// same either way. It defaults to false, the client-side patch.
func WithServerSideApply(enabled bool) GenerateOption {
	return func(o *generateOptions) {
		o.serverSideApply = enabled
	}
}

// WithApplyDryRun previews every object the release already has in the cluster
// with a server-side apply dry-run: the new manifest is sent whole, under
// fieldManager, which is the request helm upgrade makes for a release it
// applies server-side. The API server then answers from what it alone knows,
// who owns each field and which lists the schema keys by a field, where a
// patch computed here can only approximate both.
//
// A field the manifest sets to another value than the one a different manager
// gave it is a conflict. helm upgrade fails on one unless it is run with
// --force-conflicts, which overwrites the field, and forceConflicts says
// whether it will be. Either way the diff shows the field being overwritten:
// what was changed outside of Helm is what a three-way merge is asked to
// show. Without forceConflicts, Generate also lists the conflicts on stderr,
// since the upgrade would stop at them.
//
// The option is only faithful to an upgrade that applies the manifest and
// nothing else. The first server-side upgrade of a release that was applied
// client-side also hands Helm's fields over to the apply manager, which a
// dry-run cannot do first, so it is left to the caller not to ask for one
// there. ThreeWayMergeClient never contacts the API server and ignores the
// option.
func WithApplyDryRun(fieldManager string, forceConflicts bool) GenerateOption {
	return func(o *generateOptions) {
		o.applyDryRun = &applyDryRun{fieldManager: fieldManager, forceConflicts: forceConflicts}
	}
}

func Generate(actionConfig *action.Configuration, originalManifest, targetManifest []byte, opts ...GenerateOption) ([]byte, []byte, error) {
	options := generateOptions{mergeMode: ThreeWayMergeAuto}
	for _, opt := range opts {
		opt(&options)
	}

	var err error
	original, err := actionConfig.KubeClient.Build(bytes.NewBuffer(originalManifest), false)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to build kubernetes objects from original release manifest: %w", err)
	}
	target, err := actionConfig.KubeClient.Build(bytes.NewBuffer(targetManifest), false)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to build kubernetes objects from new release manifest: %w", err)
	}
	releaseManifest, installManifest := make([]byte, 0), make([]byte, 0)
	// to be deleted
	targetResources := make(map[string]bool)
	for _, r := range target {
		targetResources[objectKey(r)] = true
	}
	for _, r := range original {
		if !targetResources[objectKey(r)] {
			out, _ := yaml.Marshal(r.Object)
			releaseManifest = append(releaseManifest, yamlSeparator...)
			releaseManifest = append(releaseManifest, out...)
		}
	}

	existingResources := make(map[string]bool)
	for _, r := range original {
		existingResources[objectKey(r)] = true
	}

	var toBeCreated kube.ResourceList
	for _, r := range target {
		if !existingResources[objectKey(r)] {
			toBeCreated = append(toBeCreated, r)
		}
	}

	toBeUpdated, err := existingResourceConflict(toBeCreated)
	if err != nil {
		return nil, nil, fmt.Errorf("rendered manifests contain a resource that already exists. Unable to continue with update: %w", err)
	}

	_ = toBeUpdated.Visit(func(r *resource.Info, err error) error {
		if err != nil {
			return err
		}
		original.Append(r)
		return nil
	})

	fallback := &clientSideFallback{
		mode:     options.mergeMode,
		warn:     os.Stderr,
		canPatch: patchPermissionCheck(actionConfig),
	}

	var conflicts fieldConflicts

	err = target.Visit(func(info *resource.Info, err error) error {
		if err != nil {
			return err
		}
		kind := info.Mapping.GroupVersionKind.Kind

		// Fetch the current object for the three-way merge
		helper := resource.NewHelper(info.Client, info.Mapping)
		currentObj, err := helper.Get(info.Namespace, info.Name)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("could not get information about the resource: %w", err)
			}
			// to be created
			out, _ := yaml.Marshal(info.Object)
			installManifest = append(installManifest, yamlSeparator...)
			installManifest = append(installManifest, out...)
			return nil
		}
		// to be updated
		out, _ := jsoniter.ConfigCompatibleWithStandardLibrary.Marshal(currentObj)
		pruneObj, err := deleteStatusAndTidyMetadata(out)
		if err != nil {
			return fmt.Errorf("prune current obj %q with kind %s: %w", info.Name, kind, err)
		}
		pruneOut, err := yaml.Marshal(pruneObj)
		if err != nil {
			return fmt.Errorf("prune current out %q with kind %s: %w", info.Name, kind, err)
		}
		releaseManifest = append(releaseManifest, yamlSeparator...)
		releaseManifest = append(releaseManifest, pruneOut...)

		originalInfo := original.Get(info)
		if originalInfo == nil {
			return fmt.Errorf("could not find %q", info.Name)
		}

		target := info
		if options.release != "" {
			withMetadata := *info
			if withMetadata.Object, err = withReleaseMetadata(info.Object, options.release, options.releaseNamespace); err != nil {
				return fmt.Errorf("adding release metadata to %q with kind %s: %w", info.Name, kind, err)
			}
			target = &withMetadata
		}

		patch, err := createPatch(originalInfo.Object, currentObj, target, options.serverSideApply)
		if err != nil {
			return err
		}

		dryRun := func() (runtime.Object, error) {
			return dryRunPatch(helper, info, patch)
		}
		if options.applyDryRun != nil {
			dryRun = func() (runtime.Object, error) {
				applied, refused, err := options.applyDryRun.run(target)
				conflicts = append(conflicts, refused...)
				return applied, err
			}
		}

		// `out` still holds the live object, which is what the patch applies to.
		merged, err := applyPatch(info, patch, out, fallback.currentMode(), dryRun, fallback.patchDenied)
		if err != nil {
			return err
		}

		pruneObj, err = deleteStatusAndTidyMetadata(merged)
		if err != nil {
			return fmt.Errorf("prune current obj %q with kind %s: %w", info.Name, kind, err)
		}
		pruneOut, err = yaml.Marshal(pruneObj)
		if err != nil {
			return fmt.Errorf("prune current out %q with kind %s: %w", info.Name, kind, err)
		}
		installManifest = append(installManifest, yamlSeparator...)
		installManifest = append(installManifest, pruneOut...)
		return nil
	})

	if err == nil && len(conflicts) > 0 {
		fmt.Fprintln(os.Stderr, conflicts.warning())
	}

	return releaseManifest, installManifest, err
}

// clientSideFallback decides, for the whole run, whether a patch still goes to
// the API server.
//
// A refused dry-run says something about the credentials rather than about the
// resource, so once the server has turned one patch down the remaining
// resources are merged locally as well. Retrying each of them would only collect
// one denied request - and one audit log entry - per object in the release.
type clientSideFallback struct {
	mode ThreeWayMergeMode
	warn io.Writer
	// canPatch reports whether the credentials may patch a resource at all. It
	// is nil when the question cannot be put, and a refusal is then taken at
	// face value.
	canPatch func(*resource.Info) (bool, error)
}

// currentMode is how the next resource should be merged.
func (f *clientSideFallback) currentMode() ThreeWayMergeMode {
	return f.mode
}

// patchDenied records that the API server refused to dry-run a patch. It reports
// whether the run may carry on with the local merge; false means the refusal was
// not about permissions, so the caller has to surface it instead.
func (f *clientSideFallback) patchDenied(info *resource.Info, cause error) bool {
	if f.mode == ThreeWayMergeClient {
		return true
	}

	// A 403 need not come from RBAC. An admission webhook or a quota controller
	// can turn down a request the credentials are entitled to make, and that
	// refusal is precisely what the upgrade would run into as well - working
	// around it locally would hide the outcome the diff exists to predict. Ask
	// whether patching is permitted at all before reading a refusal as a
	// permission problem.
	//
	// Only a 403 is ambiguous that way. A 405 says the API server takes no patch
	// for this resource whoever is asking, so being entitled to send one changes
	// nothing and the local merge is the only way left.
	if apierrors.IsForbidden(cause) && f.canPatch != nil {
		if allowed, err := f.canPatch(info); err == nil && allowed {
			return false
		}
	}

	f.mode = ThreeWayMergeClient
	if _, err := fmt.Fprintf(f.warn, "Not allowed to dry-run the patch against the cluster (%v).\n"+
		"Falling back to computing the three-way merge locally for the rest of this run. The diff\n"+
		"may deviate from the actual upgrade result because server-side defaulting and mutating\n"+
		"webhooks are not applied.\n", cause); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "failed writing fallback warning: %v\n", err)
	}

	return true
}

// patchPermissionCheck asks the API server whether the credentials may patch a
// resource. It returns nil when the question cannot be put - helm hands over a
// *kube.Client in practice, but the interface does not promise one - and a
// refusal is then assumed to be about permissions, which is how the fallback
// behaved before the check existed.
func patchPermissionCheck(actionConfig *action.Configuration) func(*resource.Info) (bool, error) {
	client, ok := actionConfig.KubeClient.(*kube.Client)
	if !ok || client.Factory == nil {
		return nil
	}

	clientset, err := client.Factory.KubernetesClientSet()
	if err != nil {
		return nil
	}

	return func(info *resource.Info) (bool, error) {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Namespace: info.Namespace,
					Name:      info.Name,
					Verb:      "patch",
					Group:     info.Mapping.Resource.Group,
					Resource:  info.Mapping.Resource.Resource,
				},
			},
		}

		result, err := clientset.AuthorizationV1().SelfSubjectAccessReviews().
			Create(context.Background(), review, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}

		return result.Status.Allowed, nil
	}
}

// resourcePatch is the patch computed for a single resource, together with
// everything that is needed to apply it locally instead of on the API server.
type resourcePatch struct {
	data      []byte
	patchType types.PatchType
	// patchMeta describes how the individual fields of the object have to be
	// merged. It is only set for strategic merge patches.
	patchMeta strategicpatch.LookupPatchMeta
	// versionedObject is the target object in its versioned type. It is nil for
	// unstructured resources, which have no Go type to normalize against.
	versionedObject runtime.Object
	// originalData and modifiedData are the manifests of the old and the new
	// release, the two inputs that tell which fields a chart actually asks for.
	originalData []byte
	modifiedData []byte
}

// apply merges the patch into the live object without contacting the API
// server. Unlike the server-side dry-run this needs no permission to patch, but
// it also skips defaulting, validation and mutating webhooks, so the result is
// post-processed to stay as close to the server's answer as possible.
func (p *resourcePatch) apply(liveData []byte) ([]byte, error) {
	var merged []byte
	var err error

	switch p.patchType {
	case types.MergePatchType:
		merged, err = jsonpatch.MergePatch(liveData, p.data)
	case types.StrategicMergePatchType:
		merged, err = strategicpatch.StrategicMergePatchUsingLookupPatchMeta(liveData, p.data, p.patchMeta)
	default:
		return nil, fmt.Errorf("unsupported patch type %q", p.patchType)
	}
	if err != nil {
		return nil, err
	}

	if merged, err = p.normalize(merged); err != nil {
		return nil, err
	}

	return p.restoreServerPopulatedFields(merged, liveData)
}

// normalize round-trips the merged object through its Go type, the way the API
// server does before it answers a patch request. That drops the empty values
// the manifests spell out explicitly but the type omits, such as
// `initialDelaySeconds: 0`, `hostNetwork: false` or `sysctls: []`, which would
// otherwise show up as additions that the upgrade does not actually make.
// Fields the compiled-in type does not know are dropped here as well - see the
// "Three-way merge" section of the README for when that can be observed.
func (p *resourcePatch) normalize(merged []byte) ([]byte, error) {
	if p.versionedObject == nil {
		return merged, nil
	}

	objType := reflect.TypeOf(p.versionedObject)
	if objType.Kind() != reflect.Pointer {
		return merged, nil
	}
	typed, ok := reflect.New(objType.Elem()).Interface().(runtime.Object)
	if !ok {
		return merged, nil
	}
	if err := json.Unmarshal(merged, typed); err != nil {
		return nil, fmt.Errorf("decoding the merged object: %w", err)
	}
	out, err := json.Marshal(typed)
	if err != nil {
		return nil, fmt.Errorf("encoding the merged object: %w", err)
	}
	return out, nil
}

// restoreServerPopulatedFields copies back the fields that only the API server
// knows how to fill in.
//
// The merged object loses defaulted values in two ways. A three-way merge patch
// replaces `retainKeys` structs and atomic lists as a whole, which drops what
// the API server had defaulted into them - the rolling update strategy of a
// Deployment, the `protocol: TCP` of a NetworkPolicy port, the `volumeMode` of a
// volume claim template. A JSON merge patch, which is what custom resources get,
// replaces every list as a whole, so the defaults a CRD schema put into the
// list elements go the same way. And a manifest that renders a field as an
// explicit `null`, the way a chart writes `replicas:` for a value it leaves
// unset, turns into a `null` in the patch: the key is in both manifests, so it
// counts as a change rather than a deletion and deletes the live value. Either
// way the API server defaults the field straight back, but client-go does not
// ship the defaulting functions, so the local merge has to recover the value
// differently.
//
// A field is copied back from the live object when the old and the new release
// manifest agree about it - neither mentions it, or both give it the same value,
// `null` included. Nothing then asked for the live value to go, so its
// disappearance is an artifact of the patch rather than a change to report. Once
// the two manifests disagree the deletion is honored, because that is a change
// the chart really makes.
//
// Only fields missing from the merged object are restored, never values that it
// already carries, so drift between the cluster and the chart is still
// reported.
//
// Built-in kinds are stored as protobuf, which cannot tell `null`, `[]` and `{}`
// apart, so for a strategic merge patch two empty values are read as the same
// value. A custom resource is stored as JSON and keeps the three apart: a chart
// changing one into another is a change the upgrade makes, so for a JSON merge
// patch the equivalence is off.
//
// How the upgrade applies the release makes no difference here. A server-side
// apply does replace an atomic list Helm owns, but it is followed by the same
// defaulting, and seen from here a field the CRD is about to default straight
// back looks exactly like one that is really going away: both are fields
// neither manifest mentions. The first is the everyday case, so the fields are
// copied back for a server-side release too. Dropping them instead reports the
// removal of every CRD default inside a list, on every diff.
func (p *resourcePatch) restoreServerPopulatedFields(merged, liveData []byte) ([]byte, error) {
	coalesceEmpty := p.patchType == types.StrategicMergePatchType
	return restoreLiveFields(merged, liveData, p.originalData, p.modifiedData, coalesceEmpty)
}

// restoreLiveFields decodes the four objects, applies restoreMissing and
// encodes the result: merged gets back every field of live that it lacks and
// that neither the original nor the modified manifest mentions.
func restoreLiveFields(merged, liveData, originalData, modifiedData []byte, coalesceEmpty bool) ([]byte, error) {
	var mergedObj, liveObj, originalObj, modifiedObj interface{}

	for _, in := range []struct {
		data []byte
		out  *interface{}
	}{
		{merged, &mergedObj},
		{liveData, &liveObj},
		{originalData, &originalObj},
		{modifiedData, &modifiedObj},
	} {
		if len(in.data) == 0 {
			continue
		}
		if err := json.Unmarshal(in.data, in.out); err != nil {
			return nil, fmt.Errorf("decoding the object to restore defaulted fields: %w", err)
		}
	}

	restored := restoreMissing(mergedObj, liveObj, originalObj, modifiedObj, coalesceEmpty)

	out, err := json.Marshal(restored)
	if err != nil {
		return nil, fmt.Errorf("encoding the object with the restored defaulted fields: %w", err)
	}
	return out, nil
}

// isEmpty reports whether v carries nothing - a null, an empty list or an empty
// map. The three are interchangeable in a stored Kubernetes object, so telling
// them apart in a diff only ever produces noise.
func isEmpty(v interface{}) bool {
	switch v := v.(type) {
	case nil:
		return true
	case []interface{}:
		return len(v) == 0
	case map[string]interface{}:
		return len(v) == 0
	}
	return false
}

// restoreMissing walks merged and live in parallel and copies over the parts of
// live that merged lost without either release manifest asking for it. It
// returns the updated merged value and never overwrites a value merged already
// has, so a field the chart does specify keeps whatever the patch made of it.
// coalesceEmpty reads `null`, `[]` and `{}` as the same value, which only holds
// for objects the API server stores as protobuf.
func restoreMissing(merged, live, original, modified interface{}, coalesceEmpty bool) interface{} {
	switch live := live.(type) {
	case map[string]interface{}:
		mergedMap, ok := merged.(map[string]interface{})
		if !ok {
			return merged
		}
		originalMap, _ := original.(map[string]interface{})
		modifiedMap, _ := modified.(map[string]interface{})

		for key, liveValue := range live {
			mergedValue, inMerged := mergedMap[key]
			if coalesceEmpty && inMerged && isEmpty(mergedValue) && isEmpty(liveValue) {
				// Two empty values that differ only in how they are written are
				// not a change: the API server stores objects as protobuf,
				// which cannot tell an empty list from an absent one, so a
				// chart's `rules: []` comes back from the cluster as
				// `rules: null`. Keep whichever the cluster reports.
				mergedMap[key] = liveValue
				continue
			}
			if !inMerged {
				// Only where neither manifest carries a value for the key: an
				// absent key and a `null` both read as nil here, which is what
				// lets an unset `replicas:` count as "the chart says nothing".
				// Agreeing on an actual value is not enough - two manifests that
				// both say `hostNetwork: false` are asking for false, and
				// copying a drifted `true` back would hide the correction the
				// upgrade makes.
				if originalMap[key] == nil && modifiedMap[key] == nil {
					mergedMap[key] = liveValue
				}
				continue
			}
			mergedMap[key] = restoreMissing(mergedValue, liveValue, originalMap[key], modifiedMap[key], coalesceEmpty)
		}
		return mergedMap

	case []interface{}:
		mergedList, ok := merged.([]interface{})
		if !ok || len(mergedList) != len(live) {
			return merged
		}
		// Elements are paired by position, which is only sound as long as the
		// chart itself left the list alone. Once the old and the new manifest
		// disagree about it, the positions may mean different things and the
		// list is left as the patch produced it.
		originalList, _ := original.([]interface{})
		modifiedList, _ := modified.([]interface{})
		if len(originalList) != len(mergedList) || !reflect.DeepEqual(originalList, modifiedList) {
			return mergedList
		}

		for i := range mergedList {
			mergedList[i] = restoreMissing(mergedList[i], live[i], originalList[i], modifiedList[i], coalesceEmpty)
		}
		return mergedList

	default:
		return merged
	}
}

// applyPatch computes the object the upgrade leaves behind, either by asking
// the API server with dryRun or by merging patch locally, depending on mode.
// patchDenied is called when mode is ThreeWayMergeAuto and the API server
// refused the dry-run, and decides whether the local merge may stand in.
func applyPatch(info *resource.Info, patch *resourcePatch, liveData []byte, mode ThreeWayMergeMode, dryRun func() (runtime.Object, error), patchDenied func(*resource.Info, error) bool) ([]byte, error) {
	kind := info.Mapping.GroupVersionKind.Kind

	if mode != ThreeWayMergeClient {
		targetObj, err := dryRun()
		switch {
		case err == nil:
			out, err := jsoniter.ConfigCompatibleWithStandardLibrary.Marshal(targetObj)
			if err != nil {
				return nil, fmt.Errorf("serializing patched %q with kind %s: %w", info.Name, kind, err)
			}
			return out, nil
		case mode == ThreeWayMergeAuto && isPatchNotAllowed(err):
			if !patchDenied(info, err) {
				return nil, fmt.Errorf("cannot patch %q with kind %s: %w", info.Name, kind, err)
			}
		default:
			return nil, fmt.Errorf("cannot patch %q with kind %s: %w", info.Name, kind, err)
		}
	}

	out, err := patch.apply(liveData)
	if err != nil {
		return nil, fmt.Errorf("cannot merge %q with kind %s: %w", info.Name, kind, err)
	}
	return out, nil
}

// dryRunPatch sends the three-way merge patch to the API server as a dry-run.
func dryRunPatch(helper *resource.Helper, info *resource.Info, patch *resourcePatch) (runtime.Object, error) {
	return helper.DryRun(true).Patch(info.Namespace, info.Name, patch.patchType, patch.data, nil)
}

// isPatchNotAllowed reports whether the API server rejected the patch because
// the caller is not allowed to perform it, rather than because the patch itself
// is bad.
func isPatchNotAllowed(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsMethodNotSupported(err)
}

func createPatch(originalObj, currentObj runtime.Object, target *resource.Info, serverSideApply bool) (*resourcePatch, error) {
	oldData, err := json.Marshal(originalObj)
	if err != nil {
		return nil, fmt.Errorf("serializing original configuration: %w", err)
	}
	newData, err := json.Marshal(target.Object)
	if err != nil {
		return nil, fmt.Errorf("serializing target configuration: %w", err)
	}

	// Even if currentObj is nil (because it was not found), it will marshal just fine
	currentData, err := json.Marshal(currentObj)
	if err != nil {
		return nil, fmt.Errorf("serializing live configuration: %w", err)
	}

	// Get a versioned object
	versionedObject := kube.AsVersioned(target)

	// Unstructured objects, such as CRDs, may not return a "not registered"
	// error from ConvertToVersion. Anything that is unstructured should use
	// jsonpatch.CreateMergePatch, because a strategic merge patch is not
	// supported on objects like CRDs.
	_, isUnstructured := versionedObject.(runtime.Unstructured)

	// On newer Kubernetes versions CRDs are not unstructured but have this
	// dedicated type.
	_, isCRD := versionedObject.(*apiextv1.CustomResourceDefinition)

	patch := &resourcePatch{originalData: oldData, modifiedData: newData}
	if !isUnstructured {
		patch.versionedObject = versionedObject
	}

	if isUnstructured || isCRD {
		// For unstructured objects (CRDs, CRs), we need to perform a three-way merge
		// to detect manual changes made in the cluster.
		//
		// The approach is:
		// 1. Create a patch from old -> new (chart changes)
		// 2. Apply this patch to current (live state with manual changes)
		// 3. Create a patch from current -> merged result
		// 4. If chart changed (old != new), return step 3's patch
		// 5. If chart unchanged (old == new), build desired state by applying new onto current
		//    (preserving live-only fields), then diff current -> desired to detect drift

		// Clean metadata fields that shouldn't be compared (they're server-managed)
		// This prevents "resourceVersion: Invalid value: 0" errors when dry-running patches
		cleanedOldData, err := cleanMetadataForPatch(oldData)
		if err != nil {
			return nil, fmt.Errorf("cleaning old metadata: %w", err)
		}
		cleanedNewData, err := cleanMetadataForPatch(newData)
		if err != nil {
			return nil, fmt.Errorf("cleaning new metadata: %w", err)
		}
		cleanedCurrentData, err := cleanMetadataForPatch(currentData)
		if err != nil {
			return nil, fmt.Errorf("cleaning current metadata: %w", err)
		}

		// Step 1: Create patch from old -> new (what the chart wants to change)
		chartChanges, err := jsonpatch.CreateMergePatch(cleanedOldData, cleanedNewData)
		if err != nil {
			return nil, fmt.Errorf("creating chart changes patch: %w", err)
		}

		// Check if chart actually changed anything
		chartChanged := !isPatchEmpty(chartChanges)

		if chartChanged {
			// Step 2: Apply chart changes to current (merge chart changes with live state)
			mergedData, err := jsonpatch.MergePatch(cleanedCurrentData, chartChanges)
			if err != nil {
				return nil, fmt.Errorf("applying chart changes to current: %w", err)
			}

			// Step 3: Create patch from current -> merged (what to apply to current)
			// This patch, when applied to current, will produce the merged result
			patch.data, err = jsonpatch.CreateMergePatch(cleanedCurrentData, mergedData)
			if err != nil {
				return nil, fmt.Errorf("creating patch from current to merged: %w", err)
			}
			patch.patchType = types.MergePatchType
			return patch, nil
		}

		// Chart didn't change (old == new), but we need to detect if current diverges
		// from the chart state on chart-owned fields.
		// Build desired state by applying new onto current (preserves live-only additions),
		// then diff current -> desired to detect drift on chart-owned fields.
		// A merge patch reads a null as "delete this key", but a null the chart
		// renders here is in both manifests, so the upgrade sends nothing for it
		// and leaves the live value as it is. Drop the chart's nulls first, so
		// they do not read as drift.
		desiredPatch, err := dropNulls(cleanedNewData)
		if err != nil {
			return nil, fmt.Errorf("dropping nulls from new: %w", err)
		}
		desiredData, err := jsonpatch.MergePatch(cleanedCurrentData, desiredPatch)
		if err != nil {
			return nil, fmt.Errorf("building desired state: %w", err)
		}
		// A merge patch keeps the live-only fields of a map but replaces a list
		// whole, so the desired state has lost every field the live list
		// elements carry that the manifest does not render. A client-side
		// upgrade sends this object no patch, so those fields stay: copy them
		// back where neither manifest mentions them, the rule the local merge
		// applies to the patched object. Without this the dry-run patch carries
		// the manifest's list and reports their removal on every diff (#1117).
		// For a server-side upgrade the fields stay out of the desired state.
		// It does set an atomic list Helm owns to the manifest's value, so
		// there the removal the dry-run reports is real. A list the CRD keys
		// by one of its fields keeps such fields under server-side apply, and
		// the patch cannot tell the two kinds apart; the server-side apply
		// dry-run of WithApplyDryRun can, where it is used.
		if !serverSideApply {
			desiredData, err = restoreLiveFields(desiredData, cleanedCurrentData, cleanedOldData, cleanedNewData, false)
			if err != nil {
				return nil, fmt.Errorf("keeping live fields in the desired state: %w", err)
			}
		}
		patch.data, err = jsonpatch.CreateMergePatch(cleanedCurrentData, desiredData)
		if err != nil {
			return nil, fmt.Errorf("creating patch from current to desired: %w", err)
		}
		patch.patchType = types.MergePatchType
		return patch, nil
	}

	patchMeta, err := strategicpatch.NewPatchMetaFromStruct(versionedObject)
	if err != nil {
		return nil, fmt.Errorf("unable to create patch metadata from object: %w", err)
	}

	patch.data, err = strategicpatch.CreateThreeWayMergePatch(oldData, newData, currentData, patchMeta, true)
	if err != nil {
		return nil, err
	}
	patch.patchType = types.StrategicMergePatchType
	patch.patchMeta = patchMeta
	return patch, nil
}

// withReleaseMetadata returns a copy of obj carrying the ownership metadata that
// helm install, upgrade and rollback merge into every object before computing
// the patch. A three-way patch built without it nulls a map the chart renders
// empty, and with it everything that was added to the map outside the chart.
func withReleaseMetadata(obj runtime.Object, release, namespace string) (runtime.Object, error) {
	obj = obj.DeepCopyObject()
	accessor, err := meta.Accessor(obj)
	if err != nil {
		return nil, err
	}

	accessor.SetLabels(withEntries(accessor.GetLabels(), map[string]string{
		"app.kubernetes.io/managed-by": "Helm",
	}))
	accessor.SetAnnotations(withEntries(accessor.GetAnnotations(), map[string]string{
		"meta.helm.sh/release-name":      release,
		"meta.helm.sh/release-namespace": namespace,
	}))
	return obj, nil
}

// withEntries adds entries to m, allocating m if it is nil.
func withEntries(m, entries map[string]string) map[string]string {
	if m == nil {
		m = make(map[string]string, len(entries))
	}
	for k, v := range entries {
		m[k] = v
	}
	return m
}

// dropNulls removes every null-valued key from the JSON object in data, at any
// depth of nested objects. A list is left as it is, since a merge patch
// replaces a list whole.
func dropNulls(data []byte) ([]byte, error) {
	var obj interface{}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	return json.Marshal(dropNullValues(obj))
}

func dropNullValues(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, val := range t {
			if val == nil {
				delete(t, k)
				continue
			}
			t[k] = dropNullValues(val)
		}
	}
	return v
}

func isPatchEmpty(patch []byte) bool {
	return len(patch) == 0 || string(patch) == "{}" || string(patch) == "null"
}

func cleanMetadataForPatch(data []byte) ([]byte, error) {
	objMap, err := deleteStatusAndTidyMetadata(data)
	if err != nil {
		return nil, err
	}
	if objMap == nil {
		return []byte("null"), nil
	}
	return json.Marshal(objMap)
}

func objectKey(r *resource.Info) string {
	gvk := r.Object.GetObjectKind().GroupVersionKind()
	return fmt.Sprintf("%s/%s/%s/%s", gvk.GroupVersion().String(), gvk.Kind, r.Namespace, r.Name)
}

func existingResourceConflict(resources kube.ResourceList) (kube.ResourceList, error) {
	var requireUpdate kube.ResourceList

	err := resources.Visit(func(info *resource.Info, err error) error {
		if err != nil {
			return err
		}

		helper := resource.NewHelper(info.Client, info.Mapping)
		_, err = helper.Get(info.Namespace, info.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("could not get information about the resource: %w", err)
		}

		requireUpdate.Append(info)
		return nil
	})

	return requireUpdate, err
}
