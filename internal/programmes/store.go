package programmes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/clidive410/membership/internal/members"
)

// Audit actions (audit_log.action) and entities.
const (
	ActionProgrammeCreate    = "programme.create"
	ActionProgrammeUpdate    = "programme.update"
	ActionProgrammePublish   = "programme.publish"
	ActionProgrammeUnpublish = "programme.unpublish"
	ActionEventCreate        = "event.create"
	ActionEventUpdate        = "event.update"
	ActionEventCancel        = "event.cancel"
	ActionEventRestore       = "event.restore"

	entityProgramme = "programme"
	entityEvent     = "programme_event"
)

// Store is the MariaDB repository of programmes and events. Every mutation
// writes an audit_log row in the same transaction.
type Store struct{ DB *sql.DB }

// NewStore returns a Store on db.
func NewStore(db *sql.DB) *Store { return &Store{DB: db} }

type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type scanner interface{ Scan(...any) error }

func (s *Store) inTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func audit(ctx context.Context, q querier, a members.Actor, action, entity string, id int64, changes any) error {
	return members.WriteAudit(ctx, q, a, action, 0, entity, id, changes)
}

// duplicateKey reports whether err is a unique-key violation (MariaDB 1062).
func duplicateKey(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

const kindCols = `slug, name, event_label, organiser_label, page_url, uses_grade, uses_bookings, uses_deposit, uses_checks`

func scanKind(sc scanner) (Kind, error) {
	var k Kind
	err := sc.Scan(&k.Slug, &k.Name, &k.EventLabel, &k.OrganiserLabel, &k.PageURL, &k.UsesGrade, &k.UsesBookings, &k.UsesDeposit, &k.UsesChecks)
	return k, err
}

// Kinds lists the kinds of programme in their display order.
func (s *Store) Kinds(ctx context.Context) ([]Kind, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+kindCols+` FROM programme_kinds ORDER BY sort_order, slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Kind
	for rows.Next() {
		k, err := scanKind(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Kind returns one kind, or ErrNotFound.
func (s *Store) Kind(ctx context.Context, slug string) (*Kind, error) {
	k, err := scanKind(s.DB.QueryRowContext(ctx, `SELECT `+kindCols+` FROM programme_kinds WHERE slug = ?`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &k, err
}

const programmeCols = `p.id, p.kind_slug, p.year, p.title, p.intro, p.members_notes, p.publish_at, p.published_at, p.created_at, p.updated_at`

func scanProgramme(sc scanner, extra ...any) (Programme, error) {
	var p Programme
	err := sc.Scan(append([]any{&p.ID, &p.KindSlug, &p.Year, &p.Title, &p.Intro, &p.MembersNotes, &p.PublishAt, &p.PublishedAt,
		&p.CreatedAt, &p.UpdatedAt}, extra...)...)
	return p, err
}

// Summary is a programme with the number of its events that are not cancelled.
type Summary struct {
	Programme
	Events int
}

// ListProgrammes lists every programme, newest year first, kinds in their
// display order.
func (s *Store) ListProgrammes(ctx context.Context) ([]Summary, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+programmeCols+`,
			(SELECT COUNT(*) FROM programme_events e WHERE e.programme_id = p.id AND e.cancelled_at IS NULL)
		FROM programmes p JOIN programme_kinds k ON k.slug = p.kind_slug
		ORDER BY p.year DESC, k.sort_order, k.slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Summary
	for rows.Next() {
		var n int
		p, err := scanProgramme(rows, &n)
		if err != nil {
			return nil, err
		}
		out = append(out, Summary{Programme: p, Events: n})
	}
	return out, rows.Err()
}

func getProgramme(ctx context.Context, q querier, where string, args ...any) (*Programme, error) {
	p, err := scanProgramme(q.QueryRowContext(ctx, `SELECT `+programmeCols+` FROM programmes p WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &p, err
}

// Programme returns the programme of a kind and year, released or not, or
// ErrNotFound.
func (s *Store) Programme(ctx context.Context, kind string, year int) (*Programme, error) {
	return getProgramme(ctx, s.DB, "p.kind_slug = ? AND p.year = ?", kind, year)
}

// LatestReleased returns the kind's released programme with the highest
// year at the given time, or ErrNotFound when none is released.
func (s *Store) LatestReleased(ctx context.Context, kind string, now time.Time) (*Programme, error) {
	return getProgramme(ctx, s.DB, `p.kind_slug = ? AND (p.published_at IS NOT NULL OR p.publish_at <= ?)
		ORDER BY p.year DESC LIMIT 1`, kind, now.UTC())
}

// CreateProgramme inserts p (ErrExists when the kind already has that
// year). With copyFromYear non-zero it also copies that year's events of
// the same kind which are not cancelled (see Event.CopyForYear); the new
// programme is never released. It returns the number of events copied.
func (s *Store) CreateProgramme(ctx context.Context, a members.Actor, p *Programme, copyFromYear int) (int, error) {
	copied := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO programmes (kind_slug, year, title, intro, members_notes) VALUES (?, ?, ?, ?, ?)`,
			p.KindSlug, p.Year, p.Title, p.Intro, p.MembersNotes)
		if duplicateKey(err) {
			return ErrExists
		} else if err != nil {
			return err
		}
		if p.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		changes := map[string]any{"kind": p.KindSlug, "year": p.Year}
		if copyFromYear != 0 {
			src, err := getProgramme(ctx, tx, "p.kind_slug = ? AND p.year = ?", p.KindSlug, copyFromYear)
			if err != nil {
				return fmt.Errorf("programme to copy from: %w", err)
			}
			events, err := listEvents(ctx, tx, src.ID)
			if err != nil {
				return err
			}
			for i := range events {
				if events[i].Cancelled() {
					continue
				}
				c := events[i].CopyForYear(src.Year, p.Year)
				c.ProgrammeID = p.ID
				if c.DepositCode != "" {
					if taken, err := codeTaken(ctx, tx, c.DepositCode, 0); err != nil {
						return err
					} else if taken {
						c.DepositCode = ""
					}
				}
				if err := insertEvent(ctx, tx, &c); err != nil {
					return err
				}
				copied++
			}
			changes["copied_from"], changes["events"] = copyFromYear, copied
		}
		return audit(ctx, tx, a, ActionProgrammeCreate, entityProgramme, p.ID, changes)
	})
	return copied, err
}

func fmtTime(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.UTC().Format(time.RFC3339)
}

// UpdateProgramme saves the title, texts and timed release of p (by ID).
func (s *Store) UpdateProgramme(ctx context.Context, a members.Actor, p *Programme) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := getProgramme(ctx, tx, "p.id = ? FOR UPDATE", p.ID)
		if err != nil {
			return err
		}
		changes := members.Changes{}
		for _, f := range [][3]string{{"title", old.Title, p.Title}, {"intro", old.Intro, p.Intro},
			{"members_notes", old.MembersNotes, p.MembersNotes}, {"publish_at", fmtTime(old.PublishAt), fmtTime(p.PublishAt)}} {
			if f[1] != f[2] {
				changes[f[0]] = [2]string{f[1], f[2]}
			}
		}
		if len(changes) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE programmes SET title = ?, intro = ?, members_notes = ?, publish_at = ? WHERE id = ?`,
			p.Title, p.Intro, p.MembersNotes, p.PublishAt, p.ID); err != nil {
			return err
		}
		return audit(ctx, tx, a, ActionProgrammeUpdate, entityProgramme, p.ID, changes)
	})
}

// SetPublished releases the programme now (publish) or withdraws it,
// which also clears the timed release so that it stays withdrawn.
func (s *Store) SetPublished(ctx context.Context, a members.Actor, id int64, publish bool, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := getProgramme(ctx, tx, "p.id = ? FOR UPDATE", id); err != nil {
			return err
		}
		q, action := `UPDATE programmes SET published_at = NULL, publish_at = NULL WHERE id = ?`, ActionProgrammeUnpublish
		args := []any{id}
		if publish {
			q, action = `UPDATE programmes SET published_at = ? WHERE id = ?`, ActionProgrammePublish
			args = []any{now.UTC(), id}
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
		return audit(ctx, tx, a, action, entityProgramme, id, nil)
	})
}

const eventCols = `e.id, e.programme_id, e.starts_on, e.ends_on, e.title, e.location, COALESCE(e.grade, ''), e.spaces, e.cost, e.deposit,
	e.cost_note, COALESCE(e.deposit_code, ''), e.details, e.status_note, e.organiser_member_id,
	COALESCE(TRIM(CONCAT(m.first_name, ' ', m.last_name)), ''), COALESCE(m.email1, ''), e.cancelled_at, e.created_at, e.updated_at,
	(SELECT COUNT(*) FROM programme_bookings b WHERE b.event_id = e.id AND b.status = 'approved'),
	(SELECT COUNT(*) FROM programme_bookings b WHERE b.event_id = e.id AND b.status = 'waitlist')`

const eventFrom = ` FROM programme_events e LEFT JOIN members m ON m.id = e.organiser_member_id`

func scanEvent(sc scanner) (Event, error) {
	var e Event
	err := sc.Scan(&e.ID, &e.ProgrammeID, &e.StartsOn, &e.EndsOn, &e.Title, &e.Location, &e.Grade, &e.Spaces, &e.Cost, &e.Deposit,
		&e.CostNote, &e.DepositCode, &e.Details, &e.StatusNote, &e.OrganiserMemberID, &e.OrganiserName, &e.OrganiserEmail,
		&e.CancelledAt, &e.CreatedAt, &e.UpdatedAt, &e.Booked, &e.Waiting)
	return e, err
}

func listEvents(ctx context.Context, q querier, programmeID int64) ([]Event, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+eventCols+eventFrom+` WHERE e.programme_id = ? ORDER BY e.starts_on, e.ends_on, e.id`, programmeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Events lists a programme's events by date, cancelled ones included.
func (s *Store) Events(ctx context.Context, programmeID int64) ([]Event, error) {
	return listEvents(ctx, s.DB, programmeID)
}

func getEvent(ctx context.Context, q querier, id int64, lock string) (*Event, error) {
	e, err := scanEvent(q.QueryRowContext(ctx, `SELECT `+eventCols+eventFrom+` WHERE e.id = ?`+lock, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &e, err
}

// Event returns one event, or ErrNotFound.
func (s *Store) Event(ctx context.Context, id int64) (*Event, error) {
	return getEvent(ctx, s.DB, id, "")
}

func nullStr(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func codeTaken(ctx context.Context, q querier, code string, exceptID int64) (bool, error) {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT id FROM programme_events WHERE deposit_code = ? AND id <> ?`, code, exceptID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func insertEvent(ctx context.Context, tx *sql.Tx, e *Event) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO programme_events (programme_id, starts_on, ends_on, title, location, grade, spaces, cost,
			deposit, cost_note, deposit_code, details, status_note, organiser_member_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ProgrammeID, e.StartsOn, e.EndsOn, e.Title, e.Location, nullStr(e.Grade), e.Spaces, e.Cost, e.Deposit, e.CostNote,
		nullStr(e.DepositCode), e.Details, e.StatusNote, e.OrganiserMemberID)
	if duplicateKey(err) {
		return ErrCodeTaken
	} else if err != nil {
		return err
	}
	e.ID, err = res.LastInsertId()
	return err
}

// freeCode returns base, or base with a digit appended, whichever no
// event uses yet ("" when base is empty or nothing is free).
func freeCode(ctx context.Context, q querier, base string) (string, error) {
	if base == "" {
		return "", nil
	}
	for i := 1; i <= 9; i++ {
		code := base
		if i > 1 {
			code += strconv.Itoa(i)
		}
		taken, err := codeTaken(ctx, q, code, 0)
		if err != nil || !taken {
			return code, err
		}
	}
	return "", nil
}

// CreateEvent inserts e into its programme (e.ProgrammeID). With
// suggestCode and an empty deposit code, a free one is derived from the
// programme's year and the location (or the title). ErrCodeTaken when the
// given code is in use.
func (s *Store) CreateEvent(ctx context.Context, a members.Actor, e *Event, suggestCode bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := getProgramme(ctx, tx, "p.id = ?", e.ProgrammeID)
		if err != nil {
			return err
		}
		if suggestCode && e.DepositCode == "" {
			base := SuggestCode(p.Year, e.Location)
			if base == "" {
				base = SuggestCode(p.Year, e.Title)
			}
			if e.DepositCode, err = freeCode(ctx, tx, base); err != nil {
				return err
			}
		}
		if err := insertEvent(ctx, tx, e); err != nil {
			return err
		}
		return audit(ctx, tx, a, ActionEventCreate, entityEvent, e.ID, map[string]any{
			"programme": p.ID, "starts_on": e.StartsOn.Format(members.DateLayout), "title": e.Title, "location": e.Location})
	})
}

func nullInt(n sql.NullInt64) string {
	if !n.Valid {
		return ""
	}
	return strconv.FormatInt(n.Int64, 10)
}

// auditFields flattens an event for the audit diff.
func (e *Event) auditFields() [][2]string {
	return [][2]string{
		{"starts_on", e.StartsOn.Format(members.DateLayout)}, {"ends_on", members.FormatDate(e.EndsOn)},
		{"title", e.Title}, {"location", e.Location}, {"grade", e.Grade}, {"spaces", nullInt(e.Spaces)},
		{"cost", e.Cost.String()}, {"deposit", e.Deposit.String()}, {"cost_note", e.CostNote},
		{"deposit_code", e.DepositCode}, {"details", e.Details}, {"status_note", e.StatusNote},
		{"organiser_member_id", nullInt(e.OrganiserMemberID)},
	}
}

// UpdateEvent saves e (by ID; the programme cannot change). ErrCodeTaken
// when another event uses the deposit code, ErrBelowBooked when the spaces
// would be fewer than the bookings already accepted.
func (s *Store) UpdateEvent(ctx context.Context, a members.Actor, e *Event) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := getEvent(ctx, tx, e.ID, " FOR UPDATE")
		if err != nil {
			return err
		}
		if e.Spaces.Valid && e.Spaces.Int64 < old.Booked {
			return ErrBelowBooked
		}
		changes := members.Changes{}
		before, after := old.auditFields(), e.auditFields()
		for i := range before {
			if before[i][1] != after[i][1] {
				changes[before[i][0]] = [2]string{before[i][1], after[i][1]}
			}
		}
		if len(changes) == 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE programme_events SET starts_on = ?, ends_on = ?, title = ?, location = ?, grade = ?, spaces = ?,
				cost = ?, deposit = ?, cost_note = ?, deposit_code = ?, details = ?, status_note = ?, organiser_member_id = ? WHERE id = ?`,
			e.StartsOn, e.EndsOn, e.Title, e.Location, nullStr(e.Grade), e.Spaces, e.Cost, e.Deposit, e.CostNote,
			nullStr(e.DepositCode), e.Details, e.StatusNote, e.OrganiserMemberID, e.ID)
		if duplicateKey(err) {
			return ErrCodeTaken
		} else if err != nil {
			return err
		}
		return audit(ctx, tx, a, ActionEventUpdate, entityEvent, e.ID, changes)
	})
}

// SetEventCancelled cancels or restores an event. A cancelled event stays
// on the programme, marked as cancelled.
func (s *Store) SetEventCancelled(ctx context.Context, a members.Actor, id int64, cancel bool, now time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		old, err := getEvent(ctx, tx, id, " FOR UPDATE")
		if err != nil {
			return err
		}
		if old.Cancelled() == cancel {
			return nil
		}
		at, action := sql.NullTime{}, ActionEventRestore
		if cancel {
			at, action = sql.NullTime{Time: now.UTC(), Valid: true}, ActionEventCancel
		}
		if _, err := tx.ExecContext(ctx, `UPDATE programme_events SET cancelled_at = ? WHERE id = ?`, at, id); err != nil {
			return err
		}
		return audit(ctx, tx, a, action, entityEvent, id, nil)
	})
}

// Organiser is a member who can be chosen as an event's organiser.
type Organiser struct {
	ID int64
	// Name is "First Last". It identifies the member in the form, so
	// members who share a name get their member number appended (see
	// DistinctNames).
	Name string
}

// DistinctNames makes the names in list unique: members who share a name
// become "First Last (member 12)".
func DistinctNames(list []Organiser) {
	count := map[string]int{}
	for _, o := range list {
		count[strings.ToLower(o.Name)]++
	}
	for i, o := range list {
		if count[strings.ToLower(o.Name)] > 1 || o.Name == "" {
			list[i].Name = strings.TrimSpace(o.Name + " (member " + strconv.FormatInt(o.ID, 10) + ")")
		}
	}
}

// Organisers lists the current (not archived) members by first name, with
// distinct names.
func (s *Store) Organisers(ctx context.Context) ([]Organiser, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, last_name, first_name FROM members WHERE deleted_at IS NULL ORDER BY first_name, last_name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Organiser
	for rows.Next() {
		var (
			o           Organiser
			last, first string
		)
		if err := rows.Scan(&o.ID, &last, &first); err != nil {
			return nil, err
		}
		o.Name = strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
		out = append(out, o)
	}
	DistinctNames(out)
	return out, rows.Err()
}
