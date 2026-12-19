package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	apiv1 "meridian/api/v1"
	"meridian/internal/enroll"
)

// fakeSSH is an in-process SSH server emulating a Linux host. It
// implements exactly the commands the ssh driver sends (with an in-memory
// filesystem) and performs the agent's real enrollment callback against
// the fixture controller when the install script runs.
type fakeSSH struct {
	t        *testing.T
	addr     string
	hostKey  string // SHA256:... fingerprint
	user     string
	clientPK ssh.PublicKey
	uname    string
	ctlURL   string
	nodeDir  string

	mu        sync.Mutex
	conns     int
	authed    int
	commands  []string
	files     map[string][]byte
	dirs      map[string]bool
	removed   []string
	scripts   []string
	installs  int
	failFirst int           // fail this many installs with exit 65
	block     chan struct{} // non-nil: install blocks until closed or killed
	killed    int
	enrolled  string // fingerprint of the enrolled key
}

func newFakeSSH(t *testing.T, f *fixture) (*fakeSSH, []byte) {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	cpk, _ := ssh.NewPublicKey(clientPub)
	s := &fakeSSH{
		t: t, hostKey: ssh.FingerprintSHA256(hostSigner.PublicKey()), user: "deploy", clientPK: cpk,
		uname: "Linux x86_64\n", ctlURL: f.url, nodeDir: filepath.Join(f.dir, "ssh-node"),
		files: map[string][]byte{}, dirs: map[string]bool{},
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == s.user && bytes.Equal(key.Marshal(), s.clientPK.Marshal()) {
				s.mu.Lock()
				s.authed++
				s.mu.Unlock()
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unknown key")
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.addr = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns++
			s.mu.Unlock()
			go s.serve(c, cfg)
		}
	}()
	return s, pem.EncodeToMemory(block)
}

func (s *fakeSSH) serve(c net.Conn, cfg *ssh.ServerConfig) {
	defer c.Close()
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go s.session(ch, creqs)
	}
}

func (s *fakeSSH) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmdc := make(chan string, 1)
	go func() {
		defer cancel() // channel closed by the client
		for r := range reqs {
			switch r.Type {
			case "exec":
				var p struct{ Command string }
				_ = ssh.Unmarshal(r.Payload, &p)
				_ = r.Reply(true, nil)
				cmdc <- p.Command
			case "signal":
				s.mu.Lock()
				s.killed++
				s.mu.Unlock()
				cancel()
			default:
				_ = r.Reply(false, nil)
			}
		}
	}()
	var cmd string
	select {
	case cmd = <-cmdc:
	case <-ctx.Done():
		return
	}
	s.mu.Lock()
	s.commands = append(s.commands, cmd)
	s.mu.Unlock()
	stdout, stderr, code := s.exec(ctx, cmd, ch)
	_, _ = io.WriteString(ch, stdout)
	_, _ = io.WriteString(ch.Stderr(), stderr)
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
}

func unquote(t *testing.T, s string) string {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		t.Errorf("not shell-quoted: %s", s)
		return s
	}
	return strings.ReplaceAll(s[1:len(s)-1], `'\''`, `'`)
}

// shArgs splits a command of single-quoted arguments.
func shArgs(s string) []string {
	var out []string
	for len(s) > 0 {
		s = strings.TrimLeft(s, " ")
		if s == "" {
			break
		}
		if s[0] != '\'' {
			i := strings.IndexByte(s, ' ')
			if i < 0 {
				i = len(s)
			}
			out = append(out, s[:i])
			s = s[i:]
			continue
		}
		// quoted, possibly with '\'' sequences
		var b strings.Builder
		i := 1
		for {
			j := strings.IndexByte(s[i:], '\'')
			b.WriteString(s[i : i+j])
			i += j + 1
			if strings.HasPrefix(s[i:], `\''`) {
				b.WriteByte('\'')
				i += 3
				continue
			}
			break
		}
		out = append(out, b.String())
		s = s[i:]
	}
	return out
}

func (s *fakeSSH) exec(ctx context.Context, cmd string, ch ssh.Channel) (string, string, int) {
	switch {
	case cmd == sshUname:
		return s.uname, "", 0
	case cmd == sshMktemp:
		var rb [6]byte
		_, _ = rand.Read(rb[:])
		dir := "/tmp/meridian-enroll." + hex.EncodeToString(rb[:])
		s.mu.Lock()
		s.dirs[dir] = true
		s.mu.Unlock()
		return dir + "\n", "", 0
	case strings.HasPrefix(cmd, "umask 077 && cat > "):
		path := unquote(s.t, strings.TrimPrefix(cmd, "umask 077 && cat > "))
		data, _ := io.ReadAll(ch)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.dirs[filepath.Dir(path)] {
			return "", "no such directory", 1
		}
		s.files[path] = data
		return "", "", 0
	case strings.HasPrefix(cmd, "sha256sum "):
		path := unquote(s.t, strings.TrimPrefix(cmd, "sha256sum "))
		s.mu.Lock()
		data, ok := s.files[path]
		s.mu.Unlock()
		if !ok {
			return "", "no such file", 1
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]) + "  " + path + "\n", "", 0
	case strings.HasPrefix(cmd, "rm -rf -- "):
		dir := unquote(s.t, strings.TrimPrefix(cmd, "rm -rf -- "))
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.dirs, dir)
		for p := range s.files {
			if strings.HasPrefix(p, dir+"/") {
				delete(s.files, p)
			}
		}
		s.removed = append(s.removed, dir)
		return "", "", 0
	case strings.HasPrefix(cmd, "sh -s -- ") || strings.HasPrefix(cmd, "sudo -n sh -s -- "):
		script, _ := io.ReadAll(ch)
		args := shArgs(strings.SplitN(cmd, "sh -s -- ", 2)[1])
		return s.install(ctx, string(script), args)
	}
	return "", "unknown command", 127
}

func (s *fakeSSH) install(ctx context.Context, script string, args []string) (string, string, int) {
	s.mu.Lock()
	s.scripts = append(s.scripts, script)
	s.installs++
	n, failFirst, block := s.installs, s.failFirst, s.block
	s.mu.Unlock()
	if !strings.HasPrefix(script, "# meridian:install-linux") || len(args) != 5 {
		return "", "bad install invocation", 2
	}
	dir, pkg, url, name := args[0], args[1], args[2], args[4]
	s.mu.Lock()
	_, hasPkg := s.files[dir+"/"+pkg]
	token := string(s.files[dir+"/"+tokenFile])
	delete(s.files, dir+"/"+tokenFile) // the script deletes the token
	s.mu.Unlock()
	if !hasPkg {
		return "", "package missing", exitInstallFailed
	}
	if n <= failFirst {
		return "", "dpkg: error: simulated failure", exitInstallFailed
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", "killed", 137
		}
	}
	if url != s.ctlURL {
		return "", "wrong controller url " + url, exitEnrollFailed
	}
	c := enroll.NewClient(s.nodeDir, url, nil)
	e, err := c.Enroll(ctx, token, nodeInfoNamed("ssh-host", name, apiv1.Platform{OS: "linux", Arch: "amd64"}))
	if err != nil {
		return "", "meridian enroll: " + err.Error(), exitEnrollFailed
	}
	s.mu.Lock()
	s.enrolled = e.Fingerprint
	s.mu.Unlock()
	return "Enrolled as " + e.NodeID + "\nNode key fingerprint: " + e.Fingerprint + "\n", "", 0
}

func nodeInfoNamed(host, name string, plat apiv1.Platform) enroll.EnrollInfo {
	i := nodeInfo(host, plat)
	i.Name = name
	return i
}
