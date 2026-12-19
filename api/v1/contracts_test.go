package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite golden files in testdata/")

// fixedID builds a deterministic valid ID for fixtures.
func fixedID(prefix string, n byte) string {
	var b [16]byte
	b[0], b[15] = n, n
	return prefix + "_" + idEncoding.EncodeToString(b[:])
}

var t0 = time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC)

func sampleNode() *NodeIdentity {
	return &NodeIdentity{
		Schema:      SchemaNode,
		ID:          fixedID(PrefixNode, 1),
		Name:        "sfo-edge-01",
		Hostname:    "sfo-edge-01.example.internal",
		Fingerprint: "sha256:" + strings.Repeat("ab", 32),
		Platform:    Platform{OS: "linux", Arch: "amd64"},
		Roles:       []Role{RoleAgent, RoleEdge},
		SiteID:      fixedID(PrefixSite, 2),
		GroupIDs:    []string{fixedID(PrefixGroup, 3)},
		Membership:  MembershipPending,
		Delivery:    DeliveryHeld,
		Version:     "0.1.0",
		EnrolledAt:  t0,
		Revision:    1,
	}
}

func sampleInventory() *Inventory {
	return &Inventory{
		Schema:     SchemaInventory,
		NodeID:     fixedID(PrefixNode, 1),
		ShareID:    fixedID(PrefixShare, 4),
		Generation: 7,
		Full:       true,
		ScannedAt:  t0,
		Entries: []InventoryEntry{
			{Path: "assets", Kind: KindDir, Mode: 0o755, ModTime: t0, Seq: 1},
			{Path: "assets/app.js", Kind: KindFile, Size: 1024, Mode: 0o644, ModTime: t0, Hash: "sha256:" + strings.Repeat("0f", 32), Seq: 2},
			{Path: "latest.js", Kind: KindSymlink, Mode: 0o777, ModTime: t0, Target: "assets/app.js", Seq: 3},
		},
	}
}

func sampleDelta() *Inventory {
	return &Inventory{
		Schema:         SchemaInventory,
		NodeID:         fixedID(PrefixNode, 1),
		ShareID:        fixedID(PrefixShare, 4),
		Generation:     8,
		BaseGeneration: 7,
		ScannedAt:      t0.Add(time.Minute),
		Entries: []InventoryEntry{
			{Path: "latest.js", Kind: KindSymlink, Deleted: true, Seq: 4},
		},
	}
}

func sampleRevision() *Revision {
	return &Revision{
		Schema: SchemaRevision, Kind: ResourceShare, ResourceID: fixedID(PrefixShare, 4),
		Number: 3, Parent: 2, CreatedAt: t0, Actor: Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 5)},
		Summary: "exclusions updated",
	}
}

func sampleEvent() *Event {
	return &Event{
		Schema:   SchemaEvent,
		ID:       fixedID(PrefixEvent, 6),
		Seq:      42,
		Time:     t0,
		Type:     "node.enrolled",
		Source:   Source{Role: RoleController},
		Actor:    Actor{Kind: ActorUser, ID: fixedID(PrefixUser, 5)},
		Subject:  Subject{Kind: ResourceNode, ID: fixedID(PrefixNode, 1)},
		Revision: 1,
		Data:     json.RawMessage(`{"delivery":"held"}`),
	}
}

func sampleUser() User {
	return User{
		Schema: SchemaUser, ID: fixedID(PrefixUser, 5), Email: "owner@example.com", DisplayName: "Ops Owner",
		Role: UserOwner, Status: UserActive, CreatedAt: t0,
	}
}

func sampleSession() *Session {
	return &Session{
		Schema: SchemaSession, ID: fixedID(PrefixSession, 7), User: sampleUser(),
		CSRFToken: "q5Xk2c0m9d3oNw4fVb1zR8yHt6uJpLsE7aGiOxKeWnY",
		CreatedAt: t0, ExpiresAt: t0.Add(7 * 24 * time.Hour), IdleExpiresAt: t0.Add(12 * time.Hour),
	}
}

func TestGolden(t *testing.T) {
	cases := []struct {
		file   string
		schema string
		doc    any
		fresh  func() any
	}{
		{"node.json", SchemaNode, sampleNode(), func() any { return &NodeIdentity{} }},
		{"inventory_full.json", SchemaInventory, sampleInventory(), func() any { return &Inventory{} }},
		{"inventory_delta.json", SchemaInventory, sampleDelta(), func() any { return &Inventory{} }},
		{"revision.json", SchemaRevision, sampleRevision(), func() any { return &Revision{} }},
		{"event.json", SchemaEvent, sampleEvent(), func() any { return &Event{} }},
		{"error.json", SchemaError, Envelope(Errorf(CodeRevisionMismatch, "share changed").WithField("revision").WithDetail("current", "4")), func() any { return &ErrorEnvelope{} }},
		{"user.json", SchemaUser, func() *User { u := sampleUser(); return &u }(), func() any { return &User{} }},
		{"session.json", SchemaSession, sampleSession(), func() any { return &Session{} }},
		{"setup_status.json", SchemaSetupStatus, &SetupStatus{Schema: SchemaSetupStatus, Bootstrapped: true}, func() any { return &SetupStatus{} }},
		{"invitation.json", SchemaInvitation, sampleInvitation(), func() any { return &Invitation{} }},
		{"enrollment.json", SchemaEnrollment, sampleEnrollment(), func() any { return &Enrollment{} }},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) { checkGolden(t, c.file, c.schema, c.doc, c.fresh) })
	}
}

// checkGolden pins doc's encoding to testdata/file and checks the golden
// decodes as schema, validates and re-encodes identically.
func checkGolden(t *testing.T, file, schema string, doc any, fresh func() any) {
	t.Helper()
	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", file)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./api/v1 -update to create)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("wire format changed for %s:\n got: %s\nwant: %s", file, got, want)
	}
	// The golden file must decode, validate and re-encode identically.
	v := fresh()
	if err := Decode(want, schema, v); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	again, _ := json.MarshalIndent(v, "", "  ")
	if !bytes.Equal(append(again, '\n'), want) {
		t.Fatalf("round trip changed %s:\n%s", file, again)
	}
}

func TestDecodeCompatibility(t *testing.T) {
	good, _ := json.Marshal(sampleNode())

	// Additive fields from a newer minor revision are ignored.
	extended := bytes.Replace(good, []byte(`{`), []byte(`{"future_field":{"x":1},`), 1)
	var n NodeIdentity
	if err := Decode(extended, SchemaNode, &n); err != nil {
		t.Fatalf("unknown field should be ignored: %v", err)
	}

	for name, tc := range map[string]struct {
		data []byte
		code Code
	}{
		"next major":  {bytes.Replace(good, []byte(SchemaNode), []byte("meridian.node/v2"), 1), CodeUnsupportedSchema},
		"wrong kind":  {bytes.Replace(good, []byte(SchemaNode), []byte(SchemaEvent), 1), CodeInvalidArgument},
		"missing":     {bytes.Replace(good, []byte(`"schema":"meridian.node/v1",`), nil, 1), CodeInvalidArgument},
		"malformed":   {[]byte(`{"schema":`), CodeInvalidArgument},
		"wrong type":  {bytes.Replace(good, []byte(`"revision":1`), []byte(`"revision":"1"`), 1), CodeInvalidArgument},
		"fails check": {bytes.Replace(good, []byte(`"delivery":"held"`), []byte(`"delivery":"active"`), 1), CodeInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			var n NodeIdentity
			err := Decode(tc.data, SchemaNode, &n)
			if CodeOf(err) != tc.code {
				t.Fatalf("got %v, want code %s", err, tc.code)
			}
		})
	}
}

func TestIDs(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewID(PrefixNode)
		if err := ValidateID(id, PrefixNode); err != nil {
			t.Fatalf("NewID produced invalid %q: %v", id, err)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	good := fixedID(PrefixShare, 9)
	bad := []string{
		"",
		"share",
		good[:len(good)-1],
		strings.Replace(good, "share_", "node_", 1),
		strings.ToUpper(good),
		"share_" + strings.Repeat("o", 26),       // 'o' not in alphabet
		"share_" + strings.Repeat("0", 25) + "1", // padding bits set
	}
	for _, id := range bad {
		if err := ValidateID(id, PrefixShare); err == nil {
			t.Errorf("ValidateID(%q) accepted", id)
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("NewID with unregistered prefix did not panic")
		}
	}()
	NewID("bogus")
}

func TestValidatePath(t *testing.T) {
	ok := []string{"a", "a/b.txt", "dir with space/file", "ünïcode/文件.bin", ".hidden", "a..b"}
	for _, p := range ok {
		if err := ValidatePath(p); err != nil {
			t.Errorf("ValidatePath(%q) = %v", p, err)
		}
	}
	bad := []string{"", "/abs", "trail/", "a//b", "./a", "a/../b", "..", `a\b`, "c:/x", "a\x00b", "a\nb",
		"CON", "dir/nul.txt", "Lpt1.log", "name.", "name ", "q?", strings.Repeat("x", 256), "\xff"}
	for _, p := range bad {
		if err := ValidatePath(p); err == nil {
			t.Errorf("ValidatePath(%q) accepted", p)
		}
	}
}

func TestNodeValidate(t *testing.T) {
	if err := sampleNode().Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		mut   func(*NodeIdentity)
		field string
	}{
		"active while pending": {func(n *NodeIdentity) { n.Delivery = DeliveryActive }, "delivery"},
		"controller role":      {func(n *NodeIdentity) { n.Roles = []Role{RoleController} }, "roles[0]"},
		"duplicate role":       {func(n *NodeIdentity) { n.Roles = []Role{RoleEdge, RoleEdge} }, "roles[1]"},
		"no roles":             {func(n *NodeIdentity) { n.Roles = nil }, "roles"},
		"bad fingerprint":      {func(n *NodeIdentity) { n.Fingerprint = "sha1:abc" }, "fingerprint"},
		"unsupported platform": {func(n *NodeIdentity) { n.Platform = Platform{"windows", "arm64"} }, "platform"},
		"bad hostname":         {func(n *NodeIdentity) { n.Hostname = "-bad-" }, "hostname"},
		"bad group":            {func(n *NodeIdentity) { n.GroupIDs = []string{"grp_x"} }, "group_ids[0]"},
		"unknown membership":   {func(n *NodeIdentity) { n.Membership = "maybe" }, "membership"},
		"missing enrolled_at":  {func(n *NodeIdentity) { n.EnrolledAt = time.Time{} }, "enrolled_at"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			n := sampleNode()
			c.mut(n)
			assertField(t, n.Validate(), c.field)
		})
	}

	n := sampleNode()
	if n.Serving() {
		t.Error("new node must not serve")
	}
	n.Membership, n.Delivery = MembershipApproved, DeliveryActive
	if err := n.Validate(); err != nil || !n.Serving() {
		t.Errorf("approved active node: err=%v serving=%v", err, n.Serving())
	}
	n.Maintenance = true
	if n.Serving() {
		t.Error("maintenance node must not serve")
	}
}

func TestInventoryValidate(t *testing.T) {
	for _, inv := range []*Inventory{sampleInventory(), sampleDelta()} {
		if err := inv.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]struct {
		base  func() *Inventory
		mut   func(*Inventory)
		field string
	}{
		"tombstone in full":   {sampleInventory, func(i *Inventory) { i.Entries[1].Deleted = true }, "entries[1].deleted"},
		"full with base":      {sampleInventory, func(i *Inventory) { i.BaseGeneration = 3 }, "base_generation"},
		"delta base too high": {sampleDelta, func(i *Inventory) { i.BaseGeneration = 8 }, "base_generation"},
		"zero generation":     {sampleInventory, func(i *Inventory) { i.Generation = 0 }, "generation"},
		"duplicate path":      {sampleInventory, func(i *Inventory) { i.Entries[2].Path = "assets" }, "entries[2].path"},
		"file without hash":   {sampleInventory, func(i *Inventory) { i.Entries[1].Hash = "" }, "entries[1].hash"},
		"uppercase hash":      {sampleInventory, func(i *Inventory) { i.Entries[1].Hash = strings.ToUpper(i.Entries[1].Hash) }, "entries[1].hash"},
		"dir with size":       {sampleInventory, func(i *Inventory) { i.Entries[0].Size = 1 }, "entries[0].kind"},
		"escaping symlink":    {sampleInventory, func(i *Inventory) { i.Entries[2].Target = "../etc/passwd" }, "entries[2].target"},
		"bad path":            {sampleInventory, func(i *Inventory) { i.Entries[1].Path = "/abs" }, "entries[1].path"},
		"setuid mode":         {sampleInventory, func(i *Inventory) { i.Entries[1].Mode = 0o4755 }, "entries[1].mode"},
		"zero seq":            {sampleInventory, func(i *Inventory) { i.Entries[1].Seq = 0 }, "entries[1].seq"},
		"unknown kind":        {sampleInventory, func(i *Inventory) { i.Entries[0].Kind = "fifo" }, "entries[0].kind"},
		"bad share id":        {sampleInventory, func(i *Inventory) { i.ShareID = fixedID(PrefixNode, 1) }, "share_id"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			inv := c.base()
			c.mut(inv)
			assertField(t, inv.Validate(), c.field)
		})
	}
}

func TestRevision(t *testing.T) {
	if err := sampleRevision().Validate(); err != nil {
		t.Fatal(err)
	}
	r := sampleRevision()
	r.Parent = 1
	assertField(t, r.Validate(), "number")
	r = sampleRevision()
	r.Actor = Actor{Kind: ActorSystem, ID: "Bad Name"}
	assertField(t, r.Validate(), "actor.id")

	if err := CheckRevision(ResourceShare, "share_x", 3, 3); err != nil {
		t.Fatal(err)
	}
	err := CheckRevision(ResourceShare, "share_x", 2, 3)
	if !errors.Is(err, ErrRevisionMismatch) || CodeOf(err).HTTPStatus() != http.StatusPreconditionFailed {
		t.Fatalf("stale write: %v", err)
	}
	if e := err.(*Error); e.Details["current"] != "3" || e.Details["expected"] != "2" {
		t.Errorf("details = %v", e.Details)
	}
	if CodeOf(CheckRevision(ResourceShare, "share_x", 0, 3)) != CodeFailedPrecondition {
		t.Error("unconditional write must be rejected")
	}

	for _, n := range []uint64{1, 42, 1<<64 - 1} {
		got, err := ParseETag(ETag(n))
		if err != nil || got != n {
			t.Errorf("ETag round trip %d: %d %v", n, got, err)
		}
	}
	for _, tag := range []string{"", `""`, `"0"`, `W/"1"`, `"x"`, `1`} {
		if _, err := ParseETag(tag); err == nil {
			t.Errorf("ParseETag(%q) accepted", tag)
		}
	}
}

func TestEventValidate(t *testing.T) {
	if err := sampleEvent().Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		mut   func(*Event)
		field string
	}{
		"type no dot":         {func(e *Event) { e.Type = "enrolled" }, "type"},
		"type uppercase":      {func(e *Event) { e.Type = "Node.Enrolled" }, "type"},
		"controller node id":  {func(e *Event) { e.Source.NodeID = fixedID(PrefixNode, 1) }, "source.node_id"},
		"agent no node id":    {func(e *Event) { e.Source = Source{Role: RoleAgent} }, "source.node_id"},
		"bad role":            {func(e *Event) { e.Source.Role = "proxy" }, "source.role"},
		"data not object":     {func(e *Event) { e.Data = json.RawMessage(`[1]`) }, "data"},
		"missing subject":     {func(e *Event) { e.Subject = Subject{} }, "subject"},
		"bad actor kind":      {func(e *Event) { e.Actor.Kind = "robot" }, "actor.kind"},
		"node actor wrong id": {func(e *Event) { e.Actor = Actor{Kind: ActorNode, ID: fixedID(PrefixUser, 5)} }, "actor.id"},
		"missing id":          {func(e *Event) { e.ID = "" }, "id"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := sampleEvent()
			c.mut(e)
			assertField(t, e.Validate(), c.field)
		})
	}
	e := sampleEvent()
	e.Source = Source{Role: RoleAgent, NodeID: fixedID(PrefixNode, 1)}
	e.Actor = Actor{Kind: ActorSystem, ID: "inventory.scanner"}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestErrors(t *testing.T) {
	all := []Code{CodeInvalidArgument, CodeUnauthenticated, CodePermissionDenied, CodeNotFound, CodeAlreadyExists,
		CodeConflict, CodeRevisionMismatch, CodeFailedPrecondition, CodeUnsupportedSchema, CodeResourceExhausted,
		CodeUnavailable, CodeDeadlineExceeded, CodeCanceled, CodeNotImplemented, CodeInternal}
	statuses := map[int]bool{}
	for _, c := range all {
		if !c.Known() {
			t.Errorf("%s not known", c)
		}
		s := c.HTTPStatus()
		if s < 400 || s > 599 {
			t.Errorf("%s -> %d", c, s)
		}
		statuses[s] = true
	}
	if Code("made_up").Known() || Code("made_up").HTTPStatus() != 500 {
		t.Error("unknown code handling")
	}
	if !CodeUnavailable.Retryable() || CodeInvalidArgument.Retryable() {
		t.Error("Retryable mapping")
	}

	cause := errors.New("disk on fire: /secret/path")
	wrapped := fmt.Errorf("outer: %w", Wrap(CodeUnavailable, cause, "store unavailable"))
	if !errors.Is(wrapped, ErrUnavailable) || !errors.Is(wrapped, cause) || errors.Is(wrapped, ErrNotFound) {
		t.Error("errors.Is through wrap")
	}
	if CodeOf(wrapped) != CodeUnavailable {
		t.Error("CodeOf through wrap")
	}
	env, _ := json.Marshal(Envelope(wrapped))
	if bytes.Contains(env, []byte("secret")) {
		t.Errorf("cause leaked into envelope: %s", env)
	}

	plain := errors.New("sql: connection refused at 10.0.0.5")
	env, _ = json.Marshal(Envelope(plain))
	if bytes.Contains(env, []byte("10.0.0.5")) || !bytes.Contains(env, []byte(`"code":"internal"`)) {
		t.Errorf("internal error leaked: %s", env)
	}

	if CodeOf(context.Canceled) != CodeCanceled || CodeOf(fmt.Errorf("x: %w", context.DeadlineExceeded)) != CodeDeadlineExceeded {
		t.Error("context codes")
	}
	if CodeOf(nil) != "" {
		t.Error("CodeOf(nil)")
	}

	base := NewError(CodeNotFound, "x").WithDetail("a", "1")
	derived := base.WithDetail("b", "2")
	if len(base.Details) != 1 || len(derived.Details) != 2 {
		t.Error("WithDetail must not mutate the receiver")
	}
	if got := NewError(CodeNotFound, "share missing").WithField("id").Error(); got != "not_found: share missing (field id)" {
		t.Errorf("Error() = %q", got)
	}
}

func TestParseRole(t *testing.T) {
	for _, s := range []string{"controller", " Agent ", "LOOKUP", "edge"} {
		if _, err := ParseRole(s); err != nil {
			t.Errorf("ParseRole(%q): %v", s, err)
		}
	}
	if _, err := ParseRole("proxy"); CodeOf(err) != CodeInvalidArgument {
		t.Error("unknown role accepted")
	}
}

func assertField(t *testing.T, err error, field string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *Error on field %q, got %v", field, err)
	}
	if e.Code != CodeInvalidArgument || e.Field != field {
		t.Fatalf("got code=%s field=%q (%v), want invalid_argument on %q", e.Code, e.Field, e, field)
	}
}
