package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReleaseCommand_DifferentCharts(t *testing.T) {
	setupFakeHelm(t, "capture_args", "", "", "")
	t.Setenv("HELM_DIFF_FAKE_GET_ALL_OUTPUT", "chart-of-{release}")

	cmd := releaseCmd()
	cmd.SetArgs([]string{"first", "second", "--detailed-exitcode"})
	err := cmd.Execute()

	require.ErrorContains(t, err, `two different charts "chart-of-first" and "chart-of-second"`)
	// Exit code 2 means changes were seen, and nothing was compared here.
	var cmdErr Error
	require.NotErrorAs(t, err, &cmdErr)
}
