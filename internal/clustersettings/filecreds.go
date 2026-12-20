package clustersettings

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"strings"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/config"
	"eridian/internal/httpapi"
	"eridian/internal/secrets"
	"eridian/internal/store"
)

// File credentials (card ST2): controller.cloud.credentials,
// controller.remote_enroll.credentials and controller.smtp.password_file
// are deprecated file references. They keep working, are listed with
// what uses them, and can be imported into stored credentials (the
// encrypted secret store) with a password confirmation; the import
// re-points remote targets, smtp.password and cloud accounts at the new
// scred_ ID.

// CloudImporter imports a controller.cloud.credentials file into a
// stored credential and re-points the accounts using it (internal/cloud).
type CloudImporter interface {
	FileCredentialUsers(ctx context.Context, name string) ([]string, error)
	ImportFileCredential(ctx context.Context, actor apiv1.Actor, name, storedName, factor string) (apiv1.StoredCredential, []string, error)
}

// Attach wires services created after the settings service.
func (s *Service) Attach(sec *secrets.Service, cloud CloudImporter) {
	s.mu.Lock()
	s.sec, s.cloud = sec, cloud
	s.mu.Unlock()
}

func remoteKind(k string) string {
	switch k {
	case config.CredSSHKey:
		return apiv1.CredentialKindRemoteSSHKey
	case config.CredSSHPassword:
		return apiv1.CredentialKindRemoteSSHPass
	case config.CredWinRMBasic:
		return apiv1.CredentialKindRemoteWinRMBasic
	}
	return ""
}

// FileCredentials lists the file credentials still configured.
func (s *Service) FileCredentials(ctx context.Context) (apiv1.FileCredentials, error) {
	out := apiv1.FileCredentials{Schema: apiv1.SchemaFileCredentials, Items: []apiv1.FileCredential{}}
	b := s.base()
	live := s.Controller()
	if b.RemoteEnroll != nil {
		for _, c := range b.RemoteEnroll.Credentials {
			fc := apiv1.FileCredential{Source: apiv1.FileCredentialRemote, Name: c.Name, Kind: remoteKind(c.Kind), User: c.User,
				File: c.KeyFile + c.PasswordFile, UsedBy: []string{}, Deprecated: true}
			for _, t := range live.RemoteEnroll.Targets {
				if t.Credential == c.Name {
					fc.UsedBy = append(fc.UsedBy, "target "+t.Name)
				}
			}
			out.Items = append(out.Items, fc)
		}
	}
	if b.Cloud != nil {
		for _, c := range b.Cloud.Credentials {
			fc := apiv1.FileCredential{Source: apiv1.FileCredentialCloud, Name: c.Name, Kind: apiv1.CloudCredentialKind(c.Provider),
				File: c.File, UsedBy: []string{}, Deprecated: true}
			if s.cloud != nil {
				if users, err := s.cloud.FileCredentialUsers(ctx, c.Name); err == nil {
					fc.UsedBy = append(fc.UsedBy, users...)
				}
			}
			out.Items = append(out.Items, fc)
		}
	}
	if b.SMTP != nil && b.SMTP.PasswordFile != "" {
		fc := apiv1.FileCredential{Source: apiv1.FileCredentialSMTP, Name: "smtp", Kind: apiv1.CredentialKindSMTPPassword,
			User: b.SMTP.Username, File: b.SMTP.PasswordFile, UsedBy: []string{}, Deprecated: true}
		if m := live.SMTP; m != nil && m.PasswordFile != "" {
			fc.UsedBy = append(fc.UsedBy, "smtp")
		}
		out.Items = append(out.Items, fc)
	}
	return out, nil
}

// readFileSecret reads a credential file: regular, under 64 KiB and, on
// Unix, not accessible by group or others.
func readFileSecret(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 64<<10 {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file is missing or not a regular file under 64 KiB")
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file must be accessible only by its owner (chmod 600)")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", apiv1.Errorf(apiv1.CodeFailedPrecondition, "credential file is not readable")
	}
	return string(b), nil
}

// ImportFileCredential imports one file credential; factor is the
// re-authentication factor already confirmed by the caller.
func (s *Service) ImportFileCredential(ctx context.Context, actor apiv1.Actor, req apiv1.FileCredentialImport, factor string) (apiv1.FileCredentialImported, error) {
	out := apiv1.FileCredentialImported{Schema: apiv1.SchemaFileCredentialImported, Repointed: []string{}}
	s.mu.RLock()
	sec, cl := s.sec, s.cloud
	s.mu.RUnlock()
	if sec == nil {
		return out, apiv1.NewError(apiv1.CodeUnavailable, "the secret store is not available")
	}
	stored := strings.TrimSpace(req.StoredName)
	if stored == "" {
		stored = req.Name
	}
	b := s.base()
	switch req.Source {
	case apiv1.FileCredentialCloud:
		if cl == nil {
			return out, apiv1.NewError(apiv1.CodeUnavailable, "cloud provisioning is not available")
		}
		cred, users, err := cl.ImportFileCredential(ctx, actor, req.Name, stored, factor)
		if err != nil {
			return out, err
		}
		out.Credential, out.Repointed = cred, append(out.Repointed, users...)
		return out, nil
	case apiv1.FileCredentialRemote:
		var fc *config.RemoteCredential
		if b.RemoteEnroll != nil {
			for i := range b.RemoteEnroll.Credentials {
				if b.RemoteEnroll.Credentials[i].Name == req.Name {
					fc = &b.RemoteEnroll.Credentials[i]
				}
			}
		}
		if fc == nil {
			return out, apiv1.Errorf(apiv1.CodeNotFound, "no remote enrollment credential %q in the configuration file", req.Name).WithField("name")
		}
		data := map[string]string{}
		switch fc.Kind {
		case config.CredSSHKey:
			key, err := readFileSecret(fc.KeyFile)
			if err != nil {
				return out, err
			}
			data["private_key"], data["username"] = key, fc.User
			if fc.PassphraseFile != "" {
				p, err := readFileSecret(fc.PassphraseFile)
				if err != nil {
					return out, err
				}
				data["passphrase"] = strings.TrimRight(p, "\r\n")
			}
		default:
			p, err := readFileSecret(fc.PasswordFile)
			if err != nil {
				return out, err
			}
			data["password"], data["username"] = strings.TrimRight(p, "\r\n"), fc.User
		}
		cred, err := s.createStored(ctx, sec, actor, remoteKind(fc.Kind), stored, data, factor)
		if err != nil {
			return out, err
		}
		out.Credential = cred
		rev, names, err := s.repoint(ctx, actor, func(values map[string]json.RawMessage) ([]string, error) {
			var targets []apiv1.SettingsRemoteTarget
			_ = json.Unmarshal(values["remote.targets"], &targets)
			var changed []string
			for i := range targets {
				if targets[i].Credential == req.Name {
					targets[i].Credential = cred.ID
					if targets[i].User == "" {
						targets[i].User = fc.User
					}
					changed = append(changed, "target "+targets[i].Name)
				}
			}
			if len(changed) > 0 {
				raw, err := s.idx["remote.targets"].CheckValue(mustJSON(targets))
				if err != nil {
					return nil, err
				}
				values["remote.targets"] = raw
			}
			return changed, nil
		}, "import remote credential "+req.Name)
		out.SettingsRevision, out.Repointed = rev, append(out.Repointed, names...)
		return out, err
	case apiv1.FileCredentialSMTP:
		if b.SMTP == nil || b.SMTP.PasswordFile == "" {
			return out, apiv1.NewError(apiv1.CodeNotFound, "controller.smtp.password_file is not set").WithField("name")
		}
		p, err := readFileSecret(b.SMTP.PasswordFile)
		if err != nil {
			return out, err
		}
		cred, err := s.createStored(ctx, sec, actor, apiv1.CredentialKindSMTPPassword, stored, map[string]string{"password": strings.TrimRight(p, "\r\n")}, factor)
		if err != nil {
			return out, err
		}
		out.Credential = cred
		rev, names, err := s.repoint(ctx, actor, func(values map[string]json.RawMessage) ([]string, error) {
			var cur string
			if raw, set := values["smtp.password"]; set && json.Unmarshal(raw, &cur) == nil && cur != "" {
				return nil, nil
			}
			values["smtp.password"] = mustJSON(cred.ID)
			return []string{"smtp.password"}, nil
		}, "import smtp password file")
		out.SettingsRevision, out.Repointed = rev, append(out.Repointed, names...)
		return out, err
	}
	return out, apiv1.NewError(apiv1.CodeInvalidArgument, "source must be cloud, remote or smtp").WithField("source")
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (s *Service) createStored(ctx context.Context, sec *secrets.Service, actor apiv1.Actor, kind, name string, data map[string]string, factor string) (apiv1.StoredCredential, error) {
	for k, v := range data {
		if v == "" {
			delete(data, k)
		}
	}
	cred, _, err := sec.Create(ctx, actor, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: kind, Name: name,
		Data: mustJSON(data)}, factor)
	return cred, err
}

// repoint writes one settings revision with change applied to the
// current values (nothing when change reports no change).
func (s *Service) repoint(ctx context.Context, actor apiv1.Actor, change func(values map[string]json.RawMessage) ([]string, error), note string) (uint64, []string, error) {
	var names []string
	var rev uint64
	err := s.write(ctx, actor, 0, func(doc stored) (apiv1.SettingsDocument, string, error) {
		next := doc.Current
		next.Values = cloneValues(doc.Current.Values)
		var err error
		if names, err = change(next.Values); err != nil {
			return next, "", err
		}
		if len(names) == 0 {
			return next, "", errNothing
		}
		next.Note = note
		rev = doc.Current.Revision + 1
		return next, note + ": " + apiv1.SettingsSummary(apiv1.DiffSettings(doc.Current.Values, next.Values)), nil
	}, func(*stored) bool { return true })
	if err == errNothing {
		return 0, nil, nil
	}
	return rev, names, err
}

// versionValues returns the values of history revision rev (0: empty).
func (s *Service) versionValues(ctx context.Context, rev uint64) (map[string]json.RawMessage, error) {
	if rev == 0 {
		return map[string]json.RawMessage{}, nil
	}
	st, err := s.store()
	if err != nil {
		return nil, err
	}
	var out map[string]json.RawMessage
	err = st.View(ctx, func(r *store.ReadTx) error {
		doc, _, err := load(r)
		if err != nil {
			return err
		}
		for _, h := range doc.History {
			if h.Revision == rev {
				out = h.Values
			}
		}
		return nil
	})
	if err == nil && out == nil {
		err = apiv1.Errorf(apiv1.CodeNotFound, "settings revision %d is not in the history", rev).WithField("revision")
	}
	return out, err
}

// fileCredentialRoutes:
//
//	GET  /api/v1/settings/file-credentials         cluster.read  eridian.file_credentials/v1
//	POST /api/v1/settings/file-credentials/import  cluster.edit  eridian.file_credential_import/v1 (password) -> eridian.file_credential_imported/v1
func (s *Service) fileCredentialRoutes(mux *http.ServeMux, handle func(auth.Permission, func(http.ResponseWriter, *http.Request) error) http.Handler,
	actor func(*http.Request) apiv1.Actor) {
	mux.Handle("GET /api/v1/settings/file-credentials", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) error {
		v, err := s.FileCredentials(r.Context())
		if err != nil {
			return err
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, v)
		return nil
	}))
	mux.Handle("POST /api/v1/settings/file-credentials/import", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) error {
		body, err := readBody(w, r)
		if err != nil {
			return err
		}
		var req apiv1.FileCredentialImport
		if err := apiv1.Decode(body, apiv1.SchemaFileCredentialImport, &req); err != nil {
			return err
		}
		if s.opts.Reauth == nil {
			return apiv1.NewError(apiv1.CodeFailedPrecondition, "re-authentication is not available")
		}
		factor, err := s.opts.Reauth(r, req.Password, req.Code)
		if err != nil {
			return err
		}
		v, err := s.ImportFileCredential(r.Context(), actor(r), req, factor)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, http.StatusOK, v)
		return nil
	}))
}
