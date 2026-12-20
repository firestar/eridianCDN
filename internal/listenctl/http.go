package listenctl

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

func readRaw(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return body, nil
}

func readBody(w http.ResponseWriter, r *http.Request, schema string, v any) error {
	body, err := readRaw(w, r)
	if err != nil {
		return err
	}
	return apiv1.Decode(body, schema, v)
}

// Routes registers the listen settings API on the controller's /api/ mux
// (behind auth.Service.Protect: session or API credential, CSRF):
//
//	GET  /api/v1/settings/listen           cluster.read  eridian.listen_settings/v1
//	POST /api/v1/settings/listen/validate  cluster.read  eridian.listen_change/v1 -> eridian.listen_validation/v1
//	POST /api/v1/settings/listen           cluster.edit  eridian.listen_change/v1 -> eridian.listen_settings/v1 (trial started)
//	POST /api/v1/settings/listen/confirm   cluster.edit  eridian.listen_decision/v1 -> eridian.listen_settings/v1
//	POST /api/v1/settings/listen/revert    cluster.edit  eridian.listen_decision/v1 -> eridian.listen_settings/v1
//	POST /api/v1/settings/listen/revert    cluster.edit  eridian.listen_decision/v1 -> eridian.listen_settings/v1
//	POST /api/v1/settings/listen/close-previous  cluster.edit  eridian.listen_decision/v1 -> eridian.listen_settings/v1
//	     (closes the previous node listener kept open for servers that have not moved yet)
// Confirm must arrive on the new API listener when listen changes, and from
// a browser on the new public URL (Origin header) when public_url changes;
// MCP and API clients send no Origin, so they cannot keep a public URL.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request) (any, error)) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v, err := f(w, r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			httpapi.WriteJSON(w, http.StatusOK, v)
		}))
	}
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("GET /api/v1/settings/listen", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.Get(r.Context())
	}))
	mux.Handle("POST /api/v1/settings/listen/validate", handle(auth.PermClusterRead, func(w http.ResponseWriter, r *http.Request) (any, error) {
		body, err := readRaw(w, r)
		if err != nil {
			return nil, err
		}
		var ch apiv1.ListenChange
		if err := json.Unmarshal(body, &ch); err != nil {
			return nil, apiv1.Errorf(apiv1.CodeInvalidArgument, "malformed JSON: %v", err)
		}
		if err := apiv1.CheckSchema(ch.Schema, apiv1.SchemaListenChange); err != nil {
			return nil, err
		}
		// Value problems are reported as checks, not as an error.
		return s.Validate(r.Context(), ch), nil
	}))
	mux.Handle("POST /api/v1/settings/listen", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var ch apiv1.ListenChange
		if err := readBody(w, r, apiv1.SchemaListenChange, &ch); err != nil {
			return nil, err
		}
		return s.Apply(r.Context(), actor(r), ch, r.Host, r.TLS != nil)
	}))
	mux.Handle("POST /api/v1/settings/listen/confirm", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var d apiv1.ListenDecision
		if err := readBody(w, r, apiv1.SchemaListenDecision, &d); err != nil {
			return nil, err
		}
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		return s.Confirm(r.Context(), actor(r), d.TrialID, local, r.Header.Get("Origin"))
	}))
	mux.Handle("POST /api/v1/settings/listen/revert", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var d apiv1.ListenDecision
		if err := readBody(w, r, apiv1.SchemaListenDecision, &d); err != nil {
			return nil, err
		}
		return s.Revert(r.Context(), actor(r), d.TrialID, "reverted by "+actor(r).ID)
	}))
	mux.Handle("POST /api/v1/settings/listen/close-previous", handle(auth.PermClusterEdit, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var d apiv1.ListenDecision
		if err := readBody(w, r, apiv1.SchemaListenDecision, &d); err != nil {
			return nil, err
		}
		return s.ClosePrevious(r.Context(), actor(r), d.TrialID)
	}))
}

// Reset stores the configuration file's values again (`eridian settings
// reset`, controller stopped). It reports the values replaced.
func Reset(ctx context.Context, st *store.Store, file apiv1.ListenValues, by string) (before apiv1.ListenValues, err error) {
	actor := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "cli_reset"}
	err = st.Update(ctx, func(tx *store.Tx) error {
		cur, rev, ok, err := read(&tx.ReadTx)
		if err != nil {
			return err
		}
		before = cur.Current
		if !ok {
			before = file
		}
		cur.Current = file
		// The configuration file's node listener is all that opens now.
		cur.Retiring, cur.RetireTo = nil, ""
		cur.History = prepend(cur.History, apiv1.ListenHistoryEntry{Values: file, Outcome: "reset",
			Reason: "eridian settings reset", At: tx.Now().UTC().Truncate(1e9), By: by})
		data, _ := json.Marshal(cur)
		ch := store.Change{Actor: actor, Summary: "listen settings reset to the configuration file"}
		if ok {
			_, err = tx.Update(apiv1.ResourceSettings, apiv1.ListenSettingsID, rev, data, ch)
		} else {
			_, err = tx.Create(apiv1.ResourceSettings, apiv1.ListenSettingsID, data, ch)
		}
		return err
	})
	return before, err
}
