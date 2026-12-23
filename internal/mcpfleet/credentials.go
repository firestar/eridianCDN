package mcpfleet

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
	"eridian/internal/mcpserver"
)

// Stored-credential writes over MCP (card "ST4 gap: MCP create/rotate
// stored-credential secrets via input"). eridian_credential_change creates,
// rotates and tests stored credentials with the secret passed as
// secret_data (mcpserver.ToolSpec.SecretInputs: write-only, screened out of
// every result and error, never logged), deletes them, and imports
// deprecated file credentials and edge origin credentials. Everything but
// delete needs credentials.secret_write: the controller accepts it in
// place of a fresh password (auth.Service.Reauthenticate) because the
// owner confirmed with password (+MFA) when granting it. Previews and
// results show the data's field names only.

// Credential actions besides create/delete.
const (
	ActionRotate       = "rotate"
	ActionTest         = "test"
	ActionImportFile   = "import_file"
	ActionImportOrigin = "import_origin"
)

// PermSecretWrite lets a credential write secret material
// (auth.PermCredentialSecretWrite).
const PermSecretWrite = "credentials.secret_write"

// SecretInput is the input property carrying secret material.
const SecretInput = "secret_data"

var credentialActions = []string{ActionCreate, ActionRotate, ActionTest, ActionDelete, ActionImportFile, ActionImportOrigin}

// CredentialChangeInput is a stored-credential change.
type CredentialChangeInput struct {
	Action     string `json:"action"`
	ID         string `json:"id,omitempty" jsonschema:"the stored credential (rotate, delete)"`
	Kind       string `json:"kind,omitempty" jsonschema:"create, test: the credential kind (eridian_credentials extra.kinds)"`
	Name       string `json:"name,omitempty" jsonschema:"create: display name; import_file: the file credential's name; import_origin: the edge's origin credential name"`
	Source     string `json:"source,omitempty" jsonschema:"import_file: cloud, remote or smtp (eridian_credentials extra.file_credentials)"`
	StoredName string `json:"stored_name,omitempty" jsonschema:"import_file: name of the new stored credential (default: name)"`
	NodeID     string `json:"node_id,omitempty" jsonschema:"import_origin: the edge holding the origin credential file"`
	// SecretData is write-only (mcpserver.ToolSpec.SecretInputs).
	SecretData       map[string]any `json:"secret_data,omitempty" jsonschema:"create, rotate, test: the kind's secret data object (for example smtp.password: {\"password\": ...}). Write-only: never shown in previews, results or logs."`
	ExpectedRevision *uint64        `json:"expected_revision,omitempty" jsonschema:"rotate, delete: the revision the change is based on; default: the current one"`
	Mode             string         `json:"mode,omitempty"`
	Confirmation     string         `json:"confirmation,omitempty"`
}

// credentialKey is what a confirmation binds (the whole request).
type credentialKey struct {
	Action, ID, Kind, Name, Source, StoredName, NodeID string
	SecretData                                         map[string]any
}

func (m *module) credentialChange(r *mcpserver.Registry, res resource) {
	mcpserver.Register(r, mcpserver.ToolSpec{
		Name: res.changeName(), Title: "Change " + res.title, Group: mcpserver.GroupFleet, Permissions: res.editPerms, Destructive: true,
		SecretInputs: []string{SecretInput},
		Description: "Change stored credentials: create (kind, name, secret_data), rotate (id, secret_data), test (kind, secret_data: " +
			"runs the kind's check, stores nothing), delete (id), import_file (source, name[, stored_name]: a deprecated configuration-file " +
			"credential) and import_origin (node_id, name: an edge's origin credential file). Every action but delete needs " +
			PermSecretWrite + " (granted on the API credential by its owner); it replaces the console's password confirmation. " +
			"secret_data is write-only: previews, results and errors never contain it. Preview first (default): nothing changes; show the " +
			"impact to the user, then apply with the confirmation. Rotate and delete are conditional on the previewed revision.",
		Schema: func(in *jsonschema.Schema) {
			enum(in, "action", credentialActions...)
			maxLen(in, 64, "id", "kind", "node_id", "source")
			maxLen(in, 128, "name", "stored_name")
			n := 64
			in.Properties[SecretInput].MaxProperties = &n
			modeSchema(in)
		},
	}, func(ctx context.Context, c *mcpserver.Call, in CredentialChangeInput) (ChangeResult[ResourceImpact, map[string]any], error) {
		return m.doCredentialChange(ctx, c, res, in)
	})
}

// dataFields lists secret_data's field names (shown instead of values).
func dataFields(d map[string]any) []string {
	out := make([]string, 0, len(d))
	for k := range d {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// errSigningKey: the key of signed links never passes through MCP
// (contract v47, section 15).
func errSigningKey(field string) error {
	return apiv1.NewError(apiv1.CodeInvalidArgument, "keys for signed links never pass through MCP: the user creates one in the console, "+
		"which shows it once").WithField(field)
}

// checkCredentialArgs checks which arguments an action takes.
func checkCredentialArgs(in CredentialChangeInput, prefix string) error {
	type arg struct {
		name string
		set  bool
	}
	args := []arg{{"id", in.ID != ""}, {"kind", in.Kind != ""}, {"name", in.Name != ""}, {"source", in.Source != ""},
		{"stored_name", in.StoredName != ""}, {"node_id", in.NodeID != ""}, {SecretInput, len(in.SecretData) > 0}}
	need := map[string][]string{
		ActionCreate: {"kind", "name", SecretInput}, ActionRotate: {"id", SecretInput}, ActionTest: {"kind", SecretInput},
		ActionDelete: {"id"}, ActionImportFile: {"source", "name"}, ActionImportOrigin: {"node_id", "name"},
	}[in.Action]
	optional := map[string][]string{ActionImportFile: {"stored_name"}}[in.Action]
	for _, a := range args {
		switch {
		case slices.Contains(need, a.name) && !a.set:
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s needs %s", in.Action, a.name).WithField(a.name)
		case !slices.Contains(need, a.name) && !slices.Contains(optional, a.name) && a.set:
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s takes no %s", in.Action, a.name).WithField(a.name)
		}
	}
	if in.ID != "" {
		if err := checkID(in.ID, prefix, "id"); err != nil {
			return err
		}
	}
	if in.NodeID != "" {
		if err := checkID(in.NodeID, apiv1.PrefixNode, "node_id"); err != nil {
			return err
		}
	}
	if in.Kind != "" && !apiv1.ValidCredentialKind(in.Kind) {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "kind must name a credential kind such as smtp.password").WithField("kind")
	}
	if in.Kind == apiv1.CredentialKindURLSigning {
		return errSigningKey("kind")
	}
	return nil
}

func (m *module) doCredentialChange(ctx context.Context, c *mcpserver.Call, res resource, in CredentialChangeInput) (ChangeResult[ResourceImpact, map[string]any], error) {
	type R = ChangeResult[ResourceImpact, map[string]any]
	tool := res.changeName()
	mode, err := checkMode(in.Mode)
	if err != nil {
		return R{}, err
	}
	if !slices.Contains(credentialActions, in.Action) {
		return R{}, apiv1.NewError(apiv1.CodeInvalidArgument, "action must be one of "+strings.Join(credentialActions, ", ")).WithField("action")
	}
	if err := checkCredentialArgs(in, res.prefix); err != nil {
		return R{}, err
	}
	if in.Action != ActionDelete && !c.Has(PermSecretWrite) {
		return R{}, apiv1.Errorf(apiv1.CodePermissionDenied, "%s with %s writes secret material: it needs an API credential granted %s",
			tool, in.Action, PermSecretWrite).WithDetail("permission", PermSecretWrite)
	}
	// The request sent to the controller and its redacted preview.
	var (
		method, path string
		body         map[string]any
		ifMatch      bool
	)
	proposed := map[string]any{}
	if len(in.SecretData) > 0 {
		proposed[SecretInput] = Redacted
		proposed["data_fields"] = dataFields(in.SecretData)
	}
	switch in.Action {
	case ActionCreate:
		method, path = http.MethodPost, res.base
		body = map[string]any{"schema": apiv1.SchemaStoredCredentialRequest, "kind": in.Kind, "name": in.Name, "data": in.SecretData}
	case ActionRotate:
		method, path, ifMatch = http.MethodPost, res.item(in.ID)+"/rotate", true
		body = map[string]any{"schema": apiv1.SchemaStoredCredentialRotation, "data": in.SecretData}
	case ActionTest:
		method, path = http.MethodPost, res.base+"/test"
		body = map[string]any{"schema": apiv1.SchemaStoredCredentialTest, "kind": in.Kind, "data": in.SecretData}
	case ActionDelete:
		method, path, ifMatch = http.MethodDelete, res.item(in.ID), true
	case ActionImportFile:
		method, path = http.MethodPost, "/api/v1/settings/file-credentials/import"
		body = map[string]any{"schema": apiv1.SchemaFileCredentialImport, "source": in.Source, "name": in.Name}
		if in.StoredName != "" {
			body["stored_name"] = in.StoredName
		}
	case ActionImportOrigin:
		method, path = http.MethodPost, "/api/v1/origin-credentials/import"
		body = map[string]any{"schema": apiv1.SchemaOriginCredentialImport, "node_id": in.NodeID, "name": in.Name}
	}
	for k, v := range body {
		if k != "data" {
			proposed[k] = v
		}
	}
	imp := ResourceImpact{Action: in.Action, ID: in.ID}
	if len(body) > 0 {
		imp.Proposed = redactMap(proposed)
	}

	// test stores nothing: it runs in either mode, without confirmation.
	if in.Action == ActionTest {
		var chk map[string]any
		if err := send(ctx, c, method, path, 0, body, &chk); err != nil {
			return R{}, err
		}
		r := redactMap(chk)
		return R{Mode: mode, Impact: imp, Result: &r,
			Next: "Nothing was stored. To store this data, call again with action create (or rotate) and the same secret_data."}, nil
	}

	key := credentialKey{in.Action, in.ID, in.Kind, in.Name, in.Source, in.StoredName, in.NodeID, in.SecretData}
	var g *grant
	if mode == ModeApply && in.Confirmation != "" {
		if g, err = m.conf.redeem(c, tool, in.Confirmation, key); err != nil {
			return R{}, err
		}
	}
	usedBy := 0
	if in.ID != "" {
		var cur map[string]any
		if err := get(ctx, c, res.item(in.ID), nil, &cur); err != nil {
			return R{}, err
		}
		if in.Action == ActionRotate && cur["kind"] == apiv1.CredentialKindURLSigning {
			return R{}, errSigningKey("id")
		}
		imp.Current, imp.Revision = redactMap(cur), revisionOf(cur)
		if f, ok := cur["used_by"].(float64); ok {
			usedBy = int(f)
		}
		if in.ExpectedRevision != nil && *in.ExpectedRevision != imp.Revision {
			return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the %s is at revision %d, not %d: read it again", res.noun, imp.Revision,
				*in.ExpectedRevision).WithField("expected_revision")
		}
		if g != nil && g.revs[in.ID] != imp.Revision {
			return R{}, apiv1.Errorf(apiv1.CodeRevisionMismatch, "the %s changed since the preview (now revision %d): preview again", res.noun, imp.Revision)
		}
	}
	out := R{Mode: mode, Impact: imp, RequiresConfirmation: true}
	switch {
	case in.Action == ActionDelete:
		out.DisruptiveReasons = []string{"deletes the " + res.noun}
	case in.Action == ActionRotate && usedBy > 0:
		out.DisruptiveReasons = []string{"replaces the secret of a credential in use (used_by " + strconv.Itoa(usedBy) + "): its users switch to the new data"}
	}
	out.Disruptive = len(out.DisruptiveReasons) > 0
	if mode == ModePreview {
		tok, exp := m.conf.issue(c, tool, key, map[string]uint64{in.ID: imp.Revision}, "")
		out.Confirmation, out.ConfirmationExpires, out.Next = tok, &exp, previewNext(out.Disruptive)
		return out, nil
	}
	if g == nil {
		return R{}, errNeedConfirmation(out.DisruptiveReasons)
	}
	var rev uint64
	if ifMatch {
		rev = imp.Revision
	}
	var result map[string]any
	if in.Action == ActionDelete {
		err = send(ctx, c, method, path, rev, nil, nil)
	} else {
		err = send(ctx, c, method, path, rev, body, &result)
	}
	if err != nil {
		return R{}, err
	}
	out.Applied = true
	if result != nil {
		r := redactMap(result)
		out.Result = &r
	}
	return out, nil
}
