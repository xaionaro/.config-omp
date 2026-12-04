// Command eci-command-plan is the CLI for package plan.
package main

import (
	"io"
	"os"

	"github.com/xaionaro-go/eci-command-plan/plan"
)

// main selects the process protocol and reports its status to the caller.
//
// Example: --hook consumes one PreToolUse callback.
func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run routes the fixed private parser selector separately from ordinary plans.
//
// Example: --bash-roles-v1 asks only for complete source roles.
func run(
	args []string,
	input io.Reader,
	output io.Writer,
	diagnostics io.Writer,
) int {
	if len(args) == 1 {
		switch args[0] {
		case "--hook":
			return plan.RunHook(input, output, diagnostics)
		case "--bash-roles-v1":
			return plan.RunBashRoles(input, output)
		}
	}
	return plan.Run(input, output)
}
