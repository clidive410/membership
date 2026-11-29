package web

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// newTripEnv is newProgEnv with the Spain trip (id 11, 2 spaces, deposit
// £200, code 27SPAIN) managed by Ada (member 1), a Treasurer, and three
// more members to book: Dee (4), Eli (5) and Fay (6, no email address).
func newTripEnv(t *testing.T) *progEnv {
	t.Helper()
	e := newProgEnv(t)
	e.fp.events[0].Spaces = nid(2)
	e.fm.add(members.Member{ID: 4, FirstName: "Dee", LastName: "Diver", Email1: "dee@example.org", BSACMemberID: "A1", MembershipExpiry: day(2028, 3, 31)})
	e.fm.add(members.Member{ID: 5, FirstName: "Eli", LastName: "Eel", Email1: "eli@example.org", BSACMemberID: "A2", MembershipExpiry: day(2027, 3, 31)})
	e.fm.add(members.Member{ID: 6, FirstName: "Fay", LastName: "Fin", BSACMemberID: "A3"})
	e.fa.addUser("tess@example.org", "", 0, auth.RoleTreasurer)
	e.fa.addUser("dee@example.org", "", 4, auth.RoleMember)
	e.fp.settings = map[string]string{programmes.SettingPaymentDetails: "Clidive, sort code 00-00-00, account 12345678"}
	return e
}

const trip = "/trips/11"

var errSend = errors.New("smtp is down")

func (e *progEnv) bookingOf(memberID int64) *programmes.Booking {
	for _, b := range e.fp.bookings {
		if b.MemberID == memberID {
			return b
		}
	}
	return nil
}

// Who may see and do what on a trip: its dive manager everything, the
// Diving Officer and admins the same on every trip, the Treasurer deposits
// only, anyone else nothing.
func TestTripPermissions(t *testing.T) {
	e := newTripEnv(t)
	ada, dora, admin := e.fa.session("ada@example.org"), e.fa.session("dora@example.org"), e.fa.session("admin@example.org")
	tess, bob, manager := e.fa.session("tess@example.org"), e.fa.session("bob@example.org"), e.fa.session("manager@example.org")
	for who, want := range map[string]int{ada: 200, dora: 200, admin: 200, tess: 200, bob: 403, manager: 403} {
		if w := e.do(t, "GET", trip, who, nil); w.Code != want {
			t.Errorf("GET trip: %d, want %d", w.Code, want)
		}
	}
	if w := e.do(t, "GET", trip, "", nil); w.Code != 303 {
		t.Errorf("visitor: %d", w.Code)
	}
	// Bob has no rights on Ada's trip, the membership manager none on trips,
	// and the Treasurer none beyond deposits.
	for _, who := range []string{bob, manager, tess} {
		for path, form := range map[string]url.Values{
			trip + "/bookings": {"member": {"Dee Diver"}, "as": {"waitlist"}},
			trip + "/spaces":   {"spaces": {"9"}},
		} {
			if w := e.do(t, "POST", path, who, form); w.Code != 403 {
				t.Errorf("POST %s: %d", path, w.Code)
			}
		}
	}
	if len(e.fp.bookings) != 0 || e.fp.event(11).Spaces.Int64 != 2 || len(e.fp.audit) != 0 {
		t.Fatalf("a refused request changed something: %v", e.fp.audit)
	}
	// Lists: the dive manager's own, everything for the roles, nothing to manage for Bob.
	if body := e.do(t, "GET", "/trips", ada, nil).Body.String(); !strings.Contains(body, `href="/trips/11"`) {
		t.Error("the dive manager's list lacks their trip")
	}
	if body := e.do(t, "GET", "/trips", bob, nil).Body.String(); strings.Contains(body, `href="/trips/11"`) || !strings.Contains(body, "not the dive manager of any trip") {
		t.Error("another member's list")
	}
	for _, who := range []string{dora, tess, admin} {
		if body := e.do(t, "GET", "/trips", who, nil).Body.String(); !strings.Contains(body, `href="/trips/11"`) {
			t.Error("a role's list lacks the trip")
		}
	}
	if w := e.do(t, "GET", "/trips", manager, nil); w.Code != 403 {
		t.Errorf("membership manager's list (no member record, no role): %d", w.Code)
	}
	// What the Treasurer sees: names and deposits, no contact details, no way to add or accept.
	e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	body := e.do(t, "GET", trip, tess, nil).Body.String()
	if !strings.Contains(body, "Eli Eel") || strings.Contains(body, "eli@example.org") || strings.Contains(body, "Clidive membership ends") ||
		strings.Contains(body, `name="member"`) || strings.Contains(body, "Accept…") {
		t.Error("the Treasurer's view of a trip")
	}
	if w := e.do(t, "GET", "/trips/999", ada, nil); w.Code != 404 {
		t.Errorf("unknown trip: %d", w.Code)
	}
	// A booking is only reachable through its own trip.
	e.fp.events = append(e.fp.events, programmes.Event{ID: 13, ProgrammeID: 1, StartsOn: day(2027, 6, 1).Time, Title: "Other", OrganiserMemberID: nid(1)})
	if w := e.do(t, "POST", "/trips/13/bookings/"+itoa(e.bookingOf(5).ID)+"/status", ada, url.Values{"to": {"cancelled"}}); w.Code != 404 {
		t.Errorf("booking through another trip: %d", w.Code)
	}
}

// Accepting a member emails them, so it asks first: the first post shows
// the email and changes nothing, the confirmed post does both.
func TestAcceptConfirmsTheEmail(t *testing.T) {
	e := newTripEnv(t)
	ada := e.fa.session("ada@example.org")
	form := url.Values{"member": {"dee diver"}, "as": {"approved"}, "note": {"boat handler"}}
	w := e.do(t, "POST", trip+"/bookings", ada, form)
	body := w.Body.String()
	if w.Code != 200 || len(e.fp.bookings) != 0 || len(e.fs.sent()) != 0 {
		t.Fatalf("the first post must only ask: %d, %d bookings, %d emails", w.Code, len(e.fp.bookings), len(e.fs.sent()))
	}
	for _, want := range []string{"Accept Dee Diver on this trip", "dee@example.org", "Ada Anchor &lt;ada@example.org&gt;", "£200", "27SPAIN",
		"sort code 00-00-00", "Your place is not secured yet", `name="confirm" value="1"`, `name="member" value="dee diver"`,
		`name="note" value="boat handler"`, "Accept and send the email", "Cancel, change nothing"} {
		if !strings.Contains(body, want) {
			t.Errorf("confirmation page lacks %q", want)
		}
	}
	form.Set("confirm", "1")
	w = e.do(t, "POST", trip+"/bookings", ada, form)
	if w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=booking-approved" {
		t.Fatalf("confirmed: %d %q %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	b := e.bookingOf(4)
	if b == nil || b.Status != programmes.StatusApproved || b.Note != "boat handler" || b.ApprovedBy != "ada@example.org" || !b.ApprovedEmailAt.Valid {
		t.Fatalf("booking: %+v", b)
	}
	sent := e.fs.sent()
	if len(sent) != 1 || sent[0].To != "dee@example.org" || sent[0].ReplyTo != "ada@example.org" || sent[0].ReplyToName != "Ada Anchor" ||
		!strings.Contains(sent[0].Subject, "Spain: Wrecks and pinnacles") || !strings.Contains(sent[0].Subject, "please pay your deposit") {
		t.Fatalf("email: %+v", sent)
	}
	for _, want := range []string{"Hello Dee,", "Deposit:   £200", "Reference: 27SPAIN", "Clidive, sort code 00-00-00, account 12345678",
		"places are not held while a deposit is outstanding", "The estimated cost of the trip is £350", BookingPolicyURL} {
		if !strings.Contains(sent[0].Text, want) {
			t.Errorf("email text lacks %q:\n%s", want, sent[0].Text)
		}
	}
	if !strings.Contains(sent[0].HTML, "<strong>27SPAIN</strong>") {
		t.Error("HTML alternative")
	}
	if body := e.do(t, "GET", trip, ada, nil).Body.String(); !strings.Contains(body, "awaiting deposit") || !strings.Contains(body, "boat handler") ||
		!strings.Contains(body, "dee@example.org") || strings.Contains(body, `<option value="Dee Diver">`) {
		t.Error("trip page after accepting")
	}
}

// The wait list sends nothing and needs no confirmation; accepting from it
// does. A full trip refuses, and says how to make room.
func TestWaitlistFlow(t *testing.T) {
	e := newTripEnv(t)
	ada := e.fa.session("ada@example.org")
	add := func(name, as string, confirm bool) int {
		f := url.Values{"member": {name}, "as": {as}}
		if confirm {
			f.Set("confirm", "1")
		}
		return e.do(t, "POST", trip+"/bookings", ada, f).Code
	}
	if add("Dee Diver", "approved", true) != 303 || add("Bob Buoy", "approved", true) != 303 {
		t.Fatal("filling the trip")
	}
	w := e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"approved"}, "confirm": {"1"}})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "The trip is full") || e.bookingOf(5) != nil {
		t.Fatalf("third acceptance on two spaces: %d", w.Code)
	}
	before := len(e.fs.sent())
	if add("Eli Eel", "waitlist", false) != 303 || add("Fay Fin", "waitlist", false) != 303 || len(e.fs.sent()) != before {
		t.Fatal("the wait list must not ask or email")
	}
	eli, fay := e.bookingOf(5), e.bookingOf(6)
	if eli.WaitlistPosition.Int64 != 1 || fay.WaitlistPosition.Int64 != 2 {
		t.Fatalf("order: %d %d", eli.WaitlistPosition.Int64, fay.WaitlistPosition.Int64)
	}
	e.do(t, "POST", trip+"/bookings/"+itoa(fay.ID)+"/move", ada, url.Values{"dir": {"up"}})
	if fay.WaitlistPosition.Int64 != 1 || eli.WaitlistPosition.Int64 != 2 {
		t.Errorf("after moving up: %d %d", fay.WaitlistPosition.Int64, eli.WaitlistPosition.Int64)
	}
	for name, form := range map[string]url.Values{"member": {"member": {"Nobody Here"}, "as": {"waitlist"}}, "twice": {"member": {"Eli Eel"}, "as": {"waitlist"}},
		"archived": {"member": {"Cy Current"}, "as": {"waitlist"}}, "as": {"member": {"Eli Eel"}, "as": {"maybe"}}} {
		if w := e.do(t, "POST", trip+"/bookings", ada, form); w.Code != 422 {
			t.Errorf("bad add (%s): %d", name, w.Code)
		}
	}
	// Accepting from the wait list while full is refused before any email.
	status := trip + "/bookings/" + itoa(eli.ID) + "/status"
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"approved"}, "confirm": {"1"}}); w.Code != 422 || eli.Status != programmes.StatusWaitlist {
		t.Errorf("accept when full: %d", w.Code)
	}
	// Raising the spaces makes room; fewer than accepted is refused.
	if w := e.do(t, "POST", trip+"/spaces", ada, url.Values{"spaces": {"1"}}); w.Code != 422 || !strings.Contains(w.Body.String(), "already 2 accepted") {
		t.Errorf("spaces below the bookings: %d", w.Code)
	}
	for _, bad := range []string{"-1", "many", "1000"} {
		if w := e.do(t, "POST", trip+"/spaces", ada, url.Values{"spaces": {bad}}); w.Code != 422 {
			t.Errorf("spaces %q: %d", bad, w.Code)
		}
	}
	if w := e.do(t, "POST", trip+"/spaces", ada, url.Values{"spaces": {"3"}}); w.Code != 303 || e.fp.event(11).Spaces.Int64 != 3 {
		t.Fatalf("raise spaces: %d", w.Code)
	}
	w = e.do(t, "POST", status, ada, url.Values{"to": {"approved"}})
	if w.Code != 200 || eli.Status != programmes.StatusWaitlist || !strings.Contains(w.Body.String(), "Accept Eli Eel on this trip") ||
		!strings.Contains(w.Body.String(), "Clidive membership ends 31 Mar 2027") {
		t.Fatalf("accepting from the wait list must ask first, and the email warns about the membership: %d", w.Code)
	}
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"approved"}, "confirm": {"1"}}); w.Code != 303 || eli.Status != programmes.StatusApproved ||
		len(e.fs.sent()) != before+1 || fay.WaitlistPosition.Int64 != 1 {
		t.Fatalf("confirmed acceptance: %d, %d emails", w.Code, len(e.fs.sent()))
	}
	// Back to the wait list and cancelling send nothing and ask nothing.
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"waitlist"}}); w.Code != 303 || eli.Status != programmes.StatusWaitlist || eli.WaitlistPosition.Int64 != 2 {
		t.Errorf("back to the wait list: %d", w.Code)
	}
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"cancelled"}}); w.Code != 303 || eli.Status != programmes.StatusCancelled || len(e.fs.sent()) != before+1 {
		t.Errorf("cancel: %d", w.Code)
	}
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"deleted"}}); w.Code != 400 {
		t.Errorf("unknown status: %d", w.Code)
	}
	// A member without an email address is accepted without the question.
	fayStatus := trip + "/bookings/" + itoa(fay.ID) + "/status"
	if w := e.do(t, "POST", fayStatus, ada, url.Values{"to": {"approved"}}); w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=booking-approved-noaddress" ||
		fay.Status != programmes.StatusApproved {
		t.Errorf("no address: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// Recording a deposit confirms the place and emails the member, after the
// same question. The Treasurer may do it; changing the date or undoing it
// emails nobody.
func TestDepositFlow(t *testing.T) {
	e := newTripEnv(t)
	ada, tess, bob := e.fa.session("ada@example.org"), e.fa.session("tess@example.org"), e.fa.session("bob@example.org")
	e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}, "confirm": {"1"}})
	e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	dee, eli := e.bookingOf(4), e.bookingOf(5)
	deposit := trip + "/bookings/" + itoa(dee.ID) + "/deposit"
	if w := e.do(t, "POST", deposit, bob, url.Values{"paid_on": {"20/10/2026"}, "confirm": {"1"}}); w.Code != 403 || dee.Paid() {
		t.Fatalf("another member recording a deposit: %d", w.Code)
	}
	for name, bad := range map[string]string{"empty": "", "american": "10/20/2026", "future": "28/10/2026", "words": "yesterday"} {
		if w := e.do(t, "POST", deposit, tess, url.Values{"paid_on": {bad}, "confirm": {"1"}}); w.Code != 422 || dee.Paid() {
			t.Errorf("bad date (%s): %d", name, w.Code)
		}
	}
	w := e.do(t, "POST", deposit, tess, url.Values{"paid_on": {"20/10/2026"}})
	if w.Code != 200 || dee.Paid() || len(e.fs.sent()) != 1 || !strings.Contains(w.Body.String(), "Record the deposit of Dee Diver, paid on 20/10/2026") ||
		!strings.Contains(w.Body.String(), "Your place is confirmed") {
		t.Fatalf("recording a deposit must ask first: %d", w.Code)
	}
	w = e.do(t, "POST", deposit, tess, url.Values{"paid_on": {"20/10/2026"}, "confirm": {"1"}})
	if w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=deposit-paid" || !dee.Paid() || dee.DepositMarkedBy != "tess@example.org" || !dee.PaidEmailAt.Valid {
		t.Fatalf("confirmed deposit: %d %q %+v", w.Code, w.Header().Get("Location"), dee)
	}
	sent := e.fs.sent()
	if len(sent) != 2 || sent[1].To != "dee@example.org" || sent[1].ReplyTo != "ada@example.org" || !strings.Contains(sent[1].Subject, "deposit received") ||
		!strings.Contains(sent[1].Text, "Your deposit of £200") || !strings.Contains(sent[1].Text, "about £150 is still to pay") {
		t.Fatalf("deposit email: %+v", sent[len(sent)-1])
	}
	// A new date is a correction: no question, no email.
	if w := e.do(t, "POST", deposit, tess, url.Values{"paid_on": {"19/10/2026"}}); w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=deposit-updated" || len(e.fs.sent()) != 2 {
		t.Errorf("changing the date: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.do(t, "POST", trip+"/bookings/"+itoa(eli.ID)+"/deposit", tess, url.Values{"paid_on": {"20/10/2026"}, "confirm": {"1"}}); w.Code != 422 || eli.Paid() {
		t.Errorf("deposit for someone on the wait list: %d", w.Code)
	}
	// The record survives a cancellation (the club keeps the money) until someone removes it.
	e.do(t, "POST", trip+"/bookings/"+itoa(dee.ID)+"/status", ada, url.Values{"to": {"cancelled"}})
	if !dee.Paid() || !strings.Contains(e.do(t, "GET", trip, tess, nil).Body.String(), "deposit on record, paid 19/10/2026") {
		t.Error("a cancelled booking must keep its deposit record")
	}
	if w := e.do(t, "POST", deposit, tess, url.Values{"action": {"clear"}}); w.Code != 303 || dee.Paid() || len(e.fs.sent()) != 2 {
		t.Errorf("removing the record: %d", w.Code)
	}
}

// Sending an email again asks too; a failed send is reported and does not
// undo the change.
func TestResendAndFailedEmail(t *testing.T) {
	e := newTripEnv(t)
	ada, tess := e.fa.session("ada@example.org"), e.fa.session("tess@example.org")
	e.fs.err = errSend
	w := e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}, "confirm": {"1"}})
	dee := e.bookingOf(4)
	if w.Header().Get("Location") != "/trips/11?flash=booking-approved-noemail" || dee == nil || dee.Status != programmes.StatusApproved || dee.ApprovedEmailAt.Valid {
		t.Fatalf("failed email on accept: %q %+v", w.Header().Get("Location"), dee)
	}
	if body := e.do(t, "GET", "/trips/11?flash=booking-approved-noemail", ada, nil).Body.String(); !strings.Contains(body, "could not be sent") || !strings.Contains(body, "not emailed") {
		t.Error("the page should say that the email failed")
	}
	e.fs.err = nil
	email := trip + "/bookings/" + itoa(dee.ID) + "/email"
	if w := e.do(t, "POST", email, ada, url.Values{"email": {"approved"}}); w.Code != 200 || len(e.fs.sent()) != 0 || !strings.Contains(w.Body.String(), "Send this email to Dee Diver again") {
		t.Fatalf("resend must ask: %d", w.Code)
	}
	if w := e.do(t, "POST", email, ada, url.Values{"email": {"approved"}, "confirm": {"1"}}); w.Code != 303 || len(e.fs.sent()) != 1 || !dee.ApprovedEmailAt.Valid {
		t.Fatalf("resend: %d", w.Code)
	}
	if w := e.do(t, "POST", email, ada, url.Values{"email": {"paid"}, "confirm": {"1"}}); w.Code != 422 || len(e.fs.sent()) != 1 {
		t.Errorf("deposit email without a deposit: %d", w.Code)
	}
	if w := e.do(t, "POST", email, tess, url.Values{"email": {"approved"}, "confirm": {"1"}}); w.Code != 403 {
		t.Errorf("the Treasurer resending the acceptance: %d", w.Code)
	}
	if w := e.do(t, "POST", email, ada, url.Values{"email": {"newsletter"}, "confirm": {"1"}}); w.Code != 400 {
		t.Errorf("unknown email: %d", w.Code)
	}
	// Without payment details the confirmation warns, and the email points to the dive manager.
	delete(e.fp.settings, programmes.SettingPaymentDetails)
	body := e.do(t, "POST", email, ada, url.Values{"email": {"approved"}}).Body.String()
	if !strings.Contains(body, "payment details are not set") || !strings.Contains(body, "Ada Anchor will tell you how to pay") {
		t.Error("missing payment details")
	}
}

func TestPaymentDetails(t *testing.T) {
	e := newTripEnv(t)
	const path = "/trips/payment-details"
	for who, want := range map[string]int{"tess@example.org": 200, "dora@example.org": 200, "admin@example.org": 200, "ada@example.org": 403, "manager@example.org": 403} {
		if w := e.do(t, "GET", path, e.fa.session(who), nil); w.Code != want {
			t.Errorf("%s: %d, want %d", who, w.Code, want)
		}
	}
	if w := e.do(t, "POST", path, e.fa.session("ada@example.org"), url.Values{"value": {"mine"}}); w.Code != 403 {
		t.Errorf("a dive manager changing the bank details: %d", w.Code)
	}
	w := e.do(t, "POST", path, e.fa.session("tess@example.org"), url.Values{"value": {" Clidive\r\nSort code 11-11-11 "}})
	if w.Code != 303 || e.fp.settings[programmes.SettingPaymentDetails] != "Clidive\nSort code 11-11-11" {
		t.Errorf("save: %d %q", w.Code, e.fp.settings[programmes.SettingPaymentDetails])
	}
}

// A member sees their own places once the programme is released, and a
// dive manager their trips; the website's "spaces left" follows the
// bookings.
func TestMyTripsAndSpacesLeft(t *testing.T) {
	e := newTripEnv(t)
	ada, dee := e.fa.session("ada@example.org"), e.fa.session("dee@example.org")
	e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}, "confirm": {"1"}})
	if body := e.do(t, "GET", "/me", dee, nil).Body.String(); strings.Contains(body, "Spain") {
		t.Error("a member must not learn of a trip from their page before the programme is released")
	}
	if body := e.do(t, "GET", "/me", ada, nil).Body.String(); !strings.Contains(body, "Trips you are the dive manager of") || !strings.Contains(body, `href="/trips/11"`) {
		t.Error("the dive manager's page lacks their trip")
	}
	e.fp.progs[0].PublishedAt = day(2026, 10, 1)
	body := e.do(t, "GET", "/me", dee, nil).Body.String()
	if !strings.Contains(body, "Spain: Wrecks and pinnacles") || !strings.Contains(body, "accepted, awaiting deposit") || !strings.Contains(body, "27SPAIN") ||
		!strings.Contains(body, "ada@example.org") || strings.Contains(body, "Trips you are the dive manager of") {
		t.Error("member's own trips")
	}
	if w := e.do(t, "GET", trip, dee, nil); w.Code != 403 {
		t.Errorf("a member on the trip opening its bookings: %d", w.Code)
	}
	_, mem := e.api(t, "/api/programmes/dive/2027", apiToken)
	i := slices.IndexFunc(mem.Events, func(ev apiEvent) bool { return ev.DepositCode == "27SPAIN" })
	if *mem.Events[i].Spaces != 2 || *mem.Events[i].SpacesLeft != 1 || mem.Events[i].Full {
		t.Errorf("spaces left after one acceptance: %+v", mem.Events[i])
	}
	e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"approved"}, "confirm": {"1"}})
	_, pub := e.api(t, "/api/programmes/dive/2027", "")
	if !pub.Events[0].Full || pub.Events[0].Spaces != nil {
		t.Errorf("a full trip in the public view: %+v", pub.Events[0])
	}
	e.do(t, "POST", trip+"/bookings/"+itoa(e.bookingOf(4).ID)+"/deposit", ada, url.Values{"paid_on": {"01/10/2026"}, "confirm": {"1"}})
	if body := e.do(t, "GET", "/me", dee, nil).Body.String(); !strings.Contains(body, "confirmed") || !strings.Contains(body, "deposit received 01/10/2026") {
		t.Error("a paid place should read confirmed")
	}
}

func TestGrantTreasurer(t *testing.T) {
	e := newTripEnv(t)
	admin := e.fa.session("admin@example.org")
	e.do(t, "POST", "/admin/members/2/access", admin, url.Values{"access": {"member"}, "treasurer": {"1"}, "action": {"save"}})
	roles := e.fa.users["bob@example.org"].p.Roles
	if !slices.Contains(roles, auth.RoleTreasurer) || slices.Contains(roles, auth.RoleDivingOfficer) {
		t.Fatalf("roles: %v", roles)
	}
	bob := e.fa.session("bob@example.org")
	if w := e.do(t, "GET", "/trips", bob, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Treasurer") {
		t.Errorf("treasurer's trips: %d", w.Code)
	}
	if w := e.do(t, "GET", "/admin/members", bob, nil); w.Code != 403 {
		t.Errorf("treasurer on the member list: %d", w.Code)
	}
	if w := e.do(t, "GET", "/admin/programmes", bob, nil); w.Code != 403 {
		t.Errorf("treasurer on the programmes: %d", w.Code)
	}
}
