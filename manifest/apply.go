package manifest

import (
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
)

// applyDryRun is the server-side apply a release is previewed with.
type applyDryRun struct {
	fieldManager   string
	forceConflicts bool
}

// run asks the API server for the object a server-side apply of target would
// store. Where the upgrade would be refused over fields another manager owns,
// it returns those fields along with the object that forcing them gives.
func (a *applyDryRun) run(target *resource.Info) (runtime.Object, fieldConflicts, error) {
	applied, err := a.apply(target, a.forceConflicts)
	refused := conflictsOf(target, err)
	if len(refused) == 0 {
		return applied, nil, err
	}

	applied, err = a.apply(target, true)
	return applied, refused, err
}

// apply sends the manifest of target to the API server as a server-side apply
// dry-run. It is the request Helm makes in patchResourceServerSide, down to
// the strict field validation, short of persisting the result.
func (a *applyDryRun) apply(target *resource.Info, force bool) (runtime.Object, error) {
	data, err := runtime.Encode(unstructured.UnstructuredJSONScheme, target.Object)
	if err != nil {
		return nil, fmt.Errorf("serializing target configuration: %w", err)
	}

	return resource.NewHelper(target.Client, target.Mapping).
		DryRun(true).
		WithFieldManager(a.fieldManager).
		WithFieldValidation(metav1.FieldValidationStrict).
		Patch(target.Namespace, target.Name, types.ApplyPatchType, data, &metav1.PatchOptions{Force: &force})
}

// fieldConflict is a field of a release object that a server-side apply does
// not set unless forced to, because another field manager gave it a different
// value.
type fieldConflict struct {
	// resource names the object the way the diff does.
	resource string
	// field is the path of the field in the object, such as ".spec.replicas".
	field string
	// owner is the API server's description of who holds the field, such as
	// `conflict with "kubectl-patch" using apps/v1`.
	owner string
}

type fieldConflicts []fieldConflict

// conflictsOf returns the fields of info that the API server refused to apply
// because another manager owns them, or nil when err is anything else. A 409
// can have other reasons, so the status is only read as a list of fields when
// that is what its causes are.
func conflictsOf(info *resource.Info, err error) fieldConflicts {
	var status apierrors.APIStatus
	if !apierrors.IsConflict(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return nil
	}

	var conflicts fieldConflicts
	for _, cause := range status.Status().Details.Causes {
		if cause.Type != metav1.CauseTypeFieldManagerConflict {
			return nil
		}
		conflicts = append(conflicts, fieldConflict{
			resource: resourceName(info),
			field:    cause.Field,
			owner:    cause.Message,
		})
	}
	return conflicts
}

// warning says that the upgrade would fail and on which fields, object by
// object, and how that squares with a diff that shows them changing.
func (c fieldConflicts) warning() string {
	count, fields, them := "1 conflict", "a field", "it"
	if len(c) != 1 {
		count, fields, them = fmt.Sprintf("%d conflicts", len(c)), "fields", "them"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Warning: helm upgrade would fail on %s: the release sets %s that another field manager has set to a different value.\n", count, fields)

	resource := ""
	for _, conflict := range c {
		if conflict.resource != resource {
			resource = conflict.resource
			fmt.Fprintf(&b, "\n%s\n", resource)
		}
		fmt.Fprintf(&b, "  %s: %s\n", conflict.field, conflict.owner)
	}

	fmt.Fprintf(&b, "\nThe diff shows what the upgrade does when it is run with --force-conflicts, which overwrites %s.", them)
	return b.String()
}

// resourceName names info like the header of its diff: namespace, name, kind
// and API group.
func resourceName(info *resource.Info) string {
	gvk := info.Mapping.GroupVersionKind
	group := gvk.Group
	if group == "" {
		group = gvk.Version
	}
	return fmt.Sprintf("%s, %s, %s (%s)", info.Namespace, info.Name, gvk.Kind, group)
}
