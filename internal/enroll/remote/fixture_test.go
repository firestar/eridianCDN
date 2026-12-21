package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/enroll"
	"eridian/internal/store"
)

// fixture is an isolated controller: store, enrollment service with its
// mutual-TLS node listener on loopback, and the remote enrollment service.
// Targets are fakes in the same process; nothing leaves the machine.
type fixture struct {
	t     *testing.T
	ctx   context.Context
	dir   string
	st    *store.Store
	en    *enroll.Service
	url   string // node listener (LAN agents enroll through it; fakeReach simulates controller-opened connections over it)
	owner apiv1.Actor
	cfg   *config.RemoteEnroll
	svc   *Service
	reach *fakeReach
	caPin string

	signKey ed25519.PrivateKey
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, ctx: context.Background(), dir: t.TempDir()}
	st, err := store.Open(f.ctx, filepath.Join(f.dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	f.en = enroll.New(auth.Static(st), enroll.Options{CADir: filepath.Join(f.dir, "ca")})
	if err := f.en.Start(); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	f.en.NodeRoutes(mux)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(tls.NewListener(ln, f.en.ServerTLSConfig()))
	t.Cleanup(func() { srv.Close() })
	f.url = "https://" + ln.Addr().String()
	f.owner = apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	f.reach = newFakeReach(f)
	if f.caPin, err = f.en.CAPin(); err != nil {
		t.Fatal(err)
	}

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	f.signKey = priv
	pkgDir := filepath.Join(f.dir, "packages")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.cfg = &config.RemoteEnroll{
		PackageDir:  pkgDir,
		TrustedKeys: []string{"ed25519:" + base64.StdEncoding.EncodeToString(pub)},
	}
	return f
}

// start runs the service with fast timings until the test ends.
func (f *fixture) start() {
	f.t.Helper()
	f.svc = New(auth.Static(f.st), f.en, f.cfg, Options{
		Lease: 3 * time.Second, Poll: 20 * time.Millisecond, CallbackWait: 5 * time.Second, Retry: 50 * time.Millisecond,
	})
	f.svc.SetReach(f.reach)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { _ = f.svc.Run(ctx); close(done) }()
	f.t.Cleanup(func() { cancel(); <-done })
}

// writePackage creates a fake package in package_dir, signed by key (nil:
// the fixture's trusted key).
func (f *fixture) writePackage(name string, content []byte, key ed25519.PrivateKey) string {
	f.t.Helper()
	path := filepath.Join(f.cfg.PackageDir, name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		f.t.Fatal(err)
	}
	if key == nil {
		key = f.signKey
	}
	if err := SignPackage(path, key); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// secretFile writes a credential file with mode perm.
func (f *fixture) secretFile(name string, data []byte, perm os.FileMode) string {
	f.t.Helper()
	p := filepath.Join(f.dir, "creds", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, perm); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, perm); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) create(target, name string, attempts int) apiv1.RemoteEnrollment {
	f.t.Helper()
	e, err := f.svc.Create(f.ctx, f.owner, apiv1.RemoteEnrollmentRequest{
		Schema: apiv1.SchemaRemoteEnrollmentRequest, Target: target, Name: name, MaxAttempts: attempts})
	if err != nil {
		f.t.Fatal(err)
	}
	return e
}

// wait polls the enrollment until cond holds.
func (f *fixture) wait(id string, what string, cond func(apiv1.RemoteEnrollment) bool) apiv1.RemoteEnrollment {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var e apiv1.RemoteEnrollment
	for time.Now().Before(deadline) {
		var err error
		if e, err = f.svc.Get(f.ctx, id); err != nil {
			f.t.Fatal(err)
		}
		if cond(e) {
			return e
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Fatalf("timed out waiting for %s; last: %+v", what, e)
	return e
}

func (f *fixture) waitState(id string, state apiv1.RemoteState) apiv1.RemoteEnrollment {
	f.t.Helper()
	return f.wait(id, "state "+string(state), func(e apiv1.RemoteEnrollment) bool { return e.State == state })
}

// cancel cancels with the current revision, retrying lost races against
// worker progress writes.
func (f *fixture) cancel(id string) apiv1.RemoteEnrollment {
	f.t.Helper()
	for range 50 {
		cur, err := f.svc.Get(f.ctx, id)
		if err != nil {
			f.t.Fatal(err)
		}
		e, err := f.svc.Cancel(f.ctx, f.owner, id, cur.Revision)
		if apiv1.CodeOf(err) == apiv1.CodeRevisionMismatch {
			continue
		}
		if err != nil {
			f.t.Fatal(err)
		}
		return e
	}
	f.t.Fatal("cancel kept losing revision races")
	return apiv1.RemoteEnrollment{}
}

func (f *fixture) node(id string) apiv1.NodeIdentity {
	f.t.Helper()
	n, err := f.en.GetNode(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) invitations() []apiv1.Invitation {
	f.t.Helper()
	invs, err := f.en.ListInvitations(f.ctx, "", 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	return invs
}

func (f *fixture) activeInvitations() int {
	n := 0
	for _, inv := range f.invitations() {
		if inv.State == apiv1.InvitationActive {
			n++
		}
	}
	return n
}

func (f *fixture) events(typ string) []apiv1.Event {
	f.t.Helper()
	evs, err := f.st.Events(f.ctx, store.EventQuery{Type: typ, Limit: 1000})
	if err != nil {
		f.t.Fatal(err)
	}
	return evs
}

// assertNoSecrets checks no event, resource or job payload carries an
// invitation token or the given secrets.
func (f *fixture) assertNoSecrets(secrets ...string) {
	f.t.Helper()
	secrets = append(secrets, "erdn1.")
	var blobs []string
	for _, ev := range f.events("") {
		b, _ := json.Marshal(ev)
		blobs = append(blobs, string(b))
	}
	list, err := f.svc.List(f.ctx, "", 1000)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range list {
		b, _ := json.Marshal(e)
		blobs = append(blobs, string(b))
		if e.JobID != "" {
			j, err := f.st.Job(f.ctx, e.JobID)
			if err == nil {
				blobs = append(blobs, string(j.Payload), j.LastError, string(j.Result))
			}
		}
	}
	for _, b := range blobs {
		for _, s := range secrets {
			if s != "" && strings.Contains(b, s) {
				f.t.Fatalf("secret %q leaked into %s", s, b)
			}
		}
	}
}

// nodeInfo describes fake hosts when they enroll.
func nodeInfo(host string, plat apiv1.Platform) enroll.EnrollInfo {
	return enroll.EnrollInfo{Hostname: host, Platform: plat, Roles: []apiv1.Role{apiv1.RoleAgent}, Version: "0.0.0-test"}
}
