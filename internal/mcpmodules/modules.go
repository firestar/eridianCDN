// Package mcpmodules lists the MCP tool modules every transport serves:
// `eridian mcp stdio` (internal/cli) and the controller's remote endpoint
// (internal/mcpremote, card MCP5). Feature packages (fleet, delivery,
// guide: cards MCP6-MCP8) add their Module here once, so both transports
// expose the same tools and resources. The core tools are always present.
package mcpmodules

import (
	"eridian/internal/mcpdelivery"
	"eridian/internal/mcpdns"
	"eridian/internal/mcpfleet"
	"eridian/internal/mcpguide"
	"eridian/internal/mcpserver"
)

// modules is the shared list, in registration order. The guide stays
// last: it writes a eridian_help page for every tool registered before it.
var modules = []mcpserver.Module{
	mcpfleet.Tools,    // card MCP6: fleet, shares, replication, telemetry, alerts, jobs
	mcpdelivery.Tools, // card MCP7: services, publish, zones, route tests, customers, cloud
	mcpdns.Tools,      // card D7: DNS domains, records, history, import/export, delegation, nameservers
	mcpguide.Tools,    // card MCP8: eridian_help, eridian_config_check, eridian://guide resources
}

// All returns the tool modules.
func All() []mcpserver.Module { return append([]mcpserver.Module(nil), modules...) }
