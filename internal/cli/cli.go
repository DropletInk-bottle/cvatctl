package cli

import (
	"cvatctl/internal/cvat"
	"github.com/spf13/cobra"
)

// New builds the cvatctl command tree.
func New() *cobra.Command {
	root := &cobra.Command{Use: "cvatctl", Short: "Back up and restore a CVAT Compose deployment", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(operation(false), operation(true))
	return root
}

// operation binds flags for a backup or restore command.
func operation(restore bool) *cobra.Command {
	name, flag, description := "backup", "to", "Create a CVAT backup directory"
	if restore {
		name, flag, description = "restore", "from", "Restore a CVAT backup directory"
	}
	var opts cvat.Options
	cmd := &cobra.Command{
		Use: name, Short: description, Args: cobra.NoArgs,
		Example: "  cvatctl " + name + " --cvat-host annotation --" + flag + " ssh://vault/srv/backups/run-001 --restart",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cvat.Run(cmd.Context(), opts, restore, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Location, flag, "", "Exact backup directory (local path or ssh://alias/absolute/path)")
	cmd.MarkFlagRequired(flag)
	f.StringVar(&opts.Host, "cvat-host", "", "SSH alias of the CVAT host (default: local)")
	f.BoolVar(&opts.SSHPassword, "ssh-password", false, "Prompt for a password per SSH host (direct connections, requires ~/.ssh/known_hosts)")
	f.StringVar(&opts.Project, "project", "", "Select a Compose project by name")
	f.StringVar(&opts.Directory, "project-directory", "", "Absolute project directory on the CVAT host")
	f.StringArrayVarP(&opts.Files, "file", "f", nil, "Compose file on the CVAT host, in merge order (repeatable)")
	f.BoolVar(&opts.Restart, "restart", false, "After success, start containers that were running before shutdown")
	if restore {
		f.BoolVar(&opts.Yes, "yes", false, "Confirm replacement of all three target volumes")
	}
	return cmd
}
