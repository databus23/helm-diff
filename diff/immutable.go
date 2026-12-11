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
// between two manifests of the same object.
func immutableFieldChanges(oldContent, newContent *manifest.MappingResult) []string {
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
	if apiVersion, _ := oldObj["apiVersion"].(string); !strings.HasPrefix(apiVersion, rule.group+"/") {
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
