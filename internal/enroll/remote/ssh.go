package remote

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/config"
)

// sshDriver installs a signed Linux package over SSH. The host key must
// match the pinned SHA256 fingerprint before authentication proceeds (no
// trust on first use, no known_hosts). Files go to a private mktemp
// directory that is removed afterwards, also on cancellation.
type sshDriver struct {
	// dial overrides net dialing (tests).
	dial func(ctx context.Context, addr string) (net.Conn, error)
}

const sshCleanupTimeout = 30 * time.Second

func sshAuth(c *config.RemoteCredential) ([]ssh.AuthMethod, error) {
	if c == nil {
		return nil, permanent(apiv1.NewError(apiv1.CodeFailedPrecondition, "ssh target has no credential"))
	}
	switch c.Kind {
	case config.CredSSHKey:
		key, err := secretOr([]byte(c.KeyPEM), c.KeyFile)
		if err != nil {
			return nil, err
		}
		var signer ssh.Signer
		if c.Passphrase != "" || c.PassphraseFile != "" {
			pass, err := passwordOr(c.Passphrase, c.PassphraseFile)
			if err != nil {
				return nil, err
			}
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(pass))
			if err != nil {
				return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential %s: cannot decrypt the private key", c.Name))
			}
		} else {
			signer, err = ssh.ParsePrivateKey(key)
			if err != nil {
				return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential %s: not a usable private key (encrypted keys need a passphrase)", c.Name))
			}
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	case config.CredSSHPassword:
		pw, err := passwordOr(c.Password, c.PasswordFile)
		if err != nil {
			return nil, err
		}
		return []ssh.AuthMethod{ssh.Password(pw)}, nil
	}
	return nil, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential %s (%s) cannot be used for ssh", c.Name, c.Kind))
}

func (d *sshDriver) connect(ctx context.Context, s *session) (*ssh.Client, error) {
	auth, err := sshAuth(s.Cred)
	if err != nil {
		return nil, err
	}
	var seen string
	cfg := &ssh.ClientConfig{
		User: s.Cred.User,
		Auth: auth,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			seen = ssh.FingerprintSHA256(key)
			if seen != s.Target.HostKey {
				return &hostKeyMismatch{got: seen}
			}
			return nil
		},
		Timeout: 20 * time.Second,
	}
	dial := d.dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 20 * time.Second}).DialContext(ctx, "tcp", addr)
		}
	}
	conn, err := dial(ctx, s.Target.Address)
	if err != nil {
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "cannot reach "+s.Target.Address)
	}
	// Bound the handshake by ctx as well as the timeout.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(cfg.Timeout))
	cc, chans, reqs, err := ssh.NewClientConn(conn, s.Target.Address, cfg)
	stopped := stop()
	if err != nil {
		conn.Close()
		var hk *hostKeyMismatch
		switch {
		case errors.As(err, &hk):
			return nil, mismatchError(hk.got)
		case ctx.Err() != nil || !stopped:
			return nil, ctx.Err()
		case strings.Contains(err.Error(), "unable to authenticate"):
			return nil, permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "ssh authentication as %s failed (credential %s)", s.Cred.User, s.Cred.Name))
		}
		return nil, apiv1.Wrap(apiv1.CodeUnavailable, err, "ssh handshake with "+s.Target.Address+" failed")
	}
	_ = conn.SetDeadline(time.Time{})
	s.Verified(seen)
	return ssh.NewClient(cc, chans, reqs), nil
}

// capBuffer keeps at most max bytes.
type capBuffer struct {
	bytes.Buffer
	max int
}

func (b *capBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// sshExec runs cmd with stdin; ctx cancellation kills the remote command.
func sshExec(ctx context.Context, c *ssh.Client, cmd string, stdin io.Reader) (stdout, stderr string, code int, err error) {
	sess, err := c.NewSession()
	if err != nil {
		return "", "", -1, apiv1.Wrap(apiv1.CodeUnavailable, err, "open ssh session")
	}
	defer sess.Close()
	o, e := &capBuffer{max: 64 << 10}, &capBuffer{max: 16 << 10}
	sess.Stdout, sess.Stderr = o, e
	if stdin != nil {
		sess.Stdin = stdin
	}
	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		sess.Close()
		// Output copiers may still be running; their buffers are dropped.
		return "", "", -1, ctx.Err()
	}
	if err != nil {
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			return o.String(), e.String(), ee.ExitStatus(), nil
		}
		return o.String(), e.String(), -1, apiv1.Wrap(apiv1.CodeUnavailable, err, "ssh command failed")
	}
	return o.String(), e.String(), 0, nil
}

func (d *sshDriver) run(ctx context.Context, s *session) (out outcome, err error) {
	if err := s.Progress(apiv1.RemoteConnecting, "connecting over SSH to "+s.Target.Address); err != nil {
		return out, err
	}
	c, err := d.connect(ctx, s)
	if err != nil {
		return out, err
	}
	defer c.Close()

	// Platform check before anything is uploaded.
	so, _, code, err := sshExec(ctx, c, sshUname, nil)
	if err != nil {
		return out, err
	}
	plat, ok := platformFromUname(so)
	if code != 0 || !ok {
		return out, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "unsupported host platform %q", strings.TrimSpace(so)))
	}
	if s.Target.OS != "" && (plat.OS != s.Target.OS || plat.Arch != s.Target.Arch) {
		return out, permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "host is %s/%s, target expects %s/%s", plat.OS, plat.Arch, s.Target.OS, s.Target.Arch))
	}

	so, se, code, err := sshExec(ctx, c, sshMktemp, nil)
	if err != nil {
		return out, err
	}
	dir := strings.TrimSpace(so)
	if code != 0 || !tmpDirRe.MatchString(dir) {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "cannot create a temporary directory on the host: %s", lastLine(se))
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), sshCleanupTimeout)
		defer cancel()
		if _, _, code, cerr := sshExec(cctx, c, sshCleanup(dir), nil); cerr != nil || code != 0 {
			out.Cleanup = "failed"
			s.Log.Warn("could not remove temporary directory on host", "dir", dir, "err", cerr, "exit", code)
		} else {
			out.Cleanup = "done"
		}
	}()

	if err := s.Progress(apiv1.RemoteInstalling, "uploading "+s.Package.Name); err != nil {
		return out, err
	}
	pkgPath := dir + "/" + s.Package.Name
	f, err := os.Open(s.Package.Path)
	if err != nil {
		return out, apiv1.Wrap(apiv1.CodeUnavailable, err, "open package")
	}
	_, se, code, err = sshExec(ctx, c, sshWrite(pkgPath), f)
	f.Close()
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "upload failed: %s", lastLine(se))
	}
	so, _, code, err = sshExec(ctx, c, sshSHA256(pkgPath), nil)
	if err != nil {
		return out, err
	}
	if sum := strings.Fields(so); code != 0 || len(sum) == 0 || "sha256:"+sum[0] != s.Package.SHA256 {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "uploaded package hash differs from the signed package; not installing")
	}
	if _, se, code, err = sshExec(ctx, c, sshWrite(dir+"/"+tokenFile), strings.NewReader(s.Token)); err != nil {
		return out, err
	} else if code != 0 {
		return out, apiv1.Errorf(apiv1.CodeUnavailable, "token upload failed: %s", lastLine(se))
	}

	if err := s.Progress(apiv1.RemoteInstalling, "installing "+s.Package.Name+" and enrolling"); err != nil {
		return out, err
	}
	so, se, code, err = sshExec(ctx, c, sshInstall(s.Target.Become, dir, s.Package.Name, s.CallbackURL, s.Roles, s.Name), strings.NewReader(linuxInstallScript))
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, installError(code, se)
	}
	out.Fingerprint = reportedFingerprint(so)
	return out, nil
}

// installError classifies an install script failure.
func installError(code int, stderr string) error {
	msg := lastLine(stderr)
	switch {
	case code == exitUnsupported:
		return permanent(apiv1.Errorf(apiv1.CodeFailedPrecondition, "unsupported package: %s", msg))
	case strings.Contains(stderr, "a password is required") || strings.Contains(stderr, "is not in the sudoers"):
		return permanent(apiv1.Errorf(apiv1.CodePermissionDenied, "sudo refused: %s", msg))
	case strings.Contains(stderr, "already enrolled"):
		return permanent(apiv1.Errorf(apiv1.CodeAlreadyExists, "host is already enrolled: %s", msg))
	case code == exitInstallFailed:
		return apiv1.Errorf(apiv1.CodeUnavailable, "package installation failed: %s", msg)
	case code == exitEnrollFailed:
		return apiv1.Errorf(apiv1.CodeUnavailable, "eridian enroll failed: %s", msg)
	case code == exitServiceFailed:
		return apiv1.Errorf(apiv1.CodeUnavailable, "service did not start: %s", msg)
	}
	return apiv1.Errorf(apiv1.CodeUnavailable, "installer exited with %d: %s", code, msg)
}
