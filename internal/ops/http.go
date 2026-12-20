package ops

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
	"eridian/internal/store"
)

const maxBody = 32 << 10

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

// readRule decodes a rule request and applies defaults before validating.
func readRule(w http.ResponseWriter, r *http.Request) (apiv1.AutomationRuleRequest, error) {
	var req apiv1.AutomationRuleRequest
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return req, apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return req, apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return req, apiv1.Errorf(apiv1.CodeInvalidArgument, "malformed JSON: %v", err)
	}
	if err := apiv1.CheckSchema(req.Schema, apiv1.SchemaAutomationRuleRequest); err != nil {
		return req, err
	}
	req.Normalize()
	return req, req.Validate()
}

func ifMatch(r *http.Request, required bool) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		if required {
			return 0, apiv1.NewError(apiv1.CodeFailedPrecondition, "If-Match header required").WithField("If-Match")
		}
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func limitParam(r *http.Request) (int, error) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
	}
	return n, nil
}

func noStore(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpapi.WriteJSON(w, status, v)
}

// Routes registers the operations API on the controller's /api/ mux
// (behind auth.Service.Protect; session + CSRF). Reads need cluster.read,
// changes cluster.edit; the inbox, read marks and alert preferences are
// the caller's own.
//
//	GET    /api/v1/jobs?state=&type=&before=&limit=     eridian.job_page/v1 (type exact or "prefix.")
//	GET    /api/v1/jobs/{id}                            eridian.job/v1 with timeline
//	POST   /api/v1/jobs/{id}/retry|cancel               ops jobs only
//	GET    /api/v1/automation/rules                     Page[eridian.automation_rule/v1]
//	POST   /api/v1/automation/rules                     eridian.automation_rule_request/v1 -> 201 rule
//	GET    /api/v1/automation/rules/{id}                rule + ETag
//	PUT    /api/v1/automation/rules/{id}                If-Match + request -> rule
//	DELETE /api/v1/automation/rules/{id}                If-Match -> 204
//	POST   /api/v1/automation/dry-run                   request -> eridian.automation_dry_run/v1 (writes nothing)
//	POST   /api/v1/automation/rules/{id}/dry-run        stored rule with live state -> dry run
//	GET    /api/v1/automation/approvals?state=&before=&limit=
//	POST   /api/v1/automation/approvals/{id}/approve|reject  eridian.approval_decision/v1
//	GET    /api/v1/ops/settings                         eridian.ops_settings/v1 + ETag
//	PUT    /api/v1/ops/settings                         If-Match (omit only before the first write)
//	GET    /api/v1/ops/settings/history                 eridian.ops_settings_history/v1 (earlier versions)
//	POST   /api/v1/ops/settings/rollback                If-Match + eridian.version_rollback/v1 -> settings
//	POST   /api/v1/ops/test-email                       queue a test email to the caller -> job
//	GET    /api/v1/alerts?state=&node=&rule=&source=&before=&limit=   eridian.alert_page/v1
//	GET    /api/v1/alerts/{id}
//	POST   /api/v1/alerts/{id}/acknowledge
//	GET    /api/v1/notifications?unread=true&before=&limit=  eridian.notification_inbox/v1
//	POST   /api/v1/notifications/read                   eridian.notification_read/v1 -> 204
//	GET    /api/v1/me/alert-preferences                 eridian.alert_preferences/v1
//	PUT    /api/v1/me/alert-preferences                 eridian.alert_preferences/v1
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	handle := func(perm auth.Permission, f func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error) http.Handler {
		return a.Require(perm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := auth.PrincipalFrom(r.Context())
			if !ok {
				httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "sign in required"))
				return
			}
			if err := f(w, r, p); err != nil {
				httpapi.WriteError(w, err)
			}
		}))
	}
	read, edit := auth.PermClusterRead, auth.PermClusterEdit

	mux.Handle("GET /api/v1/jobs", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		q := r.URL.Query()
		limit, err := limitParam(r)
		if err != nil {
			return err
		}
		page, err := s.Jobs(r.Context(), store.JobQuery{State: store.JobState(q.Get("state")), Type: q.Get("type"), Before: q.Get("before"), Limit: limit})
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, page)
		return nil
	}))
	mux.Handle("GET /api/v1/jobs/{id}", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		j, err := s.Job(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, j)
		return nil
	}))
	mux.Handle("POST /api/v1/jobs/{id}/retry", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		j, err := s.RetryJob(r.Context(), p.Actor(), r.PathValue("id"))
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, j)
		return nil
	}))
	mux.Handle("POST /api/v1/jobs/{id}/cancel", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		j, err := s.CancelJob(r.Context(), p.Actor(), r.PathValue("id"))
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, j)
		return nil
	}))

	writeRule := func(w http.ResponseWriter, status int, rule apiv1.AutomationRule) {
		w.Header().Set("ETag", apiv1.ETag(rule.Revision))
		noStore(w, status, rule)
	}
	mux.Handle("GET /api/v1/automation/rules", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		rules, err := s.Rules(r.Context())
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, apiv1.Page[apiv1.AutomationRule]{Items: rules})
		return nil
	}))
	mux.Handle("POST /api/v1/automation/rules", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		req, err := readRule(w, r)
		if err != nil {
			return err
		}
		rule, err := s.CreateRule(r.Context(), p.Actor(), req)
		if err != nil {
			return err
		}
		writeRule(w, http.StatusCreated, rule)
		return nil
	}))
	mux.Handle("GET /api/v1/automation/rules/{id}", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		rule, err := s.Rule(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		writeRule(w, http.StatusOK, rule)
		return nil
	}))
	mux.Handle("PUT /api/v1/automation/rules/{id}", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		rev, err := ifMatch(r, true)
		if err != nil {
			return err
		}
		req, err := readRule(w, r)
		if err != nil {
			return err
		}
		rule, err := s.UpdateRule(r.Context(), p.Actor(), r.PathValue("id"), rev, req)
		if err != nil {
			return err
		}
		writeRule(w, http.StatusOK, rule)
		return nil
	}))
	mux.Handle("DELETE /api/v1/automation/rules/{id}", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		rev, err := ifMatch(r, true)
		if err != nil {
			return err
		}
		if err := s.DeleteRule(r.Context(), p.Actor(), r.PathValue("id"), rev); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("POST /api/v1/automation/dry-run", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		req, err := readRule(w, r)
		if err != nil {
			return err
		}
		out, err := s.DryRun(r.Context(), "", req.AutomationRuleSpec)
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, out)
		return nil
	}))
	mux.Handle("POST /api/v1/automation/rules/{id}/dry-run", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		out, err := s.DryRun(r.Context(), r.PathValue("id"), apiv1.AutomationRuleSpec{})
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, out)
		return nil
	}))

	mux.Handle("GET /api/v1/automation/approvals", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		limit, err := limitParam(r)
		if err != nil {
			return err
		}
		page, err := s.Approvals(r.Context(), r.URL.Query().Get("state"), r.URL.Query().Get("before"), limit)
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, page)
		return nil
	}))
	decide := func(approve bool) http.Handler {
		return handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
			var d apiv1.ApprovalDecision
			if err := readJSON(w, r, apiv1.SchemaApprovalDecision, &d); err != nil {
				return err
			}
			out, err := s.Decide(r.Context(), p.Actor(), r.PathValue("id"), approve, d)
			if err != nil {
				return err
			}
			noStore(w, http.StatusOK, out)
			return nil
		})
	}
	mux.Handle("POST /api/v1/automation/approvals/{id}/approve", decide(true))
	mux.Handle("POST /api/v1/automation/approvals/{id}/reject", decide(false))

	writeSettings := func(w http.ResponseWriter, v apiv1.OpsSettings) {
		if v.Revision > 0 {
			w.Header().Set("ETag", apiv1.ETag(v.Revision))
		}
		noStore(w, http.StatusOK, v)
	}
	mux.Handle("GET /api/v1/ops/settings", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		v, err := s.Settings(r.Context())
		if err != nil {
			return err
		}
		writeSettings(w, v)
		return nil
	}))
	mux.Handle("PUT /api/v1/ops/settings", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		rev, err := ifMatch(r, false)
		if err != nil {
			return err
		}
		var next apiv1.OpsSettings
		if err := readJSON(w, r, apiv1.SchemaOpsSettings, &next); err != nil {
			return err
		}
		v, err := s.PutSettings(r.Context(), p.Actor(), rev, next)
		if err != nil {
			return err
		}
		writeSettings(w, v)
		return nil
	}))
	mux.Handle("GET /api/v1/ops/settings/history", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		v, err := s.SettingsHistory(r.Context())
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, v)
		return nil
	}))
	mux.Handle("POST /api/v1/ops/settings/rollback", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		rev, err := ifMatch(r, true)
		if err != nil {
			return err
		}
		var rb apiv1.VersionRollback
		if err := readJSON(w, r, apiv1.SchemaVersionRollback, &rb); err != nil {
			return err
		}
		v, err := s.RollbackSettings(r.Context(), p.Actor(), rev, rb)
		if err != nil {
			return err
		}
		writeSettings(w, v)
		return nil
	}))
	mux.Handle("POST /api/v1/ops/test-email", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		j, err := s.TestEmail(r.Context(), p.Actor())
		if err != nil {
			return err
		}
		noStore(w, http.StatusAccepted, j)
		return nil
	}))

	mux.Handle("GET /api/v1/alerts", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		q := r.URL.Query()
		limit, err := limitParam(r)
		if err != nil {
			return err
		}
		page, err := s.Alerts(r.Context(), AlertQuery{State: q.Get("state"), NodeID: q.Get("node"), RuleID: q.Get("rule"),
			Source: q.Get("source"), Before: q.Get("before"), Limit: limit})
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, page)
		return nil
	}))
	mux.Handle("GET /api/v1/alerts/{id}", handle(read, func(w http.ResponseWriter, r *http.Request, _ *auth.Principal) error {
		al, err := s.Alert(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, al)
		return nil
	}))
	mux.Handle("POST /api/v1/alerts/{id}/acknowledge", handle(edit, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		al, err := s.Acknowledge(r.Context(), p.Actor(), r.PathValue("id"))
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, al)
		return nil
	}))

	mux.Handle("GET /api/v1/notifications", handle(read, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		q := r.URL.Query()
		limit, err := limitParam(r)
		if err != nil {
			return err
		}
		var unread bool
		switch q.Get("unread") {
		case "", "false":
		case "true":
			unread = true
		default:
			return apiv1.NewError(apiv1.CodeInvalidArgument, "unread must be true or false").WithField("unread")
		}
		in, err := s.Inbox(r.Context(), p.User.ID, q.Get("before"), limit, unread)
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, in)
		return nil
	}))
	mux.Handle("POST /api/v1/notifications/read", handle(read, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		var req apiv1.NotificationRead
		if err := readJSON(w, r, apiv1.SchemaNotificationRead, &req); err != nil {
			return err
		}
		if err := s.MarkRead(r.Context(), p.User.ID, req); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.Handle("GET /api/v1/me/alert-preferences", handle(read, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		v, err := s.Preferences(r.Context(), p.User.ID)
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, v)
		return nil
	}))
	mux.Handle("PUT /api/v1/me/alert-preferences", handle(read, func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		var v apiv1.AlertPreferences
		if err := readJSON(w, r, apiv1.SchemaAlertPreferences, &v); err != nil {
			return err
		}
		out, err := s.SetPreferences(r.Context(), p.User.ID, v)
		if err != nil {
			return err
		}
		noStore(w, http.StatusOK, out)
		return nil
	}))
}
