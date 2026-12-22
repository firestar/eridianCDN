package mcpserver

import (
	"regexp"
	"strings"

	apiv1 "eridian/api/v1"
)

// Schema validation errors name the argument at fault, as controller
// errors do, so clients can branch on field.

var (
	schemaPath    = regexp.MustCompile(`validating (/[^:\s]+)`)
	schemaUnknown = regexp.MustCompile(`unexpected additional properties \["([^"]+)"`)
	schemaMissing = regexp.MustCompile(`missing properties: \["([^"]+)"`)
)

// schemaField is the argument a validator message is about, for example
// "nodes[].id" or "fields.name" ("" when it names none).
func schemaField(msg string) string {
	var parts []string
	if all := schemaPath.FindAllStringSubmatch(msg, -1); len(all) > 0 {
		segs := strings.Split(strings.Trim(all[len(all)-1][1], "/"), "/")
		for i := 0; i < len(segs); i++ {
			switch {
			case segs[i] == "properties" && i+1 < len(segs):
				i++
				parts = append(parts, segs[i])
			case segs[i] == "items" && len(parts) > 0:
				parts[len(parts)-1] += "[]"
			}
		}
	}
	for _, re := range []*regexp.Regexp{schemaUnknown, schemaMissing} {
		if m := re.FindStringSubmatch(msg); m != nil {
			parts = append(parts, m[1])
			break
		}
	}
	return strings.Join(parts, ".")
}

// schemaError reports arguments that do not match the tool's schema.
func (e *toolEntry) schemaError(err error) error {
	field := schemaField(err.Error())
	msg := "arguments do not match the input schema: " + err.Error()
	if len(e.spec.SecretInputs) > 0 { // validator messages may quote values
		msg = "arguments do not match the input schema (details withheld: the input holds secret material); check the tool's input schema"
		// Property names come from the caller too: name only declared ones.
		top, _, _ := strings.Cut(field, ".")
		top = strings.TrimSuffix(top, "[]")
		if field = ""; e.resolved.Schema().Properties[top] != nil {
			field = top
		}
	}
	top, _, _ := strings.Cut(field, ".")
	if h := e.spec.FieldHelp[strings.TrimSuffix(top, "[]")]; h != "" {
		msg += "; " + h
	}
	ae := apiv1.NewError(apiv1.CodeInvalidArgument, msg)
	if field != "" {
		ae = ae.WithField(field)
	}
	return ae
}
