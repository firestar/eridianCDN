package clustersettings

import (
	"bytes"
	"encoding/json"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Settings documents never hold secrets: keys of type secret_ref name a
// stored credential (scred_...) of the key's SecretKind. RegisterKinds
// adds those kinds to internal/secrets so the console can create them;
// deleting one is refused while a settings value names it.

// secretShape lists a kind's fields: required, then optional.
var secretShape = map[string][2][]string{
	apiv1.CredentialKindSMTPPassword:     {{"password"}, nil},
	apiv1.CredentialKindRemoteSSHKey:     {{"private_key"}, {"passphrase", "username"}},
	apiv1.CredentialKindRemoteSSHPass:    {{"password"}, {"username"}},
	apiv1.CredentialKindRemoteWinRMBasic: {{"username", "password"}, nil},
	apiv1.CredentialKindOriginS3:         {{"access_key_id", "secret_access_key"}, {"session_token"}},
}

// RegisterKinds registers the settings credential kinds with sec.
func RegisterKinds(sec *secrets.Service) {
	for _, kind := range apiv1.SettingsCredentialKinds {
		kind := kind
		sec.Register(secrets.Kind{
			Name:    kind,
			Prepare: func(data json.RawMessage) ([]byte, error) { return prepareSecret(kind, data) },
			UsedBy:  func(r *store.ReadTx, id string) (int, error) { return usedBy(r, id) },
		})
	}
}

// prepareSecret checks data against the kind's fields (errors name
// fields, never values) and returns it compacted.
func prepareSecret(kind string, data json.RawMessage) ([]byte, error) {
	shape, ok := secretShape[kind]
	if !ok {
		return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown credential kind %q", kind).WithField("kind")
	}
	var m map[string]string
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&m); err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data must be an object of text fields").WithField("data")
	}
	allowed := append(append([]string{}, shape[0]...), shape[1]...)
	for k, v := range m {
		found := false
		for _, a := range allowed {
			found = found || a == k
		}
		if !found {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is not a field of %s (fields: %s)", k, kind,
				strings.Join(allowed, ", ")).WithField("data." + k)
		}
		if len(v) > 16<<10 {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is too long", k).WithField("data." + k)
		}
	}
	for _, req := range shape[0] {
		if strings.TrimSpace(m[req]) == "" {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "data.%s is required", req).WithField("data." + req)
		}
	}
	return json.Marshal(m)
}

// usedBy counts settings values naming credential id.
func usedBy(r *store.ReadTx, id string) (int, error) {
	doc, ok, err := load(r)
	if err != nil || !ok {
		return 0, err
	}
	idx := apiv1.KeyIndex(apiv1.ClusterSettingKeys())
	n := 0
	for k, v := range doc.Current.Values {
		if idx[k].Type != apiv1.SettingSecretRef {
			continue
		}
		var ref string
		if json.Unmarshal(v, &ref) == nil && ref == id {
			n++
		}
	}
	return n + listRefCount(doc.Current.Values, id), nil
}

// checkRefs verifies that every secret_ref value names an existing
// stored credential of the key's kind, and every value of a key with Ref
// an existing resource.
func checkRefs(r *store.ReadTx, keys map[string]apiv1.SettingKey, values map[string]json.RawMessage) error {
	for k, v := range values {
		key := keys[k]
		if key.Ref != "" {
			if err := checkResourceRef(r, key, v); err != nil {
				return err
			}
			continue
		}
		if key.Type != apiv1.SettingSecretRef {
			continue
		}
		var ref string
		_ = json.Unmarshal(v, &ref)
		res, err := r.Get(apiv1.ResourceStoredCredential, ref)
		if apiv1.CodeOf(err) == apiv1.CodeNotFound {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s does not exist", ref).WithField("values." + k)
		}
		if err != nil {
			return err
		}
		var sc apiv1.StoredCredential
		if json.Unmarshal(res.Data, &sc) != nil || (key.SecretKind != "" && sc.Kind != key.SecretKind) {
			return apiv1.Errorf(apiv1.CodeInvalidArgument, "stored credential %s is not of kind %s", ref, key.SecretKind).WithField("values." + k)
		}
	}
	return nil
}
