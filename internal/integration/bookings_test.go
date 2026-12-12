package integration

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// TestBookingsAgainstMariaDB runs a trip's bookings on the migrated schema:
// capacity, the ordered wait list, deposits, changing the spaces and what
// a member sees of their own bookings.
func TestBookingsAgainstMariaDB(t *testing.T) {
	f := setup(t)
	ctx := f.ctx
	store := programmes.NewStore(f.app)
	dm := members.Actor{Label: "dm@example.org"}
	now := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

	// Six invented members: five current, one archived.
	ids := map[string]int64{}
	for _, name := range []string{"Ada", "Bea", "Cal", "Dee", "Eli", "Old"} {
		var del any
		if name == "Old" {
			del = now
		}
		res, err := f.app.ExecContext(ctx, `INSERT INTO members (first_name, last_name, email1, deleted_at) VALUES (?, 'Diver', ?, ?)`,
			name, strings.ToLower(name)+"@example.org", del)
		if err != nil {
			t.Fatal(err)
		}
		ids[name], _ = res.LastInsertId()
	}
	p := &programmes.Programme{KindSlug: "dive", Year: 2027, Title: "Dive programme 2027"}
	if _, err := store.CreateProgramme(ctx, dm, p, 0); err != nil {
		t.Fatal(err)
	}
	ev := &programmes.Event{ProgrammeID: p.ID, StartsOn: date(2027, 5, 29), EndsOn: sql.NullTime{Time: date(2027, 5, 31), Valid: true},
		Title: "Hardboat", Location: "Plymouth", Spaces: sql.NullInt64{Int64: 2, Valid: true}, OrganiserMemberID: sql.NullInt64{Int64: ids["Ada"], Valid: true}}
	if err := store.CreateEvent(ctx, dm, ev, true); err != nil {
		t.Fatal(err)
	}
	add := func(who, status string) (*programmes.Booking, error) {
		return store.AddBooking(ctx, dm, ev.ID, ids[who], status, "", now)
	}
	counts := func() (booked, waiting, left int64) {
		t.Helper()
		e, err := store.Event(ctx, ev.ID)
		if err != nil {
			t.Fatal(err)
		}
		return e.Booked, e.Waiting, e.Availability().Left().Int64
	}

	bea, err := add("Bea", programmes.StatusApproved)
	if err != nil || bea.Status != programmes.StatusApproved || bea.MemberName != "Bea Diver" || bea.MemberEmail != "bea@example.org" ||
		!bea.ApprovedAt.Valid || bea.ApprovedBy != "dm@example.org" || bea.Paid() {
		t.Fatalf("add approved: %+v %v", bea, err)
	}
	if _, err := add("Bea", programmes.StatusWaitlist); !errors.Is(err, programmes.ErrAlreadyBooked) {
		t.Errorf("adding twice: %v", err)
	}
	if _, err := add("Old", programmes.StatusApproved); !errors.Is(err, programmes.ErrNoMember) {
		t.Errorf("archived member: %v", err)
	}
	cal, _ := add("Cal", programmes.StatusApproved)
	// Full: a third approval is refused, the wait list is not.
	if _, err := add("Dee", programmes.StatusApproved); !errors.Is(err, programmes.ErrFull) {
		t.Errorf("third approval on two spaces: %v", err)
	}
	if b, w, l := counts(); b != 2 || w != 0 || l != 0 {
		t.Fatalf("counts after a refused booking: %d %d %d", b, w, l)
	}
	dee, err := add("Dee", programmes.StatusWaitlist)
	if err != nil || dee.WaitlistPosition.Int64 != 1 || dee.ApprovedAt.Valid || !dee.WaitlistedAt.Time.Equal(now) {
		t.Fatalf("wait list: %+v %v", dee, err)
	}
	eli, _ := add("Eli", programmes.StatusWaitlist)
	if eli.WaitlistPosition.Int64 != 2 {
		t.Fatalf("second on the wait list: %+v", eli)
	}
	order := func() string {
		t.Helper()
		list, err := store.Bookings(ctx, ev.ID)
		if err != nil {
			t.Fatal(err)
		}
		s := ""
		for _, b := range list {
			s += b.MemberName[:3] + ":" + b.Status[:1]
			if b.WaitlistPosition.Valid {
				s += string(rune('0' + b.WaitlistPosition.Int64))
			}
			s += " "
		}
		return s
	}
	if got := order(); got != "Bea:a Cal:a Dee:w1 Eli:w2 " {
		t.Fatalf("list: %q", got)
	}
	if err := store.MoveWaitlist(ctx, dm, ev.ID, eli.ID, true); err != nil || order() != "Bea:a Cal:a Eli:w1 Dee:w2 " {
		t.Fatalf("move up: %v %q", err, order())
	}
	if err := store.MoveWaitlist(ctx, dm, ev.ID, eli.ID, true); err != nil || order() != "Bea:a Cal:a Eli:w1 Dee:w2 " {
		t.Errorf("moving the first one up changes nothing: %v %q", err, order())
	}
	if err := store.MoveWaitlist(ctx, dm, ev.ID, eli.ID, false); err != nil || order() != "Bea:a Cal:a Dee:w1 Eli:w2 " {
		t.Errorf("move down: %v %q", err, order())
	}
	// Approving from the wait list needs a space.
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, dee.ID, programmes.StatusApproved, now); !errors.Is(err, programmes.ErrFull) {
		t.Errorf("approve when full: %v", err)
	}

	// Deposits: only for approved bookings; the first payment is reported.
	paid := sql.NullTime{Time: date(2027, 1, 9), Valid: true}
	if first, err := store.SetDeposit(ctx, dm, bea.ID, paid, now); err != nil || !first {
		t.Fatalf("deposit: %v %v", first, err)
	}
	if first, err := store.SetDeposit(ctx, dm, bea.ID, paid, now); err != nil || first {
		t.Errorf("same deposit again: %v %v", first, err)
	}
	if _, err := store.SetDeposit(ctx, dm, dee.ID, paid, now); !errors.Is(err, programmes.ErrNotApproved) {
		t.Errorf("deposit on the wait list: %v", err)
	}
	if b, _ := store.Booking(ctx, bea.ID); !b.Paid() || !b.DepositPaidOn.Time.Equal(date(2027, 1, 9)) || b.DepositMarkedBy != "dm@example.org" {
		t.Errorf("paid booking: %+v", b)
	}
	if b, _ := store.Booking(ctx, cal.ID); b.DaysUnpaid(now.AddDate(0, 0, 9)) != 9 {
		t.Errorf("days unpaid: %d", b.DaysUnpaid(now.AddDate(0, 0, 9)))
	}

	// Spaces: never below the approved count; raising them makes room.
	if err := store.SetSpaces(ctx, dm, ev.ID, sql.NullInt64{Int64: 1, Valid: true}); !errors.Is(err, programmes.ErrBelowBooked) {
		t.Errorf("spaces below the bookings: %v", err)
	}
	if err := store.SetSpaces(ctx, dm, ev.ID, sql.NullInt64{Int64: 3, Valid: true}); err != nil {
		t.Fatal(err)
	}
	if b, _ := store.Booking(ctx, bea.ID); b.WaitlistedAt.Valid {
		t.Errorf("an accepted booking has no wait list date: %+v", b)
	}

	// Details: the dive manager's edit changes that field only.
	if err := store.SetDetails(ctx, dm, ev.ID, "Meet at 8am."); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Event(ctx, ev.ID); err != nil || got.Details != "Meet at 8am." || got.Title != ev.Title || got.Spaces.Int64 != 3 {
		t.Errorf("details: %+v %v", got, err)
	}
	if changed, err := store.SetBookingStatus(ctx, dm, ev.ID, dee.ID, programmes.StatusApproved, now); err != nil || !changed || order() != "Bea:a Cal:a Dee:a Eli:w1 " {
		t.Fatalf("approve from the wait list: %v %v %q", changed, err, order())
	}
	if b, w, l := counts(); b != 3 || w != 1 || l != 0 {
		t.Errorf("counts: %d %d %d", b, w, l)
	}

	// The programme form's save goes through the same floor.
	if e, _ := store.Event(ctx, ev.ID); true {
		e.Spaces = sql.NullInt64{Int64: 2, Valid: true}
		if err := store.UpdateEvent(ctx, dm, e); !errors.Is(err, programmes.ErrBelowBooked) {
			t.Errorf("UpdateEvent cutting the spaces below the bookings: %v", err)
		}
	}
	// A booking is only reachable through its own event.
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID+999, bea.ID, programmes.StatusCancelled, now); !errors.Is(err, programmes.ErrNotFound) {
		t.Errorf("status through another event: %v", err)
	}
	if err := store.MoveWaitlist(ctx, dm, ev.ID+999, eli.ID, true); !errors.Is(err, programmes.ErrNotFound) {
		t.Errorf("move through another event: %v", err)
	}

	// Moving a paid member back to the wait list frees the space and
	// keeps the deposit record; cancelling takes them off both lists.
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, bea.ID, programmes.StatusWaitlist, now); err != nil || order() != "Cal:a Dee:a Eli:w1 Bea:w2 " {
		t.Fatalf("back to the wait list: %v %q", err, order())
	}
	// Back on the list at a later moment: that moment is the new "since", and it goes with acceptance.
	later := now.Add(48 * time.Hour)
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, dee.ID, programmes.StatusWaitlist, later); err != nil {
		t.Fatal(err)
	}
	if b, _ := store.Booking(ctx, dee.ID); !b.WaitlistedAt.Time.Equal(later) {
		t.Errorf("wait list date after moving back: %v", b.WaitlistedAt)
	}
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, dee.ID, programmes.StatusApproved, later); err != nil {
		t.Fatal(err)
	}
	if b, _ := store.Booking(ctx, dee.ID); b.WaitlistedAt.Valid {
		t.Errorf("wait list date kept after acceptance: %v", b.WaitlistedAt)
	}
	// The deposit record stays: the club still holds the money.
	if b, _ := store.Booking(ctx, bea.ID); !b.Paid() || b.ApprovedAt.Valid {
		t.Errorf("a wait-listed booking must keep its deposit record and lose its approval: %+v", b)
	}
	if _, err := store.SetDeposit(ctx, dm, bea.ID, sql.NullTime{}, now); err != nil {
		t.Errorf("clearing a deposit recorded by mistake on a wait-listed booking: %v", err)
	}
	if err := store.MarkEmailed(ctx, cal.ID, programmes.EmailApproved, now); err != nil {
		t.Fatal(err)
	}
	if b, _ := store.Booking(ctx, cal.ID); !b.ApprovedEmailAt.Valid || b.PaidEmailAt.Valid {
		t.Errorf("email stamps: %+v", b)
	}
	if v, err := store.Setting(ctx, programmes.SettingPaymentDetails); err != nil || v != "" {
		t.Errorf("unset setting: %q %v", v, err)
	}
	for _, v := range []string{"Sort code 00-00-00", "Sort code 11-11-11\nAccount 12345678"} {
		if err := store.SetSetting(ctx, dm, programmes.SettingPaymentDetails, v); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.Setting(ctx, programmes.SettingPaymentDetails); got != v {
			t.Errorf("setting: %q", got)
		}
	}
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, eli.ID, programmes.StatusCancelled, now); err != nil || order() != "Cal:a Dee:a Bea:w1 Eli:c " {
		t.Fatalf("cancel renumbers the wait list: %v %q", err, order())
	}
	if b, err := add("Eli", programmes.StatusApproved); err != nil || b.ID != eli.ID || order() != "Cal:a Dee:a Eli:a Bea:w1 " {
		t.Fatalf("re-adding a cancelled member reuses the booking: %+v %v %q", b, err, order())
	}
	if err := store.SetSpaces(ctx, dm, ev.ID, sql.NullInt64{}); err != nil {
		t.Errorf("no limit: %v", err)
	}
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, bea.ID, programmes.StatusApproved, now); err != nil {
		t.Errorf("approve without a limit: %v", err)
	}

	// The trip lists: all, and the dive manager's own.
	all, err := store.Trips(ctx, 0, date(2027, 1, 1))
	if err != nil || len(all) != 1 || all[0].KindSlug != "dive" || all[0].Year != 2027 || all[0].Booked != 4 {
		t.Fatalf("trips: %+v %v", all, err)
	}
	if mine, _ := store.Trips(ctx, ids["Ada"], date(2027, 1, 1)); len(mine) != 1 || mine[0].OrganiserOn {
		t.Errorf("the dive manager's trips (she has no place on hers): %+v", mine)
	}
	// The dive manager is on her trip once she has a place, on the wait list too.
	ada, err := store.AddBooking(ctx, dm, ev.ID, ids["Ada"], programmes.StatusWaitlist, "Dive manager", now)
	if err != nil {
		t.Fatal(err)
	}
	if tr, err := store.Trip(ctx, ev.ID); err != nil || !tr.OrganiserOn {
		t.Errorf("the dive manager on the wait list is on the trip: %+v %v", tr, err)
	}
	if _, err := store.SetBookingStatus(ctx, dm, ev.ID, ada.ID, programmes.StatusCancelled, now); err != nil {
		t.Fatal(err)
	}
	if tr, _ := store.Trip(ctx, ev.ID); tr.OrganiserOn {
		t.Error("a cancelled booking is not a place")
	}
	if others, _ := store.Trips(ctx, ids["Bea"], date(2027, 1, 1)); len(others) != 0 {
		t.Errorf("someone else's trips: %+v", others)
	}
	if past, _ := store.Trips(ctx, 0, date(2027, 6, 1)); len(past) != 0 {
		t.Errorf("a trip that is over: %+v", past)
	}
	if on, _ := store.Trips(ctx, 0, date(2027, 5, 31)); len(on) != 1 {
		t.Error("a trip is listed until its last day")
	}

	// A member's own bookings: only once the programme is released.
	if mb, err := store.MemberBookings(ctx, ids["Cal"], date(2027, 1, 1), now); err != nil || len(mb) != 0 {
		t.Fatalf("bookings shown before the release: %+v %v", mb, err)
	}
	if err := store.SetPublished(ctx, dm, p.ID, true, now); err != nil {
		t.Fatal(err)
	}
	mb, err := store.MemberBookings(ctx, ids["Cal"], date(2027, 1, 1), now)
	if err != nil || len(mb) != 1 || mb[0].Status != programmes.StatusApproved || mb[0].Trip.Location != "Plymouth" || mb[0].Trip.OrganiserName != "Ada Diver" {
		t.Fatalf("member bookings: %+v %v", mb, err)
	}
	if err := store.SetEventCancelled(ctx, dm, ev.ID, true, now); err != nil {
		t.Fatal(err)
	}
	if mb, _ := store.MemberBookings(ctx, ids["Cal"], date(2027, 1, 1), now); len(mb) != 0 {
		t.Error("a cancelled trip is not on the member's page")
	}
	if _, err := add("Dee", programmes.StatusWaitlist); !errors.Is(err, programmes.ErrEventClosed) && !errors.Is(err, programmes.ErrAlreadyBooked) {
		t.Errorf("booking on a cancelled trip: %v", err)
	}
	var n int
	f.app.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE entity = 'programme_booking' AND member_id = ?`, ids["Bea"]).Scan(&n)
	if n < 4 {
		t.Errorf("Bea's booking history in the audit log: %d entries", n)
	}
}

// TestLastSpaceIsTakenOnce has many requests accept different members from
// the wait list at the same moment with one space left: exactly one may
// succeed. (Reading the booking before locking the event let several
// through.)
func TestLastSpaceIsTakenOnce(t *testing.T) {
	f := setup(t)
	ctx := f.ctx
	store := programmes.NewStore(f.app)
	dm := members.Actor{Label: "dm@example.org"}
	now := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	p := &programmes.Programme{KindSlug: "dive", Year: 2027, Title: "Dive programme 2027"}
	if _, err := store.CreateProgramme(ctx, dm, p, 0); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 5; round++ {
		ev := &programmes.Event{ProgrammeID: p.ID, StartsOn: time.Date(2027, 5, 1+round, 0, 0, 0, 0, time.UTC), Title: "Race",
			Location: "Round " + strings.Repeat("I", round+1), Spaces: sql.NullInt64{Int64: 1, Valid: true}}
		if err := store.CreateEvent(ctx, dm, ev, false); err != nil {
			t.Fatal(err)
		}
		const n = 8
		var ids, direct []int64
		for i := 0; i < n; i++ {
			res, err := f.app.ExecContext(ctx, `INSERT INTO members (first_name, last_name, email1) VALUES (?, 'Racer', ?)`,
				fmt.Sprintf("R%d-%d", round, i), fmt.Sprintf("r%d-%d@example.org", round, i))
			if err != nil {
				t.Fatal(err)
			}
			id, _ := res.LastInsertId()
			if i%2 == 0 { // half wait on the list and are accepted from it, half are added straight as accepted
				b, err := store.AddBooking(ctx, dm, ev.ID, id, programmes.StatusWaitlist, "", now)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, b.ID)
			} else {
				direct = append(direct, id)
			}
		}
		var wg sync.WaitGroup
		var won, full, other atomic.Int32
		count := func(err error) {
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, programmes.ErrFull):
				full.Add(1)
			default:
				other.Add(1)
				t.Logf("unexpected: %v", err)
			}
		}
		start := make(chan struct{})
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := store.SetBookingStatus(ctx, dm, ev.ID, id, programmes.StatusApproved, now)
				count(err)
			}()
		}
		for _, id := range direct {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := store.AddBooking(ctx, dm, ev.ID, id, programmes.StatusApproved, "", now)
				count(err)
			}()
		}
		close(start)
		wg.Wait()
		e, err := store.Event(ctx, ev.ID)
		if err != nil {
			t.Fatal(err)
		}
		if won.Load() != 1 || full.Load() != n-1 || other.Load() != 0 || e.Booked != 1 {
			t.Fatalf("round %d: %d accepted, %d refused as full, %d other errors; the event has %d accepted on 1 space",
				round, won.Load(), full.Load(), other.Load(), e.Booked)
		}
		// The wait list is still numbered 1..k without gaps or repeats.
		list, _ := store.Bookings(ctx, ev.ID)
		next := int64(1)
		for _, b := range list {
			if b.Status == programmes.StatusWaitlist {
				if b.WaitlistPosition.Int64 != next {
					t.Fatalf("round %d: wait list position %d, want %d", round, b.WaitlistPosition.Int64, next)
				}
				next++
			}
		}
	}
	// A member with bookings cannot be deleted from under them.
	var member int64
	f.app.QueryRowContext(ctx, `SELECT member_id FROM programme_bookings LIMIT 1`).Scan(&member)
	if _, err := f.app.ExecContext(ctx, `DELETE FROM members WHERE id = ?`, member); err == nil {
		t.Error("deleting a member with bookings must be refused")
	}
}
