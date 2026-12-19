package mcpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"

	apiv1 "eridian/api/v1"
)

// Environment variables read by `eridian mcp stdio`. The credential is
// only ever read from the environment or a protected file: never from a
// flag (shell history, process listings) and never from tool arguments.
const (
	// EnvAPIURL is the controller console/API base URL, e.g.
	// https://eridian.example.net (or http://127.0.0.1:7400 on the
	// controller itself).
	EnvAPIURL = "ERIDIAN_API_URL"
	// EnvCredential holds an API credential secret (erdk1_...).
	EnvCredential = "ERIDIAN_API_CREDENTIAL"
	// EnvCredentialFile names a file holding the secret; on Unix it must be
	// accessible only by its owner (chmod 600).
	EnvCredentialFile = "ERIDIAN_API_CREDENTIAL_FILE"
	// EnvCAFile names a PEM bundle that replaces the system roots when
	// verifying the controller's TLS certificate.
	EnvCAFile = "ERIDIAN_API_CA_FILE"
)
// maxCredentialFile bounds a credential file: one token and a newline.
const maxCredentialFile = 4 << 10

// tokenLen is the length of a well-formed secret: the prefix and 43
// base64url characters (256 bits).
var tokenLen = len(apiv1.APICredentialTokenPrefix) + 43

const redacted = "[redacted]"

// Secret is an API credential secret. It formats, logs and marshals as
// "[redacted]"; only Reveal returns the value (for the Authorization
// header).
type Secret struct{ v string }

// Reveal returns the secret for the Authorization header. Never log it.
func (s Secret) Reveal() string { return s.v }

// Empty reports whether no secret is set.
func (s Secret) Empty() bool { return s.v == "" }

func (Secret) String() string                { return redacted }
func (Secret) GoString() string              { return redacted }
func (Secret) LogValue() slog.Value          { return slog.StringValue(redacted) }
func (Secret) MarshalJSON() ([]byte, error)  { return json.Marshal(redacted) }
func (Secret) MarshalText() ([]byte, error)  { return []byte(redacted), nil }
func (Secret) Format(f fmt.State, _ rune)    { _, _ = f.Write([]byte(redacted)) }
func (s Secret) contains(text string) bool   { return s.v != "" && strings.Contains(text, s.v) }
func (s Secret) containsBytes(b []byte) bool { return s.v != "" && bytes.Contains(b, []byte(s.v)) }

// ParseCredential checks a secret's shape. Errors never echo the value.
func ParseCredential(raw string) (Secret, error) {
	tok := strings.TrimSpace(raw)
	bad := apiv1.NewError(apiv1.CodeInvalidArgument,
		"the API credential is malformed: expected erdk1_ followed by 43 characters (copy it again from Accounts > API credentials)")
	if !strings.HasPrefix(tok, apiv1.APICredentialTokenPrefix) || len(tok) != tokenLen {
		return Secret{}, bad
	}
	for _, c := range tok[len(apiv1.APICredentialTokenPrefix):] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return Secret{}, bad
		}
	}
	return Secret{v: tok}, nil
}

// CredentialSource says where a credential came from (for status output;
// never the value).
type CredentialSource struct {
	Kind string `json:"kind"`           // "file" or "environment"
	Name string `json:"name,omitempty"` // file path or variable name
}

// LoadCredential finds the API credential: file (the --credential-file
// flag), else $ERIDIAN_API_CREDENTIAL_FILE, else $ERIDIAN_API_CREDENTIAL.
// Setting both a file and the variable is refused as ambiguous. getenv is
// os.Getenv outside tests.
func LoadCredential(file string, getenv func(string) string) (Secret, CredentialSource, error) {
	if file == "" {
		file = getenv(EnvCredentialFile)
	}
	env := getenv(EnvCredential)
	switch {
	case file != "" && env != "":
		return Secret{}, CredentialSource{}, apiv1.Errorf(apiv1.CodeInvalidArgument,
			"both a credential file and $%s are set; use one", EnvCredential)
	case file != "":
		b, err := readCredentialFile(file)
		if err != nil {
			return Secret{}, CredentialSource{}, err
		}
		s, err := ParseCredential(string(b))
		if err != nil {
			return Secret{}, CredentialSource{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "credential file %s: %s", file, err.(*apiv1.Error).Message)
		}
		return s, CredentialSource{Kind: "file", Name: file}, nil
	case env != "":
		s, err := ParseCredential(env)
		if err != nil {
			return Secret{}, CredentialSource{}, apiv1.Errorf(apiv1.CodeInvalidArgument, "$%s: %s", EnvCredential, err.(*apiv1.Error).Message)
		}
		return s, CredentialSource{Kind: "environment", Name: EnvCredential}, nil
	}
	return Secret{}, CredentialSource{}, apiv1.Errorf(apiv1.CodeUnauthenticated,
		"no API credential: set $%s to a protected file holding it (chmod 600) or $%s; create one in the console under Accounts > API credentials",
		EnvCredentialFile, EnvCredential)
}

// readCredentialFile reads a protected secret file. On Unix it must be a
// regular file not readable or writable by group or others, like the
// controller's remote enrollment key files.
func readCredentialFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s is not readable", path)
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxCredentialFile {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s must be a regular file under 4 KiB", path)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition,
			"credential file %s is accessible by other users (mode %04o); run chmod 600 %s", path, fi.Mode().Perm(), path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file %s is not readable", path)
	}
	return b, nil
}
