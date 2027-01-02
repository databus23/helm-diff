package diff

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mgutz/ansi"
	"github.com/stretchr/testify/require"

	"github.com/databus23/helm-diff/v3/manifest"
)

func TestImmutableFieldWarnings(t *testing.T) {
	ansi.DisableColors(true)

	resource := func(key, kind, content string) map[string]*manifest.MappingResult {
		return map[string]*manifest.MappingResult{key: {Name: key, Kind: kind, Content: content}}
	}
	inNamespace := func(namespace, content string) string {
		return strings.Replace(content, "metadata:\n", "metadata:\n  namespace: "+namespace+"\n", 1)
	}
	statefulSet := func(serviceName, extra string) string {
		return "apiVersion: apps/v1\nkind: StatefulSet\nmetadata:\n  name: db\nspec:\n  serviceName: " + serviceName + "\n" +
			"  selector:\n    matchLabels:\n      app: db\n" + extra
	}
	job := func(annotations, image string) string {
		return "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: migrate\n" + annotations +
			"spec:\n  template:\n    spec:\n      restartPolicy: Never\n      containers:\n" +
			"      - name: migrate\n        image: " + image + "\n"
	}
	const (
		noAnnotations = ""
		hookAnnotated = "  annotations:\n    " + manifest.HookAnnotation + ": pre-upgrade\n"
	)
	warning := func(key, fields string) string {
		return "Warning: " + key + " changes immutable field(s) " + fields +
			": Kubernetes rejects this change on an existing resource, it has to be deleted and recreated\n"
	}

	const (
		deploymentKey  = "default, web, Deployment (apps)"
		statefulSetKey = "default, db, StatefulSet (apps)"
		jobKey         = "default, migrate, Job (batch)"
		customKey      = "default, web, Deployment (example.com)"
	)

	tests := []struct {
		name          string
		old, new      map[string]*manifest.MappingResult
		suppressLines []string
		wantStderr    string
	}{
		{
			name:       "deployment selector change",
			old:        resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 1)),
			new:        resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web-v2", 1)),
			wantStderr: warning(deploymentKey, "spec.selector"),
		},
		{
			name:       "deployment selector change while the release namespace is written out",
			old:        manifest.Parse([]byte(deploymentManifest("apps/v1", "web", "web", 1)), "default", false),
			new:        manifest.Parse([]byte(inNamespace("default", deploymentManifest("apps/v1", "web", "web-v2", 1))), "default", false),
			wantStderr: warning(deploymentKey, "spec.selector"),
		},
		{
			name:       "deployment selector change while the release namespace is left out",
			old:        manifest.Parse([]byte(inNamespace("default", deploymentManifest("apps/v1", "web", "web", 1))), "default", false),
			new:        manifest.Parse([]byte(deploymentManifest("apps/v1", "web", "web-v2", 1)), "default", false),
			wantStderr: warning(deploymentKey, "spec.selector"),
		},
		{
			name:          "deployment selector change with every diff line suppressed",
			old:           resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 1)),
			new:           resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web-v2", 1)),
			suppressLines: []string{".*"},
			wantStderr:    warning(deploymentKey, "spec.selector"),
		},
		{
			name: "deployment replicas change only",
			old:  resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 1)),
			new:  resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 3)),
		},
		{
			name:       "statefulset gains volumeClaimTemplates and a new serviceName",
			old:        resource(statefulSetKey, "StatefulSet", statefulSet("db", "")),
			new:        resource(statefulSetKey, "StatefulSet", statefulSet("db-headless", "  volumeClaimTemplates:\n  - metadata:\n      name: data\n")),
			wantStderr: warning(statefulSetKey, "spec.serviceName, spec.volumeClaimTemplates"),
		},
		{
			name:       "job template change",
			old:        resource(jobKey, "Job", job(noAnnotations, "migrate:v1")),
			new:        resource(jobKey, "Job", job(noAnnotations, "migrate:v2")),
			wantStderr: warning(jobKey, "spec.template"),
		},
		{
			name: "job hook template change",
			old:  resource(jobKey, "Job", job(hookAnnotated, "migrate:v1")),
			new:  resource(jobKey, "Job", job(hookAnnotated, "migrate:v2")),
		},
		{
			name: "custom resource of the same kind in another group",
			old:  resource(customKey, "Deployment", deploymentManifest("example.com/v1", "web", "web", 1)),
			new:  resource(customKey, "Deployment", deploymentManifest("example.com/v1", "web", "web-v2", 1)),
		},
		{
			// helm diff release pairs the two revisions per template file, so
			// one key can hold different objects.
			name: "deployment renamed under the same key",
			old:  resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 1)),
			new:  resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web-v2", "web-v2", 1)),
		},
		{
			name: "deployment moved to another namespace under the same key",
			old:  resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 1)),
			new: map[string]*manifest.MappingResult{deploymentKey: {
				Name:    "other, web, Deployment (apps)",
				Kind:    "Deployment",
				Content: inNamespace("other", deploymentManifest("apps/v1", "web", "web-v2", 1)),
			}},
		},
		{
			name: "statefulset replaced by a deployment under the same key",
			old:  resource(statefulSetKey, "StatefulSet", statefulSet("db", "")),
			new:  resource(statefulSetKey, "Deployment", deploymentManifest("apps/v1", "db", "db", 1)),
		},
		{
			name: "added resource",
			old:  map[string]*manifest.MappingResult{},
			new:  resource(deploymentKey, "Deployment", deploymentManifest("apps/v1", "web", "web", 1)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, format := range []string{"diff", "json"} {
				var stdout bytes.Buffer
				options := Options{OutputFormat: format, OutputContext: -1, SuppressedOutputLineRegex: tt.suppressLines}

				var seen bool
				stderr := captureStderr(t, func() {
					seen = Manifests(tt.old, tt.new, &options, &stdout)
				})

				require.True(t, seen, "output format %s: the change must still be reported", format)
				require.Equal(t, tt.wantStderr, stderr, "output format %s", format)
				require.NotContains(t, stdout.String(), "immutable", "output format %s: the warning must not go to stdout", format)
				if format == "json" {
					require.True(t, json.Valid(stdout.Bytes()), "json output must stay valid: %s", stdout.String())
				}
			}
		})
	}
}

// helm diff release indexes the manifests of both revisions by template file,
// so one key can hold the old and the new version of a renamed object.
func TestImmutableFieldWarningsOfReleases(t *testing.T) {
	ansi.DisableColors(true)

	const template = "mychart/templates/web.yaml"
	fromTemplate := func(name, app string) map[string]*manifest.MappingResult {
		content := "# Source: " + template + "\n" + deploymentManifest("apps/v1", name, app, 1)
		key := "default, " + name + ", Deployment (apps)"
		return map[string]*manifest.MappingResult{key: {Name: key, Kind: "Deployment", Content: content}}
	}

	var stdout bytes.Buffer
	options := Options{OutputFormat: "diff", OutputContext: -1}

	var seen bool
	stderr := captureStderr(t, func() {
		seen = Releases(fromTemplate("web", "web"), fromTemplate("web-v2", "web-v2"), &options, &stdout)
	})

	require.True(t, seen, "the change must still be reported")
	require.Empty(t, stderr, "the two manifests are different objects, none of them is updated in place")
}

func deploymentManifest(apiVersion, name, app string, replicas int) string {
	return fmt.Sprintf("apiVersion: %s\nkind: Deployment\nmetadata:\n  name: %s\nspec:\n  replicas: %d\n"+
		"  selector:\n    matchLabels:\n      app: %s\n", apiVersion, name, replicas, app)
}
