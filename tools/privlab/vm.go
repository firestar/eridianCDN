package main

// privlab vm: what cloud-init does on a fresh cloud VM, and nothing more.
// It makes new SSH host keys, waits for the instance's user data on the
// metadata service, runs it once as root and copies the bootstrap log
// (with the host key fingerprints) to the instance console. Everything
// else (package copy, install, enrollment, revoking the bootstrap user)
// is done by the controller over SSH.

import (
	"bytes"
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/exec"
	"time"

	"eridian/internal/cloud"
)

func runVM(args []string) {
	fs := flag.NewFlagSet("vm", flag.ExitOnError)
	meta := fs.String("meta", "http://198.51.100.10:8080", "metadata service")
	ip := fs.String("ip", "", "this VM's public address")
	_ = fs.Parse(args)
	log.SetFlags(log.Ltime)
	if out, err := exec.Command("ssh-keygen", "-A").CombinedOutput(); err != nil {
		log.Fatalf("ssh-keygen -A: %v %s", err, out)
	}
	hc := &http.Client{Timeout: 10 * time.Second}
	var ud []byte
	for {
		res, err := hc.Get(*meta + "/lab/vm/" + *ip + "/userdata")
		if err == nil {
			if res.StatusCode == http.StatusOK {
				var b bytes.Buffer
				_, _ = b.ReadFrom(res.Body)
				ud = b.Bytes()
			}
			res.Body.Close()
		}
		if len(ud) > 0 {
			break
		}
		time.Sleep(time.Second)
	}
	must(os.MkdirAll("/var/lib/privlab", 0o700))
	must(os.WriteFile("/var/lib/privlab/user-data", ud, 0o700))
	log.Printf("running user data (%d bytes)", len(ud))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/sh", "/var/lib/privlab/user-data").CombinedOutput()
	if err != nil {
		log.Printf("user data failed: %v %s", err, out)
	}
	console, _ := os.ReadFile(cloud.LinuxBootstrapLog)
	res, err := hc.Post(*meta+"/lab/vm/"+*ip+"/console", "text/plain", bytes.NewReader(console))
	if err != nil {
		log.Fatalf("post console: %v", err)
	}
	res.Body.Close()
	log.Printf("first boot done; console %d bytes posted (%s)", len(console), res.Status)
}
