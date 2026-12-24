package publish

import (
	"fmt"
	"net/http"
	"strings"

	apiv1 "eridian/api/v1"
)

// Request fields this controller does not know (contract v47, section
// 13.1). A write reports them in the answer and in a header, refuses known
// wrong names, and with ?strict=1 refuses all of them.

// writtenService is the answer to a service write.
type writtenService struct {
	apiv1.Service
	UnknownFields []string `json:"unknown_fields,omitempty"`
}

func queryFlag(r *http.Request, name string) bool {
	v := r.URL.Query().Get(name)
	return v == "1" || v == "true"
}

// readRequest is readJSON for service and draft writes; specPath is where
// the service request is in the document ("" or "spec."). It returns the
// unknown fields and announces them in the response header.
func readRequest(w http.ResponseWriter, r *http.Request, want, specPath string, v any) ([]string, error) {
	body, err := readBody(w, r)
	if err != nil {
		return nil, err
	}
	// Wrong names are looked at before the values: a request with one may
	// fail validation for a reason that the right name would remove.
	var unknown []string
	if apiv1.Decode(body, want, &struct{}{}) == nil {
		unknown = apiv1.AllUnknownFields(body, v)
	}
	if err := apiv1.CheckMisnamed(unknown, specPath); err != nil {
		return nil, err
	}
	unknown = apiv1.LimitUnknownFields(unknown)
	if err := apiv1.Decode(body, want, v); err != nil {
		return nil, err
	}
	if len(unknown) == 0 {
		return nil, nil
	}
	if queryFlag(r, "strict") {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "this controller does not know %s", strings.Join(unknown, ", ")).
			WithField(unknown[0]).WithDetail("reason", "unknown_field").WithDetail("fields", strings.Join(unknown, ","))
	}
	enc := make([]string, len(unknown))
	for i, f := range unknown {
		enc[i] = headerSafe(f)
	}
	w.Header().Set(apiv1.HeaderUnknownFields, strings.Join(enc, ", "))
	return unknown, nil
}

// headerSafe percent-encodes what would break a comma-separated header
// value; the names come from the request.
func headerSafe(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c >= 0x7f || c == ',' || c == '%' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// writeOpts are the options a request's query asks for.
func writeOpts(r *http.Request) []WriteOption {
	if queryFlag(r, "allow_unprotect") {
		return []WriteOption{AllowUnprotect}
	}
	return nil
}
