package cmd

import (
	"os"
	"strings"
	"testing"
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
		cmd.SetArgs([]string{"my-release", "1", "2", "--storage-namespace", "flux-system", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing revision command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get manifest my-release --revision 1 --namespace flux-system") {
			t.Errorf("expected 'helm get manifest' for revision 1 to use --namespace flux-system, got:\n%s", argsContent)
		}
		if !strings.Contains(argsContent, "get manifest my-release --revision 2 --namespace flux-system") {
			t.Errorf("expected 'helm get manifest' for revision 2 to use --namespace flux-system, got:\n%s", argsContent)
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

		if !strings.Contains(argsContent, "get manifest my-release --revision 1 --namespace flux-system-env") {
			t.Errorf("expected 'helm get manifest' to use env var --namespace flux-system-env, got:\n%s", argsContent)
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

		if !strings.Contains(argsContent, "get manifest my-release --revision 1 --namespace prod-apps") {
			t.Errorf("expected 'helm get manifest' to fall back to target namespace --namespace prod-apps, got:\n%s", argsContent)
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
