package cloud

import (
	"context"
	"encoding/json"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// File credential import (card ST2): controller.cloud.credentials are
// deprecated file references. ImportFileCredential reads one, stores it
// as a console credential of the provider's kind (validated like any
// console entry) and re-points every account using the file reference at
// the new scred_ ID. The file itself is left alone.

// FileCredentialUsers lists the accounts whose credential_ref is name.
func (s *Service) FileCredentialUsers(ctx context.Context, name string) ([]string, error) {
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out []string
	err = st.View(ctx, func(r *store.ReadTx) error {
		list, err := s.accountsUsing(r, name)
		for _, a := range list {
			out = append(out, "account "+a.Name)
		}
		return err
	})
	return out, err
}

// secretData maps a credential file back to the stored kind's fields.
func secretData(p apiv1.CloudProvider, file []byte) (json.RawMessage, error) {
	bad := func() error {
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "the %s credential file is not in a format that can be imported; enter the credential in the console instead", p)
	}
	switch p {
	case apiv1.CloudAWS:
		var a apiv1.CloudAWSSecret
		if decodeStrict(file, &a) != nil || a.Validate() != nil {
			return nil, bad()
		}
		return file, nil
	case apiv1.CloudAzure:
		var a apiv1.CloudAzureSecret
		if decodeStrict(file, &a) != nil || a.Validate() != nil {
			return nil, bad()
		}
		return file, nil
	case apiv1.CloudGCP:
		var key map[string]any
		if json.Unmarshal(file, &key) != nil {
			return nil, bad()
		}
		var zones []string
		if z, ok := key["zones"]; ok {
			b, _ := json.Marshal(z)
			_ = json.Unmarshal(b, &zones)
			delete(key, "zones")
		}
		k, _ := json.Marshal(key)
		return json.Marshal(apiv1.CloudGCPSecret{ServiceAccountKey: string(k), Zones: zones})
	}
	return nil, bad()
}

// ImportFileCredential stores file credential name as storedName and
// re-points its accounts. factor is the confirmed re-authentication.
func (s *Service) ImportFileCredential(ctx context.Context, actor apiv1.Actor, name, storedName, factor string) (apiv1.StoredCredential, []string, error) {
	c, ok := s.conf().Credential(name)
	if !ok {
		return apiv1.StoredCredential{}, nil, apiv1.Errorf(apiv1.CodeNotFound, "no cloud credential %q in the configuration file", name).WithField("name")
	}
	if s.opts.Secrets == nil {
		return apiv1.StoredCredential{}, nil, apiv1.NewError(apiv1.CodeUnavailable, "the secret store is not available")
	}
	cred, err := s.readCredential(apiv1.CloudAccount{CredentialRef: name, Provider: c.Provider})
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	data, err := secretData(c.Provider, cred.Data)
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	sc, _, err := s.opts.Secrets.Create(ctx, actor, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest,
		Kind: apiv1.CloudCredentialKind(c.Provider), Name: storedName, Data: data}, factor)
	if err != nil {
		return apiv1.StoredCredential{}, nil, err
	}
	st, err := s.store()
	if err != nil {
		return sc, nil, err
	}
	var ids []apiv1.CloudAccount
	_ = st.View(ctx, func(r *store.ReadTx) error {
		ids, err = s.accountsUsing(r, name)
		return err
	})
	var moved []string
	for _, a := range ids {
		if _, err := s.updateAccount(ctx, actor, a.ID, 0, "cloud account credential imported from file", func(_ *store.Tx, acc *apiv1.CloudAccount) ([]apiv1.Event, error) {
			acc.CredentialRef = sc.ID
			return []apiv1.Event{controllerEvent("cloud_account.credential_imported", actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: acc.ID},
				map[string]any{"from_file_credential": name, "stored_credential": sc.ID})}, nil
		}); err != nil {
			return sc, moved, err
		}
		moved = append(moved, "account "+a.Name)
	}
	return sc, moved, nil
}
