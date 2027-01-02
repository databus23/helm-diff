package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/pflag"

	"github.com/databus23/helm-diff/v3/diff"
)

// diffOptionEnvVars lists the flags of AddDiffOptions that applyDiffOptionEnvVars
// reads from the environment.
var diffOptionEnvVars = []struct {
	flag string
	env  string
}{
	{flag: "find-renames", env: "HELM_DIFF_FIND_RENAMES"},
	{flag: "strip-trailing-cr", env: "HELM_DIFF_STRIP_TRAILING_CR"},
	{flag: "suppress", env: "HELM_DIFF_SUPPRESS"},
	{flag: "suppress-secrets", env: "HELM_DIFF_SUPPRESS_SECRETS"},
}

// AddDiffOptions adds flags for the various consolidated options to the functions in the diff package
func AddDiffOptions(f *pflag.FlagSet, o *diff.Options) {
	f.BoolP("suppress-secrets", "q", false, "suppress secrets in the output (can also be set via the env var HELM_DIFF_SUPPRESS_SECRETS)")
	f.BoolVar(&o.ShowSecrets, "show-secrets", false, "do not redact secret values in the output")
	f.BoolVar(&o.ShowSecretsDecoded, "show-secrets-decoded", false, "decode secret values in the output")
	f.StringArrayVar(&o.SuppressedKinds, "suppress", []string{}, "allows suppression of the kinds listed in the diff output (can specify multiple, like '--suppress Deployment --suppress Service'). Can also be set via the env var HELM_DIFF_SUPPRESS, as a comma-separated list")
	f.IntVarP(&o.OutputContext, "context", "C", -1, "output NUM lines of context around changes")
	f.StringVar(&o.OutputFormat, "output", "diff", "Possible values: diff, simple, template, json, structured, dyff. When set to \"template\", use the env var HELM_DIFF_TPL to specify the template.")
	f.StringVar(&o.DiffToolCommand, "diff-tool", "", "command used to compare the manifests instead of the built-in --output renderers (can also be set via the env var HELM_DIFF_TOOL). The old and the new manifest file paths are appended as the last two arguments")
	f.BoolVar(&o.StripTrailingCR, "strip-trailing-cr", false, "strip trailing carriage return on input (can also be set via the env var HELM_DIFF_STRIP_TRAILING_CR)")
	f.Float32VarP(&o.FindRenames, "find-renames", "D", 0, "Enable rename detection if set to any value greater than 0 (can also be set via the env var HELM_DIFF_FIND_RENAMES). If specified, the value denotes the maximum fraction of changed content as lines added + removed compared to total lines in a diff for considering it a rename. Only objects of the same Kind are attempted to be matched")
	f.StringArrayVar(&o.SuppressedOutputLineRegex, "suppress-output-line-regex", []string{}, "a regex to suppress diff output lines that match")
}

// applyDiffOptionEnvVars sets the flags in diffOptionEnvVars from their
// environment variables. An explicit flag wins over the variable, a blank
// variable counts as unset, and flags that f does not have are skipped. The
// value is parsed like that of the flag, except that a variable for a flag that
// can be given multiple times holds a comma-separated list. An invalid value is
// an error: ignoring a typo in HELM_DIFF_SUPPRESS_SECRETS would print what the
// variable was meant to hide.
func applyDiffOptionEnvVars(f *pflag.FlagSet) error {
	for _, v := range diffOptionEnvVars {
		flag := f.Lookup(v.flag)
		if flag == nil || flag.Changed {
			continue
		}

		values := []string{os.Getenv(v.env)}
		if _, ok := flag.Value.(pflag.SliceValue); ok {
			values = strings.Split(values[0], ",")
		}
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if err := f.Set(v.flag, value); err != nil {
				return fmt.Errorf("env var %q: %w", v.env, err)
			}
		}
	}
	return nil
}

// ProcessDiffOptions processes the set flags and handles possible interactions between them
func ProcessDiffOptions(f *pflag.FlagSet, o *diff.Options) {
	if q, _ := f.GetBool("suppress-secrets"); q {
		o.SuppressedKinds = append(o.SuppressedKinds, "Secret")
	}

	// HELM_DIFF_TOOL is a convenience for interactive use (e.g. set in a shell
	// profile). An explicit flag is a deliberate choice and must win over it —
	// explicit flag > environment > default — so that e.g. a CI job parsing
	// `--output json` stdout cannot be silently broken by an inherited variable.
	// An explicitly empty --diff-tool likewise disables the tool outright.
	if f.Changed("diff-tool") || f.Changed("output") {
		o.IgnoreDiffToolEnvVar()
	}
}
