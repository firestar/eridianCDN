package mcpserver

import (
	"context"
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	apiv1 "eridian/api/v1"
)

// Page bounds for list tools.
const (
	DefaultPageLimit = 50
	MaxPageLimit     = 200
)

// Page is the result shape of every list tool: pass NextCursor back as
// cursor to get the following page; it is empty (and HasMore false) on
// the last page.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// PageLimit applies the default and bounds to a limit argument.
func PageLimit(limit int) (int, error) {
	switch {
	case limit == 0:
		return DefaultPageLimit, nil
	case limit < 1 || limit > MaxPageLimit:
		return 0, apiv1.Errorf(apiv1.CodeInvalidArgument, "limit must be 1-%d", MaxPageLimit).WithField("limit")
	}
	return limit, nil
}

// PageSchema documents and bounds the "cursor" and "limit" properties of a
// list tool's input schema (use in ToolSpec.Schema).
func PageSchema(in *jsonschema.Schema) {
	if p := in.Properties["limit"]; p != nil {
		lo, hi := 1.0, float64(MaxPageLimit)
		p.Minimum, p.Maximum = &lo, &hi
		if p.Description == "" {
			p.Description = "Items per page (1-" + strconv.Itoa(MaxPageLimit) + ", default " + strconv.Itoa(DefaultPageLimit) + ")."
		}
	}
	if p := in.Properties["cursor"]; p != nil {
		n := 512
		p.MaxLength = &n
		if p.Description == "" {
			p.Description = "next_cursor from the previous page; omit for the first page."
		}
	}
}

// ListControllerPage reads one page of a controller list endpoint (which
// takes after and limit and answers apiv1.Page). The controller's cursor
// is passed through opaquely.
func ListControllerPage[T any](ctx context.Context, c Controller, path string, q url.Values, cursor string, limit int) (Page[T], error) {
	n, err := PageLimit(limit)
	if err != nil {
		return Page[T]{}, err
	}
	if len(cursor) > 512 {
		return Page[T]{}, apiv1.NewError(apiv1.CodeInvalidArgument, "cursor is not one this server returned").WithField("cursor")
	}
	v := url.Values{}
	for k, vs := range q {
		v[k] = vs
	}
	v.Set("limit", strconv.Itoa(n))
	if cursor != "" {
		v.Set("after", cursor)
	}
	var p apiv1.Page[T]
	if err := Get(ctx, c, path, v, &p); err != nil {
		return Page[T]{}, err
	}
	if p.Items == nil {
		p.Items = []T{}
	}
	return Page[T]{Items: p.Items, NextCursor: p.NextCursor, HasMore: p.NextCursor != ""}, nil
}

const sliceCursorPrefix = "o1:"

// PaginateSlice pages a list the server holds (registry contents). Cursors
// are opaque offsets.
func PaginateSlice[T any](items []T, cursor string, limit int) (Page[T], error) {
	n, err := PageLimit(limit)
	if err != nil {
		return Page[T]{}, err
	}
	off := 0
	if cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(cursor)
		bad := apiv1.NewError(apiv1.CodeInvalidArgument, "cursor is not one this server returned").WithField("cursor")
		if err != nil || !strings.HasPrefix(string(b), sliceCursorPrefix) {
			return Page[T]{}, bad
		}
		off, err = strconv.Atoi(strings.TrimPrefix(string(b), sliceCursorPrefix))
		if err != nil || off < 0 || off > len(items) {
			return Page[T]{}, bad
		}
	}
	end := min(off+n, len(items))
	p := Page[T]{Items: append([]T{}, items[off:end]...)}
	if end < len(items) {
		p.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(sliceCursorPrefix + strconv.Itoa(end)))
		p.HasMore = true
	}
	return p, nil
}
