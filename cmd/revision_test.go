package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// configMapManifest returns the manifest of a ConfigMap whose data.key holds value.
func configMapManifest(value string) string {
	return `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
  namespace: default
data:
  key: ` + value + `
`
}

func TestRevisionCommand_DetailedExitCodeWithOneRevision(t *testing.T) {
	setupFakeHelmDual(t, configMapManifest("latest"), configMapManifest("previous"))

	cmd := revisionCmd()
	cmd.SetArgs([]string{"my-release", "1", "--detailed-exitcode", "--output=simple"})

	expectDetailedExitCode(t, cmd.Execute())
}

func TestRevisionCommand_DetailedExitCodeWithOneRevisionNoChanges(t *testing.T) {
	unchanged := configMapManifest("unchanged")
	setupFakeHelmDual(t, unchanged, unchanged)

	cmd := revisionCmd()
	cmd.SetArgs([]string{"my-release", "1", "--detailed-exitcode", "--output=simple"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected no error when the revision matches the latest release, got %v", err)
	}
}

func TestRevisionCommand_DetailedExitCodeWithTwoRevisions(t *testing.T) {
	setupFakeHelmDual(t, configMapManifest("revision 2"), configMapManifest("revision 3"))

	cmd := revisionCmd()
	cmd.SetArgs([]string{"my-release", "2", "3", "--detailed-exitcode", "--output=simple"})

	expectDetailedExitCode(t, cmd.Execute())
}

func TestRevisionCommand_StorageNamespaceFlag(t *testing.T) {
	cmd := revisionCmd()
	f := cmd.Flags()

	if f.Lookup("storage-namespace") == nil {
		t.Fatal("expected flag --storage-namespace to be registered on revisionCmd")
	}

	if f.Lookup("namespace") == nil {
		t.Fatal("expected flag --namespace to be registered on revisionCmd")
	}

	if f.ShorthandLookup("n") == nil {
		t.Fatal("expected shorthand flag -n to be registered on revisionCmd")
	}

	err := cmd.ParseFlags([]string{"--storage-namespace", "flux-system", "-n", "prod-apps"})
	if err != nil {
		t.Fatalf("unexpected error parsing flags: %v", err)
	}

	storageNs, err := cmd.Flags().GetString("storage-namespace")
	if err != nil || storageNs != "flux-system" {
		t.Errorf("expected storage-namespace=flux-system, got %q (err: %v)", storageNs, err)
	}

	ns, err := cmd.Flags().GetString("namespace")
	if err != nil || ns != "prod-apps" {
		t.Errorf("expected namespace=prod-apps, got %q (err: %v)", ns, err)
	}
}

func TestRevisionCommand_Execution_StorageNamespace(t *testing.T) {
	manifestYAML := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
  namespace: prod-apps
data:
  key: value
`

	t.Run("explicit flag passes storage namespace to helm get", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")

		cmd := revisionCmd()
		cmd.SetArgs([]string{"my-release", "1", "2", "--storage-namespace", "flux-system", "-n", "prod-apps", "--kube-context", "prod"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing revision command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get all my-release --revision 1 --namespace flux-system --kube-context prod --template ") {
			t.Errorf("expected 'helm get all' for revision 1 to use --namespace flux-system and --kube-context prod, got:\n%s", argsContent)
		}
		if !strings.Contains(argsContent, "get all my-release --revision 2 --namespace flux-system --kube-context prod --template ") {
			t.Errorf("expected 'helm get all' for revision 2 to use --namespace flux-system and --kube-context prod, got:\n%s", argsContent)
		}
	})

	t.Run("env var sets storage namespace when flag is omitted", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "flux-system-env")

		cmd := revisionCmd()
		cmd.SetArgs([]string{"my-release", "1", "2", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing revision command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get all my-release --revision 1 --namespace flux-system-env") {
			t.Errorf("expected 'helm get all' to use env var --namespace flux-system-env, got:\n%s", argsContent)
		}
	})

	t.Run("defaults to target namespace when storage namespace is omitted", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "")

		cmd := revisionCmd()
		cmd.SetArgs([]string{"my-release", "1", "2", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing revision command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get all my-release --revision 1 --namespace prod-apps") {
			t.Errorf("expected 'helm get all' to fall back to target namespace --namespace prod-apps, got:\n%s", argsContent)
		}
	})
}

func TestRevisionCommand_InvalidRevision(t *testing.T) {
	manifestYAML := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
data:
  key: value
`

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "a revision that is not a number", args: []string{"my-release", "two"}, wantErr: "could not convert revision to a number"},
		{name: "a negative revision", args: []string{"--", "my-release", "-1"}, wantErr: "invalid release revision -1"},
		{name: "a second revision that is not a number", args: []string{"my-release", "1", "two"}, wantErr: "could not convert revision to a number"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsFile := t.TempDir() + "/args"
			setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")

			cmd := revisionCmd()
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
			}
			if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
				t.Errorf("expected helm not to be called for an invalid revision")
			}
		})
	}
}

type revisionTestHook struct {
	Path     string
	Manifest string
}

func TestRevisionCommand_HookChanges(t *testing.T) {
	hook := func(name, event string) revisionTestHook {
		return revisionTestHook{
			Path: "chart/templates/" + name + ".yaml",
			Manifest: fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  name: %s
  annotations:
    "helm.sh/hook": %s
`, name, event),
		}
	}
	lifecycle := []revisionTestHook{
		hook("migration", "pre-upgrade"),
		hook("cleanup", "post-upgrade"),
	}
	tests := []revisionTestHook{
		hook("smoke-test", "test"),
		hook("legacy-smoke-test", "test-success"),
	}

	cases := []struct {
		name      string
		revisions []string
		first     []revisionTestHook
		second    []revisionTestHook
		flags     []string
		want      []string
	}{
		{
			name:      "latest lifecycle hooks",
			revisions: []string{"1"},
			first:     lifecycle,
			want:      []string{"migration", "cleanup"},
		},
		{
			name:      "explicit revisions with lifecycle hooks",
			revisions: []string{"3", "2"},
			second:    lifecycle,
			flags:     []string{"--normalize-manifests"},
			want:      []string{"migration", "cleanup"},
		},
		{
			name:      "test hooks hidden by default",
			revisions: []string{"2", "3"},
			second:    tests,
		},
		{
			name:      "test hooks included on request",
			revisions: []string{"2", "3"},
			second:    tests,
			flags:     []string{"--include-tests"},
			want:      []string{"smoke-test", "legacy-smoke-test"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			unchanged := strings.TrimSuffix(configMapManifest("unchanged"), "\n")
			setupFakeHelmDual(t, unchanged, unchanged)
			first, err := json.Marshal(tc.first)
			require.NoError(t, err)
			second, err := json.Marshal(tc.second)
			require.NoError(t, err)
			t.Setenv("HELM_DIFF_FAKE_HOOKS_1", string(first))
			t.Setenv("HELM_DIFF_FAKE_HOOKS_2", string(second))

			cmd := revisionCmd()
			args := append([]string{"my-release", "--detailed-exitcode", "--output=diff", "-n", "prod-apps"}, tc.revisions...)
			cmd.SetArgs(append(args, tc.flags...))
			var execErr error
			output, err := captureStdout(func() { execErr = cmd.Execute() })
			require.NoError(t, err)
			if len(tc.want) == 0 {
				require.NoError(t, execErr)
				require.Empty(t, output)
				return
			}
			expectDetailedExitCode(t, execErr)
			for _, name := range tc.want {
				require.Contains(t, output, "prod-apps, "+name+", Job")
			}
			require.NotContains(t, output, "test-config")
		})
	}
}
