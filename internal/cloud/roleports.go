package cloud

import (
	"slices"

	apiv1 "eridian/api/v1"
)

// PortRoles are the roles whose inbound ports a server with roles needs
// (agent when roles is empty). Card PD3 gap 2: a lookup without the agent
// role runs the peer listener (agent.listen :7401, written by `config
// example`) so LAN edges it cannot dial open reversed links to it; it
// needs the agent's peer port, so the agent role is added.
func PortRoles(roles []apiv1.Role) []apiv1.Role {
	if len(roles) == 0 {
		return []apiv1.Role{apiv1.RoleAgent}
	}
	if slices.Contains(roles, apiv1.RoleLookup) && !slices.Contains(roles, apiv1.RoleAgent) {
		return append([]apiv1.Role{apiv1.RoleAgent}, roles...)
	}
	return roles
}

// EntryRoles are the requested roles a firewall entry for portRole's port
// serves: the peer port of a lookup without the agent role names the
// lookup (PortRoles added the agent only for its port).
func EntryRoles(requested []apiv1.Role, portRole apiv1.Role) []apiv1.Role {
	if portRole == apiv1.RoleAgent && len(requested) > 0 && !slices.Contains(requested, apiv1.RoleAgent) && slices.Contains(requested, apiv1.RoleLookup) {
		return []apiv1.Role{apiv1.RoleLookup}
	}
	return []apiv1.Role{portRole}
}
