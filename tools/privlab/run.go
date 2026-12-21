package main

// privlab run: builds the lab with the docker CLI, runs the PD6 scenario
// against it from the host (the operator's workstation on the LAN talks
// to the console at 10.66.1.10:7400 over the lan bridge) and writes
// evidence. See main.go for the topology.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	apiv1 "eridian/api/v1"
)

const (
	lanNet, pubNet = "pd6-lan", "pd6-pub"
	lanCIDR        = "10.66.1.0/24"
	pubCIDR        = "198.51.100.0/24"
	routerLAN      = "10.66.1.2"
	routerPub      = "198.51.100.2" // the controller's egress (NAT) address
	ctlIP          = "10.66.1.10"
	lan1IP         = "10.66.1.11"
	lanClientIP    = "10.66.1.20"
	cloudIP        = "198.51.100.10"
	vm1IP          = "198.51.100.21"
	remoteIP       = "198.51.100.30"
	pubClientIP    = "198.51.100.40"
	image          = "eridian-privlab"
	ownerEmail     = "owner@lab.test"
	ownerPassword  = "privlab owner password 0001"
	zoneHost       = "files.example.test"
	edgeDomain     = "edge.example.test"
)

type host struct{ name, hostname, net, ip string }

var hosts = []host{
	{"router", "router", lanNet, routerLAN},
	{"ctl", "controller", lanNet, ctlIP},
	{"lan1", "lan-1", lanNet, lan1IP},
	{"lanclient", "lan-client", lanNet, lanClientIP},
	{"cloud", "cloud-api", pubNet, cloudIP},
	{"vm1", "vm-1", pubNet, vm1IP},
	{"remote1", "remote-1", pubNet, remoteIP},
	{"pubclient", "public-client", pubNet, pubClientIP},
}

type step struct {
	Name   string  `json:"name"`
	At     float64 `json:"at_seconds"`
	Detail string  `json:"detail"`
}

type evidence struct {
	Schema    string            `json:"schema"`
	StartedAt time.Time         `json:"started_at"`
	Package   string            `json:"package"`
	Topology  map[string]string `json:"topology"`
	Steps     []step            `json:"steps"`
	Firewall  map[string]int64  `json:"firewall_drops"`
	Control   map[string]int64  `json:"firewall_negative_control,omitempty"`
	Passed    bool              `json:"passed"`
	Failure   string            `json:"failure,omitempty"`
}

type labRun struct {
	dir, out, deb string
	ev            *evidence
	start         time.Time
	c             *apiClient
	ids           map[string]string // lab host → node ID
	fps           map[string]string
}

func runLab(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	dir := fs.String("lab", "", "lab directory mounted at /lab (bin/privlab, pkgs/*.deb)")
	out := fs.String("out", "", "evidence directory")
	keep := fs.Bool("keep", false, "leave the lab running (browser walkthrough)")
	down := fs.Bool("down", false, "only remove the lab")
	_ = fs.Parse(args)
	log.SetFlags(log.Ltime)
	if *down {
		teardown()
		return
	}
	abs, err := filepath.Abs(*dir)
	must(err)
	debs, _ := filepath.Glob(filepath.Join(abs, "pkgs", "eridian_*_amd64.deb"))
	if len(debs) != 1 {
		log.Fatalf("want exactly one eridian_*_amd64.deb in %s/pkgs, got %v", abs, debs)
	}
	r := &labRun{dir: abs, out: *out, deb: filepath.Base(debs[0]), start: time.Now(), ids: map[string]string{}, fps: map[string]string{},
		ev: &evidence{Schema: "eridian.pd6_lab_evidence/v1", StartedAt: time.Now().UTC(), Package: filepath.Base(debs[0]),
			Topology: map[string]string{}, Firewall: map[string]int64{}}}
	for _, h := range hosts {
		r.ev.Topology[h.name] = h.net + " " + h.ip
	}
	r.ev.Topology["router"] += " + " + pubNet + " " + routerPub + " (NAT, drops inbound)"
	defer func() {
		if p := recover(); p != nil {
			r.ev.Failure = fmt.Sprint(p)
			log.Printf("FAILED: %v", p)
			r.collectLogs()
		}
		r.writeEvidence()
		if !*keep {
			teardown()
		} else {
			log.Printf("lab left running: console http://%s:7400 owner %s / %s", ctlIP, ownerEmail, ownerPassword)
		}
		if !r.ev.Passed {
			os.Exit(1)
		}
	}()
	r.scenario()
	r.ev.Passed = true
	log.Printf("PASS")
}

func (r *labRun) step(name, format string, a ...any) {
	s := step{Name: name, At: time.Since(r.start).Round(100 * time.Millisecond).Seconds(), Detail: fmt.Sprintf(format, a...)}
	r.ev.Steps = append(r.ev.Steps, s)
	log.Printf("STEP %s: %s", name, s.Detail)
}

func failf(format string, a ...any) { panic(fmt.Sprintf(format, a...)) }

// ---- docker -------------------------------------------------------------

func docker(stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	return b.String(), err
}

func sh(c, script string) string {
	out, err := docker(nil, "exec", "pd6-"+c, "sh", "-c", script)
	if err != nil {
		failf("%s: %s: %v\n%s", c, script, err, tail(out, 3000))
	}
	return out
}

func shOK(c, script string) (string, bool) {
	out, err := docker(nil, "exec", "pd6-"+c, "sh", "-c", script)
	return out, err == nil
}

func put(c, path string, data []byte, mode string) {
	if out, err := docker(data, "exec", "-i", "pd6-"+c, "sh", "-c", "cat >"+path+" && chmod "+mode+" "+path); err != nil {
		failf("write %s:%s: %v %s", c, path, err, out)
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func teardown() {
	var names []string
	for _, h := range hosts {
		names = append(names, "pd6-"+h.name)
	}
	_, _ = docker(nil, append([]string{"rm", "-f"}, names...)...)
	_, _ = docker(nil, "network", "rm", lanNet, pubNet)
}

func (r *labRun) up() {
	teardown()
	for _, n := range [][2]string{{lanNet, lanCIDR}, {pubNet, pubCIDR}} {
		if out, err := docker(nil, "network", "create", "--internal", "--subnet", n[1], n[0]); err != nil {
			failf("network %s: %v %s", n[0], err, out)
		}
	}
	for _, h := range hosts {
		args := []string{"run", "-d", "--name", "pd6-" + h.name, "--hostname", h.hostname, "--privileged", "--cgroupns=private",
			"--tmpfs", "/run", "--tmpfs", "/run/lock", "--network", h.net, "--ip", h.ip, "-v", r.dir + ":/lab:ro", image}
		if out, err := docker(nil, args...); err != nil {
			failf("run %s: %v %s", h.name, err, out)
		}
	}
	if out, err := docker(nil, "network", "connect", "--ip", routerPub, pubNet, "pd6-router"); err != nil {
		failf("router public leg: %v %s", err, out)
	}
	for _, h := range hosts {
		waitFor("systemd up on "+h.name, time.Minute, func() (bool, string) {
			out, _ := shOK(h.name, "systemctl is-system-running")
			s := strings.TrimSpace(out)
			return s == "running" || s == "degraded", s
		})
		switch {
		case h.name == "router":
		case h.net == lanNet:
			sh(h.name, "ip route replace default via "+routerLAN)
		default:
			// A route to the LAN exists, so any attempt to dial into it
			// reaches the router and is counted (not just unroutable).
			sh(h.name, "ip route replace "+lanCIDR+" via "+routerPub)
		}
	}
	sh("router", routerScript)
	r.step("lab-up", "networks %s (%s) and %s (%s), both --internal; %d hosts with systemd; router %s/%s masquerades lan→public and drops (counts) every packet from public that is not a reply",
		lanNet, lanCIDR, pubNet, pubCIDR, len(hosts), routerLAN, routerPub)
}

const routerScript = `set -e
lan=$(ip -o -4 addr show | awk '$4 ~ /^10\.66\.1\.2\// {print $2}')
pub=$(ip -o -4 addr show | awk '$4 ~ /^198\.51\.100\.2\// {print $2}')
[ -n "$lan" ] && [ -n "$pub" ]
sysctl -qw net.ipv4.ip_forward=1
iptables -F; iptables -t nat -F
for c in LAN_IN_NEW LAN_IN_STRAY ROUTER_IN; do iptables -N $c; iptables -A $c -j DROP; done
iptables -P FORWARD DROP
iptables -A FORWARD -i $lan -o $pub -j ACCEPT
iptables -A FORWARD -i $pub -o $lan -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A FORWARD -i $pub -p tcp --syn -j LAN_IN_NEW
iptables -A FORWARD -i $pub -p udp -m conntrack --ctstate NEW -j LAN_IN_NEW
iptables -A FORWARD -i $pub -p icmp --icmp-type echo-request -j LAN_IN_NEW
iptables -A FORWARD -i $pub -j LAN_IN_STRAY
iptables -A INPUT -i $pub -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A INPUT -i $pub -j ROUTER_IN
iptables -t nat -A POSTROUTING -s 10.66.1.0/24 -o $pub -j MASQUERADE
echo "router lan=$lan pub=$pub"
`

func firewall() map[string]int64 {
	out := map[string]int64{}
	for _, c := range []string{"LAN_IN_NEW", "LAN_IN_STRAY", "ROUTER_IN"} {
		s := sh("router", "iptables -L "+c+" -v -x -n | tail -n 1")
		f := strings.Fields(s)
		if len(f) == 0 {
			failf("counter %s: %q", c, s)
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			failf("counter %s: %q", c, s)
		}
		out[c] = n
	}
	return out
}

// ---- API ------------------------------------------------------------------

type apiClient struct {
	base string
	hc   *http.Client
	csrf string
}

func (a *apiClient) call(method, path string, body any, hdr map[string]string) (int, []byte, http.Header) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.csrf != "" {
		req.Header.Set(apiv1.CSRFHeader, a.csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := a.hc.Do(req)
	if err != nil {
		return 0, []byte(err.Error()), nil
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header
}

func (a *apiClient) must(want int, method, path string, body, out any, hdr map[string]string) {
	code, b, _ := a.call(method, path, body, hdr)
	if code != want {
		failf("%s %s: %d (want %d) %s", method, path, code, want, tail(string(b), 1500))
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			failf("%s %s: decode: %v", method, path, err)
		}
	}
}

func (a *apiClient) etag(path string) map[string]string {
	_, _, h := a.call("GET", path, nil, nil)
	return map[string]string{"If-Match": h.Get("ETag")}
}

func (a *apiClient) health(id string) apiv1.NodeHealth {
	var h apiv1.NodeHealth
	a.must(200, "GET", "/api/v1/nodes/"+id+"/health", nil, &h, nil)
	return h
}

func waitFor(what string, d time.Duration, f func() (bool, string)) string {
	deadline := time.Now().Add(d)
	last := ""
	for time.Now().Before(deadline) {
		ok, msg := f()
		last = msg
		if ok {
			return msg
		}
		time.Sleep(time.Second)
	}
	failf("timed out after %s waiting for %s; last: %s", d, what, tail(last, 2000))
	return ""
}

var fpRe = regexp.MustCompile(`sha256:[0-9a-f]{64}`)
var nodeRe = regexp.MustCompile(`node_[0-9a-z]{26}`)

// ---- scenario ---------------------------------------------------------------

func (r *labRun) scenario() {
	r.up()
	r.startCloud()
	r.startController()
	r.setupOwner()
	site := r.sites()
	r.enrollLAN(site)
	r.enrollRemote(site)
	r.provision(site)
	r.control()
	share := r.replicate()
	zone, svc := r.deliver(site, share)
	r.acme(svc)
	r.restarts(zone)
	r.firewallCheck()
}

func (r *labRun) startCloud() {
	sh("cloud", "nohup /lab/bin/privlab cloud -addr "+cloudIP+" -vms "+vm1IP+" -pkgdir /lab/pkgs -out /run/privlab >/var/log/privlab-cloud.log 2>&1 &")
	waitFor("mock cloud", 30*time.Second, func() (bool, string) {
		out, ok := shOK("cloud", "cat /run/privlab/info.json")
		return ok, out
	})
	sh("vm1", "nohup /lab/bin/privlab vm -meta http://"+cloudIP+":8080 -ip "+vm1IP+" >/var/log/privlab-vm.log 2>&1 &")
	r.step("mock-cloud", "AWS EC2 API :4566, metadata :8080, HTTPS package mirror :8443, ACME CA :14000, DNS (RFC 2136) :53 on %s; VM %s waits for user data (no sshd keys until first boot)", cloudIP, vm1IP)
}

func (r *labRun) startController() {
	var info map[string]any
	must(json.Unmarshal([]byte(sh("cloud", "cat /run/privlab/info.json")), &info))
	sum := strings.Fields(sh("cloud", "sha256sum /lab/pkgs/"+r.deb))[0]
	awsCred, _ := json.Marshal(info["aws_credential"])
	sh("ctl", "install -d -m 0750 /etc/eridian /var/lib/eridian")
	put("ctl", "/etc/eridian/aws-lab.json", awsCred, "0600")
	put("ctl", "/etc/eridian/pkg-ca.pem", []byte(sh("cloud", "cat /run/privlab/pkg-ca.pem")), "0644")
	// The lab CA (package mirror and ACME directory, both https) is added
	// to the roots the controller trusts, like an operator would install
	// a private CA.
	sh("ctl", "cat /etc/ssl/certs/ca-certificates.crt /etc/eridian/pkg-ca.pem >/etc/eridian/lab-roots.pem")
	cfg := map[string]any{
		"schema": "eridian.config/v1", "roles": []string{"controller"}, "data_dir": "/var/lib/eridian",
		"controller": map[string]any{
			"listen": "0.0.0.0:7400", "node_listen": "0.0.0.0:7404", "public_url": "http://" + ctlIP + ":7400",
			"acme": map[string]any{"directory_url": info["acme_directory"], "accept_terms": true, "email": "ops@example.test"},
			"cloud": map[string]any{
				"enroll_timeout": "10m",
				"credentials":    []map[string]string{{"name": "aws-lab", "provider": "aws", "file": "/etc/eridian/aws-lab.json"}},
				"packages":       []map[string]string{{"os": "linux", "arch": "amd64", "url": "https://" + cloudIP + ":8443/" + r.deb, "sha256": sum}},
			},
		},
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	put("ctl", "/etc/eridian/eridian.json", b, "0600")
	put("ctl", "/etc/systemd/system/privlab-controller.service", []byte(`[Unit]
Description=Eridian controller (PD6 lab: AWS adapter pointed at the mock EC2 API)
After=network-online.target
[Service]
Environment=SSL_CERT_FILE=/etc/eridian/lab-roots.pem
ExecStart=/lab/bin/privlab controller -config /etc/eridian/eridian.json -aws http://`+cloudIP+`:4566 -pkg-ca /etc/eridian/pkg-ca.pem
Restart=on-failure
[Install]
WantedBy=multi-user.target
`), "0644")
	sh("ctl", "systemctl daemon-reload && systemctl enable --now privlab-controller")
	jar, _ := cookiejar.New(nil)
	r.c = &apiClient{base: "http://" + ctlIP + ":7400", hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	waitFor("controller /healthz", time.Minute, func() (bool, string) {
		if out, ok := shOK("ctl", "systemctl is-failed privlab-controller"); ok && strings.TrimSpace(out) == "failed" {
			failf("controller failed: %s", sh("ctl", "journalctl -u privlab-controller --no-pager | tail -n 5"))
		}
		code, b, _ := r.c.call("GET", "/healthz", nil, nil)
		return code == 200, fmt.Sprintf("%d %s", code, b)
	})
	r.step("controller-up", "controller on %s (lan): console :7400, node listener :7404 for LAN nodes only; ACME directory %v; package %s sha256 %s from the mirror",
		ctlIP, info["acme_directory"], r.deb, sum)
}

func (r *labRun) setupOwner() {
	tok := strings.TrimSpace(sh("ctl", "cat /var/lib/eridian/controller/bootstrap-token"))
	var sess apiv1.Session
	r.c.must(201, "POST", "/api/v1/setup/owner", apiv1.OwnerSetup{Schema: apiv1.SchemaOwnerSetup, BootstrapToken: tok,
		Email: ownerEmail, DisplayName: "Lab Owner", Password: ownerPassword}, &sess, nil)
	r.c.csrf = sess.CSRFToken
	var w apiv1.SetupWizard
	r.c.must(200, "GET", "/api/v1/setup/wizard", nil, &w, nil)
	hdr := map[string]string{}
	if w.Revision != 0 {
		hdr["If-Match"] = apiv1.ETag(w.Revision)
	}
	r.c.must(200, "PUT", "/api/v1/setup/cluster", apiv1.ClusterRequest{Schema: apiv1.SchemaClusterRequest, Name: "PD6 private lab"}, &w, hdr)
	if w.Revision != 0 {
		hdr["If-Match"] = apiv1.ETag(w.Revision)
	}
	r.c.must(200, "POST", "/api/v1/setup/complete", apiv1.SetupComplete{Schema: apiv1.SchemaSetupComplete, SkipServers: true}, &w, hdr)
	r.step("owner", "owner %s created with the bootstrap token; setup completed", ownerEmail)
	// The controller's egress (NAT) address, from the console's settings:
	// first-boot keys are accepted from it only.
	var s apiv1.Settings
	r.c.must(200, "GET", "/api/v1/settings/cluster", nil, &s, nil)
	doc := s.Current
	if doc.Values == nil {
		doc.Values = map[string]json.RawMessage{}
	}
	doc.Values["cloud.egress_addresses"], _ = json.Marshal([]string{routerPub + "/32"})
	doc.Reauth = &apiv1.CredentialReauth{Password: ownerPassword}
	r.c.must(200, "PUT", "/api/v1/settings/cluster", doc, nil, map[string]string{"If-Match": apiv1.ETag(doc.Revision)})
	r.step("egress", "setting cloud.egress_addresses = %s/32 (the router's NAT address)", routerPub)
}

func (r *labRun) sites() apiv1.Site {
	var site apiv1.Site
	r.c.must(201, "POST", "/api/v1/sites", apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "Edge", Description: "LAN, remote site and cloud edges"}, &site, nil)
	return site
}

func (r *labRun) approve(name, id, fp, siteID string) {
	r.c.must(200, "POST", "/api/v1/nodes/"+id+"/approve", apiv1.NodeApproval{Schema: apiv1.SchemaNodeApproval, Fingerprint: fp}, nil, r.c.etag("/api/v1/nodes/"+id))
	r.c.must(200, "POST", "/api/v1/nodes/"+id+"/assignment", apiv1.NodeAssignment{Schema: apiv1.SchemaNodeAssignment, SiteID: siteID, GroupIDs: []string{}},
		nil, r.c.etag("/api/v1/nodes/"+id))
	r.ids[name], r.fps[name] = id, fp
}

func (r *labRun) waitOnline(name string, since time.Time) apiv1.NodeHealth {
	var h apiv1.NodeHealth
	waitFor(name+" online and in sync", 3*time.Minute, func() (bool, string) {
		h = r.c.health(r.ids[name])
		return h.Connectivity == apiv1.ConnOnline && h.InSync && h.LastHeartbeatAt != nil && h.LastHeartbeatAt.After(since),
			fmt.Sprintf("%s in_sync=%v applied=%d/%d mode=%s err=%s", h.Connectivity, h.InSync, h.AppliedRevision, h.DesiredRevision, h.ReachMode, h.ApplyError)
	})
	return h
}

func (r *labRun) enrollLAN(site apiv1.Site) {
	sh("lan1", "ERIDIAN_ROLES=agent,lookup,edge ERIDIAN_CONTROLLER_URL=https://"+ctlIP+":7404 ERIDIAN_NO_START=1 dpkg -i /lab/pkgs/"+r.deb+" >/tmp/install.log 2>&1")
	var inv apiv1.Invitation
	r.c.must(201, "POST", "/api/v1/invitations", apiv1.InvitationRequest{Schema: apiv1.SchemaInvitationRequest, Label: "lan-1"}, &inv, nil)
	out := sh("lan1", "runuser -u eridian -- env ERIDIAN_ENROLL_TOKEN='"+inv.Token+"' eridian enroll --config /etc/eridian/eridian.json --hostname lan-1 2>&1")
	id, fp := nodeRe.FindString(out), fpRe.FindString(out)
	if id == "" || fp == "" {
		failf("lan-1 enroll output: %s", out)
	}
	r.approve("lan1", id, fp, site.ID)
	// LAN edges serve internal clients only (card PD3): the node record
	// sets exposure internal; the node keeps dialing the controller.
	r.c.must(200, "PUT", "/api/v1/nodes/"+id+"/reach", apiv1.NodeReachRequest{Schema: apiv1.SchemaNodeReachRequest,
		Mode: apiv1.ReachNodeDials, Exposure: apiv1.ExposureInternal}, nil, nil)
	t := time.Now()
	sh("lan1", "systemctl start eridian")
	h := r.waitOnline("lan1", t)
	r.step("lan-node", "lan-1 (%s) installed from %s with ERIDIAN_CONTROLLER_URL=https://%s:7404, enrolled with a one-use invitation, approved by fingerprint %s; online, in sync, reach mode %s; edge exposure internal",
		id, r.deb, ctlIP, fp, h.ReachMode)
}

func (r *labRun) enrollRemote(site apiv1.Site) {
	var list apiv1.ReachEnrollmentList
	r.c.must(200, "GET", "/api/v1/reach/enrollments", nil, &list, nil)
	out := sh("remote1", "ERIDIAN_ROLES=agent,lookup,edge ERIDIAN_CONTROL_LISTEN=:7405 ERIDIAN_CONTROLLER_CA="+list.CAPin+" dpkg -i /lab/pkgs/"+r.deb+" 2>&1")
	key := fpRe.FindString(sh("remote1", "eridian identity --config /etc/eridian/eridian.json"))
	conf := sh("remote1", "cat /etc/eridian/eridian.json")
	if strings.Contains(conf, "controller_url") || !strings.Contains(conf, "control_listener") || key == "" {
		failf("remote-1 config after install: %s\n%s", conf, out)
	}
	var re apiv1.ReachEnrollment
	r.c.must(201, "POST", "/api/v1/reach/enrollments", apiv1.ReachEnroll{Schema: apiv1.SchemaReachEnroll, Address: remoteIP + ":7405",
		HostKey: key, Name: "remote-1", Public: true}, &re, nil)
	waitFor("remote-1 enrolled over the controller's connection", 2*time.Minute, func() (bool, string) {
		r.c.must(200, "GET", "/api/v1/reach/enrollments/"+re.ID, nil, &re, nil)
		return re.State == apiv1.ReachEnrollEnrolled, string(re.State)
	})
	r.approve("remote1", re.NodeID, re.Fingerprint, site.ID)
	h := r.waitOnline("remote1", time.Now().Add(-time.Minute))
	if h.ReachMode != apiv1.ReachControllerDials || h.LastControllerDialedAt == nil || h.LastNodeDialedAt != nil {
		failf("remote-1 directions: %+v", h)
	}
	r.step("remote-node", "remote-1 (%s, public %s) installed with ERIDIAN_CONTROL_LISTEN=:7405 and the CA pin only (no controller URL in its config); controller dialed it, enrolled it pinned to key %s, approved; online over controller-opened connections only (mode %s, last node-dialed heartbeat: none)",
		re.NodeID, remoteIP, key, h.ReachMode)
}

func (r *labRun) provision(site apiv1.Site) {
	var info map[string]any
	must(json.Unmarshal([]byte(sh("cloud", "cat /run/privlab/info.json")), &info))
	var acc apiv1.CloudAccount
	r.c.must(201, "POST", "/api/v1/cloud-accounts", apiv1.CloudAccountRequest{Schema: apiv1.SchemaCloudAccountRequest,
		Provider: apiv1.CloudAWS, Name: "AWS lab", CredentialRef: "aws-lab"}, &acc, nil)
	if acc.Status != apiv1.CloudConnected {
		failf("account: %+v", acc)
	}
	req := apiv1.CloudProvisionRequest{Schema: apiv1.SchemaCloudProvisionRequest, AccountID: acc.ID, Region: "us-east-1",
		Image: info["aws_image"].(string), Size: "t3.medium@us-east-1", Network: info["aws_subnet"].(string), DiskGiB: 16, Quantity: 1,
		NamePrefix: "aws", Roles: []apiv1.Role{apiv1.RoleAgent, apiv1.RoleEdge}, Placement: &apiv1.CloudPlacement{SiteID: site.ID},
		IdempotencyKey: "pd6-lab-1"}
	var est apiv1.CloudEstimate
	r.c.must(200, "POST", "/api/v1/cloud-provisions/estimate", req, &est, nil)
	fw, _ := json.Marshal(est.Firewall)
	req.ConfirmMonthlyUSDMicros = est.MonthlyUSDMicros
	var p apiv1.CloudProvision
	r.c.must(201, "POST", "/api/v1/cloud-provisions", req, &p, nil)
	waitFor("provision awaiting approval", 8*time.Minute, func() (bool, string) {
		r.c.must(200, "GET", "/api/v1/cloud-provisions/"+p.ID, nil, &p, nil)
		if p.State == apiv1.CloudFailed {
			b, _ := json.Marshal(p)
			failf("provision failed: %s", b)
		}
		step := ""
		if len(p.Servers) > 0 {
			step = string(p.Servers[0].State) + " " + p.Servers[0].Step
		}
		return p.State == apiv1.CloudAwaitingApproval, string(p.State) + " " + step
	})
	sv := p.Servers[0]
	if sv.Address != vm1IP || sv.HostKeySource != apiv1.HostKeyConsole || sv.Transport != "ssh" || sv.ControlAddress != vm1IP+":7405" {
		b, _ := json.Marshal(sv)
		failf("server bring-up: %s", b)
	}
	r.approve("vm1", sv.NodeID, sv.Fingerprint, site.ID)
	h := r.waitOnline("vm1", time.Now().Add(-time.Minute))
	waitFor("bootstrap revoked", 2*time.Minute, func() (bool, string) {
		r.c.must(200, "GET", "/api/v1/cloud-provisions/"+p.ID, nil, &p, nil)
		return p.Servers[0].Bootstrap == apiv1.BootstrapRevoked, p.Servers[0].Bootstrap
	})
	conf := sh("vm1", "cat /etc/eridian/eridian.json")
	if strings.Contains(conf, "controller_url") || !strings.Contains(conf, "control_listener") {
		failf("vm-1 config: %s", conf)
	}
	if _, ok := shOK("vm1", "test ! -e /etc/sudoers.d/eridian-bootstrap"); !ok {
		failf("vm-1 still has the bootstrap sudo rule")
	}
	ud := sh("vm1", "cat /var/lib/privlab/user-data")
	if strings.Contains(ud, "http") || strings.Contains(ud, "erdn1.") || !strings.Contains(ud, `from="`+routerPub+`/32"`) {
		failf("user data reaches out or lacks the egress restriction: %s", ud)
	}
	r.step("cloud-provision", "AWS (mock EC2) instance %s at %s: user data only adds a one-time key from=\"%s/32\" (no URL, no token); controller pinned host key %s from the console, SSH-installed %s (pushed from its package store), enrolled the node over %s, approved (%s); bootstrap %s, sudo rule gone; firewall plan %s; node online mode %s",
		sv.InstanceID, sv.Address, routerPub, sv.HostKey, r.deb, sv.ControlAddress, sv.NodeID, p.Servers[0].Bootstrap, fw, h.ReachMode)
}

// insync waits until name applied a snapshot newer than rev.
func (r *labRun) insync(name string, rev uint64) apiv1.NodeHealth {
	var h apiv1.NodeHealth
	waitFor(name+" applied a newer snapshot", 2*time.Minute, func() (bool, string) {
		h = r.c.health(r.ids[name])
		return h.InSync && h.AppliedRevision > rev, fmt.Sprintf("applied %d desired %d (before %d) %s", h.AppliedRevision, h.DesiredRevision, rev, h.ApplyError)
	})
	return h
}

// agentSettings changes a node's override record (kept values, If-Match)
// and waits until the node reports it applied.
func (r *labRun) agentSettings(id string, change func(*apiv1.AgentSettings)) apiv1.NodeAgentSettings {
	var nv apiv1.NodeAgentSettings
	r.c.must(200, "GET", "/api/v1/nodes/"+id+"/agent-settings", nil, &nv, nil)
	rec := nv.Override
	rec.Schema = apiv1.SchemaAgentSettings
	rec.Values = map[string]json.RawMessage{}
	for k, v := range nv.Override.Values {
		rec.Values[k] = v
	}
	rec.Note = "PD6 lab"
	change(&rec)
	hdr := map[string]string{}
	if rec.Revision > 0 {
		hdr["If-Match"] = apiv1.ETag(rec.Revision)
	}
	r.c.must(200, "PUT", "/api/v1/nodes/"+id+"/agent-settings", rec, nil, hdr)
	waitFor("agent settings applied on "+id, 2*time.Minute, func() (bool, string) {
		r.c.must(200, "GET", "/api/v1/nodes/"+id+"/agent-settings", nil, &nv, nil)
		return nv.State == apiv1.AgentApplied, string(nv.State)
	})
	return nv
}

func (r *labRun) control() {
	vm, rem := r.ids["vm1"], r.ids["remote1"]
	// Settings.
	before := r.c.health(vm).AppliedRevision
	scan := 45
	r.agentSettings(vm, func(a *apiv1.AgentSettings) { a.ScanIntervalMinutes = &scan })
	h := r.insync("vm1", before)
	// Every edge gets its HTTPS listener from the console (none has
	// edge.tls_listen in its file; the cloud server was installed by the
	// controller). The new address is a trial the controller probes.
	tlsVal, _ := json.Marshal(":7443")
	states := map[string]apiv1.AgentApplyState{}
	for _, n := range []string{"vm1", "remote1", "lan1"} {
		nv := r.agentSettings(r.ids[n], func(a *apiv1.AgentSettings) { a.Values[apiv1.NodeKeyListenEdgeTLS] = tlsVal })
		states[n] = nv.State
	}
	for n, ip := range map[string]string{"vm1": vm1IP, "remote1": remoteIP, "lan1": lan1IP} {
		waitFor(n+" edge HTTPS listener bound", 2*time.Minute, func() (bool, string) {
			out, _ := shOK(n, "ss -Htln 'sport = :7443'")
			return strings.Contains(out, ":7443"), ip + " " + out
		})
	}
	r.step("control-settings", "agent settings (scan interval 45m) applied by vm-1 over the controller-dialed stream (snapshot %d→%d); listen.edge_tls :7443 set from the console on vm-1, remote-1, lan-1 (%v) and bound on each (no file value)", before, h.AppliedRevision, states)

	// Rollout.
	spec := func(domains ...string) apiv1.ServiceRequest {
		return apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "media", Domains: domains,
			Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP},
			Origin: apiv1.ServiceOrigin{Kind: apiv1.OriginProxy, Endpoints: []apiv1.OriginEndpoint{
				{Name: "primary", Kind: apiv1.EndpointUpstream, URL: "https://origin.example.test"}}},
			Targets: apiv1.ServiceTargets{NodeIDs: []string{vm, rem}}, Cache: &apiv1.CachePolicy{DefaultTTLSeconds: 60}}
	}
	var svc apiv1.Service
	r.c.must(201, "POST", "/api/v1/services", spec("media.example.test"), &svc, nil)
	next := spec("media.example.test", "media2.example.test")
	var d apiv1.ServiceDraft
	r.c.must(201, "POST", "/api/v1/drafts", apiv1.ServiceDraftRequest{Schema: apiv1.SchemaServiceDraftRequest, ServiceID: svc.ID, Spec: &next}, &d, nil)
	r.c.must(201, "POST", "/api/v1/drafts/"+d.ID+"/rollout", apiv1.RolloutRequest{Schema: apiv1.SchemaRolloutRequest,
		Strategy: apiv1.RolloutStrategy{Stages: []apiv1.RolloutStage{{Percent: 100}}}}, nil, map[string]string{"If-Match": apiv1.ETag(d.Revision)})
	var ro apiv1.ServiceRollout
	waitFor("rollout applied on both controller-dialed nodes", 2*time.Minute, func() (bool, string) {
		r.c.must(200, "GET", "/api/v1/services/"+svc.ID+"/rollout", nil, &ro, nil)
		return ro.Progress.Applied == 2, fmt.Sprintf("%s %+v", ro.State, ro.Progress)
	})
	r.step("control-rollout", "service %s rolled out (draft %s, 100%%): applied on vm-1 and remote-1 (%+v)", svc.ID, d.ID, ro.Progress)

	// Purge.
	before = r.c.health(vm).AppliedRevision
	var pg apiv1.CachePurge
	r.c.must(202, "POST", "/api/v1/services/"+svc.ID+"/purges", apiv1.CachePurgeRequest{Schema: apiv1.SchemaCachePurgeRequest,
		Paths: []string{"/assets/app.js"}}, &pg, nil)
	h = r.insync("vm1", before)
	r.step("control-purge", "purge seq %d for /assets/app.js delivered: vm-1 acknowledged snapshot %d", pg.Seq, h.AppliedRevision)

	// Node action: maintenance on and off.
	before = r.c.health(vm).AppliedRevision
	r.c.must(200, "POST", "/api/v1/nodes/"+vm+"/maintenance", apiv1.NodeMaintenance{Schema: apiv1.SchemaNodeMaintenance, Maintenance: true, Reason: "PD6 lab"}, nil, r.c.etag("/api/v1/nodes/"+vm))
	h = r.insync("vm1", before)
	if !h.Maintenance {
		failf("maintenance not on: %+v", h)
	}
	before = h.AppliedRevision
	r.c.must(200, "POST", "/api/v1/nodes/"+vm+"/maintenance", apiv1.NodeMaintenance{Schema: apiv1.SchemaNodeMaintenance, Maintenance: false}, nil, r.c.etag("/api/v1/nodes/"+vm))
	h = r.insync("vm1", before)
	r.step("control-node-action", "maintenance on then off for vm-1, each acknowledged (snapshot %d)", h.AppliedRevision)
}

func (r *labRun) replicate() apiv1.Share {
	for _, n := range []string{"lan1", "vm1", "remote1"} {
		sh(n, "install -d -o eridian -g eridian -m 0755 /srv/eridian/web")
	}
	sh("lan1", "head -c 3000000 /dev/urandom >/srv/eridian/web/from-lan.bin && printf '<h1>PD6 lab</h1>\\n' >/srv/eridian/web/index.html && chown eridian:eridian /srv/eridian/web/*")
	var sh1 apiv1.Share
	r.c.must(201, "POST", "/api/v1/shares", apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"}, &sh1, nil)
	for n, role := range map[string]apiv1.ShareRole{"lan1": apiv1.ShareReadWrite, "vm1": apiv1.ShareReadWrite, "remote1": apiv1.ShareReceiveOnly} {
		r.c.must(201, "PUT", "/api/v1/shares/"+sh1.ID+"/members/"+r.ids[n], apiv1.ShareMemberRequest{Schema: apiv1.SchemaShareMemberRequest,
			Role: role, Path: "/srv/eridian/web"}, nil, nil)
	}
	sum := func(n, f string) string {
		out, ok := shOK(n, "sha256sum /srv/eridian/web/"+f+" 2>/dev/null")
		if !ok || len(out) < 64 {
			return ""
		}
		return out[:64]
	}
	want := sum("lan1", "from-lan.bin")
	t := time.Now()
	for _, n := range []string{"vm1", "remote1"} {
		waitFor("from-lan.bin on "+n, 3*time.Minute, func() (bool, string) { return sum(n, "from-lan.bin") == want, sum(n, "from-lan.bin") })
	}
	lanToCloud := time.Since(t)
	sh("vm1", "head -c 2000000 /dev/urandom >/srv/eridian/web/from-cloud.bin && chown eridian:eridian /srv/eridian/web/from-cloud.bin")
	want2 := sum("vm1", "from-cloud.bin")
	t = time.Now()
	waitFor("from-cloud.bin on lan-1", 3*time.Minute, func() (bool, string) { return sum("lan1", "from-cloud.bin") == want2, sum("lan1", "from-cloud.bin") })
	cloudToLan := time.Since(t)
	var rs apiv1.ReachStatus
	r.c.must(200, "GET", "/api/v1/nodes/"+r.ids["vm1"]+"/reach", nil, &rs, nil)
	links, _ := json.Marshal(rs.PeerLinks)
	var rl apiv1.ReachStatus
	r.c.must(200, "GET", "/api/v1/nodes/"+r.ids["lan1"]+"/reach", nil, &rl, nil)
	r.step("replication", "share %s: lan-1 read_write, vm-1 read_write, remote-1 receive_only; from-lan.bin (3 MB, %s) on vm-1 and remote-1 in %.1fs; from-cloud.bin (2 MB, %s) on lan-1 in %.1fs; vm-1 on_lan=%v peer links %s; lan-1 on_lan=%v",
		sh1.ID, want, lanToCloud.Seconds(), want2, cloudToLan.Seconds(), rs.OnLAN, links, rl.OnLAN)
	return sh1
}

func (r *labRun) edgeMap() string {
	var page apiv1.Page[apiv1.NodeIdentity]
	r.c.must(200, "GET", "/api/v1/nodes?limit=100", nil, &page, nil)
	ip := map[string]string{r.ids["lan1"]: lan1IP, r.ids["vm1"]: vm1IP, r.ids["remote1"]: remoteIP}
	var parts []string
	for _, n := range page.Items {
		if a, ok := ip[n.ID]; ok {
			for _, l := range []string{n.Name, n.Hostname} {
				if l != "" {
					first, _, _ := strings.Cut(l, ".")
					parts = append(parts, strings.ToLower(first)+"="+a)
				}
			}
		}
	}
	return strings.Join(parts, ",")
}

type fetchLine struct {
	LookupStatus int    `json:"lookup_status"`
	Location     string `json:"location"`
	EdgeAddr     string `json:"edge_addr"`
	Status       int    `json:"status"`
	SHA256       string `json:"sha256"`
	Issuer       string `json:"issuer"`
	Err          string `json:"error"`
}

// fetchFrom runs privlab fetch on lab host c. Redirects name the public
// ports (80/443, forwarded to 7403/7443 in production); the lab dials
// the edge listeners.
func fetchFrom(c string, args ...string) []fetchLine {
	out := sh(c, "/lab/bin/privlab fetch -http-port 7403 -https-port 7443 "+strings.Join(args, " "))
	var lines []fetchLine
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var f fetchLine
		if json.Unmarshal([]byte(l), &f) == nil {
			lines = append(lines, f)
		}
	}
	return lines
}

func (r *labRun) deliver(site apiv1.Site, share apiv1.Share) (apiv1.ZoneRoute, apiv1.Service) {
	var sv apiv1.Service
	r.c.must(201, "POST", "/api/v1/services", apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: "www", Domains: []string{"www.example.test"},
		Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP}, Origin: apiv1.ServiceOrigin{ShareID: share.ID},
		Targets: apiv1.ServiceTargets{SiteIDs: []string{site.ID}}, IndexDocument: "index.html"}, &sv, nil)
	var z apiv1.ZoneRoute
	r.c.must(201, "POST", "/api/v1/zones", apiv1.ZoneRouteRequest{Schema: apiv1.SchemaZoneRouteRequest, ServiceID: sv.ID, SiteID: site.ID,
		Hostname: zoneHost, EdgeDomain: edgeDomain, LookupNodeIDs: []string{r.ids["lan1"], r.ids["remote1"]}}, &z, nil)
	for _, n := range []string{"lan1", "vm1", "remote1"} {
		r.c.must(200, "POST", "/api/v1/nodes/"+r.ids[n]+"/delivery", apiv1.NodeDelivery{Schema: apiv1.SchemaNodeDelivery, Delivery: apiv1.DeliveryActive},
			nil, r.c.etag("/api/v1/nodes/"+r.ids[n]))
	}
	want := strings.TrimSpace(sh("lan1", "sha256sum /srv/eridian/web/from-lan.bin | cut -c1-64"))
	m := r.edgeMap()
	url := "http://" + zoneHost + "/from-lan.bin"
	// Internal client: the LAN lookup may pick any edge, internal ones included.
	var lanRes []fetchLine
	waitFor("LAN client served", 2*time.Minute, func() (bool, string) {
		lanRes = fetchFrom("lanclient", "-url", url, "-lookup", lan1IP+":7402", "-map", m, "-n", "1")
		return len(lanRes) == 1 && lanRes[0].Status == 200 && lanRes[0].SHA256 == want, fmt.Sprintf("%+v", lanRes)
	})
	lanRes = fetchFrom("lanclient", "-url", url, "-lookup", lan1IP+":7402", "-map", m, "-n", "12")
	lanEdges := map[string]int{}
	for _, f := range lanRes {
		if f.Status != 200 || f.SHA256 != want {
			failf("LAN client: %+v", f)
		}
		lanEdges[f.EdgeAddr]++
	}
	// Public client: the public lookup must never send it to the LAN edge.
	var pubRes []fetchLine
	waitFor("public client served", 2*time.Minute, func() (bool, string) {
		pubRes = fetchFrom("pubclient", "-url", url, "-lookup", remoteIP+":7402", "-map", m, "-n", "1")
		return len(pubRes) == 1 && pubRes[0].Status == 200 && pubRes[0].SHA256 == want, fmt.Sprintf("%+v", pubRes)
	})
	pubRes = fetchFrom("pubclient", "-url", url, "-lookup", remoteIP+":7402", "-map", m, "-n", "20")
	pubEdges := map[string]int{}
	for _, f := range pubRes {
		if f.Status != 200 || f.SHA256 != want || strings.HasPrefix(f.EdgeAddr, "10.") {
			failf("public client: %+v", f)
		}
		pubEdges[f.EdgeAddr]++
	}
	var rt apiv1.RouteTest
	r.c.must(200, "POST", "/api/v1/zones/"+z.ID+"/test", apiv1.RouteTestRequest{Schema: apiv1.SchemaRouteTestRequest, Path: "/from-lan.bin",
		LookupNodeID: r.ids["remote1"], ClientNetwork: apiv1.ClientNetworkPublic}, &rt, nil)
	if rt.Outcome != apiv1.RouteTestServed || rt.Trace == nil || rt.Trace.SelectedNodeID == r.ids["lan1"] {
		b, _ := json.Marshal(rt)
		failf("public route test: %s", b)
	}
	r.step("delivery", "zone %s (lookups lan-1, remote-1; edges lan-1 internal, remote-1 + vm-1 public): LAN client via lan-1 lookup 12/12 served, edges %v; public client via remote-1 lookup 20/20 served from public edges only %v; controller route test as public client selected %s",
		zoneHost, lanEdges, pubEdges, rt.Trace.SelectedNodeID)
	return z, sv
}

func (r *labRun) acme(sv apiv1.Service) {
	var info struct {
		DNS      string            `json:"dns"`
		TSIGName string            `json:"tsig_name"`
		RFC2136  map[string]string `json:"rfc2136"`
	}
	must(json.Unmarshal([]byte(sh("cloud", "cat /run/privlab/info.json")), &info))
	d, _ := json.Marshal(info.RFC2136)
	var cred apiv1.StoredCredential
	r.c.must(201, "POST", "/api/v1/credentials", apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "dns.rfc2136",
		Name: "Lab TSIG", Data: d, CredentialReauth: apiv1.CredentialReauth{Password: ownerPassword}}, &cred, nil)
	var p apiv1.DNSProvider
	r.c.must(201, "POST", "/api/v1/dns-providers", apiv1.DNSProviderRequest{Schema: apiv1.SchemaDNSProviderRequest, Name: "lab-dns", Kind: apiv1.DNSRFC2136,
		AuthRef: cred.ID, Zones: []string{"example.test"}, Settings: apiv1.DNSProviderSettings{Server: info.DNS, TSIGKeyName: info.TSIGName},
		Nameservers: []string{info.DNS}}, &p, nil)
	r.c.must(200, "POST", "/api/v1/dns-providers/"+p.ID+"/test", nil, &p, nil)
	var cert apiv1.Certificate
	// The edge host names (<node>.edge.example.test) the lookups redirect
	// to need a name of their own: *.example.test covers one label only.
	r.c.must(201, "POST", "/api/v1/certificates", apiv1.CertificateRequest{Schema: apiv1.SchemaCertificateRequest, Name: "wildcard", Source: apiv1.CertificateManaged,
		Domains: []string{"example.test", "*.example.test", "*." + edgeDomain}, Challenges: []apiv1.CertificateChallenge{
			{Domain: "example.test", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}, {Domain: "*.example.test", Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID},
			{Domain: "*." + edgeDomain, Type: apiv1.ChallengeDNS01, DNSProviderID: p.ID}}}, &cert, nil)
	waitFor("certificate active", 3*time.Minute, func() (bool, string) {
		r.c.must(200, "GET", "/api/v1/certificates/"+cert.ID, nil, &cert, nil)
		return cert.State == apiv1.CertificateActive, string(cert.State)
	})
	var cur apiv1.Service
	r.c.must(200, "GET", "/api/v1/services/"+sv.ID, nil, &cur, nil)
	req := apiv1.ServiceRequest{Schema: apiv1.SchemaServiceRequest, Name: cur.Name, Domains: cur.Domains, Listeners: []apiv1.ListenerKind{apiv1.ListenerHTTP, apiv1.ListenerHTTPS},
		Origin: cur.Origin, Targets: cur.Targets, IndexDocument: cur.IndexDocument, TLS: &apiv1.ServiceTLS{CertificateID: cert.ID}}
	r.c.must(200, "PUT", "/api/v1/services/"+sv.ID, req, nil, map[string]string{"If-Match": apiv1.ETag(cur.Revision)})
	put("pubclient", "/tmp/acme-ca.pem", []byte(sh("cloud", "cat /run/privlab/acme-ca.pem")), "0644")
	want := strings.TrimSpace(sh("lan1", "sha256sum /srv/eridian/web/from-lan.bin | cut -c1-64"))
	var res []fetchLine
	waitFor("HTTPS from the public edge with the ACME certificate", 3*time.Minute, func() (bool, string) {
		res = fetchFrom("pubclient", "-direct", "-url", "https://www.example.test/from-lan.bin", "-lookup", remoteIP+":7443", "-ca", "/tmp/acme-ca.pem")
		return len(res) == 1 && res[0].Status == 200 && res[0].SHA256 == want, fmt.Sprintf("%+v", res)
	})
	// The full client path: http zone URL -> lookup 307 to https on a
	// public edge -> certificate verified against the CA.
	m := r.edgeMap()
	var flow []fetchLine
	waitFor("public client over HTTPS through the lookup", 2*time.Minute, func() (bool, string) {
		flow = fetchFrom("pubclient", "-url", "http://"+zoneHost+"/from-lan.bin", "-lookup", remoteIP+":7402", "-map", m, "-ca", "/tmp/acme-ca.pem", "-n", "8")
		for _, f := range flow {
			if f.Status != 200 || f.SHA256 != want || !strings.HasPrefix(f.Location, "https://") || strings.HasPrefix(f.EdgeAddr, "10.") {
				return false, fmt.Sprintf("%+v", f)
			}
		}
		return len(flow) == 8, ""
	})
	edges := map[string]int{}
	for _, f := range flow {
		edges[f.EdgeAddr]++
	}
	stats := sh("cloud", "cat /run/privlab/stats.json")
	r.step("acme-dns01", "RFC 2136 provider %s (TSIG %s) tested; certificate %s for example.test, *.example.test, *.%s issued over dns-01 by the mock CA (stats %s); https://www.example.test on remote-1:7443 verified, issuer %q; public client http://%s -> 307 https -> 8/8 verified from public edges %v (cloud edge included)",
		p.ID, info.TSIGName, cert.ID, edgeDomain, strings.TrimSpace(stats), res[0].Issuer, zoneHost, edges)
}

func (r *labRun) restarts(z apiv1.ZoneRoute) {
	t := time.Now()
	sh("ctl", "systemctl restart privlab-controller")
	waitFor("controller back", time.Minute, func() (bool, string) {
		code, _, _ := r.c.call("GET", "/healthz", nil, nil)
		return code == 200, strconv.Itoa(code)
	})
	var sess apiv1.Session
	r.c.must(200, "GET", "/api/v1/session", nil, &sess, nil)
	for _, n := range []string{"lan1", "remote1", "vm1"} {
		h := r.waitOnline(n, t)
		if n != "lan1" && (h.LastControllerDialedAt == nil || h.LastControllerDialedAt.Before(t)) {
			failf("%s not redialed by the restarted controller: %+v", n, h)
		}
	}
	r.step("controller-restart", "controller restarted; session kept; lan-1 redialed the node listener, remote-1 and vm-1 were redialed by the new controller process (heartbeats after the restart over controller-opened connections)")
	for _, n := range []string{"vm1", "remote1", "lan1"} {
		t := time.Now()
		sh(n, "systemctl restart eridian")
		waitFor(n+" restarted agent reconnects", 3*time.Minute, func() (bool, string) {
			h := r.c.health(r.ids[n])
			return h.Connectivity == apiv1.ConnOnline && h.InSync && h.AgentStartedAt != nil && h.AgentStartedAt.After(t.Add(-time.Second)),
				fmt.Sprintf("%s started %v", h.Connectivity, h.AgentStartedAt)
		})
	}
	sh("lan1", "printf 'after restarts\\n' >/srv/eridian/web/after.txt && chown eridian:eridian /srv/eridian/web/after.txt")
	for _, n := range []string{"vm1", "remote1"} {
		waitFor("after.txt on "+n, 3*time.Minute, func() (bool, string) {
			out, _ := shOK(n, "cat /srv/eridian/web/after.txt")
			return strings.TrimSpace(out) == "after restarts", out
		})
	}
	// The lookups learn the new file from the edges' indexes; wait until
	// the public client is served (HTTPS from public edges).
	m := r.edgeMap()
	var res []fetchLine
	waitFor("public delivery of after.txt", 2*time.Minute, func() (bool, string) {
		res = fetchFrom("pubclient", "-url", "http://"+zoneHost+"/after.txt", "-lookup", remoteIP+":7402", "-map", m, "-ca", "/tmp/acme-ca.pem", "-n", "3")
		for _, f := range res {
			if f.Status != 200 || strings.HasPrefix(f.EdgeAddr, "10.") {
				return false, fmt.Sprintf("%+v", f)
			}
		}
		return len(res) == 3, ""
	})
	r.step("node-restarts", "eridian restarted on vm-1, remote-1 and lan-1: each back online and in sync (HTTPS listeners rebound from the committed console address); a new LAN file replicated to vm-1 and remote-1 and was served to the public client over HTTPS from public edges")
}

func (r *labRun) firewallCheck() {
	fw := firewall()
	r.ev.Firewall = fw
	for c, n := range fw {
		if n != 0 {
			failf("firewall chain %s dropped %d packets: something tried to enter the LAN", c, n)
		}
	}
	r.step("no-inbound", "router drop counters after the whole run: LAN_IN_NEW=%d LAN_IN_STRAY=%d ROUTER_IN=%d", fw["LAN_IN_NEW"], fw["LAN_IN_STRAY"], fw["ROUTER_IN"])
	// Negative control: an inbound attempt is blocked and counted.
	_, ok := shOK("pubclient", "nc -z -w 3 "+ctlIP+" 7404")
	after := firewall()
	r.ev.Control = after
	if ok || after["LAN_IN_NEW"] == 0 {
		failf("negative control: dial into the LAN ok=%v counters %v", ok, after)
	}
	r.step("negative-control", "public-client → %s:7404 refused at the router; LAN_IN_NEW counted %d (the counters work)", ctlIP, after["LAN_IN_NEW"])
}

func (r *labRun) collectLogs() {
	if r.out == "" {
		return
	}
	_ = os.MkdirAll(filepath.Join(r.out, "logs"), 0o755)
	logs := map[string][2]string{
		"controller.log": {"ctl", "journalctl -u privlab-controller --no-pager | tail -n 400"},
		"cloud.log":      {"cloud", "tail -n 300 /var/log/privlab-cloud.log"},
		"vm1-firstboot":  {"vm1", "cat /var/log/privlab-vm.log /var/log/eridian-bootstrap.log"},
		"vm1.log":        {"vm1", "journalctl -u eridian --no-pager | tail -n 300"},
		"remote1.log":    {"remote1", "journalctl -u eridian --no-pager | tail -n 300"},
		"lan1.log":       {"lan1", "journalctl -u eridian --no-pager | tail -n 300"},
		"router.txt":     {"router", "iptables -L -v -x -n; iptables -t nat -L -v -x -n"},
	}
	for f, c := range logs {
		out, _ := shOK(c[0], c[1])
		_ = os.WriteFile(filepath.Join(r.out, "logs", f), []byte(out), 0o644)
	}
}

func (r *labRun) writeEvidence() {
	if r.out == "" {
		return
	}
	_ = os.MkdirAll(r.out, 0o755)
	b, _ := json.MarshalIndent(r.ev, "", "  ")
	_ = os.WriteFile(filepath.Join(r.out, "evidence.json"), append(b, '\n'), 0o644)
	if r.ev.Passed {
		r.collectLogs()
	}
}
