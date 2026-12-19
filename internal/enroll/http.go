package enroll

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/httpapi"
)

const maxBody = 64 << 10

// readJSON decodes a bounded JSON request body as the v1 document want.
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

func writeError(w http.ResponseWriter, err error) {
	var e *apiv1.Error
	if errors.As(err, &e) && e.Code == apiv1.CodeResourceExhausted && e.Details["retry_after_seconds"] != "" {
		w.Header().Set("Retry-After", e.Details["retry_after_seconds"])
	}
	httpapi.WriteError(w, err)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func pageParams(r *http.Request) (string, int, error) {
	q := r.URL.Query()
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return "", 0, apiv1.NewError(apiv1.CodeInvalidArgument, "limit must be a positive integer").WithField("limit")
		}
		limit = n
	}
	return q.Get("after"), limit, nil
}

// ifMatch returns the revision in If-Match, or 0 when absent (which the
// write then refuses with failed_precondition).
func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
}

func writeNodeDoc(w http.ResponseWriter, status int, n apiv1.NodeIdentity) {
	w.Header().Set("ETag", apiv1.ETag(n.Revision))
	httpapi.WriteJSON(w, status, n)
}

func page[T any](items []T) apiv1.Page[T] {
	p := apiv1.Page[T]{Items: items}
	if p.Items == nil {
		p.Items = []T{}
	}
	return p
}

// Routes registers the operator API on the controller's /api/ mux (behind
// auth.Service.Protect):
//
//	POST   /api/v1/invitations              meridian.invitation_request/v1 -> 201 meridian.invitation/v1 (token shown once)
//	GET    /api/v1/invitations              Page[meridian.invitation/v1] (after, limit)
//	DELETE /api/v1/invitations/{id}         revoke an unused invitation -> meridian.invitation/v1
//	GET    /api/v1/nodes                    Page[meridian.node/v1] (after, limit, membership)
//	GET    /api/v1/nodes/{id}               meridian.node/v1 + ETag
//	POST   /api/v1/nodes/{id}/approve       If-Match + meridian.node_approval/v1 -> meridian.node/v1
//	POST   /api/v1/nodes/{id}/revoke        If-Match -> meridian.node/v1
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	mux.Handle("POST /api/v1/invitations", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req apiv1.InvitationRequest
		if err := readJSON(w, r, apiv1.SchemaInvitationRequest, &req); err != nil {
			writeError(w, err)
			return
		}
		inv, err := s.CreateInvitation(r.Context(), actor(r), req)
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusCreated, inv)
	})))
	mux.Handle("GET /api/v1/invitations", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after, limit, err := pageParams(r)
		if err != nil {
			writeError(w, err)
			return
		}
		invs, err := s.ListInvitations(r.Context(), after, limit)
		if err != nil {
			writeError(w, err)
			return
		}
		p := page(invs)
		if n := len(invs); n > 0 && n == pageLimit(limit) {
			p.NextCursor = invs[n-1].ID
		}
		httpapi.WriteJSON(w, http.StatusOK, p)
	})))
	mux.Handle("DELETE /api/v1/invitations/{id}", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inv, err := s.RevokeInvitation(r.Context(), actor(r), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, inv)
	})))
	mux.Handle("GET /api/v1/nodes", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after, limit, err := pageParams(r)
		if err != nil {
			writeError(w, err)
			return
		}
		m := apiv1.MembershipState(r.URL.Query().Get("membership"))
		switch m {
		case "", apiv1.MembershipPending, apiv1.MembershipApproved, apiv1.MembershipRevoked, apiv1.MembershipDecommissioned:
		default:
			writeError(w, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown membership %q", m).WithField("membership"))
			return
		}
		// The page is cut by ID before filtering, so next_cursor comes
		// from the raw scan: callers page until next_cursor is empty.
		nodes, cursor, err := s.listNodesPage(r.Context(), after, limit, m)
		if err != nil {
			writeError(w, err)
			return
		}
		p := page(nodes)
		p.NextCursor = cursor
		httpapi.WriteJSON(w, http.StatusOK, p)
	})))
	mux.Handle("GET /api/v1/nodes/{id}", a.Require(auth.PermClusterRead, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := s.GetNode(r.Context(), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeNodeDoc(w, http.StatusOK, n)
	})))
	mux.Handle("POST /api/v1/nodes/{id}/approve", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var req apiv1.NodeApproval
		if err := readJSON(w, r, apiv1.SchemaNodeApproval, &req); err != nil {
			writeError(w, err)
			return
		}
		n, err := s.Approve(r.Context(), actor(r), r.PathValue("id"), rev, req.Fingerprint)
		if err != nil {
			writeError(w, err)
			return
		}
		writeNodeDoc(w, http.StatusOK, n)
	})))
	mux.Handle("POST /api/v1/nodes/{id}/revoke", a.Require(auth.PermClusterEdit, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rev, err := ifMatch(r)
		if err != nil {
			writeError(w, err)
			return
		}
		n, err := s.Revoke(r.Context(), actor(r), r.PathValue("id"), rev)
		if err != nil {
			writeError(w, err)
			return
		}
		writeNodeDoc(w, http.StatusOK, n)
	})))
}

func (s *Service) listNodesPage(ctx context.Context, after string, limit int, m apiv1.MembershipState) ([]apiv1.NodeIdentity, string, error) {
	all, err := s.ListNodes(ctx, after, limit, "")
	if err != nil {
		return nil, "", err
	}
	cursor := ""
	if n := len(all); n > 0 && n == pageLimit(limit) {
		cursor = all[n-1].ID
	}
	if m == "" {
		return all, cursor, nil
	}
	out := all[:0]
	for _, n := range all {
		if n.Membership == m {
			out = append(out, n)
		}
	}
	return out, cursor, nil
}

// ---- node listener ----

type nodeKey struct{}

// NodeFrom returns the node stored by RequireNode.
func NodeFrom(ctx context.Context) (apiv1.NodeIdentity, bool) {
	n, ok := ctx.Value(nodeKey{}).(apiv1.NodeIdentity)
	return n, ok
}

func peerLeaf(r *http.Request) (*x509.Certificate, error) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return nil, apiv1.NewError(apiv1.CodeUnauthenticated, "a TLS client certificate is required")
	}
	return r.TLS.PeerCertificates[0], nil
}

// RequireNode runs h only for approved nodes presenting a valid,
// unrevoked certificate; the node is available through NodeFrom.
func (s *Service) RequireNode(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaf, err := peerLeaf(r)
		if err != nil {
			writeError(w, err)
			return
		}
		n, err := s.AuthenticateNode(r.Context(), leaf)
		if err != nil {
			writeError(w, err)
			return
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nodeKey{}, n)))
	})
}

// NodeRoutes registers the node-facing endpoints on the controller's
// mutual-TLS node listener (see ServerTLSConfig):
//
//	POST /node/v1/enroll       meridian.enroll_request/v1 -> 201 (200 on retry) meridian.enrollment/v1
//	GET  /node/v1/enrollment   meridian.enrollment/v1; issues the certificate once approved
//	POST /node/v1/certificate  meridian.cert_request/v1 -> meridian.enrollment/v1 (rotation)
func (s *Service) NodeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /node/v1/enroll", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		leaf, err := peerLeaf(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var req apiv1.EnrollRequest
		if err := readJSON(w, r, apiv1.SchemaEnrollRequest, &req); err != nil {
			writeError(w, err)
			return
		}
		e, created, err := s.Enroll(r.Context(), leaf.PublicKey, req, clientIP(r))
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		httpapi.WriteJSON(w, status, e)
	})
	mux.HandleFunc("GET /node/v1/enrollment", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		leaf, err := peerLeaf(r)
		if err != nil {
			writeError(w, err)
			return
		}
		e, err := s.Status(r.Context(), leaf)
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, e)
	})
	mux.HandleFunc("POST /node/v1/certificate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		leaf, err := peerLeaf(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var req apiv1.CertRequest
		if err := readJSON(w, r, apiv1.SchemaCertRequest, &req); err != nil {
			writeError(w, err)
			return
		}
		e, err := s.Rotate(r.Context(), leaf, req)
		if err != nil {
			writeError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, e)
	})
}
