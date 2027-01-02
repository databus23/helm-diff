package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/stretchr/testify/require"
)

func shouldRunFakeHelm() bool {
	if os.Getenv("HELM_DIFF_FAKE_HELM") != "1" {
		return false
	}
	if len(os.Args) < 2 {
		return false
	}
	return !strings.HasPrefix(os.Args[1], "-test.")
}

// printFakeHelmVersion prints helm version build info, so that the version
// checks in cmd (see getHelmVersion) work against the fake helm.
// The version output can be overridden via HELM_DIFF_FAKE_VERSION_OUTPUT.
func printFakeHelmVersion() {
	if v := os.Getenv("HELM_DIFF_FAKE_VERSION_OUTPUT"); v != "" {
		fmt.Print(v)
		return
	}
	fmt.Println(`version.BuildInfo{Version:"v3.18.0"}`)
}

// printFakeHelmOutput prints the output for a fake helm invocation.
// A `helm version` call prints helm version build info; a `helm get values`
// call prints HELM_DIFF_FAKE_VALUES_OUTPUT if that is set; a `helm get all`
// call prints HELM_DIFF_FAKE_GET_ALL_OUTPUT if that is set; any other
// invocation prints HELM_DIFF_FAKE_OUTPUT.
func printFakeHelmOutput() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		printFakeHelmVersion()
		return
	}
	if v, ok := os.LookupEnv("HELM_DIFF_FAKE_VALUES_OUTPUT"); ok && len(os.Args) > 2 && os.Args[1] == "get" && os.Args[2] == "values" {
		fmt.Print(v)
		return
	}
	if v, ok := os.LookupEnv("HELM_DIFF_FAKE_GET_ALL_OUTPUT"); ok && len(os.Args) > 2 && os.Args[1] == "get" && os.Args[2] == "all" {
		fmt.Print(v)
		return
	}
	fmt.Print(os.Getenv("HELM_DIFF_FAKE_OUTPUT"))
}

func printFakeHelmDualOutput(index int) error {
	manifest := os.Getenv(fmt.Sprintf("HELM_DIFF_FAKE_OUTPUT_%d", index))
	if len(os.Args) < 3 || os.Args[1] != "get" || os.Args[2] != "all" {
		fmt.Print(manifest)
		return nil
	}
	templateIndex := slices.Index(os.Args, "--template")
	if templateIndex < 0 || templateIndex+1 == len(os.Args) {
		return fmt.Errorf("fake helm get all requires a template")
	}

	data := struct {
		Release struct {
			Manifest string
			Hooks    []revisionTestHook
		}
	}{}
	data.Release.Manifest = manifest
	if hooks, ok := os.LookupEnv(fmt.Sprintf("HELM_DIFF_FAKE_HOOKS_%d", index)); ok {
		if err := json.Unmarshal([]byte(hooks), &data.Release.Hooks); err != nil {
			return err
		}
	}
	rendered, err := template.New("get-all").Parse(os.Args[templateIndex+1])
	if err != nil {
		return err
	}
	return rendered.Execute(os.Stdout, data)
}

func TestMain(m *testing.M) {
	if shouldRunFakeHelm() {
		mode := os.Getenv("HELM_DIFF_FAKE_HELM_MODE")
		switch mode {
		case "error":
			fmt.Fprintln(os.Stderr, "error: chart not found")
			os.Exit(1)
		case "dual":
			countFile := os.Getenv("HELM_DIFF_FAKE_COUNT_FILE")
			data, err := os.ReadFile(countFile)
			if err != nil && !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "failed to read count file %q: %v\n", countFile, err)
				os.Exit(1)
			}
			count := 0
			if len(data) > 0 {
				if _, err := fmt.Sscanf(string(data), "%d", &count); err != nil {
					fmt.Fprintf(os.Stderr, "failed to parse count from %q: %v\n", string(data), err)
					os.Exit(1)
				}
			}
			count++
			if err := os.WriteFile(countFile, []byte(fmt.Sprintf("%d", count)), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "failed to write count file %q: %v\n", countFile, err)
				os.Exit(1)
			}
			index := 2
			if count == 1 {
				index = 1
			}
			if err := printFakeHelmDualOutput(index); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		case "capture_args", "unreleased", "dependency_error":
			argsFile := os.Getenv("HELM_DIFF_FAKE_ARGS_FILE")
			if argsFile != "" {
				f, err := os.OpenFile(argsFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
				if err == nil {
					_, _ = fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
					_ = f.Close()
				}
			}
			// "unreleased" captures the args like "capture_args", but every
			// `helm get` fails the way helm does when the release does not exist.
			if mode == "unreleased" && len(os.Args) > 1 && os.Args[1] == "get" {
				fmt.Fprintln(os.Stderr, "Error: release: not found")
				os.Exit(1)
			}
			// "dependency_error" captures the args like "capture_args", but
			// `helm dependency update` fails the way helm does when the chart is
			// not an unpacked chart in the local file system.
			if mode == "dependency_error" && len(os.Args) > 2 && os.Args[1] == "dependency" && os.Args[2] == "update" {
				fmt.Fprintln(os.Stderr, "Error: only unpacked charts can be updated")
				os.Exit(1)
			}
			printFakeHelmOutput()
		default:
			printFakeHelmOutput()
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestFakeHelmVersionOutput(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	t.Run("custom version output via HELM_DIFF_FAKE_VERSION_OUTPUT", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "default")
		t.Setenv("HELM_DIFF_FAKE_VERSION_OUTPUT", `version.BuildInfo{Version:"v3.99.0"}`)

		out, err := exec.Command(exe, "version").CombinedOutput()
		require.NoError(t, err)
		require.Equal(t, `version.BuildInfo{Version:"v3.99.0"}`, string(out))
	})

	t.Run("default version build info", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "capture_args")

		out, err := exec.Command(exe, "version").CombinedOutput()
		require.NoError(t, err)
		require.Equal(t, "version.BuildInfo{Version:\"v3.18.0\"}\n", string(out))
	})

	t.Run("non-version invocations print HELM_DIFF_FAKE_OUTPUT", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "default")
		t.Setenv("HELM_DIFF_FAKE_OUTPUT", "manifest-output")

		out, err := exec.Command(exe, "get", "manifest").CombinedOutput()
		require.NoError(t, err)
		require.Equal(t, "manifest-output", string(out))
	})

	t.Run("get values prints HELM_DIFF_FAKE_VALUES_OUTPUT when set", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "default")
		t.Setenv("HELM_DIFF_FAKE_VALUES_OUTPUT", "user: value\n")
		t.Setenv("HELM_DIFF_FAKE_OUTPUT", "manifest-output")

		out, err := exec.Command(exe, "get", "values", "my-release").CombinedOutput()
		require.NoError(t, err)
		require.Equal(t, "user: value\n", string(out))
	})

	t.Run("get values prints empty output when HELM_DIFF_FAKE_VALUES_OUTPUT is set but empty", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "default")
		t.Setenv("HELM_DIFF_FAKE_VALUES_OUTPUT", "")
		t.Setenv("HELM_DIFF_FAKE_OUTPUT", "manifest-output")

		out, err := exec.Command(exe, "get", "values", "my-release").CombinedOutput()
		require.NoError(t, err)
		require.Empty(t, out)
	})

	t.Run("get all prints HELM_DIFF_FAKE_GET_ALL_OUTPUT when set", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "default")
		t.Setenv("HELM_DIFF_FAKE_GET_ALL_OUTPUT", "5\n")
		t.Setenv("HELM_DIFF_FAKE_OUTPUT", "manifest-output")

		out, err := exec.Command(exe, "get", "all", "my-release", "--template", "{{.Release.Version}}").CombinedOutput()
		require.NoError(t, err)
		require.Equal(t, "5\n", string(out))
	})

	t.Run("dependency_error fails helm dependency update on stderr", func(t *testing.T) {
		t.Setenv("HELM_DIFF_FAKE_HELM", "1")
		t.Setenv("HELM_DIFF_FAKE_HELM_MODE", "dependency_error")
		t.Setenv("HELM_DIFF_FAKE_OUTPUT", "manifest-output")

		out, err := exec.Command(exe, "dependency", "update", "my-chart").CombinedOutput()
		require.Error(t, err)
		require.Equal(t, "Error: only unpacked charts can be updated\n", string(out))

		// Any other invocation behaves like in the "capture_args" mode.
		out, err = exec.Command(exe, "get", "manifest", "my-release").CombinedOutput()
		require.NoError(t, err)
		require.Equal(t, "manifest-output", string(out))
	})
}
