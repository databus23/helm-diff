package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetailedExitCodeError(t *testing.T) {
	tests := []struct {
		name           string
		enabled        bool
		seenAnyChanges bool
		wantExitCode   int
	}{
		{name: "flag off and nothing changed", enabled: false, seenAnyChanges: false},
		{name: "flag off and a change seen", enabled: false, seenAnyChanges: true},
		{name: "flag on and nothing changed", enabled: true, seenAnyChanges: false},
		{name: "flag on and a change seen", enabled: true, seenAnyChanges: true, wantExitCode: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := detailedExitCodeError(tt.enabled, tt.seenAnyChanges)
			if tt.wantExitCode == 0 {
				require.NoError(t, err)
				return
			}

			var diffErr Error
			require.ErrorAs(t, err, &diffErr)
			require.Equal(t, tt.wantExitCode, diffErr.Code)
		})
	}
}
