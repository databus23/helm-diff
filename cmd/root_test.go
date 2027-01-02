package cmd

import (
	"io"
	"testing"

	"github.com/gonvenience/bunt"
	"github.com/mgutz/ansi"
	"github.com/stretchr/testify/require"
)

// resetColors restores the defaults of the color libraries, which the tests
// change as a side effect of running the command.
func resetColors() {
	ansi.DisableColors(false)
	bunt.SetColorSettings(bunt.AUTO, bunt.AUTO)
}

func TestColorFlag(t *testing.T) {
	t.Cleanup(resetColors)

	for _, tt := range []struct {
		arg     string
		colored bool
	}{
		{arg: "--color", colored: true},
		{arg: "--color=true", colored: true},
		{arg: "--color=false", colored: false},
		// Helm 4 passes its own --color flag on to the plugin.
		{arg: "--color=always", colored: true},
		{arg: "--color=never", colored: false},
		// The captured stdout is not a terminal.
		{arg: "--color=auto", colored: false},
	} {
		t.Run(tt.arg, func(t *testing.T) {
			resetColors()

			cmd := New()
			cmd.SetArgs([]string{"version", tt.arg})
			var err error
			_, captureErr := captureStdout(func() { err = cmd.Execute() })
			require.NoError(t, captureErr)
			require.NoError(t, err)

			require.Equal(t, tt.colored, ansi.Color("x", "red") != "x")
			require.Equal(t, tt.colored, bunt.UseColors())
		})
	}

	t.Run("invalid value", func(t *testing.T) {
		cmd := New()
		cmd.SetArgs([]string{"version", "--color=sometimes"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		require.ErrorContains(t, cmd.Execute(), `invalid argument "sometimes" for "--color" flag`)
	})
}

func TestColorOnTerminal(t *testing.T) {
	isTerminal := stdoutIsTerminal
	t.Cleanup(func() {
		stdoutIsTerminal = isTerminal
		resetColors()
	})

	for _, tt := range []struct {
		name      string
		terminal  bool
		term      string
		colorterm string
		args      []string
		colored   bool
		trueColor bool
	}{
		// In the automatic case, bunt only uses true color when COLORTERM says
		// that the terminal supports it. An explicit --color assumes it.
		{name: "terminal", terminal: true, term: "xterm", colored: true},
		{name: "terminal with true color", terminal: true, term: "xterm", colorterm: "truecolor", colored: true, trueColor: true},
		{name: "terminal with --color=auto", terminal: true, term: "xterm", args: []string{"--color=auto"}, colored: true},
		{name: "terminal with --no-color", terminal: true, term: "xterm", args: []string{"--no-color"}, colored: false},
		{name: "dumb terminal", terminal: true, term: "dumb", colored: false},
		{name: "no terminal", terminal: false, term: "xterm", colored: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetColors()
			t.Setenv("HELM_DIFF_COLOR", "")
			t.Setenv("TERM", tt.term)
			t.Setenv("COLORTERM", tt.colorterm)
			stdoutIsTerminal = func() bool { return tt.terminal }

			cmd := New()
			cmd.SetArgs(append([]string{"version"}, tt.args...))
			var err error
			_, captureErr := captureStdout(func() { err = cmd.Execute() })
			require.NoError(t, captureErr)
			require.NoError(t, err)

			// The diff output is colored by ansi, the dyff output by bunt.
			require.Equal(t, tt.colored, ansi.Color("x", "red") != "x", "ansi")
			require.Equal(t, tt.colored, bunt.UseColors(), "bunt")
			require.Equal(t, tt.trueColor, bunt.UseTrueColor(), "true color")
		})
	}
}

func TestDiffOptionEnvVarsOnCommands(t *testing.T) {
	t.Cleanup(resetColors)

	secret := func(password string) string {
		return `---
# Source: chart/templates/secret.yaml
apiVersion: v1
kind: Secret
metadata:
  name: credentials
stringData:
  password: ` + password + "\n"
	}
	run := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		cmd := New()
		cmd.SetArgs(args)
		cmd.SetErr(io.Discard)
		var err error
		out, captureErr := captureStdout(func() { err = cmd.Execute() })
		require.NoError(t, captureErr)
		return out, err
	}
	const (
		redacted   = "password:"
		suppressed = "Changes suppressed on sensitive content of type Secret"
	)

	t.Run("local", func(t *testing.T) {
		args := []string{"local", t.TempDir(), t.TempDir(), "--detailed-exitcode"}

		t.Setenv("HELM_DIFF_SUPPRESS_SECRETS", "")
		setupFakeHelmDual(t, secret("old"), secret("newer"))
		out, err := run(t, args...)
		require.Contains(t, out, redacted)
		require.NotContains(t, out, suppressed)
		var cmdErr Error
		require.ErrorAs(t, err, &cmdErr)
		require.Equal(t, 2, cmdErr.Code)

		// The variable hides the change, but it still counts as one.
		t.Setenv("HELM_DIFF_SUPPRESS_SECRETS", "true")
		setupFakeHelmDual(t, secret("old"), secret("newer"))
		out, err = run(t, args...)
		require.NotContains(t, out, redacted)
		require.Contains(t, out, suppressed)
		require.ErrorAs(t, err, &cmdErr)
		require.Equal(t, 2, cmdErr.Code)
	})

	t.Run("invalid value", func(t *testing.T) {
		t.Setenv("HELM_DIFF_SUPPRESS_SECRETS", "yes")
		argsFile := t.TempDir() + "/args"
		setupFakeHelm(t, "capture_args", "", argsFile, "")

		for _, args := range [][]string{
			{"my-release", "chart"}, // the deprecated root command
			{"upgrade", "my-release", "chart"},
			{"release", "release1", "release2"},
			{"revision", "my-release", "1"},
			{"rollback", "my-release", "1"},
			{"local", "chart1", "chart2"},
		} {
			out, err := run(t, args...)
			require.ErrorContains(t, err, `env var "HELM_DIFF_SUPPRESS_SECRETS"`, args)
			require.Empty(t, out, args)
		}
		require.NoFileExists(t, argsFile, "helm must not be called")

		// The version command has no such flag.
		_, err := run(t, "version")
		require.NoError(t, err)
	})
}
