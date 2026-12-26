package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// cloudVM is an in-process SSH server standing in for a new cloud server
// (card PD2): it accepts only the bootstrap user's one-time key and runs
// the commands the cloud installer sends.
type cloudVM struct {
	addr, hostKey string
	user          ssh.PublicKey
	mu            sync.Mutex
	files         map[string][]byte
	cmds          []string
	installs      int
	revoked       bool
	preinstalled  bool
	hostFirewall  []string // host firewall scripts run (card B8)
}

func newCloudVM(t *testing.T) (*cloudVM, []byte) {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hs, _ := ssh.NewSignerFromKey(hostPriv)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, _ := ssh.MarshalPrivateKey(priv, "")
	up, _ := ssh.NewPublicKey(pub)
	vm := &cloudVM{hostKey: ssh.FingerprintSHA256(hs.PublicKey()), user: up, files: map[string][]byte{}}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(meta ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		vm.mu.Lock()
		defer vm.mu.Unlock()
		if meta.User() == cloud.BootstrapUser && !vm.revoked && bytes.Equal(k.Marshal(), vm.user.Marshal()) {
			return &ssh.Permissions{}, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(hs)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	vm.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go vm.serve(c, cfg)
		}
	}()
	return vm, pem.EncodeToMemory(blk)
}

func (vm *cloudVM) serve(c net.Conn, cfg *ssh.ServerConfig) {
	defer c.Close()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			defer ch.Close()
			for r := range creqs {
				if r.Type != "exec" {
					_ = r.Reply(false, nil)
					continue
				}
				_ = r.Reply(true, nil)
				cmd := string(r.Payload[4:])
				in, _ := io.ReadAll(ch)
				out, code := vm.run(cmd, in)
				_, _ = ch.Write([]byte(out))
				st := make([]byte, 4)
				binary.BigEndian.PutUint32(st, uint32(code))
				_, _ = ch.SendRequest("exit-status", false, st)
				return
			}
		}()
	}
}

func (vm *cloudVM) run(cmd string, in []byte) (string, int) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.cmds = append(vm.cmds, cmd)
	switch {
	case cmd == sshPlatform:
		out := "Linux x86_64\ndeb\n"
		if vm.preinstalled {
			out += "preinstalled\n"
		}
		return out, 0
	case cmd == sshUname:
		return "Linux x86_64\n", 0
	case cmd == sshMktemp:
		return "/tmp/eridian-enroll.ABCDEFGH\n", 0
	case strings.HasPrefix(cmd, "umask 077 && cat > "):
		vm.files[strings.Trim(strings.TrimPrefix(cmd, "umask 077 && cat > "), "'")] = in
		return "", 0
	case strings.HasPrefix(cmd, "sha256sum "):
		s := sha256.Sum256(vm.files[strings.Trim(strings.TrimPrefix(cmd, "sha256sum "), "'")])
		return hex.EncodeToString(s[:]) + "  file\n", 0
	case strings.HasPrefix(cmd, "sudo -n sh -s -- "):
		if !strings.Contains(string(in), "# eridian:install-linux") && !strings.Contains(string(in), "# eridian:configure-linux") {
			return "", 64
		}
		vm.installs++
		return "Node key fingerprint: sha256:" + strings.Repeat("ab", 32) + "\n", 0
	case cmd == "sudo -n sh -s" && strings.Contains(string(in), "# eridian:host-firewall"):
		vm.hostFirewall = append(vm.hostFirewall, string(in))
		return "opened: ufw\n", 0
	case cmd == "sudo -n sh -s" && strings.Contains(string(in), "# eridian:revoke-bootstrap"):
		vm.revoked = true
		return "revoked\n", 0
	case strings.HasPrefix(cmd, "rm -rf -- "):
		return "", 0
	}
	return "", 127
}

// TestCloudInstallerOverSSH (card PD2): the cloud installer reuses the SSH
// driver: the dial test reports the host key without authenticating, the
// install refuses any other key, copies the controller's verified package
// and reports the node key, and revoking removes the bootstrap access so
// the one-time key no longer logs in.
func TestCloudInstallerOverSSH(t *testing.T) {
	ctx := context.Background()
	vm, key := newCloudVM(t)
	inst := &CloudInstaller{}
	target := cloud.InstallTarget{Transport: cloud.TransportSSH, Address: vm.addr, User: cloud.BootstrapUser, SSHKey: key}
	seen, err := inst.Probe(ctx, target)
	if err != nil || seen != vm.hostKey {
		t.Fatalf("probe: %q %v (want %s)", seen, err, vm.hostKey)
	}
	if len(vm.cmds) != 0 {
		t.Fatal("probe ran a command")
	}
	dir := t.TempDir()
	pkgPath := filepath.Join(dir, "eridian_1.0.0_amd64.deb")
	data := []byte("deb package bytes")
	if err := os.WriteFile(pkgPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	var asked apiv1.Platform
	req := cloud.InstallRequest{Name: "fra-edge-01", Roles: []apiv1.Role{apiv1.RoleAgent}, ControlListen: ":7405",
		ControllerCA: "sha256:" + strings.Repeat("cd", 32),
		Package: func(_ context.Context, plat apiv1.Platform, format string) (cloud.LocalPackage, error) {
			asked = plat
			if format != "deb" {
				t.Errorf("format %q", format)
			}
			return cloud.LocalPackage{Path: pkgPath, Name: "eridian_1.0.0_amd64.deb", SHA256: "sha256:" + hex.EncodeToString(sum[:])}, nil
		}}

	// A wrong pin: nothing is sent, the mismatch is the engine's error.
	req.Target = target
	req.Target.HostKey = "SHA256:" + strings.Repeat("A", 43)
	if _, err := inst.Install(ctx, req); !cloud.IsHostKeyMismatch(err) || !cloud.IsPermanent(err) || vm.installs != 0 {
		t.Fatalf("mismatch: %v (installs %d)", err, vm.installs)
	}

	req.Target.HostKey = vm.hostKey
	res, err := inst.Install(ctx, req)
	if err != nil || res.Fingerprint != "sha256:"+strings.Repeat("ab", 32) || asked.OS != "linux" || asked.Arch != "amd64" || vm.installs != 1 {
		t.Fatalf("install: %+v %v (asked %+v)", res, err, asked)
	}
	if got := vm.files["/tmp/eridian-enroll.ABCDEFGH/eridian_1.0.0_amd64.deb"]; !bytes.Equal(got, data) {
		t.Fatalf("uploaded %q", got)
	}
	for _, c := range vm.cmds {
		if strings.Contains(c, "curl") || strings.Contains(c, "wget") || strings.Contains(c, "controller-url") {
			t.Fatalf("server asked to reach out: %s", c)
		}
	}
	// Card B8: after installing, the control and role ports are opened in
	// an active host firewall (Vultr's Ubuntu image runs ufw).
	// B8 follow-up: nameserver port 53 too (the provider firewall gates it).
	if len(vm.hostFirewall) != 1 || !strings.Contains(vm.hostFirewall[0], `ports="7405 7401"`) || !strings.Contains(vm.hostFirewall[0], `53/udp 53/tcp`) {
		t.Fatalf("host firewall scripts: %q", vm.hostFirewall)
	}
	// B9: the result records what was opened (CloudServer.HostFirewall).
	if res.HostFirewall != "ufw" {
		t.Fatalf("host firewall result %q", res.HostFirewall)
	}

	// Preinstalled image: configure only, no package needed.
	vm.mu.Lock()
	vm.preinstalled = true
	vm.mu.Unlock()
	req.Package = func(context.Context, apiv1.Platform, string) (cloud.LocalPackage, error) {
		t.Error("package asked for a preinstalled server")
		return cloud.LocalPackage{}, io.EOF
	}
	if res, err := inst.Install(ctx, req); err != nil || res.Fingerprint == "" {
		t.Fatalf("preinstalled: %+v %v", res, err)
	}

	if err := inst.Revoke(ctx, req.Target); err != nil || !vm.revoked {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := inst.Install(ctx, req); err == nil || !strings.Contains(err.Error(), "authentication") {
		t.Fatalf("login after revoke: %v", err)
	}
}
