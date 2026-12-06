// Command session-archive moves omp session transcripts out of
// ~/.omp/agent/sessions into ~/tmp/backup to bound disk and RAM use.
//
// Subcommands:
//
//	unused  move sessions no process holds open and idle for -min-age
//	big     handle transcripts over the size limit (see big.go)
package main

import (
	"fmt"
	"os"
)

// main dispatches to the requested subcommand and exits non-zero on error.
//
// Example: session-archive unused -dry-run.
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: session-archive {unused|big} [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "unused":
		err = runUnused(os.Args[2:])
	case "big":
		err = runBig(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "session-archive:", err)
		os.Exit(1)
	}
}
