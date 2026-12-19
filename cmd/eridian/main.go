// Command eridian is the single Eridian executable. Roles (controller,
// agent, lookup, edge) are selected by configuration or --role.
package main

import (
	"os"

	"eridian/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
