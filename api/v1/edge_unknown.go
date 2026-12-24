package v1

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
)

// Unknown request fields (contract v47). JSON fields a build does not know
// are ignored, so that newer clients keep working with older controllers.
// Service and draft writes also report them, because a protection under a
// wrong name protects nothing.

const (
	// HeaderUnknownFields lists the unknown fields of a write, separated by
	// ", " and percent-encoded where needed.
	HeaderUnknownFields = "Eridian-Unknown-Fields"
	// MaxUnknownFields bounds the reported paths; one more entry, "...",
	// says that there were others.
	MaxUnknownFields    = 50
	maxUnknownFieldPath = 256
)

// UnknownFields returns the JSON paths in data that decoding into the type
// of v ignores, sorted, such as "access.deny_ip" or "rules[0].path". Names
// match without regard to letter case, as in encoding/json. Types with
// their own JSON decoding are not looked into. data must be valid JSON.
func UnknownFields(data []byte, v any) []string { return LimitUnknownFields(AllUnknownFields(data, v)) }

// AllUnknownFields is UnknownFields without its limit, for checks that must
// see every name (CheckMisnamed). The size of data bounds it.
func AllUnknownFields(data []byte, v any) []string {
	u := unknownFields{}
	u.walk(data, reflect.TypeOf(v), "")
	slices.Sort(u.out)
	return slices.Compact(u.out)
}

// LimitUnknownFields cuts a list of unknown fields to what is reported.
func LimitUnknownFields(all []string) []string {
	if len(all) > MaxUnknownFields {
		return append(slices.Clone(all[:MaxUnknownFields]), "...")
	}
	return all
}

type jsonMember struct {
	key   string
	value json.RawMessage
}

// jsonMembers lists an object's members in order, repeated names included:
// encoding/json reads every copy, and merges objects.
func jsonMembers(data []byte) []jsonMember {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out []jsonMember
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return out
		}
		m := jsonMember{key: k.(string)}
		if dec.Decode(&m.value) != nil {
			return out
		}
		out = append(out, m)
	}
	return out
}

type unknownFields struct{ out []string }

var unmarshalerType = reflect.TypeFor[json.Unmarshaler]()

func (u *unknownFields) walk(data json.RawMessage, t reflect.Type, path string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(unmarshalerType) {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		fields := jsonFields(t)
		for _, m := range jsonMembers(data) {
			k, sub := m.key, m.value
			p := k
			if path != "" {
				p = path + "." + k
			}
			ft, ok := fields[strings.ToLower(k)]
			if !ok {
				if len(p) > maxUnknownFieldPath {
					p = strings.ToValidUTF8(p[:maxUnknownFieldPath], "") + "..."
				}
				u.out = append(u.out, p)
				continue
			}
			u.walk(sub, ft, p)
		}
	case reflect.Slice, reflect.Array:
		var l []json.RawMessage
		if e := t.Elem(); (e.Kind() == reflect.Struct || e.Kind() == reflect.Pointer) && json.Unmarshal(data, &l) == nil {
			for i, sub := range l {
				u.walk(sub, e, indexed(path, i))
			}
		}
	case reflect.Map:
		if e := t.Elem(); e.Kind() == reflect.Struct || e.Kind() == reflect.Pointer {
			for _, m := range jsonMembers(data) {
				u.walk(m.value, e, path+"."+m.key)
			}
		}
	}
}

// jsonFields maps t's lowercase JSON names to types, embedded structs
// included.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			for k, ft := range jsonFields(f.Type) {
				if _, ok := out[k]; !ok {
					out[k] = ft
				}
			}
			continue
		}
		if !f.IsExported() || f.Tag.Get("json") == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[strings.ToLower(name)] = f.Type
	}
	return out
}

// misnamedFields are top-level names that people use for an edge feature
// setting and that never existed, with the right name.
var misnamedFields = map[string]string{
	"deny_ips": "access.deny_ips", "allow_ips": "access.allow_ips", "deny_countries": "access.deny_countries",
	"allow_countries": "access.allow_countries", "ip_rules": "access", "signed_url": "signed_urls", "rate_limits": "rate_limit",
	"redirects": "rules", "access_logs": "access_log",
}

// CheckMisnamed refuses a request with one of the known wrong names among
// its unknown fields. prefix is the path of the service request in the
// document ("" or "spec.").
func CheckMisnamed(unknown []string, prefix string) error {
	for _, f := range unknown {
		name, ok := strings.CutPrefix(f, prefix)
		if !ok {
			continue
		}
		if right, bad := misnamedFields[strings.ToLower(name)]; bad {
			return Errorf(CodeInvalidArgument, "there is no field %q; use %q", f, prefix+right).WithField(f).
				WithDetail("reason", "misnamed_field").WithDetail("use", prefix+right)
		}
	}
	return nil
}
