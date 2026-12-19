package v1

import (
	"encoding/json"
	"regexp"
	"time"
)

// ActorKind identifies who caused a change.
type ActorKind string

const (
	ActorUser   ActorKind = "user"   // console or API user; ID is usr_...
	ActorNode   ActorKind = "node"   // an enrolled node; ID is node_...
	ActorSystem ActorKind = "system" // controller automation; ID names the subsystem
)

// Actor is the principal behind a revision or event.
type Actor struct {
	Kind ActorKind `json:"kind"`
	ID   string    `json:"id"`
}

// Validate checks Actor invariants.
func (a Actor) Validate() error {
	switch a.Kind {
	case ActorUser:
		if err := ValidateID(a.ID, PrefixUser); err != nil {
			return err.(*Error).WithField("id")
		}
	case ActorNode:
		if err := ValidateID(a.ID, PrefixNode); err != nil {
			return err.(*Error).WithField("id")
		}
	case ActorSystem:
		if !subsystemRe.MatchString(a.ID) {
			return Errorf(CodeInvalidArgument, "system actor id %q must be lowercase words", a.ID).WithField("id")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown actor kind %q", a.Kind).WithField("kind")
	}
	return nil
}

// Subject is the resource an event is about.
type Subject struct {
	Kind ResourceKind `json:"kind"`
	ID   string       `json:"id"`
}

// Source is the role instance that emitted an event.
type Source struct {
	Role   Role   `json:"role"`
	NodeID string `json:"node_id,omitempty"` // empty for the controller
}

// Event is an append-only record of something that happened. The controller
// assigns Seq from a single cluster-wide counter; consumers resume a stream
// with "after=<seq>". Events double as the audit trail, so Data must never
// contain secrets: producers redact before emitting and set Redacted.
type Event struct {
	Schema   string          `json:"schema"`
	ID       string          `json:"id"`  // evt_..., unique, for deduplication
	Seq      uint64          `json:"seq"` // 0 until the controller persists it
	Time     time.Time       `json:"time"`
	Type     string          `json:"type"` // "<kind>.<verb>[.<detail>]", e.g. "node.enrolled"
	Source   Source          `json:"source"`
	Actor    Actor           `json:"actor"`
	Subject  Subject         `json:"subject"`
	Revision uint64          `json:"revision,omitempty"` // subject revision after the change, if any
	Data     json.RawMessage `json:"data,omitempty"`     // type-specific JSON object
	Redacted bool            `json:"redacted,omitempty"`
}

var (
	eventTypeRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*){1,3}$`)
	subsystemRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
)

// Validate checks Event invariants.
func (e *Event) Validate() error {
	if err := CheckSchema(e.Schema, SchemaEvent); err != nil {
		return err
	}
	if err := ValidateID(e.ID, PrefixEvent); err != nil {
		return err.(*Error).WithField("id")
	}
	if e.Time.IsZero() {
		return NewError(CodeInvalidArgument, "time required").WithField("time")
	}
	if !eventTypeRe.MatchString(e.Type) {
		return Errorf(CodeInvalidArgument, "event type %q must be dotted lowercase, e.g. node.enrolled", e.Type).WithField("type")
	}
	if !e.Source.Role.Valid() {
		return Errorf(CodeInvalidArgument, "unknown source role %q", e.Source.Role).WithField("source.role")
	}
	if e.Source.Role == RoleController {
		if e.Source.NodeID != "" {
			return NewError(CodeInvalidArgument, "controller source must not set node_id").WithField("source.node_id")
		}
	} else if err := ValidateID(e.Source.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("source.node_id")
	}
	if err := e.Actor.Validate(); err != nil {
		return err.(*Error).WithField("actor." + err.(*Error).Field)
	}
	if e.Subject.Kind == "" || e.Subject.ID == "" {
		return NewError(CodeInvalidArgument, "subject kind and id required").WithField("subject")
	}
	if len(e.Data) > 0 {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(e.Data, &obj); err != nil {
			return NewError(CodeInvalidArgument, "data must be a JSON object").WithField("data")
		}
	}
	return nil
}
