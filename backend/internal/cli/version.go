package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
)

// Build metadata. Release tooling can override these with -ldflags.
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// VersionString renders the version and available compiled build metadata.
func VersionString() string {
	parts := []string{Version}
	if desktopFlavor == "fleet-portable" {
		parts = append([]string{"AO Fleet"}, parts...)
	}
	if daemonmeta.BuildNumber != "" {
		parts = append(parts, "build "+daemonmeta.BuildNumber)
	}
	if Commit != "" {
		parts = append(parts, "commit "+Commit)
	}
	if Date != "" {
		parts = append(parts, "built "+Date)
	}
	return strings.Join(parts, " ")
}

func newVersionCommand() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput {
				return writeJSON(cmd.OutOrStdout(), struct {
					Version     string `json:"version"`
					BuildNumber string `json:"buildNumber"`
					Commit      string `json:"commit,omitempty"`
					Date        string `json:"date,omitempty"`
				}{Version, daemonmeta.BuildNumber, Commit, Date})
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), VersionString())
			return err
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output version information as JSON")
	return cmd
}
