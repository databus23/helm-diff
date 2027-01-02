package manifest_test

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"

	. "github.com/databus23/helm-diff/v3/manifest"
)

func foundObjects(result map[string]*MappingResult) []string {
	objs := make([]string, 0, len(result))
	for k := range result {
		objs = append(objs, k)
	}
	sort.Strings(objs)
	return objs
}

func TestPod(t *testing.T) {
	spec, err := os.ReadFile("testdata/pod.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"default, nginx, Pod (v1)"},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestParseStripsEmptyMetadataKeys(t *testing.T) {
	tests := []struct {
		name     string
		manifest string
		wantName string
		want     []string
	}{
		{
			name: "null labels line is removed",
			manifest: `# Source: chart/templates/cm.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels:
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"# Source: chart/templates/cm.yaml", "apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "data:", "  foo: bar"},
		},
		{
			name: "empty flow labels map is removed",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels: {}
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "data:", "  foo: bar"},
		},
		{
			name: "null annotations line is removed",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  annotations:
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "data:", "  foo: bar"},
		},
		{
			name: "labels with content are kept",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels:
    app: kept
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "  labels:", "    app: kept", "data:", "  foo: bar"},
		},
		{
			name: "nested spec template labels are kept",
			manifest: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: example
  labels:
spec:
  template:
    metadata:
      labels:
        app: kept
`,
			wantName: "default, example, Deployment (apps)",
			want:     []string{"apiVersion: apps/v1", "kind: Deployment", "metadata:", "  name: example", "spec:", "  template:", "    metadata:", "      labels:", "        app: kept"},
		},
		{
			name: "empty keys outside metadata are kept",
			manifest: `apiVersion: example.com/v1
kind: Example
metadata:
  name: example
  labels:
spec:
  labels:
    app: kept
  annotations:
`,
			wantName: "default, example, Example (example.com)",
			want:     []string{"apiVersion: example.com/v1", "kind: Example", "metadata:", "  name: example", "spec:", "  labels:", "    app: kept", "  annotations:"},
		},
		{
			name: "explicit null labels and empty annotations are removed",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels: null
  annotations: {}
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "data:", "  foo: bar"},
		},
		{
			name: "tilde annotations with trailing comment are removed",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  annotations: ~ # none
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "data:", "  foo: bar"},
		},
		{
			name: "empty flow labels map with inner spaces is removed",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels: { }
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "data:", "  foo: bar"},
		},
		{
			name: "quoted null labels are kept",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels: "null"
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", `  labels: "null"`, "data:", "  foo: bar"},
		},
		{
			name: "labels with content and inline comment are kept",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels: # app labels
    app: kept
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "  labels: # app labels", "    app: kept", "data:", "  foo: bar"},
		},
		{
			name: "non-empty annotations outside metadata are kept",
			manifest: `apiVersion: example.com/v1
kind: Example
metadata:
  name: example
  annotations:
spec:
  annotations:
    note: kept
`,
			wantName: "default, example, Example (example.com)",
			want:     []string{"apiVersion: example.com/v1", "kind: Example", "metadata:", "  name: example", "spec:", "  annotations:", "    note: kept"},
		},
		{
			name: "comment lines do not end the metadata block",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
# a comment at column 0
  name: example
  labels:
# another one
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "# a comment at column 0", "  name: example", "# another one", "data:", "  foo: bar"},
		},
		{
			name: "comment indentation is not taken as the child indentation",
			manifest: `apiVersion: v1
kind: ConfigMap
metadata:
      # a deeply indented comment
  name: example
  labels:
data:
  foo: bar
`,
			wantName: "default, example, ConfigMap (v1)",
			want:     []string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "      # a deeply indented comment", "  name: example", "data:", "  foo: bar"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := Parse([]byte(tt.manifest), "default", false)
			require.Len(t, result, 1)
			mapping, ok := result[tt.wantName]
			require.True(t, ok, "expected resource %q in %v", tt.wantName, foundObjects(result))
			require.Equal(t, tt.want, strings.Split(mapping.Content, "\n"))
		})
	}
}

func TestParseStripsNullMetadataKeysWhenNormalizing(t *testing.T) {
	// Normalizing re-marshals the manifest with yaml.v2, which renders a null
	// labels value as `labels: null`. That line must be dropped like the bare
	// `labels:` of the input, while `spec.labels` stays untouched.
	spec := []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: example
  labels:
spec:
  labels:
    app: kept
`)

	result := Parse(spec, "default", true)
	require.Len(t, result, 1)
	mapping, ok := result["default, example, ConfigMap (v1)"]
	require.True(t, ok, "expected resource in %v", foundObjects(result))
	require.Equal(t,
		[]string{"apiVersion: v1", "kind: ConfigMap", "metadata:", "  name: example", "spec:", "  labels:", "    app: kept"},
		strings.Split(strings.TrimSuffix(mapping.Content, "\n"), "\n"),
	)
}

func TestPodNamespace(t *testing.T) {
	spec, err := os.ReadFile("testdata/pod_namespace.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"batcave, nginx, Pod (v1)"},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestPodHook(t *testing.T) {
	spec, err := os.ReadFile("testdata/pod_hook.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"default, nginx, Pod (v1)"},
		foundObjects(Parse(spec, "default", false)),
	)

	require.Equal(t,
		[]string{"default, nginx, Pod (v1)"},
		foundObjects(Parse(spec, "default", false, "test-success")),
	)

	require.Equal(t,
		[]string{},
		foundObjects(Parse(spec, "default", false, "test")),
	)
}

func TestDeployV1(t *testing.T) {
	spec, err := os.ReadFile("testdata/deploy_v1.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"default, nginx, Deployment (apps)"},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestDeployV1Beta1(t *testing.T) {
	spec, err := os.ReadFile("testdata/deploy_v1beta1.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"default, nginx, Deployment (apps)"},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestList(t *testing.T) {
	spec, err := os.ReadFile("testdata/list.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{
			"default, prometheus-operator-example, PrometheusRule (monitoring.coreos.com)",
			"default, prometheus-operator-example2, PrometheusRule (monitoring.coreos.com)",
		},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestConfigMapList(t *testing.T) {
	spec, err := os.ReadFile("testdata/configmaplist_v1.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{
			"default, configmap-2-1, ConfigMap (v1)",
			"default, configmap-2-2, ConfigMap (v1)",
		},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestSecretList(t *testing.T) {
	spec, err := os.ReadFile("testdata/secretlist_v1.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{
			"default, my-secret-1, Secret (v1)",
			"default, my-secret-2, Secret (v1)",
		},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestCustomResourceKindEndingInList(t *testing.T) {
	spec, err := os.ReadFile("testdata/managedprefixlist.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"default, office, ManagedPrefixList (ec2.aws.upbound.io)"},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestListWithNullItems(t *testing.T) {
	spec := []byte(`---
# Source: prometheus-operator/templates/prometheus/additionalPrometheusRules.yaml
apiVersion: v1
kind: List
items:
`)

	require.Equal(t,
		[]string{},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestEmpty(t *testing.T) {
	spec, err := os.ReadFile("testdata/empty.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{},
		foundObjects(Parse(spec, "default", false)),
	)
}

// Helm copies the files of the crds directory as they are written, so a
// separator line can end in spaces, a comment or a carriage return.
func TestParseSeparatorLines(t *testing.T) {
	const (
		first  = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n"
		second = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: second\n"
	)

	for name, spec := range map[string]string{
		"plain":           first + "---\n" + second,
		"trailing spaces": first + "--- \t\n" + second,
		"comment":         first + "--- # second\n" + second,
		"CRLF":            strings.ReplaceAll(first+"---\n"+second, "\n", "\r\n"),
	} {
		for _, normalize := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, normalize=%t", name, normalize), func(t *testing.T) {
				result := Parse([]byte(spec), "default", normalize)
				require.Equal(t,
					[]string{"default, first, ConfigMap (v1)", "default, second, ConfigMap (v1)"},
					foundObjects(result),
				)
				require.NotContains(t, result["default, first, ConfigMap (v1)"].Content, "second")
			})
		}
	}
}

func TestParseKeepsDashesInsideDocument(t *testing.T) {
	spec := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: first\n" +
		"data:\n  doc: |\n    a: 1\n    ---\n    b: 2\n# x\n#---\n"

	result := Parse([]byte(spec), "default", false)
	require.Equal(t, []string{"default, first, ConfigMap (v1)"}, foundObjects(result))
	require.Contains(t, result["default, first, ConfigMap (v1)"].Content, "    ---\n    b: 2")
}

func TestBaseNameAnnotation(t *testing.T) {
	spec, err := os.ReadFile("testdata/secret_immutable.yaml")
	require.NoError(t, err)

	require.Equal(t,
		[]string{"default, bat-secret, Secret (v1)"},
		foundObjects(Parse(spec, "default", false)),
	)
}

func TestParseObject(t *testing.T) {
	for _, tt := range []struct {
		name        string
		filename    string
		releaseName string
		kind        string
		oldRelease  string
	}{
		{
			name:        "no release info",
			filename:    "testdata/pod_no_release_annotations.yaml",
			releaseName: "testNS, nginx, Pod (v1)",
			kind:        "Pod",
			oldRelease:  "",
		},
		{
			name:        "get old release info",
			filename:    "testdata/pod_release_annotations.yaml",
			releaseName: "testNS, nginx, Pod (v1)",
			kind:        "Pod",
			oldRelease:  "oldNS/oldReleaseName",
		},
		{
			name:        "custom resource kind ending in List",
			filename:    "testdata/managedprefixlist.yaml",
			releaseName: "testNS, office, ManagedPrefixList (ec2.aws.upbound.io)",
			kind:        "ManagedPrefixList",
			oldRelease:  "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := os.ReadFile(tt.filename)
			require.NoError(t, err)

			obj, _, err := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme).Decode(spec, nil, nil)
			require.NoError(t, err)

			release, oldRelease, err := ParseObject(obj, "testNS")
			require.NoError(t, err)

			require.Equal(t, tt.releaseName, release.Name)
			require.Equal(t, tt.kind, release.Kind)
			require.Equal(t, tt.oldRelease, oldRelease)
		})
	}
}
