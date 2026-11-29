package web

import (
	"strconv"
	"strings"
	"time"

	"github.com/clidive410/membership/internal/mail"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// BookingPolicyURL is the club's Booking Policy, linked from the emails.
const BookingPolicyURL = "https://www.clidive.org/wp-content/uploads/2025/08/Booking-Policy-General.pdf"

// tripApprovedEmail tells a member that the dive manager has accepted them
// and how to pay the deposit that secures the place. tripDepositEmail
// confirms the place once the deposit has arrived. Subjects are set per
// trip (tripMessage).
var (
	tripApprovedEmail = mustEmailTemplate("trip_approved", "")
	tripDepositEmail  = mustEmailTemplate("trip_deposit", "")
)

// tripEmailData is the data of both trip emails.
type tripEmailData struct {
	FirstName      string
	Trip           string // "Plymouth: Bank holiday hardboat"
	Dates          string // "Sat 29 May 2027 to Mon 31 May 2027"
	Manager        string // the dive manager's name, or "The dive manager"
	Deposit        string // "£100", "" when the trip has none
	Code           string // deposit code
	Cost, CostNote string
	Balance        string // cost minus deposit, "" when unknown or nothing
	// AlreadyPaid: the deposit is on record already (a member accepted
	// again after a spell on the wait list), so nothing is asked for.
	AlreadyPaid    bool
	PaymentDetails string   // the club's bank details, "" when not set
	Issues         []string // membership problems (Booking.MembershipIssues)
	PolicyURL      string
}

// poundsText formats an amount as "£350" or "£45.50", "" when not set.
func poundsText(m members.Money) string {
	if !m.Valid {
		return ""
	}
	return "£" + strings.TrimSuffix(m.String(), ".00")
}

// tripName is how a trip is called in lists and emails.
func tripName(e *programmes.Event) string {
	if e.Location == "" {
		return e.Title
	}
	return e.Location + ": " + e.Title
}

// tripDates is "Sat 29 May 2027 to Mon 31 May 2027", or one day.
func tripDates(e *programmes.Event) string {
	const layout = "Mon 2 Jan 2006"
	if e.EndsOn.Valid && !e.EndsOn.Time.Equal(e.StartsOn) {
		return e.StartsOn.Format(layout) + " to " + e.EndsOn.Time.Format(layout)
	}
	return e.StartsOn.Format(layout)
}

// tripMessage renders one of the booking emails (programmes.EmailApproved
// or EmailPaid) for a booking on a trip. Replies go to the dive manager.
func tripMessage(which string, t *programmes.Trip, b *programmes.Booking, paymentDetails string) (mail.Message, error) {
	e := &t.Event
	first, _, _ := strings.Cut(strings.TrimSpace(b.MemberName), " ")
	d := tripEmailData{
		FirstName: first, Trip: tripName(e), Dates: tripDates(e), Manager: "The dive manager",
		Deposit: poundsText(e.Deposit), Code: e.DepositCode, Cost: poundsText(e.Cost), CostNote: e.CostNote,
		PaymentDetails: strings.TrimSpace(paymentDetails), Issues: b.MembershipIssues(e.LastDay()), PolicyURL: BookingPolicyURL,
		AlreadyPaid: b.Paid(),
	}
	if e.Deposit.Valid && e.Deposit.Pence == 0 {
		d.Deposit = "" // a deposit of nothing is no deposit
	}
	if e.OrganiserName != "" {
		d.Manager = e.OrganiserName
	}
	if e.Cost.Valid && e.Deposit.Valid && e.Cost.Pence > e.Deposit.Pence {
		d.Balance = poundsText(members.Money{Pence: e.Cost.Pence - e.Deposit.Pence, Valid: true})
	}
	tmpl, subject := tripApprovedEmail, "Clidive trip: you are accepted on "+tripName(e)
	if d.Deposit != "" && !d.AlreadyPaid && which == programmes.EmailApproved {
		subject += ", please pay your deposit"
	}
	if which == programmes.EmailPaid {
		tmpl, subject = tripDepositEmail, "Clidive trip: deposit received, your place on "+tripName(e)+" is confirmed"
	}
	msg, err := tmpl.message(b.MemberEmail, d)
	if err != nil {
		return mail.Message{}, err
	}
	msg.Subject = subject
	if e.OrganiserEmail != "" {
		msg.ReplyTo, msg.ReplyToName = e.OrganiserEmail, e.OrganiserName
	}
	return msg, nil
}

// daysAgo is "today", "yesterday" or "N days ago" for a moment in the past.
func daysAgo(t, now time.Time) string {
	switch d := int(now.Sub(t).Hours() / 24); {
	case d <= 0:
		return "today"
	case d == 1:
		return "yesterday"
	default:
		return strconv.Itoa(d) + " days ago"
	}
}
