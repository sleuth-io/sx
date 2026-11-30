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

// runFollowUpInstall runs install after a vault change has already succeeded.
//
// With failOnError (the --yes paths), an install failure is returned so the
// process exits non-zero and a script or CI job can tell the change did not
// reach clients (issue 243). The vault change itself is kept; `done` names it
// in the error, e.g. "asset added". Without failOnError (a person answered an
// interactive prompt) the failure is printed and the command still succeeds.
//
// A machine with no AI coding clients (a CI box that only manages the vault)
// has nothing to install into, so that is never a failure.
func runFollowUpInstall(cmd *cobra.Command, out *outputHelper, done string, failOnError bool) error {
	err := followUpInstallFn(cmd, nil, false, "", false, "", "", false, false)
	if err == nil {
		return nil
	}
	if errors.Is(err, errNoClientsDetected) {
		out.println("No AI coding clients on this machine; nothing to install.")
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
