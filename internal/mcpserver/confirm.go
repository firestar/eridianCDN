package mcpserver

import (
	"encoding/json"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
)

// Confirmation spellings. Fleet tools were built with mode (preview or
// apply) plus confirmation, delivery tools with confirm alone. Register
// makes every confirm-gated tool accept both: it adds the other spelling
// to the published schema and rewrites a call to the tool's own spelling
// before the handler decodes it. The tool still checks the code itself, so
// no spelling skips a preview. The rules are the same for both families:
//
//   - a code (confirm or confirmation) without mode means mode apply;
//   - mode preview together with a code is contradictory and refused, as
//     are two different codes;
//   - mode preview never applies, also for changes a tool would otherwise
//     apply directly, and mode apply never falls back to a preview
//     (Call.Mode; internal/mcpdelivery run).

// Values of the mode argument.
const (
	ModePreview = "preview"
	ModeApply   = "apply"
)

type confirmStyle int

const (
	confirmNone  confirmStyle = iota
	confirmMode               // own spelling: mode + confirmation
	confirmField              // own spelling: confirm
)

func addProperty(in *jsonschema.Schema, name string, p *jsonschema.Schema) {
	in.Properties[name] = p
	if len(in.PropertyOrder) > 0 {
		in.PropertyOrder = append(in.PropertyOrder, name)
	}
}

// confirmAliases detects a tool's confirmation spelling and adds the other
// one to its input schema.
func confirmAliases(in *jsonschema.Schema) confirmStyle {
	mode, confirmation, confirm := in.Properties["mode"], in.Properties["confirmation"], in.Properties["confirm"]
	n := 128
	switch {
	case mode != nil && confirmation != nil && confirm == nil:
		addProperty(in, "confirm", &jsonschema.Schema{Type: "string", MaxLength: &n,
			Description: "Same as confirmation with mode apply (the delivery tools' spelling)."})
		return confirmMode
	case confirm != nil && mode == nil && confirmation == nil:
		addProperty(in, "mode", &jsonschema.Schema{Type: "string", Enum: []any{ModePreview, ModeApply},
			Description: "Optional: preview only shows the impact; apply needs confirm (or confirmation) unless the change applies directly."})
		addProperty(in, "confirmation", &jsonschema.Schema{Type: "string", MaxLength: &n,
			Description: "Same as confirm (the fleet tools' spelling)."})
		return confirmField
	}
	return confirmNone
}

// normalizeConfirm rewrites args to the tool's own spelling and returns
// the mode asked for ("" when none was).
func normalizeConfirm(style confirmStyle, args json.RawMessage) (json.RawMessage, string, error) {
	if style == confirmNone {
		return args, "", nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil || m == nil {
		return args, "", nil // not an object: decoding reports it
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(m[k], &s)
		return s
	}
	mode, a, b := str("mode"), str("confirm"), str("confirmation")
	if a != "" && b != "" && a != b {
		return nil, "", apiv1.NewError(apiv1.CodeInvalidArgument,
			"confirm and confirmation are the same argument but differ; pass one of them").WithField("confirmation")
	}
	code := a
	if code == "" {
		code = b
	}
	if code != "" {
		if mode == ModePreview {
			return nil, "", apiv1.NewError(apiv1.CodeInvalidArgument,
				"mode preview takes no confirmation; omit the confirmation to preview, or use mode apply to perform the change").WithField("mode")
		}
		mode = ModeApply
	}
	delete(m, "mode")
	delete(m, "confirm")
	delete(m, "confirmation")
	set := func(k, v string) {
		if v != "" {
			m[k], _ = json.Marshal(v)
		}
	}
	if style == confirmMode {
		set("mode", mode)
		set("confirmation", code)
	} else {
		set("confirm", code)
	}
	out, err := json.Marshal(m)
	return out, mode, err
}
