package cmd

import (
	"io"
	"testing"

	"github.com/gonvenience/bunt"
	"github.com/mgutz/ansi"
	"github.com/stretchr/testify/require"
)

func TestColorFlag(t *testing.T) {
	resetColors := func() {
		ansi.DisableColors(false)
		bunt.SetColorSettings(bunt.AUTO, bunt.AUTO)
	}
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
