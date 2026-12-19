// Command meridian is the single Meridian executable. Roles (controller,
// agent, lookup, edge) are selected by configuration or --role.
package main

import (
	"os"

	"meridian/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
