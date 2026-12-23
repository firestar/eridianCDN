package v1

import (
	"strings"
	"testing"
)

func TestEdgeLogOpValidate(t *testing.T) {
	ok := EdgeLogOp{ID: NewID(PrefixEdgeLogOp), Kind: EdgeLogList, ServiceID: NewID(PrefixService), Limit: 10}
	for _, c := range []struct {
		field string
		edit  func(o *EdgeLogOp)
	}{
		{"", func(o *EdgeLogOp) {}},
		{"", func(o *EdgeLogOp) { o.CustomerID = NewID(PrefixCustomer) }},
		{"", func(o *EdgeLogOp) { o.Kind, o.Limit, o.File = EdgeLogRead, 0, AccessLogCurrent }},
		{"", func(o *EdgeLogOp) {
			o.Kind, o.Limit, o.File = EdgeLogRead, 0, "20261223T101500Z-2_"+NewID(PrefixCustomer)+".jsonl.gz"
		}},
		{"", func(o *EdgeLogOp) { o.Kind, o.Limit, o.Lines = EdgeLogTail, 0, MaxAccessLogTail }},
		{"id", func(o *EdgeLogOp) { o.ID = NewID(PrefixShareFileOp) }},
		{"service_id", func(o *EdgeLogOp) { o.ServiceID = "../x" }},
		{"customer_id", func(o *EdgeLogOp) { o.CustomerID = "x" }},
		{"limit", func(o *EdgeLogOp) { o.Limit = MaxAccessLogFiles + 1 }},
		{"kind", func(o *EdgeLogOp) { o.File = AccessLogCurrent }},
		{"kind", func(o *EdgeLogOp) { o.Kind = "delete"; o.Limit = 0 }},
		{"file", func(o *EdgeLogOp) { o.Kind, o.Limit, o.File = EdgeLogRead, 0, "../current.jsonl" }},
		{"file", func(o *EdgeLogOp) { o.Kind, o.Limit = EdgeLogRead, 0 }},
		{"tail", func(o *EdgeLogOp) { o.Kind, o.Limit, o.Lines = EdgeLogTail, 0, MaxAccessLogTail+1 }},
	} {
		o := ok
		c.edit(&o)
		err := o.Validate()
		if c.field == "" && err != nil || c.field != "" && (err == nil || err.(*Error).Field != c.field) {
			t.Errorf("%+v: %v, want an error on %q", o, err, c.field)
		}
	}
	if validateEdgeLogOps(make([]EdgeLogOp, MaxEdgeLogOps+1)) == nil {
		t.Error("too many operations pass")
	}
	if err := validateEdgeLogOps([]EdgeLogOp{ok, {}}); err == nil || err.(*Error).Field != "edge_log_ops[1].id" {
		t.Errorf("%v", err)
	}
}

func TestEdgeLogOpResultValidate(t *testing.T) {
	ok := func() *EdgeLogOpResult {
		return &EdgeLogOpResult{Schema: SchemaEdgeLogOpResult, ID: NewID(PrefixEdgeLogOp),
			State: &AccessLogState{Files: []AccessLogFile{{Name: AccessLogCurrent, Size: 1}}, Total: 1, TotalBytes: 1}}
	}
	if err := ok().Validate(); err != nil {
		t.Fatal(err)
	}
	for field, edit := range map[string]func(r *EdgeLogOpResult){
		"id":                  func(r *EdgeLogOpResult) { r.ID = "x" },
		"code":                func(r *EdgeLogOpResult) { r.Code = "odd" },
		"message":             func(r *EdgeLogOpResult) { r.Message = "a\nb" },
		"state.files":         func(r *EdgeLogOpResult) { r.State.Total = 0 },
		"state.paused":        func(r *EdgeLogOpResult) { r.State.Paused = strings.Repeat("x", 5000) },
		"state.files[0].name": func(r *EdgeLogOpResult) { r.State.Files[0].Name = "<script>" },
		"state.files[0].size": func(r *EdgeLogOpResult) { r.State.Files[0].Size = -1 },
	} {
		r := ok()
		edit(r)
		if err := r.Validate(); err == nil || err.(*Error).Field != field {
			t.Errorf("%s: %v", field, err)
		}
	}
}
