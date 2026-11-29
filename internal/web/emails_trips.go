package web

import (
	"html/template"
	"strconv"
	"strings"
	"time"

	"github.com/clidive410/membership/internal/mail"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// DiveProgrammeURL is the dive programme on the club website, which links
// the Booking Policy at its top. The emails point there, not at the policy's
// file, whose address changes with every revision.
const DiveProgrammeURL = "https://www.clidive.org/diving/dive-programme/"

// tripEmailSettings is what the committee sets for the trip emails
// (/trips/payment-details).
type tripEmailSettings struct {
	PaymentDetails string // how to pay the club
	TreasurerEmail string // the member is asked to cc it when they write that they have paid
	Notes          string // general information at the end of the acceptance email; "" for DefaultAcceptedNotes
}

// DefaultAcceptedNotes is the general information at the end of the
// acceptance email until the committee writes its own: what a new member
// needs to know about dates, what the estimate leaves out, and commitment.
// Markdown, like the programme texts.
const DefaultAcceptedNotes = `If this is your first trip, here is some key information.

The trip dates are the diving days; travel needs to happen either side of them. If you are not sure what that entails, please ask.

The estimated trip cost is for diving and accommodation only, and is an estimate. There are additional costs which are too variable to include in it, such as:

- Cylinder gas refills: expect £10 for a single cylinder of air. Nitrox and other gases cost more.
- Club kit hire: £3 per item per day, capped at £10 per day.
- Hiring kit on site: at the site's prices.
- Transporting equipment in the club van: £7.50 each way for cylinders and weights and £7.50 each way for all other kit, so £15 each way if all your kit goes in the van.
- Small incidentals such as water and snacks on the boat.
- Food and eating out.
- Travel: you need to organise your own travel, although there is often collaboration in the form of car shares or coordinated trains. There are spaces to travel in the club van too, particularly if you are able to tow the boat or drive the van. Passengers in the van pay £30 to £40 each way depending on distance. Please check these costs before confirming your place.

All costs are exactly what they cost, or have been modelled as an average to account for repairs and replacement in the long term. The club does not take a premium or make a profit.

Please only book on a trip if you fully intend to go. We understand that life events sometimes mean that plans have to change, but repeatedly pulling out of trips causes uncertainty and extra work for our volunteer dive managers, and may restrict the number of trips you can book in future. You remain fully liable for the cost until a replacement is found.`

// tripApprovedEmail tells a member that the dive manager has accepted them
// and how to pay the deposit that secures the place. tripDepositEmail
// confirms the place once the deposit has arrived. Subjects are set per
// trip (tripMessage).
var (
	tripApprovedEmail = mustEmailTemplate("trip_approved", "")
	tripDepositEmail  = mustEmailTemplate("trip_deposit", "")
	// tripWaitlistEmail tells a member they are on the wait list: no place
	// yet, nothing to pay.
	tripWaitlistEmail = mustEmailTemplate("trip_waitlist", "")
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
	AlreadyPaid bool
	// For the wait list email: the place on the list, and whether the
	// member is coming back from being accepted.
	Position       int64
	WasAccepted    bool
	PaymentDetails string   // the club's bank details, "" when not set
	Issues         []string // membership problems (Booking.MembershipIssues)
	ProgrammeURL   string   // the dive programme page, which links the Booking Policy
	// Treasurer is the Treasurer's address, for the member to cc when they
	// write that they have paid; "" when none is set.
	Treasurer string
	Notes     string        // general information, as typed (Markdown)
	NotesHTML template.HTML // the same, rendered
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

// tripMessage renders one of the booking emails (programmes.EmailApproved,
// EmailPaid or EmailWaitlist) for a booking on a trip. Replies go to the
// dive manager. For the wait list email, b is the booking as it is before
// the move: its place will be the end of the list, and it says so if the
// member is losing an accepted place.
func tripMessage(which string, t *programmes.Trip, b *programmes.Booking, set tripEmailSettings) (mail.Message, error) {
	e := &t.Event
	first, _, _ := strings.Cut(strings.TrimSpace(b.MemberName), " ")
	d := tripEmailData{
		FirstName: first, Trip: tripName(e), Dates: tripDates(e), Manager: "The dive manager",
		Deposit: poundsText(e.Deposit), Code: e.DepositCode, Cost: poundsText(e.Cost), CostNote: e.CostNote,
		PaymentDetails: strings.TrimSpace(set.PaymentDetails), Issues: b.MembershipIssues(e.LastDay()), ProgrammeURL: DiveProgrammeURL,
		AlreadyPaid: b.Paid(),
	}
	if which == programmes.EmailApproved {
		d.Notes = strings.TrimSpace(set.Notes)
		if d.Notes == "" {
			d.Notes = DefaultAcceptedNotes
		}
		d.NotesHTML = programmes.RenderMarkdown(d.Notes)
		// The member is asked to cc the Treasurer on their "I have paid".
		// Nothing is sent to the Treasurer by the portal.
		d.Treasurer = set.TreasurerEmail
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
	switch which {
	case programmes.EmailPaid:
		tmpl, subject = tripDepositEmail, "Clidive trip: deposit received, your place on "+tripName(e)+" is confirmed"
	case programmes.EmailWaitlist:
		tmpl, subject = tripWaitlistEmail, "Clidive trip: you are on the wait list for "+tripName(e)
		d.Position, d.WasAccepted = e.Waiting+1, b.Status == programmes.StatusApproved
	}
	msg, err := tmpl.message(b.MemberEmail, d)
	if err != nil {
		return mail.Message{}, err
	}
	msg.Subject = subject
	if e.OrganiserEmail != "" {
		msg.ReplyTo, msg.ReplyToName = e.OrganiserEmail, e.OrganiserName
		if d.Treasurer != "" {
			// Mail programs that honour a second Reply-To address fill it
			// in on a plain reply; the others leave it to the member, who
			// is given the address in the text.
			msg.ReplyToAlso = []string{set.TreasurerEmail}
		}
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
