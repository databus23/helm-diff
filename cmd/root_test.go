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
