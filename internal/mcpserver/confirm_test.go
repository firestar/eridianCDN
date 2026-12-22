package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
)

func TestNormalizeConfirm(t *testing.T) {
	cases := []struct {
		style      confirmStyle
		args, want string // want "" = refused
		mode       string
	}{
		{confirmNone, `{"mode":"x","confirm":"c"}`, `{"mode":"x","confirm":"c"}`, ""},
		{confirmMode, `{"a":1}`, `{"a":1}`, ""},
		{confirmMode, `{"a":1,"mode":"preview","confirmation":""}`, `{"a":1,"mode":"preview"}`, ModePreview},
		{confirmMode, `{"confirm":"c"}`, `{"confirmation":"c","mode":"apply"}`, ModeApply},
		{confirmMode, `{"mode":"apply","confirm":"c","confirmation":"c"}`, `{"confirmation":"c","mode":"apply"}`, ModeApply},
		{confirmMode, `{"mode":"apply"}`, `{"mode":"apply"}`, ModeApply},
		{confirmMode, `{"mode":"preview","confirm":"c"}`, "", ""},
		{confirmField, `{"mode":"apply","confirmation":"c"}`, `{"confirm":"c"}`, ModeApply},
		{confirmField, `{"mode":"preview"}`, `{}`, ModePreview},
		{confirmField, `{"mode":"preview","confirmation":"c"}`, "", ""},
		{confirmField, `{"confirm":"c","confirmation":"d"}`, "", ""},
	}
	for _, c := range cases {
		got, mode, err := normalizeConfirm(c.style, json.RawMessage(c.args))
		if c.want == "" {
			if !IsCode(err, apiv1.CodeInvalidArgument) {
				t.Errorf("%s: %s %v, want a refusal", c.args, got, err)
			}
			continue
		}
		if err != nil || string(got) != c.want || mode != c.mode {
			t.Errorf("%s = %s mode %q err %v, want %s mode %q", c.args, got, mode, err, c.want, c.mode)
		}
	}
}

// TestSchemaErrorsNameTheField: validator failures carry the argument path
// in field; tools with secret input never repeat caller text.
func TestSchemaErrorsNameTheField(t *testing.T) {
	type item struct {
		ID string `json:"id"`
	}
	type in struct {
		Nodes  []item         `json:"nodes"`
		Data   map[string]any `json:"secret_data,omitempty"`
		Number int            `json:"number,omitempty"`
	}
	for _, secret := range []bool{false, true} {
		spec := ToolSpec{Name: "eridian_x", Description: "d", Group: GroupCore, SecretInputs: []string{"secret_data"},
			FieldHelp: map[string]string{"nodes": "split it"}, Schema: func(s *jsonschema.Schema) {
				n := 2
				s.Properties["nodes"].MaxItems = &n
			}}
		r := &Registry{byName: map[string]*toolEntry{}}
		Register(r, spec, func(_ context.Context, _ *Call, _ in) (struct{}, error) { return struct{}{}, nil })
		e := r.byName["eridian_x"]
		if !secret {
			e.spec.SecretInputs = nil
		}
		for args, want := range map[string]string{
			`{"nodes":[{"id":"a"},{"id":"b"},{"id":"c"}]}`:   "nodes",
			`{"nodes":[{"id":5}]}`:                           "nodes[].id",
			`{"nodes":[{}]}`:                                 "nodes[].id",
			`{"nodes":[],"hunter2":1}`:                       "hunter2",
			`{"nodes":[],"number":"hunter2"}`:                "number",
			`{}`:                                             "nodes",
			`{"nodes":[{"id":"x","hunter2":"hunter2"}]}`:     "nodes[].hunter2",
			`{"nodes":[],"secret_data":["hunter2","other"]}`: "secret_data",
		} {
			var v any
			_ = json.Unmarshal([]byte(args), &v)
			err := e.resolved.Validate(v)
			if err == nil {
				t.Fatalf("%s validated", args)
			}
			ae := e.schemaError(err).(*apiv1.Error)
			if secret {
				if strings.Contains(ae.Message+ae.Field, "hunter2") {
					t.Errorf("%s: caller text repeated: %+v", args, ae)
				}
				want, _, _ = strings.Cut(strings.TrimSuffix(want, "[]"), "[]")
				if want == "hunter2" {
					want = ""
				}
			}
			if ae.Field != want {
				t.Errorf("secret %v %s: field %q, want %q (%s)", secret, args, ae.Field, want, ae.Message)
			}
			if want == "nodes" && !strings.Contains(ae.Message, "split it") {
				t.Errorf("%s: no field help: %s", args, ae.Message)
			}
		}
	}
}

func TestAlreadyExistsHint(t *testing.T) {
	info := toErrorInfo(apiv1.NewError(apiv1.CodeAlreadyExists, "name taken"))
	if !strings.Contains(info.Hint, "already exists") || info.Retryable {
		t.Fatalf("hint %+v", info)
	}
}
