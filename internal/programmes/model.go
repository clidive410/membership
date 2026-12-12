// Package programmes holds the club's programmes: dated lists of events (dive
// trips, courses) of one kind, one per kind and year, each released at its
// own time.
//
// Nothing here names a year or "dive". A kind (programme_kinds) carries the
// labels and the feature flags that decide which fields its events use, so
// another year is a new Programme and the training programme is another Kind.
package programmes

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/clidive410/membership/internal/members"
)

// ErrNotFound is returned for a missing kind, programme or event.
var ErrNotFound = errors.New("not found")

// ErrExists is returned when a programme for the kind and year already exists.
var ErrExists = errors.New("a programme for this kind and year already exists")

// ErrCodeTaken is returned when another event already uses the deposit code.
var ErrCodeTaken = errors.New("another event already uses this deposit code")

// Grades are the qualification standards of the Booking Policy, lowest first.
var Grades = []string{"All", "OD", "AOD", "SD", "SD+", "DEEP"}

// MinYear and MaxYear bound a programme's year.
const (
	MinYear = 2000
	MaxYear = 2100
)

// Kind is a kind of programme: its labels and which features its events use.
type Kind struct {
	Slug           string
	Name           string // "Dive programme"
	EventLabel     string // "Trip"
	OrganiserLabel string // "Dive manager"
	UsesGrade      bool
	UsesBookings   bool // spaces, bookings and wait list
	UsesDeposit    bool // deposit amount and deposit code
	UsesChecks     bool // pre-trip checks and emergency contact list
}

// sitePages are the website pages that show a kind of programme, by slug.
var sitePages = map[string]string{
	"dive":     "https://www.clidive.org/diving/dive-programme/",
	"training": "https://www.clidive.org/training/training-programme/",
}

// SitePreviewURL is the address of the website page showing the programme of
// year, "" when the kind has no page there. The website shows a year that is
// not released yet only to the people who may preview it there.
func (k *Kind) SitePreviewURL(year int) string {
	page, ok := sitePages[k.Slug]
	if !ok {
		return ""
	}
	return page + "?programme=" + strconv.Itoa(year)
}

// Guide is a page of the website written for the organisers of events.
type Guide struct {
	Title string
	URL   string
	About string // what it is for, in a line
}

// siteSignIn is the website's sign-in page. With ?redirect_to=<a page of the
// website> it sends a visitor who is signed in there straight to that page,
// and anyone else through the portal's sign-in first, which is silent for
// someone already signed in to the portal.
const siteSignIn = "https://www.clidive.org/login/"

// SignInURL is the address that opens the guide for a reader who is not
// signed in on the website yet: through the website's sign-in, then on to
// the page.
func (g Guide) SignInURL() string {
	return siteSignIn + "?redirect_to=" + url.QueryEscape(g.URL)
}

// organiserGuides are the website pages for the organisers of a kind's
// events, by slug, the one to read first at the top. They are members'
// pages, so they are linked through SignInURL.
var organiserGuides = map[string][]Guide{
	"dive": {
		{"Planning Dive Trips", "https://www.clidive.org/diving/dm-support/planning-dive-trips/",
			"Start here: the trip checklist, trip finances and the roles that support you."},
		{"Booking Policy", sitePages["dive"],
			"Linked at the top of the Dive Programme. Worth sharing with the people who book."},
		{"All dive manager resources", "https://www.clidive.org/diving/dm-support/",
			"Boats and van, planning the diving, the dive site directory and the Diving Policy."},
	},
}

// OrganiserGuides returns the website pages for the organisers of this
// kind's events; none for a kind that has no such pages.
func (k *Kind) OrganiserGuides() []Guide { return organiserGuides[k.Slug] }

// Programme is one kind's list of events for one year.
type Programme struct {
	ID           int64
	KindSlug     string
	Year         int
	Title        string
	Intro        string // plain text, shown to everyone
	MembersNotes string // plain text, shown to members only
	// PublishAt is the timed release; PublishedAt is set by "Publish now".
	// Both are UTC.
	PublishAt   sql.NullTime
	PublishedAt sql.NullTime
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Released reports whether the programme is visible outside the
// administration pages at the given time.
func (p *Programme) Released(now time.Time) bool {
	return p.PublishedAt.Valid || (p.PublishAt.Valid && !p.PublishAt.Time.After(now))
}

// ReleasedAt returns when the programme became (or becomes) visible: the
// earlier of the two release times that are set.
func (p *Programme) ReleasedAt() sql.NullTime {
	switch {
	case p.PublishedAt.Valid && p.PublishAt.Valid && p.PublishAt.Time.Before(p.PublishedAt.Time):
		return p.PublishAt
	case p.PublishedAt.Valid:
		return p.PublishedAt
	}
	return p.PublishAt
}

// DefaultTitle is the title of a kind's programme for a year.
func DefaultTitle(k *Kind, year int) string { return fmt.Sprintf("%s %d", k.Name, year) }

// ValidYear reports whether year is acceptable for a programme.
func ValidYear(year int) bool { return year >= MinYear && year <= MaxYear }

// Validate checks the programme's own fields.
func (p *Programme) Validate() map[string]string {
	errs := map[string]string{}
	if strings.TrimSpace(p.Title) == "" {
		errs["title"] = "Title is required."
	} else if len(p.Title) > 120 {
		errs["title"] = "Title is too long."
	}
	return errs
}

// Event is one entry of a programme: a dive trip or a course.
type Event struct {
	ID          int64
	ProgrammeID int64
	StartsOn    time.Time
	EndsOn      sql.NullTime // NULL: a single day or open-ended
	Title       string       // dive type or course name
	Location    string
	Grade       string // one of Grades, or ""
	Spaces      sql.NullInt64
	Cost        members.Money
	Deposit     members.Money
	CostNote    string // free text beside or instead of Cost
	DepositCode string // payment reference, "" when none
	Details     string
	StatusNote  string // short highlighted line, e.g. "Trip full"
	// OrganiserMemberID is the dive manager (or course contact).
	OrganiserMemberID sql.NullInt64
	OrganiserName     string // read-only, joined from members
	OrganiserEmail    string // read-only, the member's primary email
	// Booked and Waiting count the event's approved and wait-listed
	// bookings (read-only).
	Booked, Waiting int64
	CancelledAt     sql.NullTime
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Cancelled reports whether the event has been cancelled.
func (e *Event) Cancelled() bool { return e.CancelledAt.Valid }

// LastDay is the event's last day: EndsOn, or StartsOn without one.
func (e *Event) LastDay() time.Time {
	if e.EndsOn.Valid {
		return e.EndsOn.Time
	}
	return e.StartsOn
}

// Normalize trims the text fields, upper-cases the deposit code and clears
// the fields the kind does not use, so a hidden form field never stores data.
func (e *Event) Normalize(k *Kind) {
	for _, p := range []*string{&e.Title, &e.Location, &e.Grade, &e.CostNote, &e.DepositCode, &e.Details, &e.StatusNote} {
		*p = strings.TrimSpace(*p)
	}
	e.DepositCode = strings.ToUpper(e.DepositCode)
	if !k.UsesGrade {
		e.Grade = ""
	}
	if !k.UsesBookings {
		e.Spaces = sql.NullInt64{}
	}
	if !k.UsesDeposit {
		e.Deposit, e.DepositCode = members.Money{}, ""
	}
}

// MaxDetailsLen is the longest an event's details text may be, in bytes.
const MaxDetailsLen = 10000

var depositCodeRE = regexp.MustCompile(`^[A-Z0-9]{3,20}$`)

// Validate checks a normalized event against its kind and the programme's
// year. Keys are form field names.
func (e *Event) Validate(k *Kind, year int) map[string]string {
	errs := map[string]string{}
	switch {
	case e.StartsOn.IsZero():
		errs["starts_on"] = "Start date is required."
	case e.StartsOn.Year() != year:
		errs["starts_on"] = fmt.Sprintf("The start date must be in %d.", year)
	}
	if e.EndsOn.Valid && !e.StartsOn.IsZero() && e.EndsOn.Time.Before(e.StartsOn) {
		errs["ends_on"] = "The end date is before the start date."
	}
	if e.Title == "" {
		errs["title"] = "This is required."
	} else if len(e.Title) > 255 {
		errs["title"] = "This is too long."
	}
	for field, v := range map[string]string{"location": e.Location, "cost_note": e.CostNote, "status_note": e.StatusNote} {
		if len(v) > 255 {
			errs[field] = "This is too long."
		}
	}
	if len(e.Details) > MaxDetailsLen {
		errs["details"] = "This is too long."
	}
	if k.UsesGrade && e.Grade != "" && !slices.Contains(Grades, e.Grade) {
		errs["grade"] = "Choose one of the grades."
	}
	if k.UsesBookings && e.Spaces.Valid && (e.Spaces.Int64 < 0 || e.Spaces.Int64 > 999) {
		errs["spaces"] = "Spaces must be between 0 and 999."
	}
	if e.Cost.Valid && e.Cost.Pence < 0 {
		errs["cost"] = "The cost cannot be negative."
	}
	if k.UsesDeposit {
		switch {
		case e.Deposit.Valid && e.Deposit.Pence < 0:
			errs["deposit"] = "The deposit cannot be negative."
		case e.Deposit.Valid && e.Cost.Valid && e.Deposit.Pence > e.Cost.Pence:
			errs["deposit"] = "The deposit is more than the cost."
		}
		if e.DepositCode != "" && !depositCodeRE.MatchString(e.DepositCode) {
			errs["deposit_code"] = "Use 3 to 20 letters and digits, e.g. 27SPAIN."
		}
	}
	return errs
}

// SuggestCode builds a deposit code from the year and a location or title:
// the last two digits of the year and up to ten letters and digits, e.g.
// (2027, "Cabo de Palos, Spain") gives "27CABODEPALO". It returns "" when
// the text has no letter or digit.
func SuggestCode(year int, text string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(text) {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
			if b.Len() == 10 {
				break
			}
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return fmt.Sprintf("%02d%s", year%100, b.String())
}

// RecodeForYear moves a deposit code to another year when it starts with the
// old year's two digits ("26SPAIN" to "27SPAIN"); otherwise it returns "".
func RecodeForYear(code string, from, to int) string {
	prefix := fmt.Sprintf("%02d", from%100)
	if len(code) <= 2 || !strings.HasPrefix(code, prefix) {
		return ""
	}
	return fmt.Sprintf("%02d%s", to%100, code[2:])
}

// ShiftToYear moves a date by whole weeks to the given year, so that it
// keeps its weekday and stays as close as possible to the same time of
// year: Saturday 10 October 2026 becomes Saturday 9 October 2027.
func ShiftToYear(d time.Time, year int) time.Time {
	target := time.Date(year, d.Month(), d.Day(), 0, 0, 0, 0, time.UTC) // 29 Feb rolls to 1 Mar
	diff := (int(d.Weekday()) - int(target.Weekday()) + 7) % 7          // days forward to the same weekday
	if diff > 3 {
		diff -= 7
	}
	out := target.AddDate(0, 0, diff)
	// Keep the event inside the year (an early January or late December
	// date could otherwise slip into a neighbouring year).
	for out.Year() < year {
		out = out.AddDate(0, 0, 7)
	}
	for out.Year() > year {
		out = out.AddDate(0, 0, -7)
	}
	return out
}

// CopyForYear returns a copy of e for a programme of another year: dates
// shifted by ShiftToYear (the length of the event is kept), the deposit code
// moved to the new year where it carries the old one, and no status note,
// cancellation or identity.
func (e *Event) CopyForYear(from, to int) Event {
	c := *e
	c.ID, c.ProgrammeID = 0, 0
	c.StartsOn = ShiftToYear(e.StartsOn, to)
	if e.EndsOn.Valid {
		c.EndsOn.Time = c.StartsOn.AddDate(0, 0, int(e.EndsOn.Time.Sub(e.StartsOn).Hours()/24))
	}
	c.DepositCode = RecodeForYear(e.DepositCode, from, to)
	c.StatusNote = ""
	c.CancelledAt = sql.NullTime{}
	c.Booked, c.Waiting = 0, 0
	return c
}

// Availability is how full an event is: an approved booking takes a space
// whether or not its deposit is paid.
type Availability struct {
	Spaces sql.NullInt64 // total, NULL when the event has no limit
	Booked int64         // approved bookings
}

// Left returns the spaces left, never negative; NULL without a limit.
func (a Availability) Left() sql.NullInt64 {
	if !a.Spaces.Valid {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: max(a.Spaces.Int64-a.Booked, 0), Valid: true}
}

// Full reports whether a limited event has no space left.
func (a Availability) Full() bool {
	l := a.Left()
	return l.Valid && l.Int64 == 0
}

// Availability returns how full the event is.
func (e *Event) Availability() Availability {
	return Availability{Spaces: e.Spaces, Booked: e.Booked}
}
