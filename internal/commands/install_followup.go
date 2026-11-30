package commands

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sleuth-io/sx/v2/internal/ui/components"
)

// followUpInstallFn runs the `sx install` that follows a vault change (add,
// remove, rename). A variable so tests can make the install fail without a
// broken vault.
var followUpInstallFn = runInstall

// runFollowUpInstall runs install after a vault change. With failOnError
// (--yes) a failure is returned, naming the change in `done`; otherwise it is
// printed. Having no clients to install into is never a failure.
func runFollowUpInstall(cmd *cobra.Command, out *outputHelper, done string, failOnError bool) error {
	err := followUpInstallFn(cmd, nil, false, "", false, "", "", false, false)
	if err == nil {
		return nil
	}
	if errors.Is(err, errNoClientsDetected) {
		out.println("Nothing to install on this machine; the vault change succeeded.")
		return nil
	}
	if failOnError {
		return fmt.Errorf("%s, but the follow-up install failed: %w", done, err)
	}
	out.printfErr("Install failed: %v\n", err)
	return nil
}

// followUpInstallAfterChange handles the install step after `sx vault remove`,
// `sx vault rename` or `sx remove`: --no-install skips it, --yes runs it and
// fails the command if it fails, and otherwise the person is asked first.
func followUpInstallAfterChange(cmd *cobra.Command, out *outputHelper, done string, yes, noInstall bool, question, laterMsg string) error {
	if noInstall {
		out.println(laterMsg)
		return nil
	}
	if !yes {
		out.println()
		confirmed, err := components.ConfirmWithIO(question, true, cmd.InOrStdin(), cmd.OutOrStdout())
		if err != nil {
			return nil
		}
		if !confirmed {
			out.println(laterMsg)
			return nil
		}
	}
	out.println()
	return runFollowUpInstall(cmd, out, done, yes)
}
