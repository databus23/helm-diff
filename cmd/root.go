package cmd

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/gonvenience/bunt"
	"github.com/mgutz/ansi"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const rootCmdLongUsage = `
The Helm Diff Plugin

* Shows a diff explaining what a helm upgrade would change:
    This fetches the currently deployed version of a release
  and compares it to a local chart plus values. This can be
  used to visualize what changes a helm upgrade will perform.

* Shows a diff explaining what had changed between two revisions:
    This fetches previously deployed versions of a release
  and compares them. This can be used to visualize what changes
  were made during revision change.

* Shows a diff explaining what a helm rollback would change:
    This fetches the currently deployed version of a release
  and compares it to the previously deployed version of the release, that you
  want to rollback. This can be used to visualize what changes a
  helm rollback will perform.
`

// stdoutIsTerminal reports whether stdout is a terminal. It is a variable so
// that tests can replace it.
var stdoutIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}

// New creates a new cobra client
func New() *cobra.Command {
	chartCommand := newChartCommand()
	var color colorFlag

	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Show manifest differences",
		Long:  rootCmdLongUsage,
		//Alias root command to chart subcommand
		Args: chartCommand.Args,
		// parse the flags and check for actions like suppress-secrets, no-colors
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			var fc *bool

			if cmd.Flags().Changed("color") {
				fc = color.value
			} else {
				v, err := strconv.ParseBool(os.Getenv("HELM_DIFF_COLOR"))
				if err == nil {
					fc = &v
				}
			}

			if !cmd.Flags().Changed("output") {
				v, set := os.LookupEnv("HELM_DIFF_OUTPUT")
				if set && strings.TrimSpace(v) != "" {
					_ = cmd.Flags().Set("output", v)
				}
			}

			if err := applyDiffOptionEnvVars(cmd.Flags()); err != nil {
				// The flags are fine, so the usage would not help.
				cmd.SilenceUsage = true
				return err
			}

			// Dyff relies on bunt, default to color=on
			bunt.SetColorSettings(bunt.ON, bunt.ON)
			nc, _ := cmd.Flags().GetBool("no-color")

			if nc || (fc != nil && !*fc) {
				ansi.DisableColors(true)
				bunt.SetColorSettings(bunt.OFF, bunt.OFF)
			} else if !cmd.Flags().Changed("no-color") && fc == nil {
				// https://github.com/databus23/helm-diff/issues/281
				if stdoutIsTerminal() && os.Getenv("TERM") != "dumb" {
					ansi.DisableColors(false)
					// Nobody asked for colors explicitly, so leave it to bunt
					// to detect whether the terminal supports true color.
					bunt.SetColorSettings(bunt.ON, bunt.AUTO)
				} else {
					ansi.DisableColors(true)
					bunt.SetColorSettings(bunt.OFF, bunt.OFF)
				}
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.Println(`Command "helm diff" is deprecated, use "helm diff upgrade" instead`)
			return chartCommand.RunE(cmd, args)
		},
	}

	// add no-color as global flag
	cmd.PersistentFlags().Bool("no-color", false, "remove colors from the output. If both --no-color and --color are unspecified, coloring enabled only when the stdout is a term and TERM is not \"dumb\"")
	cmd.PersistentFlags().Var(&color, "color", "color output. Also accepts always, never and auto, the values of the global --color flag of Helm 4. You can control the value for this flag via HELM_DIFF_COLOR=[true|false]. If both --no-color and --color are unspecified, coloring enabled only when the stdout is a term and TERM is not \"dumb\"")
	cmd.PersistentFlags().Lookup("color").NoOptDefVal = envTrue
	// add flagset from chartCommand
	cmd.Flags().AddFlagSet(chartCommand.Flags())
	cmd.AddCommand(newVersionCmd(), chartCommand)
	// add subcommands
	cmd.AddCommand(
		revisionCmd(),
		rollbackCmd(),
		releaseCmd(),
		localCmd(),
	)
	cmd.SetHelpCommand(&cobra.Command{}) // Disable the help command
	return cmd
}

// colorFlag is the value of the --color flag. Besides a bool, it accepts the
// values of the global --color flag of Helm 4, which Helm 4 passes on to the
// plugin when they are given as --color=<value>.
type colorFlag struct {
	// value is nil when the terminal decides.
	value *bool
}

func (c *colorFlag) Set(s string) error {
	switch s {
	case "always":
		s = envTrue
	case "never":
		s = envFalse
	case "auto":
		c.value = nil
		return nil
	}
	v, err := strconv.ParseBool(s)
	if err != nil {
		return errors.New(`must be a bool or one of "always", "never", "auto"`)
	}
	c.value = &v
	return nil
}

func (c *colorFlag) String() string {
	if c.value == nil {
		return ""
	}
	return strconv.FormatBool(*c.value)
}

// Type reports a bool, so that the help shows --color like the other switches.
func (c *colorFlag) Type() string {
	return "bool"
}
