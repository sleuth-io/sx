package commands

import (
	"fmt"

	"github.com/spf13/cobra"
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
func runFollowUpInstall(cmd *cobra.Command, out *outputHelper, done string, failOnError bool) error {
	err := followUpInstallFn(cmd, nil, false, "", false, "", "", false, false)
	if err == nil {
		return nil
	}
	if failOnError {
		return fmt.Errorf("%s, but the follow-up install failed: %w", done, err)
	}
	out.printfErr("Install failed: %v\n", err)
	return nil
}
