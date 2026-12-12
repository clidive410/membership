package programmes

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/clidive410/membership/internal/members"
)

// Booking statuses.
const (
	StatusApproved  = "approved"  // on the trip; takes a space, deposit paid or not
	StatusWaitlist  = "waitlist"  // waiting, in WaitlistPosition order
	StatusCancelled = "cancelled" // off the trip; kept for the record
	// StatusRequested is reserved for members asking for a place
	// themselves. Nothing creates it yet.
	StatusRequested = "requested"
)

// Audit actions and entity of bookings.
const (
	ActionBookingAdd     = "booking.add"
	ActionBookingStatus  = "booking.status"
	ActionBookingDeposit = "booking.deposit"
	ActionBookingMove    = "booking.waitlist_move"
	ActionEventSpaces    = "event.spaces"

	entityBooking = "programme_booking"
)

// Booking errors.
var (
	// ErrFull: the event has no space left for another approved booking.
	ErrFull = errors.New("the event is full")
	// ErrAlreadyBooked: the member is already approved or on the wait list.
	ErrAlreadyBooked = errors.New("the member is already on this event")
	// ErrBelowBooked: fewer spaces than approved bookings.
	ErrBelowBooked = errors.New("fewer spaces than approved bookings")
	// ErrNotApproved: a deposit can only be recorded for an approved booking.
	ErrNotApproved = errors.New("the booking is not approved")
	// ErrEventClosed: the event is cancelled.
	ErrEventClosed = errors.New("the event is cancelled")
	// ErrNoMember: the member does not exist or is archived.
	ErrNoMember = errors.New("no such current member")
)

// Booking is one member on one event.
type Booking struct {
	ID       int64
	EventID  int64
	MemberID int64
	// MemberName and MemberEmail are read-only, joined from members.
	MemberName, MemberEmail string
	// The member's Clidive expiry, BSAC number and BSAC renewal date
	// (read-only), for the Booking Policy's rule that a place needs paid-up
	// Clidive and BSAC membership.
	MembershipExpiry sql.NullTime
	BSACMemberID     string
	BSACRenewalDue   sql.NullTime
	Status           string
	WaitlistPosition sql.NullInt64
	// WaitlistedAt is when the booking was last put on the wait list.
	WaitlistedAt    sql.NullTime
	Note            string
	ApprovedAt      sql.NullTime
	ApprovedBy      string
	DepositPaidOn   sql.NullTime
	DepositMarkedAt sql.NullTime
	DepositMarkedBy string
	// When the "you are approved", "deposit received" and "you are on the
	// wait list" emails were last sent for this booking.
	ApprovedEmailAt, PaidEmailAt, WaitlistEmailAt sql.NullTime
	CreatedAt                                     time.Time
}

// MembershipIssues says what stands between the member and the Booking
// Policy's "fully paid up member of Clidive and BSAC" on the event's last
// day: nothing when both memberships run that long. A missing date is not
// reported, because the dates are not kept for every member.
func (b Booking) MembershipIssues(lastDay time.Time) []string {
	var out []string
	if b.MembershipExpiry.Valid && b.MembershipExpiry.Time.Before(lastDay) {
		out = append(out, "Clidive membership ends "+b.MembershipExpiry.Time.Format("2 Jan 2006"))
	}
	if b.BSACMemberID == "" {
		out = append(out, "no BSAC number on record")
	} else if b.BSACRenewalDue.Valid && b.BSACRenewalDue.Time.Before(lastDay) {
		out = append(out, "BSAC renewal due "+b.BSACRenewalDue.Time.Format("2 Jan 2006"))
	}
	return out
}

// Paid reports whether the deposit has been recorded.
func (b Booking) Paid() bool { return b.DepositPaidOn.Valid }

// DaysUnpaid is the number of whole days an approved booking has waited
// for its deposit, 0 when paid or not approved.
func (b Booking) DaysUnpaid(now time.Time) int {
	if b.Status != StatusApproved || b.Paid() || !b.ApprovedAt.Valid {
		return 0
	}
	return max(int(now.Sub(b.ApprovedAt.Time).Hours()/24), 0)
}

const bookingCols = `b.id, b.event_id, b.member_id, COALESCE(TRIM(CONCAT(m.first_name, ' ', m.last_name)), ''), COALESCE(m.email1, ''),
	b.status, b.waitlist_position, b.waitlisted_at, b.note, b.approved_at, b.approved_by, b.deposit_paid_on, b.deposit_marked_at, b.deposit_marked_by, b.created_at,
	b.approved_email_at, b.paid_email_at, b.waitlist_email_at, m.membership_expiry, m.bsac_member_id, m.bsac_renewal_due`

const bookingFrom = ` FROM programme_bookings b JOIN members m ON m.id = b.member_id`

func scanBooking(sc scanner) (Booking, error) {
	var b Booking
	err := sc.Scan(&b.ID, &b.EventID, &b.MemberID, &b.MemberName, &b.MemberEmail, &b.Status, &b.WaitlistPosition, &b.WaitlistedAt, &b.Note,
		&b.ApprovedAt, &b.ApprovedBy, &b.DepositPaidOn, &b.DepositMarkedAt, &b.DepositMarkedBy, &b.CreatedAt,
		&b.ApprovedEmailAt, &b.PaidEmailAt, &b.WaitlistEmailAt, &b.MembershipExpiry, &b.BSACMemberID, &b.BSACRenewalDue)
	return b, err
}

// Bookings lists an event's bookings: approved by name, then the wait
// list in its order, then cancelled by name.
func (s *Store) Bookings(ctx context.Context, eventID int64) ([]Booking, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+bookingCols+bookingFrom+` WHERE b.event_id = ?
		ORDER BY FIELD(b.status, 'approved', 'waitlist', 'requested', 'cancelled'), b.waitlist_position, m.first_name, m.last_name, b.id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func getBooking(ctx context.Context, q querier, id int64, lock string) (*Booking, error) {
	b, err := scanBooking(q.QueryRowContext(ctx, `SELECT `+bookingCols+bookingFrom+` WHERE b.id = ?`+lock, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &b, err
}

// Booking returns one booking, or ErrNotFound.
func (s *Store) Booking(ctx context.Context, id int64) (*Booking, error) {
	return getBooking(ctx, s.DB, id, "")
}

// lockEvent reads the event FOR UPDATE, so that concurrent changes to its
// bookings and spaces are decided one after the other, and returns it with
// its current counts.
func lockEvent(ctx context.Context, tx *sql.Tx, id int64) (*Event, error) {
	var locked int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM programme_events WHERE id = ? FOR UPDATE`, id).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	return getEvent(ctx, tx, id, "")
}

// nextWaitlistPosition is the position after the event's last one.
func nextWaitlistPosition(ctx context.Context, tx *sql.Tx, eventID int64) (int64, error) {
	var n sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT MAX(waitlist_position) FROM programme_bookings WHERE event_id = ? AND status = 'waitlist'`, eventID).Scan(&n)
	return n.Int64 + 1, err
}

// renumberWaitlist closes the gaps in an event's wait list.
func renumberWaitlist(ctx context.Context, tx *sql.Tx, eventID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM programme_bookings WHERE event_id = ? AND status = 'waitlist' ORDER BY waitlist_position, id`, eventID)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE programme_bookings SET waitlist_position = ? WHERE id = ?`, i+1, id); err != nil {
			return err
		}
	}
	return nil
}

// setStatus moves a locked event's booking to a status, keeping the
// approval stamp and the wait list consistent. A recorded deposit stays on
// the booking whatever happens to it: under the Booking Policy a member who
// pulls out normally loses the deposit, so the club still holds the money
// and the record must say so.
func setStatus(ctx context.Context, tx *sql.Tx, e *Event, bookingID int64, from, to string, a members.Actor, now time.Time) error {
	if to == StatusApproved && from != StatusApproved {
		if av := e.Availability(); av.Full() {
			return ErrFull
		}
	}
	var err error
	switch to {
	case StatusApproved:
		_, err = tx.ExecContext(ctx, `UPDATE programme_bookings SET status = 'approved', waitlist_position = NULL, waitlisted_at = NULL, approved_at = ?, approved_by = ? WHERE id = ?`,
			now.UTC(), a.Label, bookingID)
	case StatusWaitlist:
		var pos int64
		if pos, err = nextWaitlistPosition(ctx, tx, e.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE programme_bookings SET status = 'waitlist', waitlist_position = ?, waitlisted_at = ?, approved_at = NULL, approved_by = '' WHERE id = ?`,
			pos, now.UTC(), bookingID)
	case StatusCancelled:
		_, err = tx.ExecContext(ctx, `UPDATE programme_bookings SET status = 'cancelled', waitlist_position = NULL, waitlisted_at = NULL, approved_at = NULL, approved_by = '' WHERE id = ?`,
			bookingID)
	default:
		return errors.New("unknown booking status " + strconv.Quote(to))
	}
	if err != nil {
		return err
	}
	if from == StatusWaitlist && to != StatusWaitlist {
		return renumberWaitlist(ctx, tx, e.ID)
	}
	return nil
}

// AddBooking puts a current member on an event, approved or on the wait
// list (status). A member who was cancelled earlier is put back. Errors:
// ErrNoMember, ErrEventClosed, ErrAlreadyBooked, and ErrFull when approving
// would exceed the spaces.
func (s *Store) AddBooking(ctx context.Context, a members.Actor, eventID, memberID int64, status, note string, now time.Time) (*Booking, error) {
	if status != StatusApproved && status != StatusWaitlist {
		return nil, errors.New("a booking is added as approved or waitlist")
	}
	var id int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		e, err := lockEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if e.Cancelled() {
			return ErrEventClosed
		}
		var current bool
		err = tx.QueryRowContext(ctx, `SELECT deleted_at IS NULL FROM members WHERE id = ?`, memberID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !current) {
			return ErrNoMember
		} else if err != nil {
			return err
		}
		var old string
		err = tx.QueryRowContext(ctx, `SELECT id, status FROM programme_bookings WHERE event_id = ? AND member_id = ? FOR UPDATE`, eventID, memberID).Scan(&id, &old)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// A placeholder row in the "cancelled" state, moved to its status below.
			res, err := tx.ExecContext(ctx, `INSERT INTO programme_bookings (event_id, member_id, status, note) VALUES (?, ?, 'cancelled', ?)`, eventID, memberID, note)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		case err != nil:
			return err
		case old != StatusCancelled:
			return ErrAlreadyBooked
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE programme_bookings SET note = ? WHERE id = ?`, note, id); err != nil {
				return err
			}
		}
		if err := setStatus(ctx, tx, e, id, StatusCancelled, status, a, now); err != nil {
			return err
		}
		return members.WriteAudit(ctx, tx, a, ActionBookingAdd, memberID, entityBooking, id, map[string]any{"event": eventID, "status": status})
	})
	if err != nil {
		return nil, err
	}
	return s.Booking(ctx, id)
}

// lockBooking locks the event and then the booking, which must belong to
// it (ErrNotFound otherwise). The event lock comes first and is the
// transaction's first statement: every change to an event's bookings waits
// for it, and what is read afterwards (the counts, the wait list) is what the
// previous holder committed. Reading anything before the lock would fix the
// transaction's view too early and let two requests take the last space.
func lockBooking(ctx context.Context, tx *sql.Tx, eventID, bookingID int64) (*Event, *Booking, error) {
	e, err := lockEvent(ctx, tx, eventID)
	if err != nil {
		return nil, nil, err
	}
	b, err := getBooking(ctx, tx, bookingID, " FOR UPDATE")
	if err != nil {
		return nil, nil, err
	}
	if b.EventID != eventID {
		return nil, nil, ErrNotFound
	}
	return e, b, nil
}

// SetBookingStatus approves a booking of the event, moves it (back) to the
// end of the wait list or cancels it. Errors: ErrNotFound when the booking
// is not on this event, ErrFull when approving would exceed the spaces,
// ErrEventClosed, and ErrNoMember when a cancelled booking of a member who
// has been archived since is brought back. It reports whether anything
// changed.
func (s *Store) SetBookingStatus(ctx context.Context, a members.Actor, eventID, bookingID int64, status string, now time.Time) (bool, error) {
	changed := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		e, b, err := lockBooking(ctx, tx, eventID, bookingID)
		if err != nil {
			return err
		}
		if b.Status == status {
			return nil
		}
		if e.Cancelled() && status != StatusCancelled {
			return ErrEventClosed
		}
		if b.Status == StatusCancelled {
			var current bool
			if err := tx.QueryRowContext(ctx, `SELECT deleted_at IS NULL FROM members WHERE id = ?`, b.MemberID).Scan(&current); err != nil {
				return err
			}
			if !current {
				return ErrNoMember
			}
		}
		if err := setStatus(ctx, tx, e, b.ID, b.Status, status, a, now); err != nil {
			return err
		}
		changed = true
		return members.WriteAudit(ctx, tx, a, ActionBookingStatus, b.MemberID, entityBooking, b.ID,
			members.Changes{"status": {b.Status, status}})
	})
	return changed, err
}

// MoveWaitlist moves a wait-listed booking of the event one place up or
// down. ErrNotFound when the booking is not on this event.
func (s *Store) MoveWaitlist(ctx context.Context, a members.Actor, eventID, bookingID int64, up bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := lockBooking(ctx, tx, eventID, bookingID); err != nil {
			return err
		}
		if err := renumberWaitlist(ctx, tx, eventID); err != nil {
			return err
		}
		b, err := getBooking(ctx, tx, bookingID, "")
		if err != nil {
			return err
		}
		if b.Status != StatusWaitlist {
			return nil
		}
		pos, other := b.WaitlistPosition.Int64, b.WaitlistPosition.Int64+1
		if up {
			other = pos - 1
		}
		res, err := tx.ExecContext(ctx, `UPDATE programme_bookings SET waitlist_position = ? WHERE event_id = ? AND status = 'waitlist' AND waitlist_position = ?`,
			pos, b.EventID, other)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err // already first or last
		}
		if _, err := tx.ExecContext(ctx, `UPDATE programme_bookings SET waitlist_position = ? WHERE id = ?`, other, b.ID); err != nil {
			return err
		}
		return members.WriteAudit(ctx, tx, a, ActionBookingMove, b.MemberID, entityBooking, b.ID,
			members.Changes{"waitlist_position": {strconv.FormatInt(pos, 10), strconv.FormatInt(other, 10)}})
	})
}

// SetDeposit records the date an approved booking's deposit was paid
// (ErrNotApproved for any other booking), or clears the record (paidOn
// NULL, any booking: a mistake must be correctable wherever the booking
// has gone since). It reports whether the booking went from unpaid to paid.
func (s *Store) SetDeposit(ctx context.Context, a members.Actor, bookingID int64, paidOn sql.NullTime, now time.Time) (bool, error) {
	nowPaid := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		b, err := getBooking(ctx, tx, bookingID, " FOR UPDATE")
		if err != nil {
			return err
		}
		if b.Status != StatusApproved && paidOn.Valid {
			return ErrNotApproved
		}
		before, after := members.FormatDate(b.DepositPaidOn), members.FormatDate(paidOn)
		if before == after {
			return nil
		}
		if paidOn.Valid {
			_, err = tx.ExecContext(ctx, `UPDATE programme_bookings SET deposit_paid_on = ?, deposit_marked_at = ?, deposit_marked_by = ? WHERE id = ?`,
				paidOn.Time, now.UTC(), a.Label, b.ID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE programme_bookings SET deposit_paid_on = NULL, deposit_marked_at = NULL, deposit_marked_by = '' WHERE id = ?`, b.ID)
		}
		if err != nil {
			return err
		}
		nowPaid = paidOn.Valid && !b.DepositPaidOn.Valid
		return members.WriteAudit(ctx, tx, a, ActionBookingDeposit, b.MemberID, entityBooking, b.ID,
			members.Changes{"deposit_paid_on": {before, after}})
	})
	return nowPaid, err
}

// SetSpaces changes an event's number of spaces (NULL: no limit).
// ErrBelowBooked when it would be fewer than the approved bookings.
func (s *Store) SetSpaces(ctx context.Context, a members.Actor, eventID int64, spaces sql.NullInt64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		e, err := lockEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if spaces.Valid && spaces.Int64 < e.Booked {
			return ErrBelowBooked
		}
		before, after := nullInt(e.Spaces), nullInt(spaces)
		if before == after {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE programme_events SET spaces = ? WHERE id = ?`, spaces, eventID); err != nil {
			return err
		}
		return audit(ctx, tx, a, ActionEventSpaces, entityEvent, eventID, members.Changes{"spaces": {before, after}})
	})
}

// SetDetails changes an event's details text, the one programme field its
// organiser may edit. The caller validates the length (MaxDetailsLen).
func (s *Store) SetDetails(ctx context.Context, a members.Actor, eventID int64, details string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		e, err := lockEvent(ctx, tx, eventID)
		if err != nil {
			return err
		}
		if e.Details == details {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE programme_events SET details = ? WHERE id = ?`, details, eventID); err != nil {
			return err
		}
		return audit(ctx, tx, a, ActionEventUpdate, entityEvent, eventID, members.Changes{"details": {e.Details, details}})
	})
}

// Trip is an event with what a list of trips needs from its programme.
type Trip struct {
	Event
	KindSlug string
	Year     int
	// OrganiserOn reports whether the organiser has a place on the event,
	// accepted or on the wait list. Being its organiser does not give one.
	OrganiserOn bool
}

const tripSelect = `SELECT ` + eventCols + `, p.kind_slug, p.year,
	EXISTS (SELECT 1 FROM programme_bookings b WHERE b.event_id = e.id AND b.member_id = e.organiser_member_id AND b.status IN ('approved', 'waitlist'))` + eventFrom + `
	JOIN programmes p ON p.id = e.programme_id JOIN programme_kinds k ON k.slug = p.kind_slug`

func scanTrip(sc scanner) (Trip, error) {
	var (
		e Event
		t Trip
	)
	err := sc.Scan(&e.ID, &e.ProgrammeID, &e.StartsOn, &e.EndsOn, &e.Title, &e.Location, &e.Grade, &e.Spaces, &e.Cost, &e.Deposit,
		&e.CostNote, &e.DepositCode, &e.Details, &e.StatusNote, &e.OrganiserMemberID, &e.OrganiserName, &e.OrganiserEmail,
		&e.CancelledAt, &e.CreatedAt, &e.UpdatedAt, &e.Booked, &e.Waiting, &t.KindSlug, &t.Year, &t.OrganiserOn)
	t.Event = e
	return t, err
}

// Trips lists the events that take bookings and are not cancelled, from
// the given day on (by their last day), soonest first. With organiser
// non-zero, only that member's events.
func (s *Store) Trips(ctx context.Context, organiserMemberID int64, from time.Time) ([]Trip, error) {
	q := tripSelect + ` WHERE k.uses_bookings AND e.cancelled_at IS NULL AND COALESCE(e.ends_on, e.starts_on) >= ?`
	args := []any{from.Format(members.DateLayout)}
	if organiserMemberID != 0 {
		q += ` AND e.organiser_member_id = ?`
		args = append(args, organiserMemberID)
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY e.starts_on, e.ends_on, e.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Trip
	for rows.Next() {
		t, err := scanTrip(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Trip returns one event with its programme's kind and year, or ErrNotFound.
func (s *Store) Trip(ctx context.Context, eventID int64) (*Trip, error) {
	t, err := scanTrip(s.DB.QueryRowContext(ctx, tripSelect+` WHERE e.id = ?`, eventID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &t, err
}

// MemberBooking is a member's booking with its trip, for their own page.
type MemberBooking struct {
	Booking
	Trip Trip
}

// MemberBookings lists a member's approved and wait-listed bookings on
// events that are not cancelled and not over on the given day, soonest
// first, in released programmes only: a member must not learn of a trip
// from their own page before the programme is out.
func (s *Store) MemberBookings(ctx context.Context, memberID int64, from, now time.Time) ([]MemberBooking, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT b.id FROM programme_bookings b
		JOIN programme_events e ON e.id = b.event_id JOIN programmes p ON p.id = e.programme_id
		WHERE b.member_id = ? AND b.status IN ('approved', 'waitlist') AND e.cancelled_at IS NULL
			AND COALESCE(e.ends_on, e.starts_on) >= ? AND (p.published_at IS NOT NULL OR p.publish_at <= ?)
		ORDER BY e.starts_on, e.id`, memberID, from.Format(members.DateLayout), now.UTC())
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []MemberBooking
	for _, id := range ids {
		b, err := s.Booking(ctx, id)
		if err != nil {
			return nil, err
		}
		t, err := s.Trip(ctx, b.EventID)
		if err != nil {
			return nil, err
		}
		out = append(out, MemberBooking{Booking: *b, Trip: *t})
	}
	return out, nil
}

// The emails a booking can cause.
const (
	EmailApproved = "approved" // accepted on the trip, please pay the deposit
	EmailPaid     = "paid"     // deposit received, place confirmed
	EmailWaitlist = "waitlist" // on the wait list, no place yet
)

// MarkEmailed records that one of the booking's emails was sent now.
func (s *Store) MarkEmailed(ctx context.Context, bookingID int64, which string, now time.Time) error {
	col := map[string]string{EmailApproved: "approved_email_at", EmailPaid: "paid_email_at", EmailWaitlist: "waitlist_email_at"}[which]
	if col == "" {
		return errors.New("unknown booking email " + strconv.Quote(which))
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE programme_bookings SET `+col+` = ? WHERE id = ?`, now.UTC(), bookingID)
	return err
}

// Settings (the settings table).
const (
	// SettingPaymentDetails is how to pay the club (bank details), quoted
	// in the email that asks for a deposit.
	SettingPaymentDetails = "payment_details"
	// SettingTreasurerEmail is the address that also gets a member's reply
	// to that email ("I have paid"), next to the dive manager.
	SettingTreasurerEmail = "treasurer_email"
	// SettingAcceptedNotes is the general information at the end of that
	// email (what the estimate covers, extra costs, commitment). Empty: a
	// standard text.
	SettingAcceptedNotes = "accepted_notes"

	ActionSetting = "setting.update"
)

// Setting returns a setting's value, "" when it was never set.
func (s *Store) Setting(ctx context.Context, name string) (string, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT value FROM settings WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSetting stores a setting. The audit entry records that it changed,
// not the text.
func (s *Store) SetSetting(ctx context.Context, a members.Actor, name, value string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (name, value, updated_by) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE value = VALUES(value), updated_by = VALUES(updated_by)`, name, value, a.Label); err != nil {
			return err
		}
		return audit(ctx, tx, a, ActionSetting, "setting", 0, map[string]string{"name": name})
	})
}
