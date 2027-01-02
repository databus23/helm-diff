package cmd

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/databus23/helm-diff/v3/diff"
)

func processedOptions(t *testing.T, args ...string) diff.Options {
	t.Helper()

	var o diff.Options
	f := pflag.NewFlagSet("test", pflag.ContinueOnError)
	AddDiffOptions(f, &o)
	require.NoError(t, f.Parse(args))
	require.NoError(t, applyDiffOptionEnvVars(f))
	ProcessDiffOptions(f, &o)

	return o
}

func TestProcessDiffOptionsSuppressSecrets(t *testing.T) {
	o := processedOptions(t, "--suppress-secrets")
	require.Contains(t, o.SuppressedKinds, "Secret")
}

func TestAddDiffOptionsOutputUsage(t *testing.T) {
	var o diff.Options
	f := pflag.NewFlagSet("test", pflag.ContinueOnError)
	AddDiffOptions(f, &o)

	// --output selects one of the built-in renderers; --diff-tool is the only
	// way to select an external tool.
	require.Contains(t, f.Lookup("output").Usage,
		"diff, simple, template, json, structured, dyff")
	require.Equal(t, "diff", f.Lookup("output").DefValue)
}

func TestProcessDiffOptionsDiffTool(t *testing.T) {
	t.Run("no external diff by default", func(t *testing.T) {
		t.Setenv(diff.DiffToolEnvVar, "")
		o := processedOptions(t)
		require.Equal(t, "diff", o.OutputFormat)
		require.Empty(t, o.DiffToolCommand)
		require.False(t, o.DiffTool())
	})

	t.Run("--diff-tool enables the external tool", func(t *testing.T) {
		t.Setenv(diff.DiffToolEnvVar, "")
		o := processedOptions(t, "--diff-tool", "difft")
		require.Equal(t, "difft", o.DiffToolCommand)
		require.True(t, o.DiffTool())
	})

	t.Run("HELM_DIFF_TOOL enables the external tool", func(t *testing.T) {
		t.Setenv(diff.DiffToolEnvVar, "colordiff -u")
		o := processedOptions(t)
		require.True(t, o.DiffTool())
	})

	t.Run("the external tool overrides an explicit --output", func(t *testing.T) {
		t.Setenv(diff.DiffToolEnvVar, "")
		o := processedOptions(t, "--diff-tool", "difft", "--output", "json")
		require.Equal(t, "json", o.OutputFormat, "--output keeps its value")
		require.True(t, o.DiffTool(), "but the external tool takes precedence")
	})

	t.Run("an explicit --output wins over HELM_DIFF_TOOL", func(t *testing.T) {
		t.Setenv(diff.DiffToolEnvVar, "colordiff -u")
		o := processedOptions(t, "--output", "json")
		require.False(t, o.DiffTool(),
			"a script explicitly asking for --output json must not be surprised by an inherited environment variable")
	})

	t.Run("an explicitly empty --diff-tool disables HELM_DIFF_TOOL", func(t *testing.T) {
		t.Setenv(diff.DiffToolEnvVar, "colordiff -u")
		o := processedOptions(t, "--diff-tool", "", "--output", "simple")
		require.False(t, o.DiffTool(), "an explicitly empty --diff-tool is an explicit opt-out")
		require.Equal(t, "simple", o.OutputFormat, "the built-in renderer is used")
	})
}

func TestDiffOptionEnvVars(t *testing.T) {
	for _, v := range diffOptionEnvVars {
		t.Setenv(v.env, "")
	}

	for _, tt := range []struct {
		name string
		env  map[string]string
		args []string
		// The expected options. The zero values are the defaults.
		findRenames     float32
		stripTrailingCR bool
		suppressedKinds []string
	}{
		{name: "nothing set"},
		{
			name: "blank variables count as unset",
			env: map[string]string{
				"HELM_DIFF_FIND_RENAMES":      " ",
				"HELM_DIFF_STRIP_TRAILING_CR": " ",
				"HELM_DIFF_SUPPRESS":          " , ",
				"HELM_DIFF_SUPPRESS_SECRETS":  " ",
			},
		},
		{
			name:        "HELM_DIFF_FIND_RENAMES",
			env:         map[string]string{"HELM_DIFF_FIND_RENAMES": "0.5"},
			findRenames: 0.5,
		},
		{
			name: "--find-renames wins over the variable",
			env:  map[string]string{"HELM_DIFF_FIND_RENAMES": "0.5"},
			args: []string{"--find-renames=0"},
		},
		{
			name:            "HELM_DIFF_STRIP_TRAILING_CR",
			env:             map[string]string{"HELM_DIFF_STRIP_TRAILING_CR": "true"},
			stripTrailingCR: true,
		},
		{
			name: "--strip-trailing-cr=false wins over the variable",
			env:  map[string]string{"HELM_DIFF_STRIP_TRAILING_CR": "true"},
			args: []string{"--strip-trailing-cr=false"},
		},
		{
			name:            "HELM_DIFF_SUPPRESS with spaces and a trailing comma",
			env:             map[string]string{"HELM_DIFF_SUPPRESS": "Deployment, Service,"},
			suppressedKinds: []string{"Deployment", "Service"},
		},
		{
			name:            "--suppress replaces the kinds of the variable",
			env:             map[string]string{"HELM_DIFF_SUPPRESS": "Deployment,Service"},
			args:            []string{"--suppress", "ConfigMap"},
			suppressedKinds: []string{"ConfigMap"},
		},
		{
			name:            "HELM_DIFF_SUPPRESS_SECRETS",
			env:             map[string]string{"HELM_DIFF_SUPPRESS_SECRETS": "true"},
			suppressedKinds: []string{"Secret"},
		},
		{
			name: "HELM_DIFF_SUPPRESS_SECRETS=false",
			env:  map[string]string{"HELM_DIFF_SUPPRESS_SECRETS": "false"},
		},
		{
			name: "--suppress-secrets=false wins over the variable",
			env:  map[string]string{"HELM_DIFF_SUPPRESS_SECRETS": "true"},
			args: []string{"--suppress-secrets=false"},
		},
		{
			name:            "--suppress does not turn off HELM_DIFF_SUPPRESS_SECRETS",
			env:             map[string]string{"HELM_DIFF_SUPPRESS_SECRETS": "true"},
			args:            []string{"--suppress", "Service"},
			suppressedKinds: []string{"Service", "Secret"},
		},
		{
			name: "an invalid variable is not read when the flag is given",
			env:  map[string]string{"HELM_DIFF_SUPPRESS_SECRETS": "yes"},
			args: []string{"--suppress-secrets=false"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for env, value := range tt.env {
				t.Setenv(env, value)
			}

			o := processedOptions(t, tt.args...)
			require.InDelta(t, tt.findRenames, o.FindRenames, 0)
			require.Equal(t, tt.stripTrailingCR, o.StripTrailingCR)
			require.ElementsMatch(t, tt.suppressedKinds, o.SuppressedKinds)
		})
	}

	for env, value := range map[string]string{
		"HELM_DIFF_FIND_RENAMES":      "half",
		"HELM_DIFF_STRIP_TRAILING_CR": "on",
		"HELM_DIFF_SUPPRESS_SECRETS":  "yes",
	} {
		t.Run("invalid "+env, func(t *testing.T) {
			t.Setenv(env, value)

			var o diff.Options
			f := pflag.NewFlagSet("test", pflag.ContinueOnError)
			AddDiffOptions(f, &o)
			err := applyDiffOptionEnvVars(f)
			require.ErrorContains(t, err, env)
			require.ErrorContains(t, err, value)
		})
	}
}
