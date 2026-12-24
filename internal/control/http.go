package control

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"

	apiv1 "eridian/api/v1"
	"eridian/internal/auth"
	"eridian/internal/httpapi"
)

const maxBody = 64 << 10

// NodeAuth is the node-listener authentication the control routes need
// (enroll.Service): RequireNode admits approved nodes with a valid,
// unrevoked certificate and NodeFrom returns the node it stored.
type NodeAuth interface {
	RequireNode(http.Handler) http.Handler
}

// NodeFrom extracts the authenticated node RequireNode stored.
type NodeFrom func(ctx context.Context) (apiv1.NodeIdentity, bool)

func readJSON(w http.ResponseWriter, r *http.Request, want string, v any) error {
	return readJSONLimit(w, r, maxBody, want, v)
}

func readJSONLimit(w http.ResponseWriter, r *http.Request, limit int64, want string, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "Content-Type must be application/json")
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return apiv1.NewError(apiv1.CodeInvalidArgument, "request body too large or unreadable")
	}
	return apiv1.Decode(body, want, v)
}

func ifMatch(r *http.Request) (uint64, error) {
	v := r.Header.Get("If-Match")
	if v == "" {
		return 0, nil
	}
	return apiv1.ParseETag(v)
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

func writeDoc(w http.ResponseWriter, status int, rev uint64, v any) {
	if rev > 0 {
		w.Header().Set("ETag", apiv1.ETag(rev))
	}
	httpapi.WriteJSON(w, status, v)
}

func page[T any](items []T, limit int, cursor func(T) string) apiv1.Page[T] {
	p := apiv1.Page[T]{Items: items}
	if p.Items == nil {
		p.Items = []T{}
	}
	if n := len(items); n > 0 && n == pageLimit(limit) {
		p.NextCursor = cursor(items[n-1])
	}
	return p
}

// NodeRoutes registers the control stream on the controller's mutual-TLS
// node listener:
//
//	POST /node/v1/control   eridian.heartbeat/v1 -> eridian.control/v1 (long poll)
func (s *Service) NodeRoutes(mux *http.ServeMux, na NodeAuth, from NodeFrom) {
	mux.Handle("POST /node/v1/control", na.RequireNode(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		n, ok := from(r.Context())
		if !ok {
			httpapi.WriteError(w, apiv1.NewError(apiv1.CodeUnauthenticated, "node identity required"))
			return
		}
		var hb apiv1.Heartbeat
		// Heartbeats carry share, usage and telemetry reports (bounded by
		// their own limits), so they get a larger body than API writes.
		if err := readJSONLimit(w, r, apiv1.MaxHeartbeatBytes, apiv1.SchemaHeartbeat, &hb); err != nil {
			httpapi.WriteError(w, err)
			return
		}
		// Card PD1: explicit addresses win; bare ":port" ones are
		// resolved against the source address and flagged as guessed.
		s.applyReach(r.Context(), n.ID, &hb, r.RemoteAddr)
		if s.opts.Observed != nil {
			s.opts.Observed(stripLocalAddr(r.Context()), n, hb, r.RemoteAddr)
		}
		resp, err := s.Exchange(r.Context(), n, hb)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return // the agent went away
			}
			httpapi.WriteError(w, err)
			return
		}
		httpapi.WriteJSON(w, http.StatusOK, resp)
	})))
	// Stored origin credentials for edges (card ST3).
	s.nodeOriginRoutes(mux, na, from)
	// Signing keys of signed URLs for edges (contract v47).
	s.nodeURLKeyRoutes(mux, na, from)
	// IP geolocation database for lookups of global zones (contract v44).
	s.nodeGeoIPRoutes(mux, na, from)
	// Share file uploads and deletes (contract v45).
	s.nodeShareFileRoutes(mux, na, from)
	// Reading edges' access logs (contract v47).
	s.nodeEdgeLogRoutes(mux, na, from)
	// Hosted DNS zone content for nameservers (contract v48, dns.go).
	s.nodeDNSRoutes(mux, na, from)
}

// ResolvePeerAddress fills in the host of a bare ":port" peer address
// with the address the node connected from.
func ResolvePeerAddress(addr, remote string) string {
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "" {
		return addr
	}
	rh, _, err := net.SplitHostPort(remote)
	if err != nil || rh == "" {
		return addr
	}
	return net.JoinHostPort(rh, port)
}

// Routes registers the operator API on the controller's /api/ mux (behind
// auth.Service.Protect):
//
//	GET    /api/v1/sites                     Page[eridian.site/v1] (after, limit)
//	POST   /api/v1/sites                     eridian.site_request/v1 -> 201 eridian.site/v1
//	GET    /api/v1/sites/{id}                eridian.site/v1 + ETag
//	PUT    /api/v1/sites/{id}                If-Match + eridian.site_request/v1 -> eridian.site/v1
//	PUT    /api/v1/nodes/{id}/name           If-Match + eridian.node_rename/v1 -> eridian.node/v1 (the edge
//	                                         host label derives from the name: renaming changes <name>.<edge domain>)
//	DELETE /api/v1/sites/{id}                If-Match; refused while nodes are in the site -> 204
//	(same for /api/v1/groups with eridian.group/v1 and eridian.group_request/v1)
//	POST   /api/v1/nodes/{id}/assignment     If-Match + eridian.node_assignment/v1 -> eridian.node/v1
//	POST   /api/v1/nodes/{id}/maintenance    If-Match + eridian.node_maintenance/v1 -> eridian.node/v1
//	POST   /api/v1/nodes/{id}/delivery       If-Match + eridian.node_delivery/v1 -> eridian.node/v1
//	GET    /api/v1/nodes/{id}/health         eridian.node_health/v1
//	GET    /api/v1/node-health               Page[eridian.node_health/v1] (after, limit, connectivity)
func (s *Service) Routes(mux *http.ServeMux, a *auth.Service) {
	actor := func(r *http.Request) apiv1.Actor {
		p, _ := auth.PrincipalFrom(r.Context())
		return p.Actor()
	}
	read := func(h http.HandlerFunc) http.Handler { return a.Require(auth.PermClusterRead, h) }
	edit := func(h http.HandlerFunc) http.Handler { return a.Require(auth.PermClusterEdit, h) }

	// Sites and groups share one shape; requests travel as a SiteRequest
	// (groups ignore the location fields).
	type labelAPI struct {
		path, reqSchema string
		create          func(context.Context, apiv1.Actor, apiv1.SiteRequest) (any, uint64, error)
		get             func(context.Context, string) (any, uint64, error)
		list            func(context.Context, string, int) (any, error)
		update          func(context.Context, apiv1.Actor, string, uint64, apiv1.SiteRequest) (any, uint64, error)
		del             func(context.Context, apiv1.Actor, string, uint64) error
	}
	labels := []labelAPI{
		{
			path: "/api/v1/sites", reqSchema: apiv1.SchemaSiteRequest,
			create: func(ctx context.Context, ac apiv1.Actor, req apiv1.SiteRequest) (any, uint64, error) {
				v, err := s.CreateSite(ctx, ac, req)
				return v, v.Revision, err
			},
			get: func(ctx context.Context, id string) (any, uint64, error) {
				v, err := s.GetSite(ctx, id)
				return v, v.Revision, err
			},
			list: func(ctx context.Context, after string, limit int) (any, error) {
				v, err := s.ListSites(ctx, after, limit)
				return page(v, limit, func(x apiv1.Site) string { return x.ID }), err
			},
			update: func(ctx context.Context, ac apiv1.Actor, id string, rev uint64, req apiv1.SiteRequest) (any, uint64, error) {
				v, err := s.UpdateSite(ctx, ac, id, rev, req)
				return v, v.Revision, err
			},
			del: s.DeleteSite,
		},
		{
			path: "/api/v1/groups", reqSchema: apiv1.SchemaGroupRequest,
			create: func(ctx context.Context, ac apiv1.Actor, req apiv1.SiteRequest) (any, uint64, error) {
				v, err := s.CreateGroup(ctx, ac, apiv1.GroupRequest{Name: req.Name, Description: req.Description})
				return v, v.Revision, err
			},
			get: func(ctx context.Context, id string) (any, uint64, error) {
				v, err := s.GetGroup(ctx, id)
				return v, v.Revision, err
			},
			list: func(ctx context.Context, after string, limit int) (any, error) {
				v, err := s.ListGroups(ctx, after, limit)
				return page(v, limit, func(x apiv1.Group) string { return x.ID }), err
			},
			update: func(ctx context.Context, ac apiv1.Actor, id string, rev uint64, req apiv1.SiteRequest) (any, uint64, error) {
				v, err := s.UpdateGroup(ctx, ac, id, rev, apiv1.GroupRequest{Name: req.Name, Description: req.Description})
				return v, v.Revision, err
			},
			del: s.DeleteGroup,
		},
	}
	for _, l := range labels {
		readReq := func(w http.ResponseWriter, r *http.Request) (apiv1.SiteRequest, error) {
			if l.reqSchema == apiv1.SchemaSiteRequest {
				var req apiv1.SiteRequest
				err := readJSON(w, r, l.reqSchema, &req)
				return req, err
			}
			var req apiv1.GroupRequest
			err := readJSON(w, r, l.reqSchema, &req)
			return apiv1.SiteRequest{Name: req.Name, Description: req.Description}, err
		}
		mux.Handle("GET "+l.path, read(func(w http.ResponseWriter, r *http.Request) {
			after, limit, err := pageParams(r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			p, err := l.list(r.Context(), after, limit)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			httpapi.WriteJSON(w, http.StatusOK, p)
		}))
		mux.Handle("POST "+l.path, edit(func(w http.ResponseWriter, r *http.Request) {
			req, err := readReq(w, r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			v, rev, err := l.create(r.Context(), actor(r), req)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeDoc(w, http.StatusCreated, rev, v)
		}))
		mux.Handle("GET "+l.path+"/{id}", read(func(w http.ResponseWriter, r *http.Request) {
			v, rev, err := l.get(r.Context(), r.PathValue("id"))
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeDoc(w, http.StatusOK, rev, v)
		}))
		mux.Handle("PUT "+l.path+"/{id}", edit(func(w http.ResponseWriter, r *http.Request) {
			rev, err := ifMatch(r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			req, err := readReq(w, r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			v, nrev, err := l.update(r.Context(), actor(r), r.PathValue("id"), rev, req)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeDoc(w, http.StatusOK, nrev, v)
		}))
		mux.Handle("DELETE "+l.path+"/{id}", edit(func(w http.ResponseWriter, r *http.Request) {
			rev, err := ifMatch(r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			if err := l.del(r.Context(), actor(r), r.PathValue("id"), rev); err != nil {
				httpapi.WriteError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
	}

	nodeOp := func(schema string, decode func(w http.ResponseWriter, r *http.Request) (func(context.Context, apiv1.Actor, string, uint64) (apiv1.NodeIdentity, error), error)) http.Handler {
		return edit(func(w http.ResponseWriter, r *http.Request) {
			rev, err := ifMatch(r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			op, err := decode(w, r)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			n, err := op(r.Context(), actor(r), r.PathValue("id"), rev)
			if err != nil {
				httpapi.WriteError(w, err)
				return
			}
			writeDoc(w, http.StatusOK, n.Revision, n)
		})
	}
	type nodeFn = func(context.Context, apiv1.Actor, string, uint64) (apiv1.NodeIdentity, error)
	mux.Handle("POST /api/v1/nodes/{id}/assignment", nodeOp(apiv1.SchemaNodeAssignment, func(w http.ResponseWriter, r *http.Request) (nodeFn, error) {
		var req apiv1.NodeAssignment
		if err := readJSON(w, r, apiv1.SchemaNodeAssignment, &req); err != nil {
			return nil, err
		}
		return func(ctx context.Context, ac apiv1.Actor, id string, rev uint64) (apiv1.NodeIdentity, error) {
			return s.SetAssignment(ctx, ac, id, rev, req)
		}, nil
	}))
	mux.Handle("POST /api/v1/nodes/{id}/maintenance", nodeOp(apiv1.SchemaNodeMaintenance, func(w http.ResponseWriter, r *http.Request) (nodeFn, error) {
		var req apiv1.NodeMaintenance
		if err := readJSON(w, r, apiv1.SchemaNodeMaintenance, &req); err != nil {
			return nil, err
		}
		return func(ctx context.Context, ac apiv1.Actor, id string, rev uint64) (apiv1.NodeIdentity, error) {
			return s.SetMaintenance(ctx, ac, id, rev, req)
		}, nil
	}))
	mux.Handle("POST /api/v1/nodes/{id}/delivery", nodeOp(apiv1.SchemaNodeDelivery, func(w http.ResponseWriter, r *http.Request) (nodeFn, error) {
		var req apiv1.NodeDelivery
		if err := readJSON(w, r, apiv1.SchemaNodeDelivery, &req); err != nil {
			return nil, err
		}
		return func(ctx context.Context, ac apiv1.Actor, id string, rev uint64) (apiv1.NodeIdentity, error) {
			return s.SetDelivery(ctx, ac, id, rev, req)
		}, nil
	}))
	mux.Handle("PUT /api/v1/nodes/{id}/name", nodeOp(apiv1.SchemaNodeRename, func(w http.ResponseWriter, r *http.Request) (nodeFn, error) {
		var req apiv1.NodeRename
		if err := readJSON(w, r, apiv1.SchemaNodeRename, &req); err != nil {
			return nil, err
		}
		return func(ctx context.Context, ac apiv1.Actor, id string, rev uint64) (apiv1.NodeIdentity, error) {
			return s.RenameNode(ctx, ac, id, rev, req)
		}, nil
	}))
	mux.Handle("GET /api/v1/nodes/{id}/health", read(func(w http.ResponseWriter, r *http.Request) {
		h, err := s.Health(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, h)
	}))
	// Agent-side automation actions delivered to the node (card 37b).
	mux.Handle("GET /api/v1/nodes/{id}/actions", read(func(w http.ResponseWriter, r *http.Request) {
		l, err := s.NodeActions(r.Context(), r.PathValue("id"))
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, l)
	}))
	mux.Handle("GET /api/v1/node-health", read(func(w http.ResponseWriter, r *http.Request) {
		after, limit, err := pageParams(r)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		c := apiv1.Connectivity(r.URL.Query().Get("connectivity"))
		switch c {
		case "", apiv1.ConnUnknown, apiv1.ConnOnline, apiv1.ConnStale, apiv1.ConnOffline:
		default:
			httpapi.WriteError(w, apiv1.Errorf(apiv1.CodeInvalidArgument, "unknown connectivity %q", c).WithField("connectivity"))
			return
		}
		items, cursor, err := s.ListHealth(r.Context(), after, limit, c)
		if err != nil {
			httpapi.WriteError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		httpapi.WriteJSON(w, http.StatusOK, apiv1.Page[apiv1.NodeHealth]{Items: items, NextCursor: cursor})
	}))
	// Bulk retry of pending configuration (v25 console).
	s.RetryRoutes(mux, a)
}
