package mcpfleet

import (
	"crypto/x509"
	"encoding/pem"
	"strings"

	apiv1 "eridian/api/v1"
)

const certificatePEMField = "certificate_pem"

// checkCertificatePEM refuses a certificate_pem field holding anything but
// certificates before a preview repeats it: a private key pasted there by
// mistake must not come back. Errors never quote the input.
func checkCertificatePEM(fields map[string]any) error {
	s, ok := fields[certificatePEMField].(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil // absent, or refused by the request's own checks
	}
	refuse := func(msg string) error {
		return apiv1.NewError(apiv1.CodeInvalidArgument, certificatePEMField+" "+msg).WithField("fields." + certificatePEMField)
	}
	const only = "may hold only CERTIFICATE blocks (leaf first, then intermediates); the private key goes in the private_key_pem argument"
	if strings.Contains(strings.ToUpper(s), "PRIVATE KEY") {
		return refuse(only)
	}
	n := 0
	for rest := []byte(s); ; n++ {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return refuse(only)
		}
		// Not the parser's error: it may describe the content.
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return refuse("has a CERTIFICATE block that is not a certificate")
		}
	}
	if n == 0 || strings.Count(s, "-----BEGIN") != n {
		return refuse("must be complete PEM certificates (leaf first, then intermediates)")
	}
	return nil
}
