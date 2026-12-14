// Command ogvm runs an Opengear console server as a VM from its unmodified,
// signed firmware. A VM is a directory.
package main

import (
	"fmt"
	"os"
)

// version is set at build time.
var version = "dev"

const usage = `ogvm runs an Opengear console server as a VM from its unmodified, signed
firmware. A VM is a directory.

Usage:
  ogvm version         Print ogvm's version.

Not affiliated with Opengear.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	case "version", "--version":
		fmt.Println("ogvm", version)
		return 0
	}
	fmt.Fprintf(os.Stderr, "ogvm: unknown command %q; see ogvm help\n", args[0])
	return 2
}
