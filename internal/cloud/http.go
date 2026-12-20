package cloud

import (
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

func ifMatch(r *http.Request, required bool) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		if required {
			return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match with the current revision is required").WithField("If-Match")
		}
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func actorOf(r *http.Request) apiv1.Actor {
	p, _ := auth.PrincipalFrom(r.Context())
	return p.Actor()
}

func writeRev(w http.ResponseWriter, status int, rev uint64, doc any) {
	w.Header().Set("ETag", apiv1.ETag(rev))
	httpapi.WriteJSON(w, status, doc)
}

// Routes registers the operator API (session + CSRF, behind
// auth.Service.Protect; cluster.read / cluster.edit):
//
//	GET    /api/v1/cloud-providers                         Page[eridian.cloud_provider/v1] + readiness (eridian.cloud_readiness/v1, v28)
//	GET    /api/v1/cloud-accounts                          Page[eridian.cloud_account/v1]
//	POST   /api/v1/cloud-accounts                          eridian.cloud_account_request/v1 -> 201 (access checked first;
//	                                                       credential_ref: config name or stored credential scred_ ID)
//
// Credentials entered in the console are managed by the generic
// /api/v1/credentials API (internal/secrets, kinds cloud.aws|azure|gcp).
//
//	GET    /api/v1/cloud-accounts/{id}                     + ETag
//	DELETE /api/v1/cloud-accounts/{id}                     If-Match; refused while servers or provisions depend on it
//	POST   /api/v1/cloud-accounts/{id}/check               If-Match optional
//	POST   /api/v1/cloud-accounts/{id}/disconnect          If-Match
//	POST   /api/v1/cloud-accounts/{id}/reconnect           If-Match (access checked first)
//	GET    /api/v1/cloud-accounts/{id}/catalog             eridian.cloud_catalog/v1 (every region at once; kept for old clients)
//	GET    /api/v1/cloud-accounts/{id}/catalog/regions     eridian.cloud_region_list/v1 (v29, catalog v2)
//	GET    /api/v1/cloud-accounts/{id}/catalog/regions/{region}        eridian.cloud_region_catalog/v1 (filters, cursor)
//	GET    /api/v1/cloud-accounts/{id}/catalog/regions/{region}/image  ?ref= -> eridian.cloud_image/v1
//	PUT    /api/v1/cloud-accounts/{id}/settings            eridian.cloud_account_settings/v1, If-Match -> account
//	GET    /api/v1/cloud-settings                          eridian.cloud_settings/v1 + ETag
//	PUT    /api/v1/cloud-settings                          eridian.cloud_settings/v1, If-Match (optional while never saved)
//	GET    /api/v1/cloud-accounts/{id}/dependents          Page[eridian.cloud_server/v1]
//	POST   /api/v1/cloud-provisions/estimate               eridian.cloud_provision_request/v1 -> eridian.cloud_estimate/v1
//	POST   /api/v1/cloud-provisions                        eridian.cloud_provision_request/v1 -> 201 (200 on idempotent replay)
//	GET    /api/v1/cloud-provisions                        Page[eridian.cloud_provision/v1] (account_id, after, limit)
//	GET    /api/v1/cloud-provisions/{id}                   + ETag
//	POST   /api/v1/cloud-provisions/{id}/cancel            If-Match
//	POST   /api/v1/cloud-provisions/{id}/retry             If-Match
//	POST   /api/v1/cloud-provisions/{id}/servers/{index}/remove  If-Match
//
// Approving an enrolled server stays POST /api/v1/nodes/{id}/approve with
// the fingerprint shown on the server.
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	read := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, a.Require(auth.PermClusterRead, h)) }
	edit := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, a.Require(auth.PermClusterEdit, h)) }

	read("GET /api/v1/cloud-providers", func(w http.ResponseWriter, r *http.Request) {
		ready := s.Readiness()
		httpapi.WriteJSON(w, http.StatusOK, apiv1.CloudProviderPage{Items: s.Providers(), Readiness: &ready})
	})
	read("GET /api/v1/cloud-accounts", func(w http.ResponseWriter, r *http.Request) {
		list, err := s.ListAccounts(r.Context())
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.CloudAccount]{Items: list})
	})
	edit("POST /api/v1/cloud-accounts", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.CloudAccountRequest
		if err := readJSON(w, r, apiv1.SchemaCloudAccountRequest, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		acc, err := s.CreateAccount(r.Context(), actorOf(r), req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeRev(w, http.StatusCreated, acc.Revision, acc)
	})
	read("GET /api/v1/cloud-accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		acc, err := s.GetAccount(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeRev(w, http.StatusOK, acc.Revision, acc)
	})
	edit("DELETE /api/v1/cloud-accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r, true)
		if err == nil {
			err = s.DeleteAccount(r.Context(), actorOf(r), r.PathValue("id"), rev)
		}
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	for _, op := range []struct {
		path     string
		required bool
		fn       func(*http.Request, apiv1.Actor, string, uint64) (apiv1.CloudAccount, error)
	}{
		{"check", false, func(r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.CloudAccount, error) {
			return s.CheckAccount(r.Context(), a, id, rev)
		}},
		{"disconnect", true, func(r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.CloudAccount, error) {
			return s.Disconnect(r.Context(), a, id, rev)
		}},
		{"reconnect", true, func(r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.CloudAccount, error) {
			return s.Reconnect(r.Context(), a, id, rev)
		}},
	} {
		edit("POST /api/v1/cloud-accounts/{id}/"+op.path, func(w http.ResponseWriter, r *http.Request) {
			rev, err := ifMatch(r, op.required)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			acc, err := op.fn(r, actorOf(r), r.PathValue("id"), rev)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeRev(w, http.StatusOK, acc.Revision, acc)
		})
	}
	read("GET /api/v1/cloud-accounts/{id}/catalog", func(w http.ResponseWriter, r *http.Request) {
		c, err := s.Catalog(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, c)
	})
	read("GET /api/v1/cloud-accounts/{id}/catalog/regions", func(w http.ResponseWriter, r *http.Request) {
		l, err := s.RegionList(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, l)
	})
	read("GET /api/v1/cloud-accounts/{id}/catalog/regions/{region}", func(w http.ResponseWriter, r *http.Request) {
		q, err := apiv1.ParseCloudCatalogQuery(r.URL.Query())
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		c, err := s.RegionCatalog(r.Context(), r.PathValue("id"), r.PathValue("region"), q)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, c)
	})
	read("GET /api/v1/cloud-accounts/{id}/catalog/regions/{region}/image", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.ResolveImage(r.Context(), r.PathValue("id"), r.PathValue("region"), r.URL.Query().Get("ref"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, res)
	})
	edit("PUT /api/v1/cloud-accounts/{id}/settings", func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r, true)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		var set apiv1.CloudAccountSettings
		if err := readJSON(w, r, apiv1.SchemaCloudAccountSettings, &set); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		acc, err := s.PutAccountSettings(r.Context(), actorOf(r), r.PathValue("id"), rev, set)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeRev(w, http.StatusOK, acc.Revision, acc)
	})
	read("GET /api/v1/cloud-settings", func(w http.ResponseWriter, r *http.Request) {
		set, err := s.CloudSettings(r.Context())
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeRev(w, http.StatusOK, set.Revision, set)
	})
	edit("PUT /api/v1/cloud-settings", func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r, false)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		var set apiv1.CloudSettings
		if err := readJSON(w, r, apiv1.SchemaCloudSettings, &set); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		out, err := s.PutCloudSettings(r.Context(), actorOf(r), rev, set)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeRev(w, http.StatusOK, out.Revision, out)
	})
	read("GET /api/v1/cloud-accounts/{id}/dependents", func(w http.ResponseWriter, r *http.Request) {
		list, err := s.Dependents(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.CloudServer]{Items: list})
	})
	// Estimating calls the provider with the account's credentials, so it
	// needs the same grant as provisioning.
	edit("POST /api/v1/cloud-provisions/estimate", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.CloudProvisionRequest
		if err := readJSON(w, r, apiv1.SchemaCloudProvisionRequest, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		e, err := s.Estimate(r.Context(), req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, e)
	})
	edit("POST /api/v1/cloud-provisions", func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.CloudProvisionRequest
		if err := readJSON(w, r, apiv1.SchemaCloudProvisionRequest, &req); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		p, created, err := s.CreateProvision(r.Context(), actorOf(r), req)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		status := http.StatusCreated
		if !created {
			status = http.StatusOK
		}
		writeRev(w, status, p.Revision, p)
	})
	read("GET /api/v1/cloud-provisions", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit := 0
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 1000 {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be 1-1000").WithField("limit"))
				return
			}
			limit = n
		}
		if v := q.Get("account_id"); v != "" {
			if err := apiv1.ValidateID(v, apiv1.PrefixCloudAccount); err != nil {
				httpapi.WriteError(w, err.(*apiv1.Error).WithField("account_id"))
				return
			}
		}
		items, err := s.ListProvisions(r.Context(), q.Get("account_id"), q.Get("after"), limit)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		want := limit
		if want == 0 {
			want = 100
		}
		page := apiv1.Page[apiv1.CloudProvision]{Items: items}
		if n := len(items); n == want {
			page.NextCursor = items[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, page)
	})
	read("GET /api/v1/cloud-provisions/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.GetProvision(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		writeRev(w, http.StatusOK, p.Revision, p)
	})
	for _, op := range []struct {
		path string
		fn   func(*http.Request, apiv1.Actor, string, uint64) (apiv1.CloudProvision, error)
	}{
		{"cancel", func(r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.CloudProvision, error) {
			return s.Cancel(r.Context(), a, id, rev)
		}},
		{"retry", func(r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.CloudProvision, error) {
			return s.Retry(r.Context(), a, id, rev)
		}},
		{"servers/{index}/remove", func(r *http.Request, a apiv1.Actor, id string, rev uint64) (apiv1.CloudProvision, error) {
			n, err := strconv.Atoi(r.PathValue("index"))
			if err != nil {
				return apiv1.CloudProvision{}, apiv1.NewError(apiv1.CodeInvalidArgument, "server index must be a number").WithField("index")
			}
			return s.RemoveServer(r.Context(), a, id, n, rev)
		}},
	} {
		edit("POST /api/v1/cloud-provisions/{id}/"+op.path, func(w http.ResponseWriter, r *http.Request) {
			rev, err := ifMatch(r, true)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			p, err := op.fn(r, actorOf(r), r.PathValue("id"), rev)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeRev(w, http.StatusOK, p.Revision, p)
		})
	}
}
