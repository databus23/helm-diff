package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// expectDetailedExitCode fails the test unless err is the Error that
// --detailed-exitcode turns a seen change into.
func expectDetailedExitCode(t *testing.T, err error) {
	t.Helper()
	var diffErr Error
	require.ErrorAs(t, err, &diffErr, "expected the Error that --detailed-exitcode returns on a seen change")
	require.Equal(t, 2, diffErr.Code)
}

func TestDetailedExitCodeError(t *testing.T) {
	tests := []struct {
		name           string
		enabled        bool
		seenAnyChanges bool
		wantErr        bool
	}{
		{name: "flag off and nothing changed", enabled: false, seenAnyChanges: false},
		{name: "flag off and a change seen", enabled: false, seenAnyChanges: true},
		{name: "flag on and nothing changed", enabled: true, seenAnyChanges: false},
		{name: "flag on and a change seen", enabled: true, seenAnyChanges: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := detailedExitCodeError(tt.enabled, tt.seenAnyChanges)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			expectDetailedExitCode(t, err)
		})
	}
}
