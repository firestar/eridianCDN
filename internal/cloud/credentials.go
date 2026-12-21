package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// Stored credentials (v25): cloud accounts are the first consumer of
// internal/secrets. Kinds cloud.aws|cloud.azure|cloud.gcp take the
// provider's secret fields, are checked with the adapter's Validate before
// anything is stored, and are stored in the adapter's own file format. An
// account names an entry by its scred_ ID as credential_ref; config refs
// (controller.cloud.credentials) are resolved first and keep working.

// registerKinds adds the cloud kinds to sec.
func (s *Service) registerKinds(sec *secrets.Service) {
	for _, p := range []apiv1.CloudProvider{apiv1.CloudAWS, apiv1.CloudAzure, apiv1.CloudGCP} {
		p := p
		k := secrets.Kind{
			Name:    apiv1.CloudCredentialKind(p),
			Prepare: func(data json.RawMessage) ([]byte, error) { return renderSecret(p, data) },
			Check: func(ctx context.Context, data []byte) apiv1.CredentialCheck {
				return toCredentialCheck(s.checkWith(ctx, p, Credential{Ref: "console", Data: withoutLegacyLists(p, data)}))
			},
			BeforeRotate: func(ctx context.Context, e apiv1.StoredCredential, chk apiv1.CredentialCheck) error {
				return s.beforeRotate(ctx, e, chk)
			},
			Rotated: func(ctx context.Context, actor apiv1.Actor, e apiv1.StoredCredential, chk apiv1.CredentialCheck) {
				s.rotated(ctx, actor, e, chk)
			},
			UsedBy: func(r *store.ReadTx, id string) (int, error) {
				list, err := s.accountsUsing(r, id)
				return len(list), err
			},
		}
		if p == apiv1.CloudAzure {
			// v32: server options edited without the client secret.
			k.Options = azureOptions
			k.MergeOptions = mergeAzureOptions
			k.OptionsChanged = s.optionsChanged
		}
		sec.Register(k)
	}
}

// azureOptions returns the non-secret options of stored Azure data.
func azureOptions(data []byte) (json.RawMessage, error) {
	var a apiv1.CloudAzureSecret
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, apiv1.NewError(apiv1.CodeInternal, "stored Azure credential is unreadable")
	}
	return json.Marshal(a.AzureOptions())
}

// mergeAzureOptions applies an apiv1.CloudAzureOptionsPatch (strict: any
// other field, the client secret included, is refused) and re-validates.
func mergeAzureOptions(data []byte, patch json.RawMessage) ([]byte, []string, error) {
	var a apiv1.CloudAzureSecret
	if err := json.Unmarshal(data, &a); err != nil {
		return nil, nil, apiv1.NewError(apiv1.CodeInternal, "stored Azure credential is unreadable")
	}
	var p apiv1.CloudAzureOptionsPatch
	dec := json.NewDecoder(bytes.NewReader(patch))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, nil, apiv1.NewError(apiv1.CodeInvalidArgument,
			"options may only set disk_sku, public_ip and ssh_public_key (locations and vm_sizes only to [] to clear them); use Rotate credentials for anything else").WithField("options")
	}
	if p.Locations != nil && len(*p.Locations) > 0 {
		return nil, nil, errRegionsMoved(apiv1.CloudAzure, "options.locations")
	}
	if p.VMSizes != nil && len(*p.VMSizes) > 0 {
		return nil, nil, errVMSizesMoved("options.vm_sizes")
	}
	changed := p.Apply(&a)
	if err := a.Validate(); err != nil {
		if ae, ok := err.(*apiv1.Error); ok && strings.HasPrefix(ae.Field, "data.") {
			f := "options." + strings.TrimPrefix(ae.Field, "data.")
			return nil, nil, apiv1.NewError(ae.Code, f+strings.TrimPrefix(ae.Message, ae.Field)).WithField(f)
		}
		return nil, nil, err
	}
	out, err := json.Marshal(a)
	return out, changed, err
}

// optionsChanged drops cached catalogs and prices of every account using
// the credential (sizes, disk prices and the public IP charge change) and
// records the change on each account.
func (s *Service) optionsChanged(ctx context.Context, actor apiv1.Actor, e apiv1.StoredCredential, changed []string) {
	st, err := s.store()
	if err != nil {
		return
	}
	var ids []string
	_ = st.View(ctx, func(r *store.ReadTx) error {
		list, err := s.accountsUsing(r, e.ID)
		for _, a := range list {
			ids = append(ids, a.ID)
		}
		return err
	})
	for _, id := range ids {
		s.InvalidateCatalog(id)
		if _, err := st.Append(context.WithoutCancel(ctx), controllerEvent("cloud_account.options_changed", actor,
			apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: id}, map[string]any{"stored_credential": e.ID, "changed": changed})); err != nil {
			s.log.Warn("audit cloud account options change failed", "account", id, "err", err)
		}
	}
}
func decodeStrict(data json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "data does not match the fields of this credential kind").WithField("data")
	}
	return nil
}

// errVMSizesMoved refuses a VM size list in an Azure credential: sizes are
// the account's allowed_sizes setting (ST2 gap).
func errVMSizesMoved(field string) error {
	return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s: VM sizes are no longer kept in the credential; set allowed sizes in the cloud account's settings (allowed_sizes)", field).
		WithField(field).WithDetail("reason", "moved_to_account_settings")
}

// errRegionsMoved refuses a region, location or zone list in a credential
// or Azure options: an account offers every region of its provider, and
// the account's allowed_regions setting is the only limit (1.1.1).
func errRegionsMoved(p apiv1.CloudProvider, field string) error {
	word := map[apiv1.CloudProvider]string{apiv1.CloudAWS: "Regions", apiv1.CloudAzure: "Locations", apiv1.CloudGCP: "Zones"}[p]
	return apiv1.Errorf(apiv1.CodeInvalidArgument, "%s: %s are no longer kept in the credential; every one the provider offers is used. "+
		"To limit them, set Allowed regions in the cloud account's Settings (allowed_regions)", field, word).
		WithField(field).WithDetail("reason", "moved_to_account_settings")
}

// renderSecret validates provider secret data and returns the adapter's
// credential file format (cards 31-33).
func renderSecret(p apiv1.CloudProvider, data json.RawMessage) ([]byte, error) {
	switch p {
	case apiv1.CloudAWS:
		var a apiv1.CloudAWSSecret
		if err := decodeStrict(data, &a); err != nil {
			return nil, err
		}
		if len(a.Regions) > 0 {
			return nil, errRegionsMoved(p, "data.regions")
		}
		if err := a.Validate(); err != nil {
			return nil, err
		}
		return json.Marshal(a)
	case apiv1.CloudAzure:
		var a apiv1.CloudAzureSecret
		if err := decodeStrict(data, &a); err != nil {
			return nil, err
		}
		if len(a.Locations) > 0 {
			return nil, errRegionsMoved(p, "data.locations")
		}
		if len(a.VMSizes) > 0 {
			return nil, errVMSizesMoved("data.vm_sizes")
		}
		if err := a.Validate(); err != nil {
			return nil, err
		}
		return json.Marshal(a)
	case apiv1.CloudGCP:
		var g apiv1.CloudGCPSecret
		if err := decodeStrict(data, &g); err != nil {
			return nil, err
		}
		if len(g.Zones) > 0 {
			return nil, errRegionsMoved(p, "data.zones")
		}
		if err := g.Validate(); err != nil {
			return nil, err
		}
		var key map[string]any
		if err := json.Unmarshal([]byte(g.ServiceAccountKey), &key); err != nil {
			return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data.service_account_key: not a JSON object").WithField("data.service_account_key")
		}
		return json.Marshal(key)
	}
	return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "credentials for provider %s cannot be entered in the console", p).WithField("kind")
}

func toCredentialCheck(c apiv1.CloudAccessCheck) apiv1.CredentialCheck {
	return apiv1.CredentialCheck{Schema: apiv1.SchemaCredentialCheck, CheckedAt: c.CheckedAt, OK: c.OK, Account: c.ProviderAccount,
		Missing: c.Missing, Unverified: c.Unverified, ErrorCode: c.ErrorCode, Error: c.Error, Field: c.Field, Help: c.Help}
}

func toAccessCheck(c apiv1.CredentialCheck) apiv1.CloudAccessCheck {
	return apiv1.CloudAccessCheck{CheckedAt: c.CheckedAt, OK: c.OK, ProviderAccount: c.Account, Missing: c.Missing, Unverified: c.Unverified,
		ErrorCode: c.ErrorCode, Error: c.Error, Field: c.Field, Help: c.Help}
}

// providerOfKind maps a stored-credential kind back to its provider.
func providerOfKind(kind string) (apiv1.CloudProvider, bool) {
	p, ok := strings.CutPrefix(kind, "cloud.")
	if !ok || apiv1.CloudCredentialKind(apiv1.CloudProvider(p)) != kind {
		return "", false
	}
	return apiv1.CloudProvider(p), true
}

// credentialSource resolves ref: config first, then a stored credential.
func (s *Service) credentialSource(r *store.ReadTx, ref string) (apiv1.CloudProvider, apiv1.CloudCredentialSource, bool, error) {
	if c, ok := s.conf().Credential(ref); ok {
		return c.Provider, apiv1.CredentialFromConfig, true, nil
	}
	if s.opts.Secrets == nil {
		return "", "", false, nil
	}
	e, ok, err := secrets.Lookup(r, ref)
	if err != nil || !ok {
		return "", "", false, err
	}
	p, ok := providerOfKind(e.Kind)
	if !ok {
		return "", "", false, nil
	}
	return p, apiv1.CredentialFromConsole, true, nil
}

// accountsUsing lists accounts whose credential_ref is ref.
func (s *Service) accountsUsing(r *store.ReadTx, ref string) ([]apiv1.CloudAccount, error) {
	list, err := listAll(r, apiv1.ResourceCloudAccount)
	if err != nil {
		return nil, err
	}
	var out []apiv1.CloudAccount
	for _, res := range list {
		a, err := decodeAccount(res)
		if err != nil {
			return nil, err
		}
		if a.CredentialRef == ref {
			out = append(out, a)
		}
	}
	return out, nil
}

// beforeRotate refuses new material reaching another provider account than
// the accounts using the credential were connected to (their servers would
// be orphaned).
func (s *Service) beforeRotate(ctx context.Context, e apiv1.StoredCredential, chk apiv1.CredentialCheck) error {
	st, err := s.store()
	if err != nil {
		return err
	}
	return st.View(ctx, func(r *store.ReadTx) error {
		list, err := s.accountsUsing(r, e.ID)
		if err != nil {
			return err
		}
		for _, a := range list {
			if prev := a.LastCheck; prev != nil && prev.ProviderAccount != "" && prev.ProviderAccount != chk.Account {
				return precondition("provider_account_changed",
					"the new credentials reach provider account %s, but account %q uses %s; connect a separate account instead",
					chk.Account, a.Name, prev.ProviderAccount)
			}
		}
		return nil
	})
}

// rotated records the passing check on every account using the credential.
func (s *Service) rotated(ctx context.Context, actor apiv1.Actor, e apiv1.StoredCredential, chk apiv1.CredentialCheck) {
	st, err := s.store()
	if err != nil {
		return
	}
	var ids []string
	_ = st.View(ctx, func(r *store.ReadTx) error {
		list, err := s.accountsUsing(r, e.ID)
		for _, a := range list {
			ids = append(ids, a.ID)
		}
		return err
	})
	ac := toAccessCheck(chk)
	for _, id := range ids {
		s.InvalidateCatalog(id) // new material may see other regions, sizes or prices
	}
	for _, id := range ids {
		if _, err := s.updateAccount(ctx, actor, id, 0, "cloud account credentials rotated", func(_ *store.Tx, a *apiv1.CloudAccount) ([]apiv1.Event, error) {
			a.LastCheck = &ac
			if a.Status == apiv1.CloudAccessError {
				a.Status = apiv1.CloudConnected
			}
			return []apiv1.Event{controllerEvent("cloud_account.credentials_rotated", actor, apiv1.Subject{Kind: apiv1.ResourceCloudAccount, ID: id},
				map[string]any{"stored_credential": e.ID, "provider_account": chk.Account})}, nil
		}); err != nil {
			s.log.Warn("record rotated credential on cloud account failed", "account", id, "err", err)
		}
	}
}
