package cmd

import (
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest/fake"

	"github.com/databus23/helm-diff/v3/manifest"
)

func TestIsRemoteAccessAllowed(t *testing.T) {
	cases := []struct {
		name     string
		cmd      diffCmd
		expected bool
	}{
		{
			name: "no flags",
			cmd: diffCmd{
				dryRunMode: "none",
			},
			expected: true,
		},
		{
			name: "legacy explicit dry-run=true flag",
			cmd: diffCmd{
				dryRunMode: "true",
			},
			expected: false,
		},
		{
			name: "legacy explicit dry-run=false flag",
			cmd: diffCmd{
				dryRunMode: "false",
			},
			expected: true,
		},
		{
			name: "legacy empty dry-run flag",
			cmd: diffCmd{
				dryRunMode: dryRunNoOptDefVal,
			},
			expected: false,
		},
		{
			name: "server-side dry-run flag",
			cmd: diffCmd{
				dryRunMode: "server",
			},
			expected: true,
		},
		{
			name: "client-side dry-run flag",
			cmd: diffCmd{
				dryRunMode: "client",
			},
			expected: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := tc.cmd.clusterAccessAllowed()
			if actual != tc.expected {
				t.Errorf("Expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

func TestPrepareEnvSettings_MultiFileKubeconfig(t *testing.T) {
	original := os.Getenv("KUBECONFIG")
	defer os.Setenv("KUBECONFIG", original)

	cases := []struct {
		name            string
		kubeconfig      string
		kubeContext     string
		wantKubeConfig  string
		wantKubeContext string
	}{
		{
			name:            "single file kubeconfig is preserved",
			kubeconfig:      "/path/to/config",
			kubeContext:     "",
			wantKubeConfig:  "/path/to/config",
			wantKubeContext: "",
		},
		{
			name:            "multi-file kubeconfig is cleared",
			kubeconfig:      "/path/to/file1" + string(filepath.ListSeparator) + "/path/to/file2",
			kubeContext:     "",
			wantKubeConfig:  "",
			wantKubeContext: "",
		},
		{
			name:            "multi-file kubeconfig with three files is cleared",
			kubeconfig:      "/a" + string(filepath.ListSeparator) + "/b" + string(filepath.ListSeparator) + "/c",
			kubeContext:     "",
			wantKubeConfig:  "",
			wantKubeContext: "",
		},
		{
			name:            "empty kubeconfig is preserved",
			kubeconfig:      "",
			kubeContext:     "",
			wantKubeConfig:  "",
			wantKubeContext: "",
		},
		{
			name:            "kube-context override is applied",
			kubeconfig:      "/path/to/config",
			kubeContext:     "my-context",
			wantKubeConfig:  "/path/to/config",
			wantKubeContext: "my-context",
		},
		{
			name:            "multi-file kubeconfig with kube-context override",
			kubeconfig:      "/path/to/file1" + string(filepath.ListSeparator) + "/path/to/file2",
			kubeContext:     "my-context",
			wantKubeConfig:  "",
			wantKubeContext: "my-context",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			os.Setenv("KUBECONFIG", tc.kubeconfig)

			env := prepareEnvSettings(tc.kubeContext)

			if env.KubeConfig != tc.wantKubeConfig {
				t.Errorf("KubeConfig: got %q, want %q", env.KubeConfig, tc.wantKubeConfig)
			}
			if env.KubeContext != tc.wantKubeContext {
				t.Errorf("KubeContext: got %q, want %q", env.KubeContext, tc.wantKubeContext)
			}
		})
	}
}

func TestPrepareEnvSettings_ConfigFlagsPointToCorrectFields(t *testing.T) {
	original := os.Getenv("KUBECONFIG")
	defer os.Setenv("KUBECONFIG", original)

	t.Run("config flags reflect kube-context override", func(t *testing.T) {
		os.Setenv("KUBECONFIG", "/some/config")
		env := prepareEnvSettings("my-override-context")

		if env.KubeContext != "my-override-context" {
			t.Errorf("env.KubeContext = %q, want %q", env.KubeContext, "my-override-context")
		}
	})

	t.Run("multi-file kubeconfig does not set ExplicitPath", func(t *testing.T) {
		multiPath := "/tmp/file1" + string(filepath.ListSeparator) + "/tmp/file2"
		os.Setenv("KUBECONFIG", multiPath)

		env := prepareEnvSettings("")

		if env.KubeConfig != "" {
			t.Errorf("env.KubeConfig = %q, want empty string for multi-file KUBECONFIG", env.KubeConfig)
		}

		getter := env.RESTClientGetter()
		rawConfig := getter.ToRawKubeConfigLoader()
		loadingRules := rawConfig.ConfigAccess()

		if loadingRules != nil {
			if explicitPath := loadingRules.GetExplicitFile(); explicitPath != "" {
				t.Errorf("ExplicitPath = %q, want empty string for multi-file KUBECONFIG", explicitPath)
			}
		}
	})

	t.Run("single file kubeconfig preserves ExplicitPath", func(t *testing.T) {
		os.Setenv("KUBECONFIG", "/tmp/single-config")

		env := prepareEnvSettings("")

		if env.KubeConfig != "/tmp/single-config" {
			t.Errorf("env.KubeConfig = %q, want %q", env.KubeConfig, "/tmp/single-config")
		}
	})
}

func TestServerSideFlagValidation(t *testing.T) {
	cases := []struct {
		name      string
		value     string
		expectErr bool
	}{
		{name: "true", value: "true", expectErr: false},
		{name: "false", value: "false", expectErr: false},
		{name: "auto", value: "auto", expectErr: false},
		{name: "invalid", value: "yes", expectErr: true},
		{name: "empty", value: "", expectErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			valid := slices.Contains(validServerSideVals, tc.value)
			if valid == tc.expectErr {
				t.Errorf("value %q: expected valid=%v, got valid=%v", tc.value, !tc.expectErr, valid)
			}
		})
	}
}

func TestValidateRevision(t *testing.T) {
	cases := []struct {
		name       string
		revision   int
		changed    bool
		dryRunMode string
		expectErr  bool
	}{
		{name: "unset", revision: 0, changed: false, dryRunMode: dryRunNone, expectErr: false},
		{name: "positive revision", revision: 2, changed: true, dryRunMode: dryRunNone, expectErr: false},
		{name: "positive revision with dry-run=server", revision: 2, changed: true, dryRunMode: dryRunServer, expectErr: false},
		{name: "explicit zero", revision: 0, changed: true, dryRunMode: dryRunNone, expectErr: true},
		{name: "negative revision", revision: -1, changed: true, dryRunMode: dryRunNone, expectErr: true},
		{name: "dry-run=client denies cluster access", revision: 2, changed: true, dryRunMode: dryRunNoOptDefVal, expectErr: true},
		{name: "dry-run=true denies cluster access", revision: 2, changed: true, dryRunMode: envTrue, expectErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := diffCmd{revision: tc.revision, dryRunMode: tc.dryRunMode}
			err := d.validateRevision(tc.changed)
			if (err != nil) != tc.expectErr {
				t.Errorf("expected error=%v, got %v", tc.expectErr, err)
			}
		})
	}
}

func TestUpgradeCommand_StorageNamespaceFlag(t *testing.T) {
	cmd := newChartCommand()
	f := cmd.Flags()

	if f.Lookup("storage-namespace") == nil {
		t.Fatal("expected flag --storage-namespace to be registered")
	}

	if f.Lookup("namespace") == nil {
		t.Fatal("expected flag --namespace to be registered")
	}

	if f.ShorthandLookup("n") == nil {
		t.Fatal("expected shorthand flag -n to be registered")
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

func TestUpgradeCommand_DependencyUpdateFlag(t *testing.T) {
	cmd := newChartCommand()
	f := cmd.Flags()

	flag := f.Lookup("dependency-update")
	if flag == nil {
		t.Fatal("expected flag --dependency-update to be registered")
	}
	if flag.DefValue != "false" {
		t.Errorf("expected --dependency-update to default to false, got %q", flag.DefValue)
	}

	if err := cmd.ParseFlags([]string{"--dependency-update"}); err != nil {
		t.Fatalf("unexpected error parsing flags: %v", err)
	}
	enabled, err := f.GetBool("dependency-update")
	if err != nil || !enabled {
		t.Errorf("expected --dependency-update to be enabled, got %t (err: %v)", enabled, err)
	}
}

func TestUpdateDependencies(t *testing.T) {
	report := "Hang tight while we grab the latest from your chart repositories...\nSaving 2 charts\nDeleting outdated charts\n"

	t.Run("writes the progress report of helm to stderr and keeps stdout free for the diff", func(t *testing.T) {
		setupFakeHelm(t, "capture_args", report, "", "")
		d := &diffCmd{chart: "my-chart"}

		var err error
		stdout, stdoutErr := captureStdout(func() {
			stderr, stderrErr := captureStderr(func() {
				err = d.updateDependencies()
			})
			require.NoError(t, stderrErr)
			require.Equal(t, report, stderr)
		})
		require.NoError(t, stdoutErr)
		require.NoError(t, err)
		require.Empty(t, stdout)
	})

	t.Run("runs helm dependency update on the chart with the chart flags", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", report, argsFile, "")
		d := &diffCmd{chart: "my-chart", insecureSkipTLSVerify: true}

		require.NoError(t, d.updateDependencies())

		args, err := os.ReadFile(argsFile)
		require.NoError(t, err)
		require.Equal(t, "dependency update my-chart --insecure-skip-tls-verify\n", string(args))
	})

	t.Run("fails with the reason of helm when the update fails", func(t *testing.T) {
		setupFakeHelm(t, "dependency_error", report, "", "")
		d := &diffCmd{chart: "my-chart"}

		err := d.updateDependencies()
		require.ErrorContains(t, err, `Failed to update the dependencies of chart "my-chart": exit status 1: Error: only unpacked charts can be updated`)
	})
}

func TestUpgradeCommand_Execution_DependencyUpdate(t *testing.T) {
	manifestYAML := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
  namespace: default
data:
  key: value
`

	// runDiff runs the command against the fake helm in the given mode and
	// returns the invocations of the fake helm, one per line, with the path of
	// the chart replaced by "<chart>" to keep the assertions readable.
	runDiff := func(t *testing.T, mode string, flags ...string) ([]string, error) {
		t.Helper()
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, mode, manifestYAML, argsFile, "")

		chartDir := t.TempDir()
		cmd := newChartCommand()
		cmd.SetArgs(append([]string{"my-release", chartDir}, flags...))
		err := cmd.Execute()

		data, readErr := os.ReadFile(argsFile)
		if readErr != nil {
			t.Fatalf("failed to read fake helm args: %v", readErr)
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		for i, line := range lines {
			lines[i] = strings.ReplaceAll(line, chartDir, "<chart>")
		}
		return lines, err
	}
	// indexOf returns the index of the first invocation that starts with the
	// given prefix, or -1 when there is none.
	indexOf := func(lines []string, prefix string) int {
		return slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, prefix) })
	}

	t.Run("the dependencies are not updated without the flag", func(t *testing.T) {
		lines, err := runDiff(t, "capture_args")
		require.NoError(t, err)

		if i := indexOf(lines, "dependency update"); i != -1 {
			t.Errorf("expected no 'helm dependency update', got %q", lines[i])
		}
		if indexOf(lines, "template my-release <chart>") == -1 {
			t.Errorf("expected the chart to be rendered, got:\n%s", strings.Join(lines, "\n"))
		}
	})

	t.Run("the dependencies are updated once, with the chart flags, before the release is read and the chart is rendered", func(t *testing.T) {
		lines, err := runDiff(t, "capture_args", "--dependency-update", "--insecure-skip-tls-verify")
		require.NoError(t, err)

		update := indexOf(lines, "dependency update <chart> --insecure-skip-tls-verify")
		if update == -1 {
			t.Fatalf("expected 'helm dependency update' with the chart flags, got:\n%s", strings.Join(lines, "\n"))
		}
		count := 0
		for _, line := range lines {
			if strings.HasPrefix(line, "dependency update ") {
				count++
			}
		}
		if count != 1 {
			t.Errorf("expected 'helm dependency update' to run once, got %d times:\n%s", count, strings.Join(lines, "\n"))
		}
		for _, step := range []string{"get manifest my-release", "template my-release <chart>"} {
			if i := indexOf(lines, step); i == -1 {
				t.Errorf("expected %q after 'helm dependency update', got:\n%s", step, strings.Join(lines, "\n"))
			} else if i < update {
				t.Errorf("expected %q after 'helm dependency update', got it before:\n%s", step, strings.Join(lines, "\n"))
			}
		}
	})

	t.Run("a failed update aborts before the release is read and the chart is rendered", func(t *testing.T) {
		lines, err := runDiff(t, "dependency_error", "--dependency-update")
		require.ErrorContains(t, err, "Failed to update the dependencies of chart ")
		require.ErrorContains(t, err, "Error: only unpacked charts can be updated")

		if indexOf(lines, "dependency update <chart>") == -1 {
			t.Errorf("expected 'helm dependency update' to run, got:\n%s", strings.Join(lines, "\n"))
		}
		for _, step := range []string{"get manifest", "template "} {
			if i := indexOf(lines, step); i != -1 {
				t.Errorf("expected no %q after a failed 'helm dependency update', got:\n%s", step, strings.Join(lines, "\n"))
			}
		}
	})
}

func TestUpgradeCommand_Execution_StorageNamespace(t *testing.T) {
	manifestYAML := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
  namespace: prod-apps
data:
  key: value
`

	t.Run("explicit flag separates storage and target namespace", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")

		chartDir := t.TempDir()
		cmd := newChartCommand()
		cmd.SetArgs([]string{"my-release", chartDir, "--storage-namespace", "flux-system", "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing upgrade command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		// get manifest should use storage namespace
		if !strings.Contains(argsContent, "get manifest my-release --namespace flux-system") {
			t.Errorf("expected 'helm get manifest' to use --namespace flux-system, got:\n%s", argsContent)
		}
		// template should use target namespace
		if !strings.Contains(argsContent, "template my-release "+chartDir+" --namespace prod-apps") {
			t.Errorf("expected 'helm template' to use --namespace prod-apps, got:\n%s", argsContent)
		}
	})

	t.Run("env var sets storage namespace when flag is omitted", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "flux-system-env")

		chartDir := t.TempDir()
		cmd := newChartCommand()
		cmd.SetArgs([]string{"my-release", chartDir, "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing upgrade command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		// get manifest should use storage namespace from env var
		if !strings.Contains(argsContent, "get manifest my-release --namespace flux-system-env") {
			t.Errorf("expected 'helm get manifest' to use --namespace flux-system-env, got:\n%s", argsContent)
		}
		// template should use target namespace
		if !strings.Contains(argsContent, "template my-release "+chartDir+" --namespace prod-apps") {
			t.Errorf("expected 'helm template' to use --namespace prod-apps, got:\n%s", argsContent)
		}
	})

	t.Run("defaults to target namespace when storage namespace is omitted", func(t *testing.T) {
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", manifestYAML, argsFile, "")
		t.Setenv("HELM_DIFF_STORAGE_NAMESPACE", "")

		chartDir := t.TempDir()
		cmd := newChartCommand()
		cmd.SetArgs([]string{"my-release", chartDir, "-n", "prod-apps"})

		err := cmd.Execute()
		if err != nil {
			t.Fatalf("unexpected error executing upgrade command: %v", err)
		}

		data, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("failed to read fake helm args: %v", err)
		}
		argsContent := string(data)

		// get manifest should use target namespace as fallback
		if !strings.Contains(argsContent, "get manifest my-release --namespace prod-apps") {
			t.Errorf("expected 'helm get manifest' to fall back to --namespace prod-apps, got:\n%s", argsContent)
		}
		// template should use target namespace
		if !strings.Contains(argsContent, "template my-release "+chartDir+" --namespace prod-apps") {
			t.Errorf("expected 'helm template' to use --namespace prod-apps, got:\n%s", argsContent)
		}
	})
}

// A release that is not installed yet has no values to reuse, so the flags that
// reuse them must not make the diff of a new install fail.
// See https://github.com/databus23/helm-diff/issues/481
func TestUpgradeCommand_Execution_ReuseValues(t *testing.T) {
	manifestYAML := `---
apiVersion: v1
kind: ConfigMap
metadata:
  name: test-config
  namespace: prod-apps
data:
  key: value
`

	cases := []struct {
		name string
		// fakeHelmMode is "capture_args" for an existing release and
		// "unreleased" for a release that does not exist.
		fakeHelmMode     string
		args             []string
		useUpgradeDryRun bool
		// existingValues is what `helm get values` prints for an existing release.
		// Empty means that it prints the manifest, which stands in for some values.
		existingValues string
		// wantGetValues is the expected `helm get values` call.
		// Empty means that the values must not be fetched at all.
		wantGetValues string
		// wantValues is whether the fetched values must be passed on with --values.
		wantValues bool
		// wantFlag is a flag on the reuse of values that must be passed on to
		// `helm upgrade --dry-run`. Empty means that none may be passed on.
		wantFlag string
	}{
		{
			name:          "existing release with --reuse-values",
			fakeHelmMode:  "capture_args",
			args:          []string{"--reuse-values"},
			wantGetValues: "get values my-release --output yaml --all --namespace prod-apps\n",
			wantValues:    true,
		},
		{
			name:          "existing release with --reset-then-reuse-values",
			fakeHelmMode:  "capture_args",
			args:          []string{"--reset-then-reuse-values"},
			wantGetValues: "get values my-release --output yaml --namespace prod-apps\n",
			wantValues:    true,
		},
		{
			name:          "existing release with --install --reuse-values",
			fakeHelmMode:  "capture_args",
			args:          []string{"--install", "--reuse-values"},
			wantGetValues: "get values my-release --output yaml --all --namespace prod-apps\n",
			wantValues:    true,
		},
		{
			// Helm reuses the user-supplied values of an existing release when there is no
			// --set, --set-string, --set-literal, --set-json, --values or --set-file flag.
			// Unlike with --reuse-values, the values of the chart that the release was installed
			// from are not reused, so the values are fetched without --all.
			// See https://github.com/databus23/helm-diff/issues/464
			name:          "existing release without value flags",
			fakeHelmMode:  "capture_args",
			wantGetValues: "get values my-release --output yaml --namespace prod-apps\n",
			wantValues:    true,
		},
		{
			name:             "existing release without value flags and HELM_DIFF_USE_UPGRADE_DRY_RUN",
			fakeHelmMode:     "capture_args",
			useUpgradeDryRun: true,
			wantGetValues:    "get values my-release --output yaml --namespace prod-apps\n",
			wantValues:       true,
		},
		{
			// With HELM_DIFF_USE_UPGRADE_DRY_RUN, Helm reuses or resets the values itself.
			// See https://github.com/databus23/helm-diff/issues/457
			name:             "existing release with --reuse-values and HELM_DIFF_USE_UPGRADE_DRY_RUN",
			fakeHelmMode:     "capture_args",
			args:             []string{"--reuse-values"},
			useUpgradeDryRun: true,
			wantFlag:         "--reuse-values",
		},
		{
			name:             "existing release with --reset-values and HELM_DIFF_USE_UPGRADE_DRY_RUN",
			fakeHelmMode:     "capture_args",
			args:             []string{"--reset-values"},
			useUpgradeDryRun: true,
			wantFlag:         "--reset-values",
		},
		{
			name:             "existing release with --reset-then-reuse-values and HELM_DIFF_USE_UPGRADE_DRY_RUN",
			fakeHelmMode:     "capture_args",
			args:             []string{"--reset-then-reuse-values"},
			useUpgradeDryRun: true,
			wantFlag:         "--reset-then-reuse-values",
		},
		{
			// `helm get values` prints "null" for a release without user-supplied values.
			name:           "existing release without value flags and without user-supplied values",
			fakeHelmMode:   "capture_args",
			existingValues: "null\n",
			wantGetValues:  "get values my-release --output yaml --namespace prod-apps\n",
		},
		{
			// Helm reuses the values of an existing release only when no new values are
			// given, so with --set there is nothing to fetch and the release values are dropped.
			name:         "existing release with --set",
			fakeHelmMode: "capture_args",
			args:         []string{"--set", "key=val"},
		},
		{
			// --reset-values resets to the values built into the chart, so the values
			// of the release are not fetched at all.
			name:         "existing release with --reset-values",
			fakeHelmMode: "capture_args",
			args:         []string{"--reset-values"},
		},
		{
			// An explicit --reuse-values also reuses the values of the chart that the
			// release was installed from, even when --set is given on top.
			name:          "existing release with --reuse-values and --set",
			fakeHelmMode:  "capture_args",
			args:          []string{"--reuse-values", "--set", "key=val"},
			wantGetValues: "get values my-release --output yaml --all --namespace prod-apps\n",
			wantValues:    true,
		},
		{
			// `helm get values` prints "null" for a release without user-supplied values,
			// so --reset-then-reuse-values has nothing to pass on with --values either.
			name:           "existing release with --reset-then-reuse-values and without user-supplied values",
			fakeHelmMode:   "capture_args",
			args:           []string{"--reset-then-reuse-values"},
			existingValues: "null\n",
			wantGetValues:  "get values my-release --output yaml --namespace prod-apps\n",
		},
		{
			name:         "unreleased with --install",
			fakeHelmMode: "unreleased",
			args:         []string{"--install"},
		},
		{
			name:         "unreleased with --allow-unreleased --reuse-values",
			fakeHelmMode: "unreleased",
			args:         []string{"--allow-unreleased", "--reuse-values"},
		},
		{
			name:         "unreleased with --install --reuse-values",
			fakeHelmMode: "unreleased",
			args:         []string{"--install", "--reuse-values"},
		},
		{
			name:         "unreleased with --allow-unreleased --reset-then-reuse-values",
			fakeHelmMode: "unreleased",
			args:         []string{"--allow-unreleased", "--reset-then-reuse-values"},
		},
		{
			name:         "unreleased with --install --reset-then-reuse-values",
			fakeHelmMode: "unreleased",
			args:         []string{"--install", "--reset-then-reuse-values"},
		},
		{
			name:             "unreleased with --install --reuse-values and HELM_DIFF_USE_UPGRADE_DRY_RUN",
			fakeHelmMode:     "unreleased",
			args:             []string{"--install", "--reuse-values"},
			useUpgradeDryRun: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsFile := t.TempDir() + "/args"
			setupFakeHelm(t, tc.fakeHelmMode, manifestYAML, argsFile, "")
			if tc.existingValues != "" {
				t.Setenv("HELM_DIFF_FAKE_VALUES_OUTPUT", tc.existingValues)
			}
			renderSubcmd := "template"
			if tc.useUpgradeDryRun {
				t.Setenv("HELM_DIFF_USE_UPGRADE_DRY_RUN", "true")
				renderSubcmd = "upgrade"
			}

			chartDir := t.TempDir()
			cmd := newChartCommand()
			cmd.SetArgs(append([]string{"my-release", chartDir, "-n", "prod-apps"}, tc.args...))

			err := cmd.Execute()
			if err != nil {
				t.Fatalf("unexpected error executing upgrade command: %v", err)
			}

			data, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("failed to read fake helm args: %v", err)
			}
			argsContent := string(data)

			if !strings.Contains(argsContent, renderSubcmd+" my-release "+chartDir) {
				t.Errorf("expected the chart to be rendered with 'helm %s', got:\n%s", renderSubcmd, argsContent)
			}
			if tc.wantGetValues == "" {
				if strings.Contains(argsContent, "get values") {
					t.Errorf("expected no 'helm get values' call, got:\n%s", argsContent)
				}
			} else if !strings.Contains(argsContent, tc.wantGetValues) {
				t.Errorf("expected 'helm %s', got:\n%s", strings.TrimSpace(tc.wantGetValues), argsContent)
			}
			if strings.Contains(argsContent, " --values ") != tc.wantValues {
				t.Errorf("expected the existing values to be passed with --values: %t, got:\n%s", tc.wantValues, argsContent)
			}
			for _, flag := range []string{"--reuse-values", "--reset-values", "--reset-then-reuse-values"} {
				if want := flag == tc.wantFlag; strings.Contains(argsContent, " "+flag) != want {
					t.Errorf("expected %s to be passed on to helm: %t, got:\n%s", flag, want, argsContent)
				}
			}
		})
	}
}

func TestThreeWayMergeModeFlag(t *testing.T) {
	if f := newChartCommand().Flags().Lookup("three-way-merge-mode"); f == nil {
		t.Fatal("expected flag --three-way-merge-mode to be registered")
	} else if f.DefValue != "auto" {
		t.Errorf("expected --three-way-merge-mode to default to auto, got %q", f.DefValue)
	}

	cases := []struct {
		name      string
		args      []string
		env       string
		expectErr string
	}{
		{name: "server", args: []string{"--three-way-merge-mode", "server"}},
		{name: "client", args: []string{"--three-way-merge-mode", "client"}},
		{name: "auto", args: []string{"--three-way-merge-mode", "auto"}},
		{name: "invalid flag", args: []string{"--three-way-merge-mode", "local"}, expectErr: "three-way-merge-mode"},
		{name: "empty flag", args: []string{"--three-way-merge-mode", ""}, expectErr: "three-way-merge-mode"},
		// The env var is only consulted when the run performs a three-way merge,
		// so on its own it can neither take effect nor fail the command.
		{name: "env var without three-way-merge", env: "client"},
		{name: "invalid env var without three-way-merge", env: "local"},
		{name: "flag wins over invalid env var", args: []string{"--three-way-merge-mode", "client"}, env: "local"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HELM_DIFF_THREE_WAY_MERGE_MODE", tc.env)

			chartDir := t.TempDir()
			setupFakeHelm(t, "capture_args", "", chartDir+"/args", "")

			cmd := newChartCommand()
			cmd.SetArgs(append([]string{"my-release", chartDir}, tc.args...))

			err := cmd.Execute()
			switch {
			case tc.expectErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.expectErr != "" && err == nil:
				t.Fatalf("expected an error mentioning %q, got none", tc.expectErr)
			case tc.expectErr != "" && !strings.Contains(err.Error(), tc.expectErr):
				t.Fatalf("expected error mentioning %q, got %v", tc.expectErr, err)
			}
		})
	}
}

// The env var is rejected only where it is actually used, so that a value left
// over in the environment cannot fail an unrelated `helm diff upgrade`.
func TestThreeWayMergeModeEnvVarOnlyAppliesToThreeWayMerge(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		env       string
		expectErr bool
	}{
		{name: "--three-way-merge", args: []string{"--three-way-merge"}, env: "local", expectErr: true},
		{name: "--take-ownership", args: []string{"--take-ownership"}, env: "local", expectErr: true},
		{name: "neither", env: "local", expectErr: false},
		{name: "valid value with --three-way-merge", args: []string{"--three-way-merge"}, env: "client", expectErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HELM_DIFF_THREE_WAY_MERGE_MODE", tc.env)

			chartDir := t.TempDir()
			setupFakeHelm(t, "capture_args", "", chartDir+"/args", "")

			cmd := newChartCommand()
			cmd.SetArgs(append([]string{"my-release", chartDir}, tc.args...))

			err := cmd.Execute()
			mentionsEnvVar := err != nil && strings.Contains(err.Error(), "HELM_DIFF_THREE_WAY_MERGE_MODE")

			// A run that gets past validation goes on to reach for the cluster,
			// which is not available here, so only the env var complaint itself
			// is meaningful - not whether the command as a whole succeeded.
			if mentionsEnvVar != tc.expectErr {
				t.Fatalf("expected the env var to be rejected=%v, got err=%v", tc.expectErr, err)
			}
		})
	}
}

// ownershipTestInfo returns a rendered ConfigMap backed by a fake API server
// that serves the given live objects by name. Fetching a name listed in
// mustNotGet fails the test.
func ownershipTestInfo(t *testing.T, name string, annotations map[string]interface{}, live map[string]string, mustNotGet map[string]bool) *resource.Info {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":        name,
			"namespace":   "default",
			"annotations": annotations,
		},
	}}
	client := &fake.RESTClient{
		NegotiatedSerializer: resource.UnstructuredPlusDefaultContentConfig().NegotiatedSerializer,
		Client: fake.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
			header := http.Header{"Content-Type": []string{"application/json"}}
			liveName := path.Base(req.URL.Path)
			if mustNotGet[liveName] {
				t.Errorf("checkOwnership fetched the live object of hook %q", liveName)
			}
			body, ok := live[liveName]
			if !ok {
				return &http.Response{StatusCode: http.StatusNotFound, Header: header, Body: io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}
	return &resource.Info{
		Client:    client,
		Namespace: "default",
		Name:      name,
		Object:    obj,
		Mapping: &meta.RESTMapping{
			Resource:         schema.GroupVersionResource{Version: "v1", Resource: "configmaps"},
			GroupVersionKind: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"},
			Scope:            meta.RESTScopeNamespace,
		},
	}
}

func TestCheckOwnershipSkipsHooks(t *testing.T) {
	live := map[string]string{
		// A live object without the hook annotation: the check has to rely on
		// the rendered object, like Helm does.
		"hook":      `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"hook","namespace":"default"}}`,
		"test-hook": `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test-hook","namespace":"default","annotations":{"helm.sh/hook":"test"}}}`,
		"unmanaged": `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"unmanaged","namespace":"default"}}`,
		"owned":     `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"owned","namespace":"default","annotations":{"meta.helm.sh/release-name":"rel","meta.helm.sh/release-namespace":"default"}}}`,
	}
	hooks := map[string]bool{"hook": true, "test-hook": true}
	resources := kube.ResourceList{
		ownershipTestInfo(t, "hook", map[string]interface{}{"helm.sh/hook": "pre-install,pre-upgrade"}, live, hooks),
		ownershipTestInfo(t, "test-hook", map[string]interface{}{"helm.sh/hook": "test"}, live, hooks),
		ownershipTestInfo(t, "unmanaged", nil, live, hooks),
		ownershipTestInfo(t, "owned", nil, live, hooks),
	}
	currentSpecs := make(map[string]*manifest.MappingResult)

	newOwnedReleases, err := checkOwnership(&diffCmd{release: "rel", namespaces: namespaces{namespace: "default"}}, resources, currentSpecs)
	if err != nil {
		t.Fatalf("checkOwnership returned an error: %v", err)
	}

	const unmanagedKey = "default, unmanaged, ConfigMap (v1)"
	if len(newOwnedReleases) != 1 {
		t.Fatalf("expected an ownership change for %q only, got %v", unmanagedKey, newOwnedReleases)
	}
	if got := newOwnedReleases[unmanagedKey]; got.OldRelease != "" || got.NewRelease != "default/rel" {
		t.Errorf("unexpected ownership change for %q: %+v", unmanagedKey, got)
	}
	if _, ok := currentSpecs[unmanagedKey]; !ok || len(currentSpecs) != 1 {
		t.Errorf("expected only %q in the current specs, got %v", unmanagedKey, currentSpecs)
	}
}

// The three-way merge has to know whether the upgrade applies client-side or
// server-side, because the two leave a custom resource the chart did not
// change in different states (#1117). This is Helm 4's own resolution of
// --server-side.
func TestUpgradeAppliesServerSide(t *testing.T) {
	cases := []struct {
		name        string
		isHelmV4    bool
		serverSide  string
		newInstall  bool
		applyMethod string
		want        bool
	}{
		{name: "helm 3 never applies server-side", isHelmV4: false, serverSide: envTrue, want: false},
		{name: "true is taken as given", isHelmV4: true, serverSide: envTrue, applyMethod: "csa", want: true},
		{name: "false is taken as given", isHelmV4: true, serverSide: envFalse, applyMethod: "ssa", want: false},
		{name: "auto keeps a server-side release server-side", isHelmV4: true, serverSide: serverSideAuto, applyMethod: "ssa", want: true},
		{name: "auto keeps a client-side release client-side", isHelmV4: true, serverSide: serverSideAuto, applyMethod: "csa", want: false},
		{name: "auto treats a release Helm 3 wrote as client-side", isHelmV4: true, serverSide: serverSideAuto, applyMethod: "", want: false},
		{name: "auto installs a new release server-side", isHelmV4: true, serverSide: serverSideAuto, newInstall: true, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, upgradeAppliesServerSide(tc.isHelmV4, tc.serverSide, tc.newInstall, tc.applyMethod))
		})
	}
}

// A server-side apply dry-run previews an upgrade that does nothing but apply
// (#1119). Helm does more than that until the release has been applied
// server-side once: it first hands the fields of its client-side patches to
// the apply manager.
func TestUpgradeOnlyApplies(t *testing.T) {
	cases := []struct {
		name        string
		newInstall  bool
		applyMethod string
		want        bool
	}{
		{name: "a server-side release is applied and nothing else", applyMethod: "ssa", want: true},
		{name: "a client-side release has its fields handed over first", applyMethod: "csa", want: false},
		{name: "so has a release Helm 3 wrote", applyMethod: "", want: false},
		{name: "and whatever an install adopts", newInstall: true, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, upgradeOnlyApplies(tc.newInstall, tc.applyMethod))
		})
	}
}

// Helm resolves --server-side=auto from the last revision, but upgrades the
// deployed one, and the two differ after an upgrade that failed.
func TestApplyMethods(t *testing.T) {
	revision := func(version int, status rcommon.Status, method string) *releasev1.Release {
		return &releasev1.Release{
			Name:        "demo",
			Namespace:   "default",
			Version:     version,
			Info:        &releasev1.Info{Status: status},
			ApplyMethod: method,
		}
	}
	cases := []struct {
		name        string
		revisions   []*releasev1.Release
		wantLast    string
		wantCurrent string
	}{
		{
			name: "the last revision is the deployed one",
			revisions: []*releasev1.Release{
				revision(1, rcommon.StatusSuperseded, "csa"),
				revision(2, rcommon.StatusDeployed, "ssa"),
			},
			wantLast:    "ssa",
			wantCurrent: "ssa",
		},
		{
			name: "a failed server-side upgrade leaves the client-side release in the cluster",
			revisions: []*releasev1.Release{
				revision(1, rcommon.StatusDeployed, "csa"),
				revision(2, rcommon.StatusFailed, "ssa"),
			},
			wantLast:    "ssa",
			wantCurrent: "csa",
		},
		{
			name: "a failed install is upgraded as it is",
			revisions: []*releasev1.Release{
				revision(1, rcommon.StatusFailed, "ssa"),
			},
			wantLast:    "ssa",
			wantCurrent: "ssa",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &action.Configuration{Releases: storage.Init(driver.NewMemory())}
			for _, r := range tc.revisions {
				require.NoError(t, cfg.Releases.Create(r))
			}

			last, current, err := applyMethods(cfg, "demo")
			require.NoError(t, err)
			require.Equal(t, tc.wantLast, last)
			require.Equal(t, tc.wantCurrent, current)
		})
	}

	_, _, err := applyMethods(&action.Configuration{Releases: storage.Init(driver.NewMemory())}, "missing")
	require.Error(t, err)
}
