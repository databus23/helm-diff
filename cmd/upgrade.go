package cmd

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/kube"
	helmrelease "helm.sh/helm/v4/pkg/release"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/cli-runtime/pkg/resource"

	"github.com/databus23/helm-diff/v3/diff"
	"github.com/databus23/helm-diff/v3/manifest"
)

var (
	validDryRunValues   = []string{dryRunServer, dryRunNoOptDefVal, envTrue, envFalse}
	validServerSideVals = []string{envTrue, envFalse, serverSideAuto}
)

const (
	dryRunNoOptDefVal = "client"
	dryRunNone        = "none"
	dryRunServer      = "server"
	envTrue           = "true"
	envFalse          = "false"
	serverSideAuto    = "auto"
)

type diffCmd struct {
	release                  string
	chart                    string
	chartVersion             string
	chartRepo                string
	detailedExitCode         bool
	devel                    bool
	disableValidation        bool
	disableOpenAPIValidation bool
	enableDNS                bool
	SkipSchemaValidation     bool
	namespaces               // target namespace (-n/--namespace) and helm release storage namespace (--storage-namespace)
	valueFiles               valueFiles
	values                   []string
	stringValues             []string
	stringLiteralValues      []string
	jsonValues               []string
	fileValues               []string
	reuseValues              bool
	resetValues              bool
	resetThenReuseValues     bool
	allowUnreleased          bool
	dependencyUpdate         bool
	noHooks                  bool
	includeTests             bool
	includeCRDs              bool
	postRenderer             string
	postRendererArgs         []string
	insecureSkipTLSVerify    bool
	install                  bool
	normalizeManifests       bool
	takeOwnership            bool
	threeWayMerge            bool
	threeWayMergeMode        string
	serverSide               string
	forceConflicts           bool
	extraAPIs                []string
	kubeVersion              string
	useUpgradeDryRun         bool
	revision                 int // 0 = newest, which is what helm returns by default.
	diff.Options

	// dryRunMode can take the following values:
	// - "none": no dry run is performed
	// - "client": dry run is performed without remote cluster access
	// - "server": dry run is performed with remote cluster access
	// - "true": same as "client"
	// - "false": same as "none"
	dryRunMode  string
	kubeContext string
}

func (d *diffCmd) isAllowUnreleased() bool {
	// helm update --install is effectively the same as helm-diff's --allow-unreleased option,
	// support both so that helm diff plugin can be applied on the same command
	// https://github.com/databus23/helm-diff/issues/108
	return d.allowUnreleased || d.install
}

// clusterAccessAllowed returns true if the diff command is allowed to access the cluster at some degree.
//
// helm-diff basically have 2 modes of operation:
// 1. without cluster access at all when --dry-run=true or --dry-run=client is specified.
// 2. with cluster access when --dry-run is unspecified, false, or server.
//
// clusterAccessAllowed returns true when the mode is either 2 or 3.
//
// If false, helm-diff should not access the cluster at all.
// More concretely:
// - It shouldn't pass --validate to helm-template because it requires cluster access.
// - It shouldn't get the current release manifest using helm-get-manifest because it requires cluster access.
// - It shouldn't get the current release hooks using helm-get-hooks because it requires cluster access.
// - It shouldn't get the current release values using helm-get-values because it requires cluster access.
//
// See also https://github.com/helm/helm/pull/9426#discussion_r1181397259
func (d *diffCmd) clusterAccessAllowed() bool {
	return d.dryRunMode == dryRunNone || d.dryRunMode == envFalse || d.dryRunMode == dryRunServer
}

// validateRevision checks the --revision flag, which is only meaningful when the
// flag was set and helm-diff is allowed to read the release from the cluster.
func (d *diffCmd) validateRevision(changed bool) error {
	if !changed {
		return nil
	}
	if d.revision < 1 {
		return fmt.Errorf("flag %q must be a positive revision number, but got %d", "revision", d.revision)
	}
	if !d.clusterAccessAllowed() {
		return fmt.Errorf("flag %q requires cluster access, so it cannot be used with --dry-run=%s", "revision", d.dryRunMode)
	}
	return nil
}

const globalUsage = `Show a diff explaining what a helm upgrade would change.

This fetches the currently deployed version of a release
and compares it to a chart plus values.
This can be used to visualize what changes a helm upgrade will
perform.
`

func newChartCommand() *cobra.Command {
	diff := diffCmd{}
	unknownFlags := os.Getenv("HELM_DIFF_IGNORE_UNKNOWN_FLAGS") == envTrue

	cmd := &cobra.Command{
		Use:   "upgrade [flags] [RELEASE] [CHART]",
		Short: "Show a diff explaining what a helm upgrade would change.",
		Long:  globalUsage,
		Example: strings.Join([]string{
			"  helm diff upgrade my-release stable/postgresql --values values.yaml",
			"",
			"  # Set HELM_DIFF_IGNORE_UNKNOWN_FLAGS=true to ignore unknown flags",
			"  # It's useful when you're using `helm-diff` in a `helm upgrade` wrapper.",
			"  # See https://github.com/databus23/helm-diff/issues/278 for more information.",
			"  HELM_DIFF_IGNORE_UNKNOWN_FLAGS=true helm diff upgrade my-release stable/postgres --wait",
			"",
			"  # Set HELM_DIFF_USE_UPGRADE_DRY_RUN=true to",
			"  # use `helm upgrade --dry-run` instead of `helm template` to render manifests from the chart.",
			"  # See https://github.com/databus23/helm-diff/issues/253 for more information.",
			"  HELM_DIFF_USE_UPGRADE_DRY_RUN=true helm diff upgrade my-release datadog/datadog",
			"",
			"  # Set HELM_DIFF_THREE_WAY_MERGE=true to",
			"  # enable the three-way-merge on diff.",
			"  # This is equivalent to specifying the --three-way-merge flag.",
			"  # Read the flag usage below for more information on --three-way-merge.",
			"  HELM_DIFF_THREE_WAY_MERGE=true helm diff upgrade my-release datadog/datadog",
			"",
			"  # Set HELM_DIFF_THREE_WAY_MERGE_MODE=client to compute the three-way merge",
			"  # locally, so that no permission to patch the cluster resources is needed.",
			"  # It is only read once the three-way merge is on, hence the flag below.",
			"  # This is equivalent to specifying the --three-way-merge-mode flag.",
			"  # Read the flag usage below for more information on --three-way-merge-mode.",
			"  HELM_DIFF_THREE_WAY_MERGE_MODE=client helm diff upgrade my-release datadog/datadog --three-way-merge",
			"",
			"  # Set HELM_DIFF_NORMALIZE_MANIFESTS=true to",
			"  # normalize the yaml file content when using helm diff.",
			"  # This is equivalent to specifying the --normalize-manifests flag.",
			"  # Read the flag usage below for more information on --normalize-manifests.",
			"  HELM_DIFF_NORMALIZE_MANIFESTS=true helm diff upgrade my-release datadog/datadog",
			"",
			"# Set HELM_DIFF_OUTPUT_CONTEXT=n to configure the output context to n lines.",
			"# This is equivalent to specifying the --context flag.",
			"# Read the flag usage below for more information on --context.",
			"HELM_DIFF_OUTPUT_CONTEXT=5 helm diff upgrade my-release datadog/datadog",
		}, "\n"),
		Args: func(cmd *cobra.Command, args []string) error {
			return checkArgsLength(len(args), "release name", "chart path")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if diff.dryRunMode == "" {
				diff.dryRunMode = dryRunNone
			} else if !slices.Contains(validDryRunValues, diff.dryRunMode) {
				return fmt.Errorf("flag %q must take a bool value or either %q or %q, but got %q", "dry-run", dryRunNoOptDefVal, dryRunServer, diff.dryRunMode)
			}

			if !slices.Contains(validServerSideVals, diff.serverSide) {
				return fmt.Errorf("flag %q must be %q, %q or %q, but got %q", "server-side", envTrue, envFalse, serverSideAuto, diff.serverSide)
			}

			if !slices.Contains(manifest.ValidThreeWayMergeModes, diff.threeWayMergeMode) {
				return fmt.Errorf("flag %q must be one of %q, but got %q", "three-way-merge-mode", manifest.ValidThreeWayMergeModes, diff.threeWayMergeMode)
			}

			if err := diff.validateRevision(cmd.Flags().Changed("revision")); err != nil {
				return err
			}

			// Suppress the command usage on error. See #77 for more info
			cmd.SilenceUsage = true

			// See https://github.com/databus23/helm-diff/issues/253
			diff.useUpgradeDryRun = os.Getenv("HELM_DIFF_USE_UPGRADE_DRY_RUN") == envTrue

			if !diff.threeWayMerge && !cmd.Flags().Changed("three-way-merge") {
				enabled := os.Getenv("HELM_DIFF_THREE_WAY_MERGE") == envTrue
				diff.threeWayMerge = enabled

				if enabled {
					fmt.Fprintf(os.Stderr, "Enabled three way merge via the envvar\n")
				}
			}

			// Only consulted when the run actually performs a three-way merge:
			// the variable may well be set for a different invocation, and an
			// unrelated `helm diff upgrade` should not fail over a value it is
			// never going to use. --take-ownership turns the merge on as well.
			if (diff.threeWayMerge || diff.takeOwnership) && !cmd.Flags().Changed("three-way-merge-mode") {
				if mode := os.Getenv("HELM_DIFF_THREE_WAY_MERGE_MODE"); mode != "" {
					if !slices.Contains(manifest.ValidThreeWayMergeModes, mode) {
						return fmt.Errorf("env var %q must be one of %q, but got %q", "HELM_DIFF_THREE_WAY_MERGE_MODE", manifest.ValidThreeWayMergeModes, mode)
					}
					diff.threeWayMergeMode = mode
				}
			}

			if !diff.normalizeManifests && !cmd.Flags().Changed("normalize-manifests") {
				enabled := os.Getenv("HELM_DIFF_NORMALIZE_MANIFESTS") == envTrue
				diff.normalizeManifests = enabled

				if enabled {
					fmt.Fprintf(os.Stderr, "Enabled normalize manifests via the envvar\n")
				}
			}

			if diff.OutputContext == -1 && !cmd.Flags().Changed("context") {
				contextEnvVar := os.Getenv("HELM_DIFF_OUTPUT_CONTEXT")
				if contextEnvVar != "" {
					context, err := strconv.Atoi(contextEnvVar)
					if err == nil {
						diff.OutputContext = context
					}
				}
			}

			ProcessDiffOptions(cmd.Flags(), &diff.Options)

			diff.release = args[0]
			diff.chart = args[1]

			// helm by default looks for values.yaml in the chart. See #566
			// Looking for chart/values.yaml if valueFiles is empty
			if len(diff.valueFiles) == 0 {
				defaultValuePath := filepath.Join(diff.chart, "values.yaml")
				_, err := os.Stat(defaultValuePath)
				if !os.IsNotExist(err) {
					diff.valueFiles = append(diff.valueFiles, defaultValuePath)
				}
			}

			return diff.runHelm3()
		},
		FParseErrWhitelist: cobra.FParseErrWhitelist{
			UnknownFlags: unknownFlags,
		},
	}

	f := cmd.Flags()
	var kubeconfig string
	f.StringVar(&kubeconfig, "kubeconfig", "", "This flag is ignored, to allow passing of this top level flag to helm")
	addNamespaceFlags(f, &diff.namespaces)
	f.BoolVar(&diff.threeWayMerge, "three-way-merge", false, "use three-way-merge to compute patch and generate diff output")
	f.StringVar(&diff.threeWayMergeMode, "three-way-merge-mode", string(manifest.ThreeWayMergeAuto), `how --three-way-merge applies the computed patch. Must be "auto", "server" or "client". "server" dry-runs the patch against the API server, which requires the patch permission. "client" merges locally and needs read access only, at the cost of not applying server-side defaulting and mutating webhooks. "auto" uses the server and falls back to the client when patching is not permitted`)
	f.StringVar(&diff.kubeContext, "kube-context", "", "name of the kubeconfig context to use")
	f.StringVar(&diff.chartVersion, "version", "", "specify the exact chart version to use. If this is not specified, the latest version is used")
	f.StringVar(&diff.chartRepo, "repo", "", "specify the chart repository url to locate the requested chart")
	f.BoolVar(&diff.detailedExitCode, "detailed-exitcode", false, "return a non-zero exit code when there are changes")
	// See the below links for more context on when to use this flag
	// - https://github.com/helm/helm/blob/d9ffe37d371c9d06448c55c852c800051830e49a/cmd/helm/template.go#L184
	// - https://github.com/databus23/helm-diff/issues/318
	f.StringArrayVarP(&diff.extraAPIs, "api-versions", "a", []string{}, "Kubernetes api versions used for Capabilities.APIVersions")
	// Support for kube-version was re-enabled and ported from helm2 to helm3 on https://github.com/helm/helm/pull/9040
	f.StringVar(&diff.kubeVersion, "kube-version", "", "Kubernetes version used for Capabilities.KubeVersion")
	f.VarP(&diff.valueFiles, "values", "f", "specify values in a YAML file (can specify multiple)")
	//  Add string for the default value
	defaultValueFiles := valueFiles{"CHART/values.yaml"}
	f.Lookup("values").DefValue = defaultValueFiles.String()
	f.StringArrayVar(&diff.values, "set", []string{}, "set values on the command line (can specify multiple or separate values with commas: key1=val1,key2=val2)")
	f.StringArrayVar(&diff.stringValues, "set-string", []string{}, "set STRING values on the command line (can specify multiple or separate values with commas: key1=val1,key2=val2)")
	f.StringArrayVar(&diff.stringLiteralValues, "set-literal", []string{}, "set STRING literal values on the command line")
	f.StringArrayVar(&diff.jsonValues, "set-json", []string{}, "set JSON values on the command line (can specify multiple or separate values with commas: key1=jsonval1,key2=jsonval2)")
	f.StringArrayVar(&diff.fileValues, "set-file", []string{}, "set values from respective files specified via the command line (can specify multiple or separate values with commas: key1=path1,key2=path2)")
	f.BoolVar(&diff.reuseValues, "reuse-values", false, "reuse the last release's values and merge in any new values. If '--reset-values' is specified, this is ignored")
	f.BoolVar(&diff.resetValues, "reset-values", false, "reset the values to the ones built into the chart and merge in any new values")
	f.BoolVar(&diff.resetThenReuseValues, "reset-then-reuse-values", false, "reset the values to the ones built into the chart, apply the last release's values and merge in any new values. If '--reset-values' or '--reuse-values' is specified, this is ignored")
	f.BoolVar(&diff.allowUnreleased, "allow-unreleased", false, "enables diffing of releases that are not yet deployed via Helm")
	f.BoolVar(&diff.install, "install", false, "enables diffing of releases that are not yet deployed via Helm (equivalent to --allow-unreleased, added to match \"helm upgrade --install\" command")
	f.BoolVar(&diff.dependencyUpdate, "dependency-update", false, "update the chart dependencies before diffing, by running \"helm dependency update\" on the chart")
	f.BoolVar(&diff.noHooks, "no-hooks", false, "disable diffing of hooks")
	f.BoolVar(&diff.includeTests, "include-tests", false, "enable the diffing of the helm test hooks")
	f.BoolVar(&diff.includeCRDs, "include-crds", false, "include CRDs in the diffing")
	f.BoolVar(&diff.devel, "devel", false, "use development versions, too. Equivalent to version '>0.0.0-0'. If --version is set, this is ignored.")
	f.BoolVar(&diff.disableValidation, "disable-validation", false, "disables rendered templates validation against the Kubernetes cluster you are currently pointing to. This is the same validation performed on an install")
	f.BoolVar(&diff.disableOpenAPIValidation, "disable-openapi-validation", false, "disables rendered templates validation against the Kubernetes OpenAPI Schema")
	f.StringVar(&diff.dryRunMode, "dry-run", "", "--dry-run, --dry-run=client, or --dry-run=true disables cluster access and show diff as if it was install. Implies --install, --reset-values, and --disable-validation."+
		" --dry-run=server enables the cluster access with helm-get and the lookup template function.")
	f.Lookup("dry-run").NoOptDefVal = dryRunNoOptDefVal
	f.BoolVar(&diff.enableDNS, "enable-dns", false, "enable DNS lookups when rendering templates")
	f.BoolVar(&diff.SkipSchemaValidation, "skip-schema-validation", false, "skip validation of the rendered manifests against the Kubernetes OpenAPI schema")
	f.StringVar(&diff.postRenderer, "post-renderer", "", "the path to an executable to be used for post rendering. If it exists in $PATH, the binary will be used, otherwise it will try to look for the executable at the given path")
	f.StringArrayVar(&diff.postRendererArgs, "post-renderer-args", []string{}, "an argument to the post-renderer (can specify multiple)")
	f.BoolVar(&diff.insecureSkipTLSVerify, "insecure-skip-tls-verify", false, "skip tls certificate checks for the chart download")
	f.BoolVar(&diff.normalizeManifests, "normalize-manifests", false, "normalize manifests before running diff to exclude style differences from the output")
	f.BoolVar(&diff.takeOwnership, "take-ownership", false, "if set, upgrade will ignore the check for helm annotations and take ownership of the existing resources")
	f.IntVar(&diff.revision, "revision", 0, "revision of the release to use as the diff baseline instead of the newest one")
	f.StringVar(&diff.serverSide, "server-side", serverSideAuto, `must be "true", "false" or "auto". Object updates run in the server instead of the client ("auto" defaults the value from the previous chart release's method)`)
	f.BoolVar(&diff.forceConflicts, "force-conflicts", false, "if set server-side apply will force changes against conflicts. Without it, --three-way-merge warns of the conflicts the upgrade would fail on")

	AddDiffOptions(f, &diff.Options)

	return cmd
}

func (d *diffCmd) runHelm3() error {
	if err := compatibleHelm3Version(); err != nil {
		return err
	}

	var releaseManifest []byte

	var err error

	if d.dependencyUpdate {
		// The dependencies have to be in place before the chart is rendered,
		// be it by `helm template` or by `helm upgrade --dry-run`.
		if err := d.updateDependencies(); err != nil {
			return err
		}
	}

	if d.takeOwnership {
		// We need to do a three way merge between the manifests of the new
		// release, the manifests of the old release and what is currently deployed
		d.threeWayMerge = true
	}

	if d.clusterAccessAllowed() {
		releaseManifest, err = getRelease(d.release, d.revision, d.storage(), d.kubeContext)
	}

	var newInstall bool
	if err != nil && strings.Contains(err.Error(), "release: not found") {
		if d.revision > 0 {
			return fmt.Errorf("Failed to get revision %d of release %s in namespace %s: %w", d.revision, d.release, d.storage(), err)
		}
		if d.isAllowUnreleased() {
			newInstall = true
			err = nil
		} else {
			fmt.Fprintf(os.Stderr, "********************\n\n\tRelease was not present in Helm.  Include the `--allow-unreleased` to perform diff without exiting in error.\n\n********************\n")
			return err
		}
	}
	if err != nil {
		return fmt.Errorf("Failed to get release %s in namespace %s: %w", d.release, d.storage(), err)
	}

	installManifest, err := d.template(!newInstall)
	if err != nil {
		return fmt.Errorf("Failed to render chart: %w", err)
	}

	var actionConfig *action.Configuration
	releaseNs := d.namespace
	if d.threeWayMerge || d.takeOwnership {
		actionConfig = new(action.Configuration)
		localEnv := prepareEnvSettings(d.kubeContext)
		if releaseNs == "" {
			releaseNs = localEnv.Namespace()
		}
		storageNs := d.storage()
		if storageNs == "" {
			storageNs = localEnv.Namespace()
		}
		if err := actionConfig.Init(localEnv.RESTClientGetter(), storageNs, os.Getenv("HELM_DRIVER")); err != nil {
			log.Fatalf("%+v", err)
		}
		if err := actionConfig.KubeClient.IsReachable(); err != nil {
			return err
		}
	}

	if d.threeWayMerge {
		releaseManifest, installManifest, err = manifest.Generate(actionConfig, releaseManifest, installManifest,
			d.threeWayMergeOptions(actionConfig, releaseNs, newInstall)...)
		if err != nil {
			return fmt.Errorf("unable to generate manifests: %w", err)
		}
	}

	currentSpecs := make(map[string]*manifest.MappingResult)
	if !newInstall && d.clusterAccessAllowed() {
		if !d.noHooks && !d.threeWayMerge {
			hooks, err := getHooks(d.release, d.revision, d.storage(), d.kubeContext)
			if err != nil {
				return err
			}
			releaseManifest = append(releaseManifest, hooks...)
		}
		if d.includeTests {
			currentSpecs = manifest.Parse(releaseManifest, d.namespace, d.normalizeManifests)
		} else {
			currentSpecs = manifest.Parse(releaseManifest, d.namespace, d.normalizeManifests, manifest.Helm3TestHook, manifest.Helm2TestSuccessHook)
		}
	}
	releaseManifest = nil //nolint:ineffassign // nil to allow GC to reclaim raw bytes before diff computation

	var newOwnedReleases map[string]diff.OwnershipDiff
	if d.takeOwnership {
		resources, err := actionConfig.KubeClient.Build(bytes.NewBuffer(installManifest), false)
		if err != nil {
			return err
		}
		newOwnedReleases, err = checkOwnership(d, resources, currentSpecs)
		if err != nil {
			return err
		}
	}

	var newSpecs map[string]*manifest.MappingResult
	if d.includeTests {
		newSpecs = manifest.Parse(installManifest, d.namespace, d.normalizeManifests)
	} else {
		newSpecs = manifest.Parse(installManifest, d.namespace, d.normalizeManifests, manifest.Helm3TestHook, manifest.Helm2TestSuccessHook)
	}
	installManifest = nil //nolint:ineffassign // nil to allow GC to reclaim raw bytes before diff computation

	seenAnyChanges := diff.ManifestsOwnership(currentSpecs, newSpecs, newOwnedReleases, &d.Options, os.Stdout)

	return detailedExitCodeError(d.detailedExitCode, seenAnyChanges)
}

// threeWayMergeOptions tells the three-way merge how `helm upgrade` would
// apply the release, so that it previews that and nothing else.
func (d *diffCmd) threeWayMergeOptions(actionConfig *action.Configuration, releaseNamespace string, newInstall bool) []manifest.GenerateOption {
	isHelmV4, _ := isHelmVersionGreaterThanEqual(helmV4Version)

	var lastMethod, currentMethod string
	if isHelmV4 && d.serverSide != envFalse && !newInstall {
		var err error
		if lastMethod, currentMethod, err = applyMethods(actionConfig, d.release); err != nil {
			fmt.Fprintf(os.Stderr, "Could not read how release %s was applied, assuming it was applied client-side: %v\n", d.release, err)
		}
	}
	serverSideApply := upgradeAppliesServerSide(isHelmV4, d.serverSide, newInstall, lastMethod)

	options := []manifest.GenerateOption{
		manifest.WithThreeWayMergeMode(manifest.ThreeWayMergeMode(d.threeWayMergeMode)),
		manifest.WithRelease(d.release, releaseNamespace),
		manifest.WithServerSideApply(serverSideApply),
	}
	if serverSideApply && upgradeOnlyApplies(newInstall, currentMethod) {
		options = append(options, manifest.WithApplyDryRun(helmFieldManager, d.forceConflicts))
	}
	return options
}

// upgradeAppliesServerSide reports whether `helm upgrade` applies the release
// with server-side apply, resolving --server-side the way Helm 4 does: "true"
// and "false" are taken as given, and "auto" keeps the method the last
// revision was applied with (lastApplyMethod). A release that is not installed
// yet is installed server-side unless told otherwise. Helm 3 has no
// server-side apply.
func upgradeAppliesServerSide(isHelmV4 bool, serverSide string, newInstall bool, lastApplyMethod string) bool {
	if !isHelmV4 {
		return false
	}
	switch {
	case serverSide == envTrue:
		return true
	case serverSide == envFalse:
		return false
	case newInstall:
		return true
	default:
		return lastApplyMethod == string(releasev1.ApplyMethodServerSideApply)
	}
}

// upgradeOnlyApplies reports whether a server-side upgrade does nothing to an
// object but apply its manifest, which is what makes a server-side apply
// dry-run a preview of it. That holds once the release the upgrade starts
// from has been applied server-side. Before that, on an install and on the
// first server-side upgrade of a client-side release, Helm first rewrites the
// object's managed fields, so that what it set with client-side patches
// belongs to the apply manager. A dry-run cannot make that change and then
// apply on top of it; on its own it would report a conflict with Helm's own
// earlier patches and keep the fields the chart no longer renders.
func upgradeOnlyApplies(newInstall bool, currentApplyMethod string) bool {
	return !newInstall && currentApplyMethod == string(releasev1.ApplyMethodServerSideApply)
}

// helmFieldManager is the name under which `helm upgrade` applies a release.
// The helm binary sets it, whatever the binary itself is called. Applying
// under any other name would not be a preview of the upgrade, since every
// field Helm owns would belong to somebody else.
const helmFieldManager = "helm"

// applyMethods returns how two revisions of the release were applied, each
// "ssa", "csa", or "" for a revision Helm 3 wrote, which is client-side. The
// last revision is the one `helm upgrade` resolves --server-side=auto from.
// The current one is the release it upgrades, and whose objects are in the
// cluster: the deployed revision, which is an older one when the last upgrade
// failed, or the last one when none is deployed.
func applyMethods(cfg *action.Configuration, name string) (last, current string, err error) {
	lastRelease, err := cfg.Releases.Last(name)
	if err != nil {
		return "", "", err
	}
	accessor, err := helmrelease.NewAccessor(lastRelease)
	if err != nil {
		return "", "", err
	}
	last = accessor.ApplyMethod()

	if accessor.Status() == rcommon.StatusDeployed.String() {
		return last, last, nil
	}
	deployed, err := cfg.Releases.Deployed(name)
	if err != nil {
		return last, last, nil
	}
	accessor, err = helmrelease.NewAccessor(deployed)
	if err != nil {
		return "", "", err
	}
	return last, accessor.ApplyMethod(), nil
}

func checkOwnership(d *diffCmd, resources kube.ResourceList, currentSpecs map[string]*manifest.MappingResult) (map[string]diff.OwnershipDiff, error) {
	newOwnedReleases := make(map[string]diff.OwnershipDiff)
	err := resources.Visit(func(info *resource.Info, err error) error {
		if err != nil {
			return err
		}

		// Helm only adopts resources from the release manifest. Hooks are kept
		// out of it and carry no ownership annotations, so skip them here.
		accessor, err := meta.Accessor(info.Object)
		if err != nil {
			return err
		}
		if _, isHook := accessor.GetAnnotations()[releasev1.HookAnnotation]; isHook {
			return nil
		}

		helper := resource.NewHelper(info.Client, info.Mapping)
		currentObj, err := helper.Get(info.Namespace, info.Name)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			return nil
		}

		var result *manifest.MappingResult
		var oldRelease string
		if d.includeTests {
			result, oldRelease, err = manifest.ParseObject(currentObj, d.namespace)
		} else {
			result, oldRelease, err = manifest.ParseObject(currentObj, d.namespace, manifest.Helm3TestHook, manifest.Helm2TestSuccessHook)
		}

		if err != nil {
			return err
		}

		newRelease := d.namespace + "/" + d.release
		if oldRelease == newRelease {
			return nil
		}

		newOwnedReleases[result.Name] = diff.OwnershipDiff{
			OldRelease: oldRelease,
			NewRelease: newRelease,
		}
		currentSpecs[result.Name] = result

		return nil
	})
	return newOwnedReleases, err
}

func prepareEnvSettings(kubeContext string) *cli.EnvSettings {
	localEnv := cli.New()
	if len(filepath.SplitList(localEnv.KubeConfig)) > 1 {
		localEnv.KubeConfig = ""
	}
	if kubeContext != "" {
		localEnv.KubeContext = kubeContext
	}
	return localEnv
}
