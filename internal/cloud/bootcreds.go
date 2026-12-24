package cloud

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	apiv1 "eridian/api/v1"
)

// bootSecret is one server's one-time bootstrap credential (card PD2):
// an SSH key pair for Linux and a password plus WinRM certificate and key
// for Windows. Both are made for every server (the image's OS decides
// which the adapter renders). It lives in a private file under
// Options.BootstrapDir (0600; memory only without a directory) from
// create until the server's bootstrap is revoked or the server deleted,
// so a controller restart resumes an install. It never enters the store,
// job payloads, events or logs.
type bootSecret struct {
	SSHKey        []byte `json:"ssh_key"`    // OpenSSH private key PEM (ed25519)
	SSHPublic     string `json:"ssh_public"` // authorized_keys form
	WinRMPassword string `json:"winrm_password"`
	WinRMCert     []byte `json:"winrm_cert"` // DER, self-signed
	WinRMKey      []byte `json:"winrm_key"`  // PKCS#1 DER
	// v49: the controller-made first SSH host key (OpenSSH ed25519 PEM)
	// and its fingerprint, for providers whose console cannot be read.
	HostKey   []byte `json:"host_key,omitempty"`
	HostKeyFP string `json:"host_key_fp,omitempty"`
}

// newHostKey makes an ed25519 SSH host key: OpenSSH private key PEM and
// SHA256 fingerprint.
func newHostKey() ([]byte, string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		return nil, "", err
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, "", err
	}
	return pem.EncodeToMemory(blk), ssh.FingerprintSHA256(spub), nil
}

const passwordChars = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

// newPassword returns a 24-character password with an upper, a lower, a
// digit and a symbol (Windows complexity rules).
func newPassword() (string, error) {
	var b strings.Builder
	for range 20 {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(passwordChars))))
		if err != nil {
			return "", err
		}
		b.WriteByte(passwordChars[n.Int64()])
	}
	b.WriteString("Aa7.")
	return b.String(), nil
}

func newBootSecret(name string) (*bootSecret, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	blk, err := ssh.MarshalPrivateKey(priv, BootstrapUser)
	if err != nil {
		return nil, err
	}
	spub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	pass, err := newPassword()
	if err != nil {
		return nil, err
	}
	rk, err := rsa.GenerateKey(rand.Reader, WinRMKeyBits)
	if err != nil {
		return nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	cn := "eridian-bootstrap"
	if nodeNameRe.MatchString(name) {
		cn = name
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: cn},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(30 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rk.PublicKey, rk)
	if err != nil {
		return nil, err
	}
	hk, hkFP, err := newHostKey()
	if err != nil {
		return nil, err
	}
	return &bootSecret{SSHKey: pem.EncodeToMemory(blk), SSHPublic: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(spub))) + " " + BootstrapUser,
		WinRMPassword: pass, WinRMCert: der, WinRMKey: x509.MarshalPKCS1PrivateKey(rk), HostKey: hk, HostKeyFP: hkFP}, nil
}

// bootstrap renders what the instance gets on first boot; hostKey adds
// the controller-made SSH host key (generated mode, v49).
func (b *bootSecret) bootstrap(name string, roles []apiv1.Role, sources []string, hostKey bool) (Bootstrap, error) {
	rk, err := x509.ParsePKCS1PrivateKey(b.WinRMKey)
	if err != nil {
		return Bootstrap{}, err
	}
	out := Bootstrap{NodeName: name, Roles: roles, Sources: sources, SSHUser: BootstrapUser, SSHAuthorizedKey: b.SSHPublic,
		WinRMUser: BootstrapUser, WinRMPassword: b.WinRMPassword, WinRMCert: b.WinRMCert, WinRMKey: rk}
	if hostKey {
		if len(b.HostKey) == 0 {
			return Bootstrap{}, errors.New("the bootstrap credential has no host key")
		}
		out.SSHHostKey = b.HostKey
	}
	return out, nil
}

// winrmPin is the pin of the WinRM certificate (sha256:<hex> of its DER).
func (b *bootSecret) winrmPin() string {
	s := sha256.Sum256(b.WinRMCert)
	return "sha256:" + hex.EncodeToString(s[:])
}

// bootVault keeps bootstrap secrets by server token.
type bootVault struct {
	dir string
	mu  sync.Mutex
	mem map[string]*bootSecret
}

var vaultKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)

func (v *bootVault) path(key string) string { return filepath.Join(v.dir, key+".json") }

func (v *bootVault) put(key string, b *bootSecret) error {
	if !vaultKeyRe.MatchString(key) {
		return errors.New("bad bootstrap key name")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.mem == nil {
		v.mem = map[string]*bootSecret{}
	}
	v.mem[key] = b
	if v.dir == "" {
		return nil
	}
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(b)
	tmp := v.path(key) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, v.path(key))
}

func (v *bootVault) get(key string) (*bootSecret, bool) {
	if !vaultKeyRe.MatchString(key) {
		return nil, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if b, ok := v.mem[key]; ok {
		return b, true
	}
	if v.dir == "" {
		return nil, false
	}
	data, err := os.ReadFile(v.path(key))
	if err != nil {
		return nil, false
	}
	var b bootSecret
	if json.Unmarshal(data, &b) != nil {
		return nil, false
	}
	if v.mem == nil {
		v.mem = map[string]*bootSecret{}
	}
	v.mem[key] = &b
	return &b, true
}

// drop forgets key's secret (after revoking it on the server, or when the
// server is deleted).
func (v *bootVault) drop(key string) {
	if !vaultKeyRe.MatchString(key) {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.mem, key)
	if v.dir != "" {
		_ = os.Remove(v.path(key))
	}
}
