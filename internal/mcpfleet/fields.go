package mcpfleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
)

// The fields argument of the resource change tools: its schema is built
// from the API's own request type (names, types, nested objects), a
// preview checks the document like the controller will, and errors name the
// field as the caller passed it (fields.zones[0], not zones[0]).

// request is an API create/update request document.
type request interface{ Validate() error }

// privateKeyField is CertificateRequest.PrivateKeyPEM's JSON name.
const privateKeyField = "private_key_pem"

// CertificateChangeInput is a certificate change; the key of an imported
// certificate is write-only (mcpserver.ToolSpec.SecretInputs).
type CertificateChangeInput struct {
	ResourceChangeInput
	PrivateKeyPEM string `json:"private_key_pem,omitempty" jsonschema:"imported certificates: the PEM private key of fields.certificate_pem. Write-only: never shown in previews, results or logs."`
}

// dnsKinds lists the DNS provider kinds the tools accept: the provider
// APIs, and eridian (hosted domains, contract v48 section 11; no auth_ref)
// once the build has it.
func dnsKinds() []string {
	var out []string
	for _, k := range apiv1.DNSProviderKinds() {
		out = append(out, string(k))
	}
	if apiv1.DNSEridianBuilt {
		out = append(out, string(apiv1.DNSEridian))
	}
	return out
}

// certificateBase is the request keeping a certificate as stored: imported
// ones take their domains from the installed PEM, which is not sent again.
func certificateBase(cur map[string]any) map[string]any {
	keys := []string{"name", "source", "customer_id"}
	if cur["source"] == string(apiv1.CertificateManaged) {
		keys = append(keys, "domains", "challenges")
	}
	return pick(cur, keys...)
}

// certificateSettle drops kept challenges of domains an update removes.
func certificateSettle(body, fields map[string]any) {
	ds, given := fields["domains"].([]any)
	cs, kept := body["challenges"].([]any)
	if _, ok := fields["challenges"]; ok || !given || !kept {
		return
	}
	body["challenges"] = slices.DeleteFunc(slices.Clone(cs), func(c any) bool {
		m, _ := c.(map[string]any)
		d, _ := m["domain"].(string)
		return !slices.ContainsFunc(ds, func(x any) bool { s, _ := x.(string); return apiv1.NormalizeDomain(s) == apiv1.NormalizeDomain(d) })
	})
}

// fieldsSchema is the schema of the fields argument.
func (res resource) fieldsSchema() *jsonschema.Schema {
	s, err := jsonschema.ForType(reflect.TypeOf(res.newReq()).Elem(), nil)
	if err != nil {
		panic("mcpfleet: " + res.tool + " fields: " + err.Error())
	}
	for _, name := range []string{"schema", res.secret} {
		delete(s.Properties, name)
		s.PropertyOrder = slices.DeleteFunc(s.PropertyOrder, func(p string) bool { return p == name })
	}
	s.Required = nil // the API decides; updates may be partial
	docs, enums := map[string]bool{}, map[string]bool{}
	var walk func(prefix string, s *jsonschema.Schema)
	walk = func(prefix string, s *jsonschema.Schema) {
		for name, p := range s.Properties {
			path := prefix + name
			if d := res.fieldDocs[path]; d != "" {
				p.Description, docs[path] = d, true
			}
			if vs := res.fieldEnums[path]; vs != nil {
				p.Enum, enums[path] = nil, true
				for _, v := range vs {
					p.Enum = append(p.Enum, v)
				}
			}
			switch {
			case p.Items != nil:
				walk(path+".", p.Items)
			case len(p.Properties) > 0:
				p.Required = nil
				walk(path+".", p)
			}
			if prefix == "" && res.merge != nil && p.Type != "" { // null clears
				p.Types, p.Type = []string{"null", p.Type}, ""
				if p.Enum != nil {
					p.Enum = append(p.Enum, nil)
				}
			}
		}
	}
	walk("", s)
	if len(docs) != len(res.fieldDocs) || len(enums) != len(res.fieldEnums) {
		panic("mcpfleet: " + res.tool + " documents fields the request does not have")
	}
	s.Description = "create: the request. "
	switch {
	case res.merge != nil:
		s.Description += "update: only the fields to change; null clears one."
	case slices.Contains(res.actions, ActionUpdate):
		s.Description += "update: the complete request, omitted fields are reset (read the item first)."
	}
	s.Description = strings.TrimSpace(s.Description)
	return s
}

// check validates the request like the controller, so a preview already
// refuses what an apply would.
func (res resource) check(body map[string]any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "fields are not JSON").WithField("fields")
	}
	req := res.newReq()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(req); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return res.fieldError(apiv1.Errorf(apiv1.CodeInvalidArgument, "%s must be %s", te.Field, te.Type).WithField(te.Field))
		}
		return apiv1.NewError(apiv1.CodeInvalidArgument, "fields do not match the request document").WithField("fields")
	}
	return res.fieldError(req.Validate())
}

// fieldError names request fields as the caller passed them.
func (res resource) fieldError(err error) error {
	var e *apiv1.Error
	if !errors.As(err, &e) || e.Field == "" || res.newReq == nil {
		return err
	}
	head := e.Field
	if i := strings.IndexAny(head, ".["); i >= 0 {
		head = head[:i]
	}
	if head == res.secret || !slices.Contains(jsonNames(reflect.TypeOf(res.newReq()).Elem()), head) {
		return err
	}
	return e.WithField("fields." + e.Field)
}

// jsonNames lists the JSON names of t's fields, embedded ones included.
func jsonNames(t reflect.Type) []string {
	var out []string
	for _, f := range reflect.VisibleFields(t) {
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}
