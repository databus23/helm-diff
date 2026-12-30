package diff

import (
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/databus23/helm-diff/v3/manifest"
)

type immutableRule struct {
	group  string
	fields []string
}

// immutableFields lists, by kind, well-known fields that the Kubernetes API
// server refuses to change on an existing object: an upgrade that changes one
// of them fails with "field is immutable" until the object is recreated. The
// lists follow the update validation of the apps and batch API groups.
// Only built-in kinds with unconditional rules are listed. Conditional ones
// (Service clusterIP, PersistentVolumeClaim spec, ConfigMaps and Secrets
// marked immutable) and custom resources are not covered.
var immutableFields = map[string]immutableRule{
	"Deployment":  {"apps", []string{"spec.selector"}},
	"ReplicaSet":  {"apps", []string{"spec.selector"}},
	"DaemonSet":   {"apps", []string{"spec.selector"}},
	"StatefulSet": {"apps", []string{"spec.selector", "spec.serviceName", "spec.volumeClaimTemplates", "spec.podManagementPolicy"}},
	"Job": {"batch", []string{"spec.selector", "spec.template", "spec.completionMode", "spec.podFailurePolicy",
		"spec.backoffLimitPerIndex", "spec.managedBy", "spec.successPolicy"}},
}

// immutableFieldChanges returns the immutable fields whose value differs
// between the old and the new manifest of an object. It returns nothing for
// an object the rules do not cover, for a hook (every upgrade deletes and
// recreates its hooks, so their immutable fields may change) and when the two
// manifests do not describe the same object, which helm diff release can
// pair under one template key.
func immutableFieldChanges(oldContent, newContent *manifest.MappingResult) []string {
	if oldContent == nil || newContent == nil || oldContent.Kind != newContent.Kind {
		return nil
	}
	rule, ok := immutableFields[oldContent.Kind]
	if !ok || oldContent.Content == newContent.Content {
		return nil
	}
	_, oldObj, err := manifestToJSON(oldContent)
	if err != nil || oldObj == nil {
		return nil
	}
	_, newObj, err := manifestToJSON(newContent)
	if err != nil || newObj == nil {
		return nil
	}
	for _, obj := range []map[string]interface{}{oldObj, newObj} {
		if apiVersion, _ := obj["apiVersion"].(string); !strings.HasPrefix(apiVersion, rule.group+"/") {
			return nil
		}
	}
	if isHook(oldObj) || isHook(newObj) || !sameObject(oldContent, newContent, oldObj, newObj) {
		return nil
	}

	var changed []string
	for _, field := range rule.fields {
		if !reflect.DeepEqual(valueAt(oldObj, field), valueAt(newObj, field)) {
			changed = append(changed, field)
		}
	}
	return changed
}

// isHook reports whether the object carries the annotation that makes Helm
// run it as a hook.
func isHook(obj map[string]interface{}) bool {
	annotations, _ := valueAt(obj, "metadata.annotations").(map[string]interface{})
	_, ok := annotations[manifest.HookAnnotation]
	return ok
}

// sameObject reports whether two manifests of the same kind describe the same
// object, by namespace and name. The namespace may be written out in only one
// of them: equal mapping names, which hold the namespace with the release
// namespace filled in, mean the same namespace too.
func sameObject(oldContent, newContent *manifest.MappingResult, oldObj, newObj map[string]interface{}) bool {
	if !reflect.DeepEqual(valueAt(oldObj, "metadata.name"), valueAt(newObj, "metadata.name")) {
		return false
	}
	return oldContent.Name == newContent.Name ||
		reflect.DeepEqual(valueAt(oldObj, "metadata.namespace"), valueAt(newObj, "metadata.namespace"))
}

// valueAt returns the value found at the given dotted path, or nil when the
// path does not exist.
func valueAt(obj map[string]interface{}, path string) interface{} {
	var value interface{} = obj
	for _, key := range strings.Split(path, ".") {
		m, ok := value.(map[string]interface{})
		if !ok {
			return nil
		}
		value = m[key]
	}
	return value
}

func (r *Report) addImmutableWarning(key string, oldContent, newContent *manifest.MappingResult) {
	if fields := immutableFieldChanges(oldContent, newContent); len(fields) > 0 {
		r.immutableWarnings = append(r.immutableWarnings, fmt.Sprintf(
			"Warning: %s changes immutable field(s) %s: Kubernetes rejects this change on an existing resource, it has to be deleted and recreated\n",
			key, strings.Join(fields, ", ")))
	}
}

func (r *Report) printImmutableWarnings(to io.Writer) {
	for _, warning := range r.immutableWarnings {
		_, _ = fmt.Fprint(to, warning)
	}
}
