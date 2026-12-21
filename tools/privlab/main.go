// Command privlab is the PD6 private-controller lab (card PD6): it proves
// on real, network-isolated hosts that the Eridian controller can sit on
// a private network with outbound access only, and that nothing ever has
// to connect into that network.
//
// The lab is Docker containers (systemd as PID 1, real .deb installs,
// real sshd) on two --internal networks:
//
//	lan     10.66.1.0/24     controller, one LAN node, a LAN client;
//	                         default route via the router (NAT, outbound only)
//	public  198.51.100.0/24  mock cloud (AWS EC2 API, ACME CA, DNS with RFC 2136,
//	                         HTTPS package mirror), cloud VMs (sshd, cloud-init
//	                         style first boot), a remote-site node, a public client
//
// The router masquerades lan→public and drops every packet from public
// that is not a reply, counting it (iptables chains LAN_IN_NEW, LAN_IN_STRAY,
// ROUTER_IN). The run asserts the counters stay zero through provisioning,
// SSH install, enrollment, control, replication both ways, delivery,
// ACME DNS-01 and restarts.
//
// Subcommands (all but run execute inside lab containers):
//
//	privlab run        orchestrate the lab from the host (docker CLI)
//	privlab cloud      mock cloud on the public network
//	privlab vm         a cloud VM's first-boot agent (fetches user data like cloud-init)
//	privlab controller the real controller with the AWS adapter pointed at the mock
//	privlab fetch      HTTP(S) client: lookup redirect → edge, JSON result
//
// Nothing reaches a real cloud, CA or DNS; nothing costs money.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "run":
		runLab(args)
	case "cloud":
		runCloud(args)
	case "vm":
		runVM(args)
	case "controller":
		runController(args)
	case "fetch":
		runFetch(args)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: privlab run|cloud|vm|controller|fetch [flags]")
	os.Exit(2)
}
