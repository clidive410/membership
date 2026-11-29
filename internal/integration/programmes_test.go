package integration

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// TestProgrammesAgainstMariaDB runs the programme store on the migrated
// schema: kinds, a year, events, deposit codes, the release and the copy to
// another year.
func TestProgrammesAgainstMariaDB(t *testing.T) {
	f := setup(t)
	f.importOnce(t) // members 101 (Alice, current) and 102 (archived)
	ctx := f.ctx
	store := programmes.NewStore(f.app)
	actor := members.Actor{Label: "do@example.org"}
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	audits := func(action string) (n int) {
		if err := f.app.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_log WHERE action = ?", action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var alice int64
	if err := f.app.QueryRowContext(ctx, "SELECT id FROM members WHERE legacy_member_id = 101").Scan(&alice); err != nil {
		t.Fatal(err)
	}

	kinds, err := store.Kinds(ctx)
	if err != nil || len(kinds) != 2 || kinds[0].Slug != "dive" || !kinds[0].UsesDeposit || kinds[1].Slug != "training" || kinds[1].UsesBookings {
		t.Fatalf("kinds: %+v %v", kinds, err)
	}
	dive, err := store.Kind(ctx, "dive")
	if err != nil || dive.OrganiserLabel != "Dive manager" {
		t.Fatalf("dive kind: %+v %v", dive, err)
	}
	if _, err := store.Kind(ctx, "nosuch"); !errors.Is(err, programmes.ErrNotFound) {
		t.Errorf("unknown kind: %v", err)
	}
	organisers, err := store.Organisers(ctx)
	if err != nil || !slices.ContainsFunc(organisers, func(o programmes.Organiser) bool { return o.ID == alice && o.Name == "Alice Example" }) {
		t.Fatalf("organisers: %+v %v", organisers, err)
	}
	for _, o := range organisers {
		var archived bool
		f.app.QueryRowContext(ctx, "SELECT deleted_at IS NOT NULL FROM members WHERE id = ?", o.ID).Scan(&archived)
		if archived {
			t.Errorf("archived member offered as organiser: %+v", o)
		}
	}

	p26 := &programmes.Programme{KindSlug: "dive", Year: 2026, Title: "Dive programme 2026", Intro: "Intro", MembersNotes: "Notes"}
	if n, err := store.CreateProgramme(ctx, actor, p26, 0); err != nil || n != 0 || p26.ID == 0 {
		t.Fatalf("create: %d %v", n, err)
	}
	if _, err := store.CreateProgramme(ctx, actor, &programmes.Programme{KindSlug: "dive", Year: 2026, Title: "again"}, 0); !errors.Is(err, programmes.ErrExists) {
		t.Errorf("duplicate year: %v", err)
	}
	// The same year of another kind is a separate programme.
	if _, err := store.CreateProgramme(ctx, actor, &programmes.Programme{KindSlug: "training", Year: 2026, Title: "Training programme 2026"}, 0); err != nil {
		t.Errorf("training 2026: %v", err)
	}

	spain := &programmes.Event{ProgrammeID: p26.ID, StartsOn: date(2026, 10, 10), EndsOn: sql.NullTime{Time: date(2026, 10, 12), Valid: true},
		Title: "Wrecks and pinnacles", Location: "Spain", Grade: "SD+", Spaces: sql.NullInt64{Int64: 10, Valid: true},
		Details: "Cabo de Palos.\nMuseum on the last day.", OrganiserMemberID: sql.NullInt64{Int64: alice, Valid: true}}
	spain.Cost, _ = members.ParseMoney("350")
	spain.Deposit, _ = members.ParseMoney("200.50")
	if err := store.CreateEvent(ctx, actor, spain, true); err != nil || spain.DepositCode != "26SPAIN" {
		t.Fatalf("create event: %q %v", spain.DepositCode, err)
	}
	// A second trip to the same place gets the next free code.
	spain2 := &programmes.Event{ProgrammeID: p26.ID, StartsOn: date(2026, 11, 7), Title: "More wrecks", Location: "Spain"}
	if err := store.CreateEvent(ctx, actor, spain2, true); err != nil || spain2.DepositCode != "26SPAIN2" {
		t.Fatalf("second code: %q %v", spain2.DepositCode, err)
	}
	if err := store.CreateEvent(ctx, actor, &programmes.Event{ProgrammeID: p26.ID, StartsOn: date(2026, 5, 1), Title: "x", DepositCode: "26SPAIN"}, true); !errors.Is(err, programmes.ErrCodeTaken) {
		t.Errorf("taken code: %v", err)
	}
	// Events without a code do not collide with each other.
	stoney := &programmes.Event{ProgrammeID: p26.ID, StartsOn: date(2026, 3, 7), Title: "Shakedown", Location: "Stoney Cove", Grade: "All"}
	other := &programmes.Event{ProgrammeID: p26.ID, StartsOn: date(2026, 3, 8), Title: "Lecture"}
	for _, e := range []*programmes.Event{stoney, other} {
		if err := store.CreateEvent(ctx, actor, e, false); err != nil || e.DepositCode != "" {
			t.Fatalf("event without code: %q %v", e.DepositCode, err)
		}
	}

	got, err := store.Event(ctx, spain.ID)
	if err != nil || got.OrganiserName != "Alice Example" || got.OrganiserEmail != "alice@example.org" || got.Grade != "SD+" ||
		got.Cost.Pence != 35000 || got.Deposit.Pence != 20050 || !got.StartsOn.Equal(date(2026, 10, 10)) || !got.EndsOn.Time.Equal(date(2026, 10, 12)) ||
		got.Spaces.Int64 != 10 || got.Details != spain.Details {
		t.Fatalf("event read back: %+v %v", got, err)
	}
	if got, _ := store.Event(ctx, stoney.ID); got.EndsOn.Valid || got.Spaces.Valid || got.Cost.Valid || got.OrganiserMemberID.Valid || got.OrganiserName != "" {
		t.Errorf("empty fields read back: %+v", got)
	}
	events, err := store.Events(ctx, p26.ID)
	if err != nil || len(events) != 4 || events[0].ID != stoney.ID || events[3].ID != spain2.ID {
		t.Fatalf("events by date: %+v %v", events, err)
	}

	before := audits(programmes.ActionEventUpdate)
	if err := store.UpdateEvent(ctx, actor, got); err != nil || audits(programmes.ActionEventUpdate) != before {
		t.Errorf("an unchanged save should not be audited: %v", err)
	}
	got.Spaces, got.StatusNote = sql.NullInt64{Int64: 12, Valid: true}, "Trip full"
	if err := store.UpdateEvent(ctx, actor, got); err != nil || audits(programmes.ActionEventUpdate) != before+1 {
		t.Errorf("update: %v", err)
	}
	var changes string
	f.app.QueryRowContext(ctx, "SELECT changes FROM audit_log WHERE action = ? ORDER BY id DESC LIMIT 1", programmes.ActionEventUpdate).Scan(&changes)
	if changes != `{"spaces":["10","12"],"status_note":["","Trip full"]}` {
		t.Errorf("audit diff: %s", changes)
	}
	got.DepositCode = "26SPAIN2"
	if err := store.UpdateEvent(ctx, actor, got); !errors.Is(err, programmes.ErrCodeTaken) {
		t.Errorf("update to a taken code: %v", err)
	}
	if err := store.SetEventCancelled(ctx, actor, other.ID, true, date(2026, 2, 1)); err != nil {
		t.Fatal(err)
	}
	if e, _ := store.Event(ctx, other.ID); !e.Cancelled() {
		t.Error("cancel")
	}

	// Release: hidden as a draft, on a timer, then published by hand.
	now := time.Date(2026, 12, 5, 20, 30, 0, 0, time.UTC)
	if _, err := store.LatestReleased(ctx, "dive", now); !errors.Is(err, programmes.ErrNotFound) {
		t.Errorf("draft counted as released: %v", err)
	}
	p26.PublishAt = sql.NullTime{Time: now, Valid: true}
	if err := store.UpdateProgramme(ctx, actor, p26); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LatestReleased(ctx, "dive", now.Add(-time.Second)); !errors.Is(err, programmes.ErrNotFound) {
		t.Errorf("released before its time: %v", err)
	}
	if p, err := store.LatestReleased(ctx, "dive", now); err != nil || p.Year != 2026 || !p.PublishAt.Time.Equal(now) {
		t.Errorf("timed release: %+v %v", p, err)
	}

	// 2027 from 2026: same weekdays, new codes, no cancelled entry, not released.
	p27 := &programmes.Programme{KindSlug: "dive", Year: 2027, Title: "Dive programme 2027"}
	n, err := store.CreateProgramme(ctx, actor, p27, 2026)
	if err != nil || n != 3 {
		t.Fatalf("copy: %d %v", n, err)
	}
	copied, _ := store.Events(ctx, p27.ID)
	if len(copied) != 3 {
		t.Fatalf("copied events: %+v", copied)
	}
	c := copied[1]
	if c.DepositCode != "27SPAIN" || !c.StartsOn.Equal(date(2027, 10, 9)) || !c.EndsOn.Time.Equal(date(2027, 10, 11)) || c.Spaces.Int64 != 12 ||
		c.StatusNote != "" || c.OrganiserMemberID.Int64 != alice || c.Cost.Pence != 35000 {
		t.Errorf("copied event: %+v", c)
	}
	if copied[0].DepositCode != "" || copied[2].DepositCode != "27SPAIN2" {
		t.Errorf("copied codes: %q %q", copied[0].DepositCode, copied[2].DepositCode)
	}
	if p, _ := store.LatestReleased(ctx, "dive", now.AddDate(1, 0, 0)); p == nil || p.Year != 2026 {
		t.Errorf("the copy must not be released: %+v", p)
	}
	if _, err := store.CreateProgramme(ctx, actor, &programmes.Programme{KindSlug: "dive", Year: 2040, Title: "x"}, 2039); !errors.Is(err, programmes.ErrNotFound) {
		t.Errorf("copy from a missing year: %v", err)
	}
	if _, err := store.Programme(ctx, "dive", 2040); !errors.Is(err, programmes.ErrNotFound) {
		t.Error("a failed copy must not leave the programme behind")
	}

	if err := store.SetPublished(ctx, actor, p27.ID, true, now); err != nil {
		t.Fatal(err)
	}
	if p, err := store.LatestReleased(ctx, "dive", now); err != nil || p.Year != 2027 || !p.PublishedAt.Valid {
		t.Errorf("published now: %+v %v", p, err)
	}
	if err := store.SetPublished(ctx, actor, p26.ID, false, now); err != nil {
		t.Fatal(err)
	}
	if p, _ := store.Programme(ctx, "dive", 2026); p.PublishAt.Valid || p.PublishedAt.Valid || p.Released(now.AddDate(1, 0, 0)) {
		t.Errorf("unpublish must clear the timer too: %+v", p)
	}
	list, err := store.ListProgrammes(ctx)
	if err != nil || len(list) != 3 || list[0].Year != 2027 || list[0].Events != 3 || list[1].KindSlug != "dive" || list[1].Events != 3 || list[2].KindSlug != "training" {
		t.Errorf("list: %+v %v", list, err)
	}
	for _, action := range []string{programmes.ActionProgrammeCreate, programmes.ActionProgrammeUpdate, programmes.ActionProgrammePublish,
		programmes.ActionProgrammeUnpublish, programmes.ActionEventCreate, programmes.ActionEventCancel} {
		if audits(action) == 0 {
			t.Errorf("no audit entry for %s", action)
		}
	}

	// Deleting the dive manager's member record keeps the trip, unassigned.
	if _, err := f.app.ExecContext(ctx, "DELETE FROM members WHERE id = ?", alice); err != nil {
		t.Fatal(err)
	}
	if e, err := store.Event(ctx, spain.ID); err != nil || e.OrganiserMemberID.Valid {
		t.Errorf("event after its organiser was deleted: %+v %v", e, err)
	}
}

// The diving officer role is granted and revoked next to the access level
// and survives a change of level.
func TestDivingOfficerAccess(t *testing.T) {
	f := setup(t)
	f.importOnce(t)
	as := auth.NewStore(f.app)
	admin := members.Actor{Label: "chair@example.org"}
	roles := func() []auth.Role {
		u, err := as.UserForMember(f.ctx, 0, "alice@example.org")
		if err != nil || u == nil {
			t.Fatalf("user: %v", err)
		}
		return u.Roles
	}
	set := func(a auth.Access, extra map[auth.Role]bool) {
		t.Helper()
		if _, err := as.SetAccess(f.ctx, admin, auth.AccessRequest{Email: "alice@example.org", Access: a, Extra: extra}); err != nil {
			t.Fatal(err)
		}
	}
	set(auth.AccessMember, map[auth.Role]bool{auth.RoleDivingOfficer: true})
	if r := roles(); !slices.Contains(r, auth.RoleDivingOfficer) || !slices.Contains(r, auth.RoleMember) {
		t.Fatalf("granted: %v", r)
	}
	var changes string
	f.app.QueryRowContext(f.ctx, "SELECT changes FROM audit_log WHERE action = ? ORDER BY id DESC LIMIT 1", auth.ActionAccess).Scan(&changes)
	if changes != `{"access":["none","member"],"diving_officer":["false","true"]}` {
		t.Errorf("audit: %s", changes)
	}
	set(auth.AccessMembershipManager, nil) // not mentioned: kept
	if r := roles(); !slices.Contains(r, auth.RoleDivingOfficer) || !slices.Contains(r, auth.RoleMembershipManager) {
		t.Errorf("after a level change: %v", r)
	}
	set(auth.AccessMember, map[auth.Role]bool{auth.RoleDivingOfficer: false})
	if r := roles(); slices.Contains(r, auth.RoleDivingOfficer) {
		t.Errorf("revoked: %v", r)
	}
	set(auth.AccessMember, map[auth.Role]bool{auth.RoleDivingOfficer: true})
	set(auth.AccessNone, nil)
	if r := roles(); len(r) != 0 {
		t.Errorf("no access keeps roles: %v", r)
	}
	if _, err := as.SetAccess(f.ctx, admin, auth.AccessRequest{Email: "alice@example.org", Access: auth.AccessMember,
		Extra: map[auth.Role]bool{auth.RoleAdmin: true}}); err == nil {
		t.Error("admin must not be grantable as an extra role")
	}
	p := &auth.Principal{Roles: []auth.Role{auth.RoleMember, auth.RoleDivingOfficer}}
	if !p.CanManageProgramme("dive") || p.CanManageProgramme("training") || p.Can(auth.PermViewMembers) {
		t.Error("diving officer permissions")
	}
}
