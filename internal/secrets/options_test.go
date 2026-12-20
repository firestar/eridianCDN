package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// optsKind stores {"secret","color"}; color is its only option.
func optsKind(changedHook *[]string) Kind {
	type doc struct {
		Secret string `json:"secret"`
		Color  string `json:"color,omitempty"`
	}
	return Kind{
		Name:    "test.opts",
		Prepare: func(data json.RawMessage) ([]byte, error) { return data, nil },
		Options: func(b []byte) (json.RawMessage, error) {
			var d doc
			if err := json.Unmarshal(b, &d); err != nil {
				return nil, err
			}
			return json.Marshal(map[string]string{"color": d.Color})
		},
		MergeOptions: func(b []byte, patch json.RawMessage) ([]byte, []string, error) {
			var d doc
			_ = json.Unmarshal(b, &d)
			var p struct {
				Color *string `json:"color"`
			}
			dec := json.NewDecoder(bytes.NewReader(patch))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&p); err != nil {
				return nil, nil, apiv1.NewError(apiv1.CodeInvalidArgument, "options may only set color").WithField("options")
			}
			if p.Color == nil || *p.Color == d.Color {
				return b, nil, nil
			}
			if *p.Color == "invalid" {
				return nil, nil, apiv1.NewError(apiv1.CodeInvalidArgument, "options.color: bad").WithField("options.color")
			}
			d.Color = *p.Color
			out, err := json.Marshal(d)
			return out, []string{"color"}, err
		},
		OptionsChanged: func(_ context.Context, _ apiv1.Actor, _ apiv1.StoredCredential, changed []string) {
			*changedHook = append(*changedHook, changed...)
		},
	}
}

func TestUpdateOptions(t *testing.T) {
	f := newFixture(t)
	var hooked []string
	f.svc.Register(optsKind(&hooked))
	e, _, err := f.svc.Create(f.ctx, f.owner, apiv1.StoredCredentialRequest{Schema: apiv1.SchemaStoredCredentialRequest, Kind: "test.opts",
		Name: "with options", Data: json.RawMessage(`{"secret":"` + plain + `","color":"red"}`)}, "password")
	if err != nil {
		t.Fatal(err)
	}
	o, err := f.svc.Options(f.ctx, e.ID)
	if err != nil || string(o.Options) != `{"color":"red"}` || o.Revision != e.Revision || strings.Contains(string(o.Options), plain) {
		t.Fatalf("options: %s %v", o.Options, err)
	}
	// A kind without options refuses.
	plainEntry := f.create("no options", plain)
	if _, err := f.svc.Options(f.ctx, plainEntry.ID); !isReason(err, "no_options") {
		t.Fatalf("no options kind: %v", err)
	}
	if _, err := f.svc.UpdateOptions(f.ctx, f.owner, plainEntry.ID, plainEntry.Revision, json.RawMessage(`{}`)); !isReason(err, "no_options") {
		t.Fatalf("no options kind update: %v", err)
	}

	// Stale revision, secret fields and invalid values are refused; nothing changes.
	before, _ := os.ReadFile(f.svc.path(e.ID))
	if _, err := f.svc.UpdateOptions(f.ctx, f.owner, e.ID, e.Revision+5, json.RawMessage(`{"color":"blue"}`)); err == nil {
		t.Fatal("stale revision accepted")
	}
	if _, err := f.svc.UpdateOptions(f.ctx, f.owner, e.ID, e.Revision, json.RawMessage(`{"secret":"x"}`)); !isCode(err, apiv1.CodeInvalidArgument) {
		t.Fatal("secret field accepted")
	}
	if _, err := f.svc.UpdateOptions(f.ctx, f.owner, e.ID, e.Revision, json.RawMessage(`{"color":"invalid"}`)); !isCode(err, apiv1.CodeInvalidArgument) {
		t.Fatal("invalid value accepted")
	}
	if after, _ := os.ReadFile(f.svc.path(e.ID)); !bytes.Equal(before, after) {
		t.Fatal("refused update rewrote the file")
	}

	// Unchanged: no write, no revision.
	same, err := f.svc.UpdateOptions(f.ctx, f.owner, e.ID, e.Revision, json.RawMessage(`{"color":"red"}`))
	if err != nil || same.Revision != e.Revision || len(same.Changed) != 0 || len(hooked) != 0 {
		t.Fatalf("unchanged: %+v %v", same, err)
	}

	// Not limited to users (Create/Rotate are): no secret passes.
	bot := apiv1.Actor{Kind: apiv1.ActorSystem, ID: "test"}
	up, err := f.svc.UpdateOptions(f.ctx, bot, e.ID, e.Revision, json.RawMessage(`{"color":"blue"}`))
	if err != nil || up.Revision <= e.Revision || up.OptionsUpdatedAt == nil || string(up.Options) != `{"color":"blue"}` || len(up.Changed) != 1 {
		t.Fatalf("update: %+v %v", up, err)
	}
	if len(hooked) != 1 || hooked[0] != "color" {
		t.Fatalf("OptionsChanged not called: %v", hooked)
	}
	// The secret is kept, re-sealed; metadata carries options_updated_at.
	pt, err := f.svc.Read(f.ctx, e.ID, "test.opts")
	if err != nil || !strings.Contains(string(pt), plain) || !strings.Contains(string(pt), `"color":"blue"`) {
		t.Fatalf("read after update: %s %v", pt, err)
	}
	if raw, _ := os.ReadFile(f.svc.path(e.ID)); bytes.Contains(raw, []byte(plain)) || mode(t, f.svc.path(e.ID)) != 0o600 {
		t.Fatal("secret file not sealed 0600 after update")
	}
	got, err := f.svc.Get(f.ctx, e.ID)
	if err != nil || got.OptionsUpdatedAt == nil || got.Revision != up.Revision {
		t.Fatalf("metadata: %+v %v", got, err)
	}
	evs, err := f.st.Events(f.ctx, store.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	evb, _ := json.Marshal(evs)
	if !strings.Contains(string(evb), "credential options updated") || strings.Contains(string(evb), plain) {
		t.Fatalf("events: %s", evb)
	}
}

func isReason(err error, reason string) bool {
	e, ok := err.(*apiv1.Error)
	return ok && e.Details["reason"] == reason
}

func isCode(err error, c apiv1.Code) bool {
	e, ok := err.(*apiv1.Error)
	return ok && e.Code == c
}