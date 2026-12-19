package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
	"meridian/internal/auth"
	"meridian/internal/control"
	"meridian/internal/enroll"
	"meridian/internal/shares"
	"meridian/internal/store"
)

// TestCloudNodeSetupPlacesPendingNode drives the real control and shares
// services: a pending, held node gets the site, its groups plus the new
// one, and a share membership; it stays pending and held, and repeating
// the setup changes nothing.
func TestCloudNodeSetupPlacesPendingNode(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, store.FileName), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	src := auth.Static(st)
	actor := apiv1.Actor{Kind: apiv1.ActorUser, ID: apiv1.NewID(apiv1.PrefixUser)}
	ctl := control.New(src, control.Options{})
	sh := shares.New(src, shares.Options{})
	if err := ctl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	en := enroll.New(src, enroll.Options{CADir: filepath.Join(dir, CADir)})
	if err := en.Start(); err != nil {
		t.Fatal(err)
	}
	setup := CloudNodeSetup{Enroll: en, Control: ctl, Shares: sh}

	site, err := ctl.CreateSite(ctx, actor, apiv1.SiteRequest{Schema: apiv1.SchemaSiteRequest, Name: "SFO"})
	if err != nil {
		t.Fatal(err)
	}
	g1, err := ctl.CreateGroup(ctx, actor, apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: "edge"})
	if err != nil {
		t.Fatal(err)
	}
	g2, err := ctl.CreateGroup(ctx, actor, apiv1.GroupRequest{Schema: apiv1.SchemaGroupRequest, Name: "canary"})
	if err != nil {
		t.Fatal(err)
	}
	share, err := sh.CreateShare(ctx, actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	n := apiv1.NodeIdentity{Schema: apiv1.SchemaNode, ID: apiv1.NewID(apiv1.PrefixNode), Name: "sfo-cloud-01", Hostname: "i-0001",
		Fingerprint: "sha256:" + strings.Repeat("ab", 32), Platform: apiv1.Platform{OS: "linux", Arch: "amd64"},
		Roles: []apiv1.Role{apiv1.RoleAgent}, Membership: apiv1.MembershipPending, Delivery: apiv1.DeliveryHeld, Version: "test",
		GroupIDs: []string{g2.ID}, EnrolledAt: time.Now().UTC(), Revision: 1}
	b, _ := json.Marshal(n)
	if err := st.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.Create(apiv1.ResourceNode, n.ID, b, store.Change{Actor: actor})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	pl := &apiv1.CloudPlacement{SiteID: site.ID, GroupIDs: []string{g1.ID, g2.ID}}
	list := []apiv1.CloudShareAssignment{{ShareID: share.ID, Role: apiv1.ShareReceiveOnly, Path: "/srv/web"}}
	for range 2 {
		if err := setup.ApplyNodeSetup(ctx, actor, n.ID, pl, list); err != nil {
			t.Fatal(err)
		}
	}
	got, err := setup.Enroll.GetNode(ctx, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SiteID != site.ID || len(got.GroupIDs) != 2 || got.GroupIDs[0] != g2.ID || got.GroupIDs[1] != g1.ID {
		t.Fatalf("placement: site %s groups %v", got.SiteID, got.GroupIDs)
	}
	if got.Membership != apiv1.MembershipPending || got.Delivery != apiv1.DeliveryHeld || got.Revision != 2 {
		t.Fatalf("node state changed: %s %s rev %d", got.Membership, got.Delivery, got.Revision)
	}
	m, err := sh.GetMember(ctx, share.ID, n.ID)
	if err != nil || m.Role != apiv1.ShareReceiveOnly || m.Path != "/srv/web" {
		t.Fatalf("membership: %+v %v", m, err)
	}
	// An overlapping folder in another share is reported, not hidden.
	other, err := sh.CreateShare(ctx, actor, apiv1.ShareRequest{Schema: apiv1.SchemaShareRequest, Name: "media"})
	if err != nil {
		t.Fatal(err)
	}
	bad := []apiv1.CloudShareAssignment{{ShareID: other.ID, Role: apiv1.ShareReadWrite, Path: "/srv/web/media"}}
	if err := setup.ApplyNodeSetup(ctx, actor, n.ID, nil, bad); err == nil {
		t.Fatal("overlapping share folder accepted")
	}
}
