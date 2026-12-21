package cloudtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
	"eridian/internal/cloud"
)

// Control is the controller access adapter tests open: the harness
// egress address and the default control port.
var Control = cloud.ControlAccess{Sources: []string{Egress}, ControlPort: apiv1.DefaultNodeControlPort}

// Password is the Windows bootstrap password of Bootstrap.
const Password = "TestBootstrapPassw0rdAa7."

var (
	bootOnce sync.Once
	bootKey  *rsa.PrivateKey
	bootCert []byte
	bootSSH  string
)

// Bootstrap returns a complete one-time credential (one key pair for the
// whole test binary) for adapter tests.
func Bootstrap(name string, roles ...apiv1.Role) cloud.Bootstrap {
	bootOnce.Do(func() {
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		sp, _ := ssh.NewPublicKey(pub)
		bootSSH = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " " + cloud.BootstrapUser
		bootKey, _ = rsa.GenerateKey(rand.Reader, cloud.WinRMKeyBits)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "eridian-bootstrap"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
		bootCert, _ = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &bootKey.PublicKey, bootKey)
	})
	return cloud.Bootstrap{NodeName: name, Roles: roles, Sources: []string{Egress}, SSHUser: cloud.BootstrapUser, SSHAuthorizedKey: bootSSH,
		WinRMUser: cloud.BootstrapUser, WinRMPassword: Password, WinRMCert: bootCert, WinRMKey: bootKey}
}
