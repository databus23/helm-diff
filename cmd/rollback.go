package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/databus23/helm-diff/v3/diff"
	"github.com/databus23/helm-diff/v3/manifest"
)

type rollback struct {
	release            string
	namespaces         // target namespace (-n/--namespace) and helm release storage namespace (--storage-namespace)
	kubeContext        string
	detailedExitCode   bool
	revisions          []string
	includeTests       bool
	normalizeManifests bool
	diff.Options
}

const rollbackCmdLongUsage = `
This command compares the latest manifest details of a named release
with specific revision values to rollback.
Like helm rollback, a revision of 0 means the previous revision.

It forecasts/visualizes changes, that a helm rollback could perform.
`

func rollbackCmd() *cobra.Command {
	diff := rollback{}
	rollbackCmd := &cobra.Command{
		Use:     "rollback [flags] [RELEASE] [REVISION]",
		Short:   "Show a diff explaining what a helm rollback could perform",
		Long:    rollbackCmdLongUsage,
		Example: "  helm diff rollback my-release 2",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Suppress the command usage on error. See #77 for more info
			cmd.SilenceUsage = true

			if v, _ := cmd.Flags().GetBool("version"); v {
				fmt.Println(Version)
				return nil
			}

			if err := checkArgsLength(len(args), "release name", "revision number"); err != nil {
				return err
			}

			ProcessDiffOptions(cmd.Flags(), &diff.Options)

			diff.release = args[0]
			diff.revisions = args[1:]

			return diff.backcastHelm3()
		},
	}

	addNamespaceFlags(rollbackCmd.Flags(), &diff.namespaces)
	rollbackCmd.Flags().BoolVar(&diff.detailedExitCode, "detailed-exitcode", false, "return a non-zero exit code when there are changes")
	rollbackCmd.Flags().BoolVar(&diff.includeTests, "include-tests", false, "enable the diffing of the helm test hooks")
	rollbackCmd.Flags().BoolVar(&diff.normalizeManifests, "normalize-manifests", false, "normalize manifests before running diff to exclude style differences from the output")
	rollbackCmd.Flags().StringVar(&diff.kubeContext, "kube-context", "", "name of the kubeconfig context to use")
	AddDiffOptions(rollbackCmd.Flags(), &diff.Options)

	rollbackCmd.SuggestionsMinimumDistance = 1

	return rollbackCmd
}

func (d *rollback) backcastHelm3() error {
	storageNs := d.storage()
	targetNs := d.namespace
	excludes := []string{manifest.Helm3TestHook, manifest.Helm2TestSuccessHook}
	if d.includeTests {
		excludes = []string{}
	}
	revision, err := parseRevision(d.revisions[0])
	if err != nil {
		return err
	}
	// Like helm rollback, a revision of 0 means the revision before the latest one.
	if revision == 0 {
		if revision, err = previousRevision(d.release, storageNs, d.kubeContext); err != nil {
			return err
		}
	}

	// get manifest of the latest release
	releaseResponse, err := getRelease(d.release, 0, storageNs, d.kubeContext)
	if err != nil {
		return err
	}

	// get manifest of the release to rollback
	revisionResponse, err := getRelease(d.release, revision, storageNs, d.kubeContext)
	if err != nil {
		return err
	}

	// create a diff between the current manifest and the version of the manifest that a user is intended to rollback
	oldSpecs := manifest.Parse(releaseResponse, targetNs, d.normalizeManifests, excludes...)
	newSpecs := manifest.Parse(revisionResponse, targetNs, d.normalizeManifests, excludes...)
	releaseResponse = nil  //nolint:ineffassign // nil to allow GC to reclaim raw bytes before diff computation
	revisionResponse = nil //nolint:ineffassign // nil to allow GC to reclaim raw bytes before diff computation

	seenAnyChanges := diff.Manifests(
		oldSpecs,
		newSpecs,
		&d.Options,
		os.Stdout)

	if d.detailedExitCode && seenAnyChanges {
		return Error{
			error: errors.New("identified at least one change, exiting with non-zero exit code (detailed-exitcode parameter enabled)"),
			Code:  2,
		}
	}

	return nil
}

// previousRevision returns the revision helm rollback rolls back to when it is
// asked for revision 0: the one before the latest revision of the release.
func previousRevision(release, namespace, kubeContext string) (int, error) {
	latest, err := getLatestRevision(release, namespace, kubeContext)
	if err != nil {
		return 0, err
	}
	if latest < 2 {
		return 0, fmt.Errorf("release %s has no revision before revision %d to roll back to", release, latest)
	}
	return latest - 1, nil
}
