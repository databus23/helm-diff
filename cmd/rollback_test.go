package cmd

import (
	"os"
	"strings"
	"testing"
)

func TestRollbackCommand_StorageNamespaceFlag(t *testing.T) {
	cmd := rollbackCmd()
	f := cmd.Flags()

	if f.Lookup("storage-namespace") == nil {
		t.Fatal("expected flag --storage-namespace to be registered on rollbackCmd")
	}

	if f.Lookup("namespace") == nil {
		t.Fatal("expected flag --namespace to be registered on rollbackCmd")
	}

	if f.ShorthandLookup("n") == nil {
		t.Fatal("expected shorthand flag -n to be registered on rollbackCmd")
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

func TestRollbackCommand_Execution_StorageNamespace(t *testing.T) {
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

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"my-release", "2", "--storage-namespace", "flux-system", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing rollback command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get manifest my-release --namespace flux-system") {
			t.Errorf("expected 'helm get manifest' for latest release to use --namespace flux-system, got:\n%s", argsContent)
		}
		if !strings.Contains(argsContent, "get manifest my-release --revision 2 --namespace flux-system") {
			t.Errorf("expected 'helm get manifest' for revision 2 to use --namespace flux-system, got:\n%s", argsContent)
		}
	})

	t.Run("env var sets storage namespace when flag is omitted", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "flux-system-env")

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"my-release", "2", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing rollback command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get manifest my-release --namespace flux-system-env") {
			t.Errorf("expected 'helm get manifest' to use env var --namespace flux-system-env, got:\n%s", argsContent)
		}
	})

	t.Run("defaults to target namespace when storage namespace is omitted", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "")

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"my-release", "2", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing rollback command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get manifest my-release --namespace prod-apps") {
			t.Errorf("expected 'helm get manifest' to fall back to target namespace --namespace prod-apps, got:\n%s", argsContent)
		}
	})
}

func TestRollbackCommand_RevisionZeroIsPreviousRevision(t *testing.T) {
	manifestYAML := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
data:
  key: value
`

	t.Run("revision 0 diffs against the revision before the latest one", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "")
		t.Setenv("HELM_DIFF_FAKE_GET_ALL_OUTPUT", "5\n")

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"my-release", "0", "-n", "prod-apps", "--kube-context", "prod"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("unexpected error executing rollback command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		if !strings.Contains(argsContent, "get all my-release --template {{.Release.Version}} --namespace prod-apps --kube-context prod") {
			t.Errorf("expected the latest revision to be read with 'helm get all', got:\n%s", argsContent)
		}
		if !strings.Contains(argsContent, "get manifest my-release --revision 4 --namespace prod-apps --kube-context prod") {
			t.Errorf("expected the manifest of revision 4 to be read, got:\n%s", argsContent)
		}
	})

	t.Run("revision 0 fails when there is no previous revision", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_FAKE_GET_ALL_OUTPUT", "1")

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"my-release", "0"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "release my-release has no revision before revision 1 to roll back to") {
			t.Fatalf("expected an error for a release without a previous revision, got %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		if strings.Contains(string(data), "get manifest") {
			t.Errorf("expected no manifest to be read for a release without a previous revision, got:\n%s", data)
		}
	})

	t.Run("revision 0 fails when the latest revision cannot be read", func(t *testing.T) {
		cases := []struct {
			helmMode string
			getAll   string
			wantErr  string
		}{
			{helmMode: "error", getAll: "", wantErr: "chart not found"},
			{helmMode: "capture_args", getAll: "not-a-number", wantErr: "could not read the latest revision of release my-release"},
		}

		for _, tc := range cases {
			t.Run(tc.wantErr, func(t *testing.T) {
				setupFakeHelm(t, tc.helmMode, manifestYAML, "", "")
				t.Setenv("HELM_DIFF_FAKE_GET_ALL_OUTPUT", tc.getAll)

				cmd := rollbackCmd()
				cmd.SetArgs([]string{"my-release", "0"})
				err := cmd.Execute()
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected an error containing %q, got %v", tc.wantErr, err)
				}
			})
		}
	})

	t.Run("a negative revision is rejected", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"--", "my-release", "-1"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "invalid release revision -1") {
			t.Fatalf("expected an invalid revision error, got %v", err)
		}
		if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
			t.Errorf("expected helm not to be called for an invalid revision")
		}
	})

	t.Run("a revision that is not a number is rejected", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")

		cmd := rollbackCmd()
		cmd.SetArgs([]string{"my-release", "two"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "could not convert revision to a number") {
			t.Fatalf("expected a revision conversion error, got %v", err)
		}
		if _, err := os.Stat(argsFile); !os.IsNotExist(err) {
			t.Errorf("expected helm not to be called for an invalid revision")
		}
	})
}
