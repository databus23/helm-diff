package diff

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/aryann/difflib"
	"github.com/mgutz/ansi"
	"github.com/stretchr/testify/require"
)

func TestLoadFromKey(t *testing.T) {
	keyToReportTemplateSpec := map[string]ReportTemplateSpec{
		"default, nginx, Deployment (apps)": {
			Namespace: "default",
			Name:      "nginx",
			Kind:      "Deployment",
			API:       "apps",
		},
		"default, probes.monitoring.coreos.com, CustomResourceDefinition (apiextensions.k8s.io)": {
			Namespace: "default",
			Name:      "probes.monitoring.coreos.com",
			Kind:      "CustomResourceDefinition",
			API:       "apiextensions.k8s.io",
		},
		"default, my-cert, Certificate (cert-manager.io/v1)": {
			Namespace: "default",
			Name:      "my-cert",
			Kind:      "Certificate",
			API:       "cert-manager.io/v1",
		},
		"default, kyverno:admission-controller, ClusterRole (rbac.authorization.k8s.io)": {
			Namespace: "default",
			Name:      "kyverno:admission-controller",
			Kind:      "ClusterRole",
			API:       "rbac.authorization.k8s.io",
		},
		"default, system:auth-delegator, ClusterRoleBinding (rbac.authorization.k8s.io)": {
			Namespace: "default",
			Name:      "system:auth-delegator",
			Kind:      "ClusterRoleBinding",
			API:       "rbac.authorization.k8s.io",
		},
	}

	for key, expectedTemplateSpec := range keyToReportTemplateSpec {
		templateSpec := &ReportTemplateSpec{}
		require.NoError(t, templateSpec.loadFromKey(key))
		require.Equal(t, expectedTemplateSpec, *templateSpec)
	}
}

func TestTemplateEntryComparison(t *testing.T) {
	tpl, err := newTemplate("entries").Parse(`{{range .}}{{if eq . (index $ 0)}}{{.}}{{end}}{{end}}`)
	require.NoError(t, err)
	report := &Report{Entries: []ReportEntry{
		{Key: "default, web, Deployment (apps)", ChangeType: changeTypeModify},
		{Key: "default, api, Service (v1)", ChangeType: changeTypeAdd},
	}}
	var output bytes.Buffer
	templateReportPrinter(tpl)(report, &output)
	require.Equal(t, "{default web Deployment apps MODIFY}\n", output.String())
}

func TestPrintDyffReport(t *testing.T) {
	report := &Report{
		Entries: []ReportEntry{
			{
				Key:        "default, nginx, Deployment (apps)",
				Kind:       "Deployment",
				ChangeType: "MODIFY",
				Diffs: []difflib.DiffRecord{
					{Payload: "apiVersion: apps/v1", Delta: difflib.Common},
					{Payload: "kind: Deployment", Delta: difflib.Common},
					{Payload: "metadata:", Delta: difflib.Common},
					{Payload: "  name: nginx", Delta: difflib.Common},
					{Payload: "spec:", Delta: difflib.Common},
					{Payload: "  replicas: 2", Delta: difflib.LeftOnly},
					{Payload: "  replicas: 3", Delta: difflib.RightOnly},
				},
			},
		},
	}

	var buf bytes.Buffer
	printDyffReport(report, &buf)

	output := buf.String()
	require.NotEmpty(t, output)
	require.Contains(t, output, "replicas", "Expected dyff output to mention replicas field")
	require.Contains(t, output, "- 2", "Expected dyff output to show original replicas value")
	require.Contains(t, output, "+ 3", "Expected dyff output to show updated replicas value")
}

func TestPrintDyffReportSingleChangeIncludesResourceIdentity(t *testing.T) {
	report := &Report{
		Entries: []ReportEntry{{
			Key:        "default, heat-trusts, Job (batch)",
			Kind:       "Job",
			ChangeType: "MODIFY",
			Diffs: []difflib.DiffRecord{
				{Payload: "apiVersion: batch/v1", Delta: difflib.Common},
				{Payload: "kind: Job", Delta: difflib.Common},
				{Payload: "metadata:", Delta: difflib.Common},
				{Payload: "  name: heat-trusts", Delta: difflib.Common},
				{Payload: "spec:", Delta: difflib.Common},
				{Payload: "  parallelism: 1", Delta: difflib.LeftOnly},
				{Payload: "  parallelism: 2", Delta: difflib.RightOnly},
			},
		}},
	}

	var buf bytes.Buffer
	printDyffReport(report, &buf)
	output := buf.String()
	require.True(t, strings.HasPrefix(output, "default, heat-trusts, Job (batch)\n"),
		"Expected the resource identity to lead the single-change dyff output")
	require.Equal(t, 1, strings.Count(output, "default, heat-trusts, Job (batch)"),
		"Expected the resource identity to be printed exactly once")
	require.Contains(t, output, "spec.parallelism")
	require.Contains(t, output, "- 1")
	require.Contains(t, output, "+ 2")
}

func TestPrintDyffReportSingleChangeWithSuppressedEntryIncludesResourceIdentity(t *testing.T) {
	suppressedEntry := ReportEntry{
		Key:        "default, heat-trusts-config, ConfigMap (v1)",
		Kind:       "ConfigMap",
		ChangeType: "MODIFY_SUPPRESSED",
	}
	changedEntry := ReportEntry{
		Key:        "default, heat-trusts, Job (batch)",
		Kind:       "Job",
		ChangeType: "MODIFY",
		Diffs: []difflib.DiffRecord{
			{Payload: "apiVersion: batch/v1", Delta: difflib.Common},
			{Payload: "kind: Job", Delta: difflib.Common},
			{Payload: "metadata:", Delta: difflib.Common},
			{Payload: "  name: heat-trusts", Delta: difflib.Common},
			{Payload: "spec:", Delta: difflib.Common},
			{Payload: "  parallelism: 1", Delta: difflib.LeftOnly},
			{Payload: "  parallelism: 2", Delta: difflib.RightOnly},
		},
	}

	report := &Report{Entries: []ReportEntry{suppressedEntry, changedEntry}}
	setupDyffReport(report)

	var buf bytes.Buffer
	printDyffReport(report, &buf)
	output := buf.String()
	require.True(t, strings.HasPrefix(output, "default, heat-trusts, Job (batch)\n"),
		"A fully suppressed entry yields an empty document that dyff drops, so the changed entry is still a single-document comparison and must lead the output with its identity")
	require.Contains(t, output, "spec.parallelism")
	require.Contains(t, output, "+ 2")
	require.Contains(t, output, "default, heat-trusts-config, ConfigMap (v1) has changed, but diff is empty after suppression.",
		"An entry without diff records is not given to dyff, so it must be named after the report like the diff output does")
}

func TestPrintDyffReportOnlySuppressedEntryStillNamesResource(t *testing.T) {
	report := &Report{
		Entries: []ReportEntry{{
			Key:        "default, heat-trusts-config, ConfigMap (v1)",
			Kind:       "ConfigMap",
			ChangeType: "MODIFY_SUPPRESSED",
		}},
	}

	var buf bytes.Buffer
	setupDyffReport(report)
	printDyffReport(report, &buf)
	output := buf.String()
	require.Contains(t, output, "default, heat-trusts-config, ConfigMap (v1) has changed, but diff is empty after suppression.",
		"Expected a sole fully suppressed entry to still name its resource, like the other output formats")
}

func TestPrintDyffReportWithAddAndRemove(t *testing.T) {
	report := &Report{
		Entries: []ReportEntry{
			{
				Key:        "default, old-app, Deployment (apps)",
				Kind:       "Deployment",
				ChangeType: "REMOVE",
				Diffs: []difflib.DiffRecord{
					{Payload: "apiVersion: apps/v1", Delta: difflib.LeftOnly},
					{Payload: "kind: Deployment", Delta: difflib.LeftOnly},
					{Payload: "metadata:", Delta: difflib.LeftOnly},
					{Payload: "  name: old-app", Delta: difflib.LeftOnly},
				},
			},
			{
				Key:        "default, new-app, Deployment (apps)",
				Kind:       "Deployment",
				ChangeType: "ADD",
				Diffs: []difflib.DiffRecord{
					{Payload: "apiVersion: apps/v1", Delta: difflib.RightOnly},
					{Payload: "kind: Deployment", Delta: difflib.RightOnly},
					{Payload: "metadata:", Delta: difflib.RightOnly},
					{Payload: "  name: new-app", Delta: difflib.RightOnly},
				},
			},
		},
	}

	var buf bytes.Buffer
	printDyffReport(report, &buf)

	output := buf.String()
	require.NotEmpty(t, output)
	require.Contains(t, output, "old-app", "Expected dyff output to show removed resource old-app")
	require.Contains(t, output, "new-app", "Expected dyff output to show added resource new-app")
}

func TestPrintDyffReportAddRemoveDiffersFromModify(t *testing.T) {
	addRemoveReport := &Report{
		findRenames: 1.0,
		Entries: []ReportEntry{
			{
				Key:        "default, old-app, Deployment (apps)",
				Kind:       "Deployment",
				ChangeType: "REMOVE",
				Diffs: []difflib.DiffRecord{
					{Payload: "apiVersion: apps/v1", Delta: difflib.LeftOnly},
					{Payload: "kind: Deployment", Delta: difflib.LeftOnly},
					{Payload: "metadata:", Delta: difflib.LeftOnly},
					{Payload: "  name: old-app", Delta: difflib.LeftOnly},
				},
			},
			{
				Key:        "default, new-app, Deployment (apps)",
				Kind:       "Deployment",
				ChangeType: "ADD",
				Diffs: []difflib.DiffRecord{
					{Payload: "apiVersion: apps/v1", Delta: difflib.RightOnly},
					{Payload: "kind: Deployment", Delta: difflib.RightOnly},
					{Payload: "metadata:", Delta: difflib.RightOnly},
					{Payload: "  name: new-app", Delta: difflib.RightOnly},
				},
			},
		},
	}

	modifyReport := &Report{
		findRenames: 1.0,
		Entries: []ReportEntry{
			{
				Key:        "default, app, Deployment (apps)",
				Kind:       "Deployment",
				ChangeType: "MODIFY",
				Diffs: []difflib.DiffRecord{
					{Payload: "apiVersion: apps/v1", Delta: difflib.Common},
					{Payload: "kind: Deployment", Delta: difflib.Common},
					{Payload: "metadata:", Delta: difflib.Common},
					{Payload: "  name: app", Delta: difflib.Common},
					{Payload: "  name: old-app", Delta: difflib.LeftOnly},
					{Payload: "  name: new-app", Delta: difflib.RightOnly},
				},
			},
		},
	}

	var addRemoveBuf bytes.Buffer
	printDyffReport(addRemoveReport, &addRemoveBuf)
	addRemoveOutput := addRemoveBuf.String()

	var modifyBuf bytes.Buffer
	printDyffReport(modifyReport, &modifyBuf)
	modifyOutput := modifyBuf.String()

	require.NotEqual(t, addRemoveOutput, modifyOutput,
		"ADD+REMOVE output should differ from MODIFY output to verify dyff does not merge them as a rename")
	require.Contains(t, addRemoveOutput, "old-app")
	require.Contains(t, addRemoveOutput, "new-app")
}

func TestPrintDyffReportRenameDetectionEnabledWithFindRenames(t *testing.T) {
	entries := []ReportEntry{
		{
			Key:        "default, old-app, Deployment (apps)",
			Kind:       "Deployment",
			ChangeType: "REMOVE",
			Diffs: []difflib.DiffRecord{
				{Payload: "apiVersion: apps/v1", Delta: difflib.LeftOnly},
				{Payload: "kind: Deployment", Delta: difflib.LeftOnly},
				{Payload: "metadata:", Delta: difflib.LeftOnly},
				{Payload: "  name: old-app", Delta: difflib.LeftOnly},
				{Payload: "spec:", Delta: difflib.LeftOnly},
				{Payload: "  replicas: 3", Delta: difflib.LeftOnly},
			},
		},
		{
			Key:        "default, new-app, Deployment (apps)",
			Kind:       "Deployment",
			ChangeType: "ADD",
			Diffs: []difflib.DiffRecord{
				{Payload: "apiVersion: apps/v1", Delta: difflib.RightOnly},
				{Payload: "kind: Deployment", Delta: difflib.RightOnly},
				{Payload: "metadata:", Delta: difflib.RightOnly},
				{Payload: "  name: new-app", Delta: difflib.RightOnly},
				{Payload: "spec:", Delta: difflib.RightOnly},
				{Payload: "  replicas: 3", Delta: difflib.RightOnly},
			},
		},
	}

	var noRenameBuf bytes.Buffer
	printDyffReport(&Report{findRenames: 0, Entries: entries}, &noRenameBuf)
	noRenameOutput := noRenameBuf.String()

	require.Contains(t, noRenameOutput, "one document removed",
		"Without findRenames, dyff should report a separate document removal")
	require.Contains(t, noRenameOutput, "one document added",
		"Without findRenames, dyff should report a separate document addition")

	var withRenameBuf bytes.Buffer
	printDyffReport(&Report{findRenames: 1.0, Entries: entries}, &withRenameBuf)
	withRenameOutput := withRenameBuf.String()

	require.NotContains(t, withRenameOutput, "one document removed",
		"With findRenames > 0, dyff should match documents as a rename, not report removal")
	require.Contains(t, withRenameOutput, "value change",
		"With findRenames > 0, dyff should show the matched rename as a value change")
}

func TestPrintDyffReportEmpty(t *testing.T) {
	report := &Report{
		Entries: []ReportEntry{},
	}

	var buf bytes.Buffer
	printDyffReport(report, &buf)

	output := buf.String()
	require.Equal(t, "\n", output)
}

func TestPrintDyffReportHidesSuppressedKinds(t *testing.T) {
	suppressedEntry := ReportEntry{
		Key:             "default, app-config, ConfigMap (v1)",
		SuppressedKinds: []string{"ConfigMap"},
		Kind:            "ConfigMap",
		ChangeType:      "MODIFY",
		Context:         -1,
		Diffs: []difflib.DiffRecord{
			{Payload: "apiVersion: v1", Delta: difflib.Common},
			{Payload: "kind: ConfigMap", Delta: difflib.Common},
			{Payload: "metadata:", Delta: difflib.Common},
			{Payload: "  name: app-config", Delta: difflib.Common},
			{Payload: "data:", Delta: difflib.Common},
			{Payload: "  password: old-value", Delta: difflib.LeftOnly},
			{Payload: "  password: new-value", Delta: difflib.RightOnly},
		},
	}
	changedEntry := ReportEntry{
		Key:             "default, nginx, Deployment (apps)",
		SuppressedKinds: []string{"ConfigMap"},
		Kind:            "Deployment",
		ChangeType:      "MODIFY",
		Context:         -1,
		Diffs: []difflib.DiffRecord{
			{Payload: "apiVersion: apps/v1", Delta: difflib.Common},
			{Payload: "kind: Deployment", Delta: difflib.Common},
			{Payload: "metadata:", Delta: difflib.Common},
			{Payload: "  name: nginx", Delta: difflib.Common},
			{Payload: "spec:", Delta: difflib.Common},
			{Payload: "  replicas: 2", Delta: difflib.LeftOnly},
			{Payload: "  replicas: 3", Delta: difflib.RightOnly},
		},
	}

	report := &Report{Entries: []ReportEntry{suppressedEntry, changedEntry}}
	setupDyffReport(report)

	var buf bytes.Buffer
	printDyffReport(report, &buf)
	output := buf.String()
	require.NotContains(t, output, "old-value", "The content of a suppressed kind must not be shown")
	require.NotContains(t, output, "new-value", "The content of a suppressed kind must not be shown")
	require.Contains(t, output, "Changes suppressed on sensitive content of type ConfigMap")
	require.Contains(t, output, "default, app-config, ConfigMap (v1) has changed:",
		"The suppressed entry must be named after the report with its change type")
	require.Equal(t, 1, strings.Count(output, "default, app-config, ConfigMap (v1)"),
		"The suppressed entry must be named exactly once")
	require.True(t, strings.HasPrefix(output, "default, nginx, Deployment (apps)\n"),
		"The only shown change must lead the output with its identity")
	require.Contains(t, output, "+ 3")
}

func TestPrintDyffReportNamesSuppressedEntryWithItsChangeType(t *testing.T) {
	removedEntry := ReportEntry{
		Key:             "default, db-credentials, Secret (v1)",
		SuppressedKinds: []string{"Secret"},
		Kind:            "Secret",
		ChangeType:      "REMOVE",
		Context:         -1,
		Diffs: []difflib.DiffRecord{
			{Payload: "apiVersion: v1", Delta: difflib.LeftOnly},
			{Payload: "kind: Secret", Delta: difflib.LeftOnly},
			{Payload: "metadata:", Delta: difflib.LeftOnly},
			{Payload: "  name: db-credentials", Delta: difflib.LeftOnly},
			{Payload: "data:", Delta: difflib.LeftOnly},
			{Payload: "  password: old-value", Delta: difflib.LeftOnly},
		},
	}
	changedEntry := ReportEntry{
		Key:             "default, nginx, Deployment (apps)",
		SuppressedKinds: []string{"Secret"},
		Kind:            "Deployment",
		ChangeType:      "MODIFY",
		Context:         -1,
		Diffs: []difflib.DiffRecord{
			{Payload: "apiVersion: apps/v1", Delta: difflib.Common},
			{Payload: "kind: Deployment", Delta: difflib.Common},
			{Payload: "metadata:", Delta: difflib.Common},
			{Payload: "  name: nginx", Delta: difflib.Common},
			{Payload: "spec:", Delta: difflib.Common},
			{Payload: "  replicas: 2", Delta: difflib.LeftOnly},
			{Payload: "  replicas: 3", Delta: difflib.RightOnly},
		},
	}

	report := &Report{Entries: []ReportEntry{removedEntry, changedEntry}}
	setupDyffReport(report)

	var buf bytes.Buffer
	printDyffReport(report, &buf)
	output := buf.String()
	require.NotContains(t, output, "old-value", "The content of a suppressed kind must not be shown")
	require.Contains(t, output, "Changes suppressed on sensitive content of type Secret")
	require.Contains(t, output, "default, db-credentials, Secret (v1) has been removed:",
		"A removed resource of a suppressed kind must still be reported as removed, like in the diff output")
}

// multilineConfigEntry returns a changed ConfigMap whose data value is a
// multiline string of 16 lines: line 9 changes its timeout, and the 8 lines
// before and after it stay the same. The text of line i is "line 0i", for
// example "line 04", so that it is not part of the text of another line.
func multilineConfigEntry() ReportEntry {
	diffs := []difflib.DiffRecord{
		{Payload: "apiVersion: v1", Delta: difflib.Common},
		{Payload: "kind: ConfigMap", Delta: difflib.Common},
		{Payload: "metadata:", Delta: difflib.Common},
		{Payload: "  name: app-config", Delta: difflib.Common},
		{Payload: "data:", Delta: difflib.Common},
		{Payload: "  config.yaml: |", Delta: difflib.Common},
	}
	line := func(i int) string { return fmt.Sprintf("    line %02d", i) }
	for i := 1; i <= 8; i++ {
		diffs = append(diffs, difflib.DiffRecord{Payload: line(i), Delta: difflib.Common})
	}
	diffs = append(diffs,
		difflib.DiffRecord{Payload: "    timeout: 30", Delta: difflib.LeftOnly},
		difflib.DiffRecord{Payload: "    timeout: 60", Delta: difflib.RightOnly})
	for i := 9; i <= 16; i++ {
		diffs = append(diffs, difflib.DiffRecord{Payload: line(i), Delta: difflib.Common})
	}
	return ReportEntry{
		Key:        "default, app-config, ConfigMap (v1)",
		Kind:       "ConfigMap",
		ChangeType: "MODIFY",
		Context:    -1,
		Diffs:      diffs,
	}
}

func TestPrintDyffReportPassesContextToMultilineValueChanges(t *testing.T) {
	// lines returns the texts of the lines in the given ranges, each given
	// as a first and a last line number, both included.
	lines := func(numbers ...int) (lines []string) {
		for i := 0; i < len(numbers); i += 2 {
			for n := numbers[i]; n <= numbers[i+1]; n++ {
				lines = append(lines, fmt.Sprintf("line %02d", n))
			}
		}
		return lines
	}

	tests := []struct {
		name string
		// The --context setting the report is generated with.
		context int
		// The unchanged lines dyff shows and hides around the changed line
		// inside the data value, and the number of places that name the
		// hidden lines.
		shown, hidden []string
		hiddenNamed   int
	}{
		{
			name:    "the default leaves the output as it is",
			context: -1,
			hidden:  lines(1, 16),
		},
		{
			name:    "no context hides every unchanged line",
			context: 0,
			hidden:  lines(1, 16),
		},
		{
			name:        "the context is the number of unchanged lines shown around the change",
			context:     3,
			shown:       lines(1, 3, 6, 11, 14, 16),
			hidden:      lines(4, 5, 12, 13),
			hiddenNamed: 2,
		},
		{
			name:    "a context that covers the whole value shows all lines",
			context: 8,
			shown:   lines(1, 16),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The entry carries the default context in every case: the context
			// shown is the one of the report, which is the --context setting.
			report := &Report{
				Entries:       []ReportEntry{multilineConfigEntry()},
				outputContext: test.context,
			}
			setupDyffReport(report)

			var buf bytes.Buffer
			printDyffReport(report, &buf)
			output := buf.String()

			require.Contains(t, output, "value change in multiline text")
			require.Contains(t, output, "timeout: 30")
			require.Contains(t, output, "timeout: 60")
			for _, line := range test.shown {
				require.Contains(t, output, line)
			}
			for _, line := range test.hidden {
				require.NotContains(t, output, line)
			}
			require.Equal(t, test.hiddenNamed, strings.Count(output, "unchanged)]"),
				"The lines hidden between the shown ones must be named")
		})
	}
}

func TestPrintDyffReportKeepsContextWithOwnershipChanges(t *testing.T) {
	// Ownership changes are entries without context, which the report lists
	// first. They must not decide the context of the resource changes.
	ownershipEntry := ReportEntry{
		Key:        "default, foobar, ConfigMap (v1)",
		ChangeType: changeTypeOwnership,
		Context:    0,
		Diffs: []difflib.DiffRecord{
			{Payload: "default/oldfoobar", Delta: difflib.LeftOnly},
			{Payload: "default/foobar", Delta: difflib.RightOnly},
		},
	}
	report := &Report{
		Entries:       []ReportEntry{ownershipEntry, multilineConfigEntry()},
		outputContext: 3,
	}
	setupDyffReport(report)

	var buf bytes.Buffer
	printDyffReport(report, &buf)
	output := buf.String()

	require.Contains(t, output, "line 03")
	require.NotContains(t, output, "line 04")
}

func TestPrintSimpleReportCountsFullySuppressedChanges(t *testing.T) {
	ansi.DisableColors(true)
	report := &Report{Entries: []ReportEntry{
		{Key: "default, heat-trusts-config, ConfigMap (v1)", Kind: "ConfigMap", ChangeType: changeTypeModifySuppressed},
		{Key: "default, heat-trusts, Job (batch)", Kind: "Job", ChangeType: changeTypeModify},
	}}
	setupSimpleReport(report)

	var buf bytes.Buffer
	printSimpleReport(report, &buf)
	require.Equal(t, `default, heat-trusts-config, ConfigMap (v1) has changed, but diff is empty after suppression.
default, heat-trusts, Job (batch) to be changed.
Plan: 0 to add, 2 to change, 0 to destroy, 0 to change ownership.
`, buf.String())
}
