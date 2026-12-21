package config

import (
	"encoding/json"
	"runtime"

	apiv1 "eridian/api/v1"
)

// DefaultDataDir is the platform's conventional state directory.
func DefaultDataDir() string {
	if runtime.GOOS == "windows" {
		return `C:\ProgramData\Eridian`
	}
	return "/var/lib/eridian"
}

// Example returns a valid configuration for the given roles with
// conventional ports. It is what `eridian config example` prints.
func Example(roles []apiv1.Role) *Config {
	c := &Config{
		Schema:          Schema,
		Roles:           append([]apiv1.Role(nil), roles...),
		DataDir:         DefaultDataDir(),
		ShutdownTimeout: Duration(DefaultShutdownTimeout),
		Log:             Log{Level: DefaultLogLevel, Format: DefaultLogFormat},
	}
	nodeRole := false
	for _, r := range roles {
		switch r {
		case apiv1.RoleController:
			c.Controller = &Controller{Listen: "127.0.0.1:7400", NodeListen: ":7404"}
		case apiv1.RoleAgent:
			c.Agent = &Agent{Listen: ":7401"}
			nodeRole = true
		case apiv1.RoleLookup:
			c.Lookup = &Lookup{Listen: ":7402"}
			nodeRole = true
		case apiv1.RoleEdge:
			c.Edge = &Edge{Listen: ":7403"}
			nodeRole = true
		}
	}
	// Card PD3 gap 2: a lookup without the agent role opens the peer
	// listener too, so LAN edges it cannot dial open reversed links to it.
	if c.Lookup != nil && c.Agent == nil {
		c.Agent = &Agent{Listen: ":7401"}
	}
	if nodeRole && c.Controller == nil {
		c.ControllerURL = "https://eridian-controller.example.internal:7404"
	}
	return c
}

// MarshalIndent renders c as the on-disk JSON form.
func (c *Config) MarshalIndent() ([]byte, error) {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
