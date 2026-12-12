package web

import (
	"errors"
	"html"
	"net/http/httptest"
	"net/url"
	"regexp"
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

var confirmRE = regexp.MustCompile(`name="confirm" value="([0-9a-f]+)"`)

// confirm posts a form and, when the answer is the page that asks to
// confirm an email, posts it again with that page's confirmation value, as
// pressing its button does. It returns the last answer.
func (e *progEnv) confirm(t *testing.T, path, session string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	form.Del("confirm")
	w := e.do(t, "POST", path, session, form)
	m := confirmRE.FindStringSubmatch(w.Body.String())
	if w.Code != 200 || m == nil {
		return w
	}
	form.Set("confirm", m[1])
	form.Del("csrf_token")
	return e.do(t, "POST", path, session, form)
}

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
			trip + "/details":  {"details": {"Hacked"}},
		} {
			if w := e.do(t, "POST", path, who, form); w.Code != 403 {
				t.Errorf("POST %s: %d", path, w.Code)
			}
		}
	}
	if len(e.fp.bookings) != 0 || e.fp.event(11).Spaces.Int64 != 2 || e.fp.event(11).Details == "Hacked" || len(e.fp.audit) != 0 {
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
	// What the Treasurer sees: names, email addresses (to chase a payment) and deposits;
	// no membership warnings, no way to add or accept.
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	body := e.do(t, "GET", trip, tess, nil).Body.String()
	if !strings.Contains(body, "Eli Eel") || !strings.Contains(body, "eli@example.org") || strings.Contains(body, "Clidive membership ends") ||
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
// A trip's dive manager has no place on it until they are added like any
// other member: their trip page and their lists say so, and one button adds
// them. Nobody else is told: it is not the Diving Officer's job to chase.
func TestDiveManagerNotOnOwnTrip(t *testing.T) {
	e := newTripEnv(t)
	ada, admin, tess := e.fa.session("ada@example.org"), e.fa.session("admin@example.org"), e.fa.session("tess@example.org")
	body := e.do(t, "GET", trip, ada, nil).Body.String()
	for _, want := range []string{`id="organiser-gap"`, "You are not on this trip", `name="member_id" value="1"`, `name="note" value="Dive manager"`,
		`name="as" value="approved"`, "Add myself…", "does not take a space for you."} {
		if !strings.Contains(body, want) {
			t.Errorf("the dive manager's trip page lacks %q", want)
		}
	}
	for who, s := range map[string]string{"an admin": admin, "the Treasurer": tess} {
		if body := e.do(t, "GET", trip, s, nil).Body.String(); strings.Contains(body, "organiser-gap") || strings.Contains(body, "not on this trip") {
			t.Errorf("%s is told that the dive manager is not on the trip", who)
		}
	}
	if body := e.do(t, "GET", "/trips", ada, nil).Body.String(); !strings.Contains(body, "you are not on it") {
		t.Error("the dive manager's list does not flag the trip")
	}
	if body := e.do(t, "GET", "/trips", admin, nil).Body.String(); strings.Contains(body, "not on") {
		t.Error("the list of every trip flags the dive manager")
	}
	if body := e.do(t, "GET", "/me", ada, nil).Body.String(); !strings.Contains(body, "you are not on it") {
		t.Error("/me does not flag the trip")
	}
	// The button: the acceptance email is shown first, then she is on the trip like anyone else.
	form := url.Values{"member_id": {"1"}, "note": {"Dive manager"}, "as": {"approved"}}
	if w := e.do(t, "POST", trip+"/bookings", ada, form); w.Code != 200 || !strings.Contains(w.Body.String(), "Accept Ada Anchor on this trip") || e.bookingOf(1) != nil {
		t.Fatalf("adding herself must show the email first: %d", w.Code)
	}
	if w := e.confirm(t, trip+"/bookings", ada, form); w.Code != 303 {
		t.Fatalf("add herself: %d %s", w.Code, w.Body)
	}
	b := e.bookingOf(1)
	sent := e.fs.sent()
	if b == nil || b.Status != programmes.StatusApproved || b.Note != "Dive manager" || len(sent) != 1 || sent[0].To != "ada@example.org" ||
		!strings.Contains(sent[0].Subject, "please pay your deposit") {
		t.Fatalf("the dive manager's booking: %+v, emails %+v", b, sent)
	}
	body = e.do(t, "GET", trip, ada, nil).Body.String()
	if strings.Contains(body, "organiser-gap") || strings.Contains(body, `badge bg-azure-lt">dive manager`) {
		t.Error("once on the trip: no notice, and the note already says dive manager")
	}
	for _, path := range []string{"/trips", "/me"} {
		if body := e.do(t, "GET", path, ada, nil).Body.String(); strings.Contains(body, "you are not on it") {
			t.Errorf("%s still flags the trip", path)
		}
	}
	// Added through the ordinary form, without a note, her row is marked.
	b.Status = programmes.StatusCancelled
	if w := e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Ada Anchor"}, "as": {"waitlist"}}); w.Code != 303 {
		t.Fatalf("add by name: %d", w.Code)
	}
	if body := e.do(t, "GET", trip, ada, nil).Body.String(); strings.Contains(body, "organiser-gap") || !strings.Contains(body, `badge bg-azure-lt">dive manager`) {
		t.Error("on the wait list she is on the trip, and her row says dive manager")
	}
}

// On a full trip the dive manager is told to raise the spaces; the notice
// offers no button, not even for the wait list.
func TestDiveManagerNotOnFullTrip(t *testing.T) {
	e := newTripEnv(t)
	ada := e.fa.session("ada@example.org")
	e.fp.event(11).Spaces = nid(0)
	body := e.do(t, "GET", trip, ada, nil).Body.String()
	if !strings.Contains(body, "You are not on this trip") || !strings.Contains(body, "The trip is full: raise the number of spaces to add yourself.") ||
		strings.Contains(body, "Add myself") || strings.Contains(body, `name="member_id"`) {
		t.Error("a full trip tells the dive manager to raise the spaces, without a button")
	}
	if w := e.do(t, "POST", trip+"/bookings", ada, url.Values{"member_id": {"1"}, "as": {"approved"}}); w.Code != 422 {
		t.Errorf("accepting on a full trip: %d", w.Code)
	}
	if w := e.do(t, "POST", trip+"/bookings", ada, url.Values{"member_id": {"999"}, "as": {"waitlist"}}); w.Code != 422 {
		t.Errorf("an unknown member id: %d", w.Code)
	}
}

// Those who run a trip are pointed to the website's pages for dive managers.
func TestDiveManagerResources(t *testing.T) {
	e := newTripEnv(t)
	for who, want := range map[string]bool{"ada@example.org": true, "dora@example.org": true, "admin@example.org": true, "tess@example.org": false} {
		body := e.do(t, "GET", trip, e.fa.session(who), nil).Body.String()
		has := strings.Contains(body, "Dive manager resources") &&
			// Each link goes through the website's sign-in, which passes on to the page.
			strings.Contains(body, `href="https://www.clidive.org/login/?redirect_to=https%3A%2F%2Fwww.clidive.org%2Fdiving%2Fdm-support%2Fplanning-dive-trips%2F" target="_blank" rel="noopener"`) &&
			strings.Contains(body, `href="https://www.clidive.org/login/?redirect_to=https%3A%2F%2Fwww.clidive.org%2Fdiving%2Fdm-support%2F"`) &&
			strings.Contains(body, `href="https://www.clidive.org/login/?redirect_to=https%3A%2F%2Fwww.clidive.org%2Fdiving%2Fdive-programme%2F"`) && strings.Contains(body, "Booking Policy")
		if has != want {
			t.Errorf("%s: resources shown = %v, want %v", who, has, want)
		}
	}
	// A kind without such pages has no card.
	e.fp.progs[0].KindSlug = "training"
	e.fp.kinds[1].UsesBookings = true
	if body := e.do(t, "GET", trip, e.fa.session("admin@example.org"), nil); body.Code != 200 || strings.Contains(body.Body.String(), "resources</h2>") {
		t.Errorf("a kind without guides shows the card: %d", body.Code)
	}
}

// The dive manager edits the description of their own trip; the rest of the
// programme stays with the Diving Officer.
func TestDiveManagerEditsDetails(t *testing.T) {
	e := newTripEnv(t)
	ada, dora := e.fa.session("ada@example.org"), e.fa.session("dora@example.org")
	if body := e.do(t, "GET", trip, ada, nil).Body.String(); !strings.Contains(body, `action="/trips/11/details"`) {
		t.Fatal("the dive manager's trip page lacks the details form")
	} else if !strings.Contains(body, "including non-members") {
		t.Error("the details form does not say that the text is public")
	}
	if body := e.do(t, "GET", trip, e.fa.session("tess@example.org"), nil).Body.String(); strings.Contains(body, `action="/trips/11/details"`) {
		t.Error("the Treasurer is offered the details form")
	}
	w := e.do(t, "POST", trip+"/details", ada, url.Values{"details": {"  Meet at **8am**.\r\nBring a DSMB.  "}})
	if w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=trip-details" || e.fp.event(11).Details != "Meet at **8am**.\nBring a DSMB." {
		t.Fatalf("save details: %d %q", w.Code, e.fp.event(11).Details)
	}
	if got := e.fp.audit[len(e.fp.audit)-1]; got != "ada@example.org "+programmes.ActionEventUpdate {
		t.Errorf("audit = %q", got)
	}
	if body := e.do(t, "GET", trip, ada, nil).Body.String(); !strings.Contains(body, "Meet at **8am**.\nBring a DSMB.</textarea>") {
		t.Error("the form does not show the saved details")
	}
	long := strings.Repeat("x", programmes.MaxDetailsLen+1)
	if w := e.do(t, "POST", trip+"/details", ada, url.Values{"details": {long}}); w.Code != 422 || !strings.Contains(w.Body.String(), "too long") || !strings.Contains(w.Body.String(), long) {
		t.Errorf("too long: %d", w.Code)
	}
	// The Diving Officer can step in; the programme form is still not the dive manager's.
	if w := e.do(t, "POST", trip+"/details", dora, url.Values{"details": {""}}); w.Code != 303 || e.fp.event(11).Details != "" {
		t.Errorf("the Diving Officer clears the details: %d", w.Code)
	}
	if w := e.do(t, "GET", "/admin/programmes/dive/2027/events/11", ada, nil); w.Code != 403 {
		t.Errorf("the dive manager opens the programme form: %d", w.Code)
	}
}

// The confirmation page lets the dive manager reword the email, or do the
// same without sending one.
func TestConfirmationEditOrSkipEmail(t *testing.T) {
	e := newTripEnv(t)
	ada, tess := e.fa.session("ada@example.org"), e.fa.session("tess@example.org")
	add := url.Values{"member": {"Dee Diver"}, "as": {"approved"}}
	body := e.do(t, "POST", trip+"/bookings", ada, add).Body.String()
	for _, want := range []string{`<textarea class="form-control email-edit" id="email_text" name="email_text"`, "Hello Dee,", "You can change the message before it is sent.",
		`name="email_action" value="send"`, `name="email_action" value="skip"`, "Accept without an email"} {
		if !strings.Contains(body, want) {
			t.Errorf("confirmation page lacks %q", want)
		}
	}
	digest := func(path, session string, form url.Values) string {
		t.Helper()
		m := confirmRE.FindStringSubmatch(e.do(t, "POST", path, session, form).Body.String())
		if m == nil {
			t.Fatalf("%s: no confirmation page", path)
		}
		return m[1]
	}
	with := func(form url.Values, confirm string, extra ...string) url.Values {
		f := url.Values{"confirm": {confirm}}
		for k, v := range form {
			f[k] = v
		}
		for i := 0; i+1 < len(extra); i += 2 {
			f.Set(extra[i], extra[i+1])
		}
		return f
	}

	// An empty, oversized or undecodable message is refused, with the text kept in the box.
	d := digest(trip+"/bookings", ada, add)
	if w := e.do(t, "POST", trip+"/bookings", ada, with(add, d, "email_text", "  \r\n ")); w.Code != 422 || !strings.Contains(w.Body.String(), "The message is empty") || len(e.fp.bookings) != 0 {
		t.Errorf("empty message: %d", w.Code)
	}
	if w := e.do(t, "POST", trip+"/bookings", ada, with(add, d, "email_text", strings.Repeat("x", maxEmailText+1))); w.Code != 422 || !strings.Contains(w.Body.String(), "too long") || len(e.fp.bookings) != 0 {
		t.Errorf("long message: %d", w.Code)
	}
	if w := e.do(t, "POST", trip+"/bookings", ada, with(add, d, "email_text", "My own words \xff\xfe")); w.Code != 422 || !strings.Contains(w.Body.String(), "cannot be sent") || len(e.fp.bookings) != 0 {
		t.Errorf("message that is not UTF-8: %d", w.Code)
	}
	if w := e.do(t, "POST", trip+"/bookings", ada, with(add, d, "email_text", "Kept <b>in</b> the box\n"+strings.Repeat("x", maxEmailText))); !strings.Contains(w.Body.String(), "Kept &lt;b&gt;in&lt;/b&gt; the box") {
		t.Error("a refused message stays in the box, escaped")
	}
	// A confirmation that is not this email's saves and sends nothing, reworded or skipped.
	for _, action := range []string{"send", "skip"} {
		if w := e.do(t, "POST", trip+"/bookings", ada, with(add, "0123456789abcdef01234567", "email_text", "Other words", "email_action", action)); w.Code != 200 ||
			!strings.Contains(w.Body.String(), "has changed since you were shown it") || len(e.fp.bookings) != 0 || len(e.fs.sent()) != 0 {
			t.Errorf("stale confirmation with %s: %d", action, w.Code)
		}
	}
	// The dive manager's own wording is what is sent, as plain text.
	own := "Hi Dee,\r\n\r\nYou are on the trip. Pay me in cash on the day.\r\n\r\nAda"
	if w := e.do(t, "POST", trip+"/bookings", ada, with(add, d, "email_text", own, "email_action", "send")); w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=booking-approved" {
		t.Fatalf("reworded: %d %s", w.Code, w.Header().Get("Location"))
	}
	dee, sent := e.bookingOf(4), e.fs.sent()
	if len(sent) != 1 || sent[0].To != "dee@example.org" || sent[0].Text != "Hi Dee,\n\nYou are on the trip. Pay me in cash on the day.\n\nAda\n" || sent[0].HTML != "" ||
		!strings.Contains(sent[0].Subject, "you are accepted") || sent[0].ReplyTo != "ada@example.org" || dee == nil || !dee.ApprovedEmailAt.Valid {
		t.Fatalf("reworded email: %+v, booking %+v", sent, dee)
	}

	// The text as it was shown, posted back with the browser's line endings,
	// is the standard email, HTML alternative included.
	e.fm.add(members.Member{ID: 7, FirstName: "Gil", LastName: "Gurnard", Email1: "gil@example.org", BSACMemberID: "A7", MembershipExpiry: day(2028, 3, 31)})
	gil := url.Values{"member": {"Gil Gurnard"}, "as": {"waitlist"}}
	page := e.do(t, "POST", trip+"/bookings", ada, gil).Body.String()
	box := regexp.MustCompile(`(?s)<textarea[^>]*name="email_text"[^>]*>(.*?)</textarea>`).FindStringSubmatch(page)
	if box == nil {
		t.Fatal("no message box")
	}
	shown := html.UnescapeString(box[1])
	if w := e.do(t, "POST", trip+"/bookings", ada, with(gil, confirmRE.FindStringSubmatch(page)[1], "email_text", strings.ReplaceAll(shown, "\n", "\r\n"))); w.Code != 303 {
		t.Fatalf("unchanged text: %d", w.Code)
	}
	if sent := e.fs.sent(); len(sent) != 2 || strings.TrimSpace(sent[1].Text) != strings.TrimSpace(shown) || !strings.Contains(sent[1].HTML, "wait list") {
		t.Errorf("an unchanged message must go out as the standard email: %+v", sent)
	}

	// Without an email: the booking is saved, nothing is sent, and the page says so.
	eli := url.Values{"member": {"Eli Eel"}, "as": {"approved"}}
	w := e.do(t, "POST", trip+"/bookings", ada, with(eli, digest(trip+"/bookings", ada, eli), "email_action", "skip", "email_text", "ignored"))
	b := e.bookingOf(5)
	if w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=booking-approved-skipped" || b == nil || b.Status != programmes.StatusApproved ||
		b.ApprovedEmailAt.Valid || len(e.fs.sent()) != 2 {
		t.Fatalf("accept without an email: %d %s %+v", w.Code, w.Header().Get("Location"), b)
	}
	if body := e.do(t, "GET", "/trips/11?flash=booking-approved-skipped", ada, nil).Body.String(); !strings.Contains(body, "No email was sent, as you chose") || !strings.Contains(body, "not emailed") {
		t.Error("the trip page should say that no email was sent")
	}
	// Moving to the wait list and recording a deposit offer the same.
	status := trip + "/bookings/" + itoa(b.ID) + "/status"
	move := url.Values{"to": {"waitlist"}}
	if w := e.do(t, "POST", status, ada, with(move, digest(status, ada, move), "email_action", "skip")); w.Header().Get("Location") != "/trips/11?flash=booking-waitlisted-skipped" || b.Status != programmes.StatusWaitlist {
		t.Errorf("move without an email: %s", w.Header().Get("Location"))
	}
	deposit := trip + "/bookings/" + itoa(dee.ID) + "/deposit"
	paid := url.Values{"paid_on": {"20/10/2026"}}
	if w := e.do(t, "POST", deposit, tess, with(paid, digest(deposit, tess, paid), "email_action", "skip")); w.Header().Get("Location") != "/trips/11?flash=deposit-paid-skipped" || !dee.Paid() || dee.PaidEmailAt.Valid {
		t.Errorf("deposit without an email: %s %+v", w.Header().Get("Location"), dee)
	}
	if len(e.fs.sent()) != 2 {
		t.Errorf("emails sent without being asked: %d", len(e.fs.sent()))
	}
	// "Send again" is only an email: it can be reworded, but there is nothing to do without it.
	again := trip + "/bookings/" + itoa(dee.ID) + "/email"
	resend := url.Values{"email": {"paid"}}
	page = e.do(t, "POST", again, tess, resend).Body.String()
	if strings.Contains(page, `value="skip"`) || !strings.Contains(page, `name="email_text"`) {
		t.Error("the resend page offers the text to edit and no way to skip")
	}
	if w := e.do(t, "POST", again, tess, with(resend, digest(again, tess, resend), "email_action", "skip", "email_text", "Deposit received, thank you.")); w.Code != 303 ||
		len(e.fs.sent()) != 3 || e.fs.sent()[2].Text != "Deposit received, thank you.\n" || e.fs.sent()[2].HTML != "" {
		t.Errorf("resend: %d, %d emails", w.Code, len(e.fs.sent()))
	}
}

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
		"sort code 00-00-00", "Your place is not secured yet", `name="confirm" value="`, `name="member" value="dee diver"`,
		`name="note" value="boat handler"`, "Accept and send the email", "Cancel, change nothing"} {
		if !strings.Contains(body, want) {
			t.Errorf("confirmation page lacks %q", want)
		}
	}
	// A confirmation that is not this email's is not a confirmation: the
	// page is shown again and still nothing is saved or sent.
	form.Set("confirm", "1")
	if w := e.do(t, "POST", trip+"/bookings", ada, form); w.Code != 200 || len(e.fp.bookings) != 0 || len(e.fs.sent()) != 0 ||
		!strings.Contains(w.Body.String(), "has changed since you were shown it") {
		t.Fatalf("a made-up confirmation: %d, %d bookings, %d emails", w.Code, len(e.fp.bookings), len(e.fs.sent()))
	}
	w = e.confirm(t, trip+"/bookings", ada, form)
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
	for _, want := range []string{"Hello Dee,", "great to have you on board", "Dive manager: Ada Anchor", "please send the £200 deposit to the club account",
		"Clidive, sort code 00-00-00, account 12345678\nRef: 27SPAIN", "places are not held while a deposit is outstanding",
		"reply to this email to let Ada Anchor know.", "The estimated cost of the trip is £350", DiveProgrammeURL,
		// the standard information for accepted members
		"If this is your first trip", "£3 per item per day, capped at £10 per day", "You remain fully liable for the cost until a replacement is found."} {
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

// Putting someone on the wait list emails them too, after the same
// question, and so does accepting from it. A full trip refuses, and says how
// to make room.
func TestWaitlistFlow(t *testing.T) {
	e := newTripEnv(t)
	ada := e.fa.session("ada@example.org")
	add := func(name, as string, confirm bool) int {
		f := url.Values{"member": {name}, "as": {as}}
		if confirm {
			return e.confirm(t, trip+"/bookings", ada, f).Code
		}
		return e.do(t, "POST", trip+"/bookings", ada, f).Code
	}
	if add("Dee Diver", "approved", true) != 303 || add("Bob Buoy", "approved", true) != 303 {
		t.Fatal("filling the trip")
	}
	w := e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"approved"}})
	if w.Code != 422 || !strings.Contains(w.Body.String(), "The trip is full") || e.bookingOf(5) != nil {
		t.Fatalf("third acceptance on two spaces: %d", w.Code)
	}
	before := len(e.fs.sent())
	// The first post only asks, showing the wait list email.
	w = e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	if w.Code != 200 || e.bookingOf(5) != nil || len(e.fs.sent()) != before {
		t.Fatalf("the wait list must ask first: %d", w.Code)
	}
	for _, want := range []string{"Put Eli Eel on the wait list", "You are number 1 on the wait list", "please do not pay a deposit", "Add to the wait list and send the email"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("wait list confirmation lacks %q", want)
		}
	}
	// Eli is emailed; Fay has no address, so she is added without the question.
	if add("Eli Eel", "waitlist", true) != 303 || add("Fay Fin", "waitlist", false) != 303 {
		t.Fatal("adding to the wait list")
	}
	sent := e.fs.sent()
	if len(sent) != before+1 || sent[before].To != "eli@example.org" || sent[before].ReplyTo != "ada@example.org" ||
		!strings.Contains(sent[before].Subject, "you are on the wait list for Spain") || strings.Contains(sent[before].Text, "27SPAIN") ||
		strings.Contains(sent[before].Text, "sort code") || !e.bookingOf(5).WaitlistEmailAt.Valid {
		t.Fatalf("wait list email: %+v", sent[len(sent)-1])
	}
	before = len(e.fs.sent())
	eli, fay := e.bookingOf(5), e.bookingOf(6)
	if eli.WaitlistPosition.Int64 != 1 || fay.WaitlistPosition.Int64 != 2 {
		t.Fatalf("order: %d %d", eli.WaitlistPosition.Int64, fay.WaitlistPosition.Int64)
	}
	// The wait list says since when each member has been on it (27/10/2026 is the test's today).
	if body := e.do(t, "GET", trip, ada, nil).Body.String(); !strings.Contains(body, "On the list since") || strings.Count(body, "27/10/2026") < 2 ||
		!strings.Contains(body, "emailed 27/10/2026") || !strings.Contains(body, "not emailed") {
		t.Error("the wait list should show when each member joined it, and whether they were emailed")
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
	if w := e.confirm(t, status, ada, url.Values{"to": {"approved"}}); w.Code != 422 || eli.Status != programmes.StatusWaitlist {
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
	if w := e.confirm(t, status, ada, url.Values{"to": {"approved"}}); w.Code != 303 || eli.Status != programmes.StatusApproved ||
		len(e.fs.sent()) != before+1 || fay.WaitlistPosition.Int64 != 1 {
		t.Fatalf("confirmed acceptance: %d, %d emails", w.Code, len(e.fs.sent()))
	}
	// Back to the wait list asks and tells the member their place was released.
	w = e.do(t, "POST", status, ada, url.Values{"to": {"waitlist"}})
	if w.Code != 200 || eli.Status != programmes.StatusApproved || !strings.Contains(w.Body.String(), "Move Eli Eel to the wait list") ||
		!strings.Contains(w.Body.String(), "that place has been released") || !strings.Contains(w.Body.String(), "You are number 2 on the wait list") {
		t.Fatalf("moving back must ask first: %d", w.Code)
	}
	if w := e.confirm(t, status, ada, url.Values{"to": {"waitlist"}}); w.Code != 303 || eli.Status != programmes.StatusWaitlist || eli.WaitlistPosition.Int64 != 2 ||
		len(e.fs.sent()) != before+2 {
		t.Errorf("back to the wait list: %d, %d emails", w.Code, len(e.fs.sent()))
	}
	// Cancelling sends nothing and asks nothing.
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"cancelled"}}); w.Code != 303 || eli.Status != programmes.StatusCancelled || len(e.fs.sent()) != before+2 {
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
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	dee, eli := e.bookingOf(4), e.bookingOf(5)
	base := len(e.fs.sent()) // the acceptance and the wait list email
	deposit := trip + "/bookings/" + itoa(dee.ID) + "/deposit"
	if w := e.confirm(t, deposit, bob, url.Values{"paid_on": {"20/10/2026"}}); w.Code != 403 || dee.Paid() {
		t.Fatalf("another member recording a deposit: %d", w.Code)
	}
	for name, bad := range map[string]string{"empty": "", "american": "10/20/2026", "future": "28/10/2026", "words": "yesterday"} {
		if w := e.confirm(t, deposit, tess, url.Values{"paid_on": {bad}}); w.Code != 422 || dee.Paid() {
			t.Errorf("bad date (%s): %d", name, w.Code)
		}
	}
	w := e.do(t, "POST", deposit, tess, url.Values{"paid_on": {"20/10/2026"}})
	if w.Code != 200 || dee.Paid() || len(e.fs.sent()) != base || !strings.Contains(w.Body.String(), "Record the deposit of Dee Diver, paid on 20/10/2026") ||
		!strings.Contains(w.Body.String(), "Your place is confirmed") {
		t.Fatalf("recording a deposit must ask first: %d", w.Code)
	}
	w = e.confirm(t, deposit, tess, url.Values{"paid_on": {"20/10/2026"}})
	if w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=deposit-paid" || !dee.Paid() || dee.DepositMarkedBy != "tess@example.org" || !dee.PaidEmailAt.Valid {
		t.Fatalf("confirmed deposit: %d %q %+v", w.Code, w.Header().Get("Location"), dee)
	}
	sent := e.fs.sent()
	if len(sent) != base+1 || sent[base].To != "dee@example.org" || sent[base].ReplyTo != "ada@example.org" || !strings.Contains(sent[base].Subject, "deposit received") ||
		!strings.Contains(sent[base].Text, "Your deposit of £200") || !strings.Contains(sent[base].Text, "about £150 is still to pay") {
		t.Fatalf("deposit email: %+v", sent[len(sent)-1])
	}
	// A new date is a correction: no question, no email.
	if w := e.do(t, "POST", deposit, tess, url.Values{"paid_on": {"19/10/2026"}}); w.Code != 303 || w.Header().Get("Location") != "/trips/11?flash=deposit-updated" || len(e.fs.sent()) != base+1 {
		t.Errorf("changing the date: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.confirm(t, trip+"/bookings/"+itoa(eli.ID)+"/deposit", tess, url.Values{"paid_on": {"20/10/2026"}}); w.Code != 422 || eli.Paid() {
		t.Errorf("deposit for someone on the wait list: %d", w.Code)
	}
	// The record survives a cancellation (the club keeps the money) until someone removes it.
	e.do(t, "POST", trip+"/bookings/"+itoa(dee.ID)+"/status", ada, url.Values{"to": {"cancelled"}})
	if !dee.Paid() || !strings.Contains(e.do(t, "GET", trip, tess, nil).Body.String(), "deposit on record, paid 19/10/2026") {
		t.Error("a cancelled booking must keep its deposit record")
	}
	if w := e.do(t, "POST", deposit, tess, url.Values{"action": {"clear"}}); w.Code != 303 || dee.Paid() || len(e.fs.sent()) != base+1 {
		t.Errorf("removing the record: %d", w.Code)
	}
}

// Sending an email again asks too; a failed send is reported and does not
// undo the change.
func TestResendAndFailedEmail(t *testing.T) {
	e := newTripEnv(t)
	ada, tess := e.fa.session("ada@example.org"), e.fa.session("tess@example.org")
	e.fs.err = errSend
	w := e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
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
	if w := e.confirm(t, email, ada, url.Values{"email": {"approved"}}); w.Code != 303 || len(e.fs.sent()) != 1 || !dee.ApprovedEmailAt.Valid {
		t.Fatalf("resend: %d", w.Code)
	}
	if w := e.confirm(t, email, ada, url.Values{"email": {"paid"}}); w.Code != 422 || len(e.fs.sent()) != 1 {
		t.Errorf("deposit email without a deposit: %d", w.Code)
	}
	if w := e.confirm(t, email, tess, url.Values{"email": {"approved"}}); w.Code != 403 {
		t.Errorf("the Treasurer resending the acceptance: %d", w.Code)
	}
	if w := e.confirm(t, email, ada, url.Values{"email": {"newsletter"}}); w.Code != 400 {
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
	tess := e.fa.session("tess@example.org")
	// The page offers the standard information until the club writes its own.
	if body := e.do(t, "GET", path, tess, nil).Body.String(); !strings.Contains(body, "If this is your first trip") || !strings.Contains(body, "sort code 00-00-00") {
		t.Error("the page should show the payment details and the standard information")
	}
	w := e.do(t, "POST", path, tess, url.Values{"value": {" Clidive\r\nSort code 11-11-11 "}, "treasurer_email": {" Treasurer@Example.org "}, "notes": {DefaultAcceptedNotes}})
	if w.Code != 303 || e.fp.settings[programmes.SettingPaymentDetails] != "Clidive\nSort code 11-11-11" ||
		e.fp.settings[programmes.SettingTreasurerEmail] != "treasurer@example.org" || e.fp.settings[programmes.SettingAcceptedNotes] != "" {
		t.Errorf("save: %d %q", w.Code, e.fp.settings)
	}
	for name, form := range map[string]url.Values{"address": {"treasurer_email": {"not an address"}}, "two addresses": {"treasurer_email": {"a@example.org, b@example.org"}},
		"long": {"value": {strings.Repeat("x", 2001)}}} {
		if w := e.do(t, "POST", path, tess, form); w.Code != 422 {
			t.Errorf("bad %s: %d", name, w.Code)
		}
	}
	if e.fp.settings[programmes.SettingTreasurerEmail] != "treasurer@example.org" {
		t.Error("a refused save changed the settings")
	}
}

// The acceptance email: the member's "I have paid" goes to the dive manager
// and the Treasurer, and the club's own information replaces the standard.
func TestAcceptanceEmailSettings(t *testing.T) {
	e := newTripEnv(t)
	ada := e.fa.session("ada@example.org")
	e.fp.settings[programmes.SettingTreasurerEmail] = "treasurer@example.org"
	e.fp.settings[programmes.SettingAcceptedNotes] = "Gas fills are **£12** now.\n\n- bring a torch\n<script>alert(1)</script>"
	page := e.do(t, "POST", trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}}).Body.String()
	for _, want := range []string{"Ada Anchor &lt;ada@example.org&gt; and treasurer@example.org", "let Ada Anchor know, and cc the Treasurer\n(treasurer@example.org) in", "Gas fills are **£12** now."} {
		if !strings.Contains(page, want) {
			t.Errorf("confirmation page lacks %q", want)
		}
	}
	if strings.Contains(page, "If this is your first trip") {
		t.Error("the club's own information should replace the standard text")
	}
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
	sent := e.fs.sent()
	if len(sent) != 1 || sent[0].ReplyTo != "ada@example.org" || len(sent[0].ReplyToAlso) != 1 || sent[0].ReplyToAlso[0] != "treasurer@example.org" {
		t.Fatalf("replies: %+v", sent)
	}
	// The portal itself sends the Treasurer nothing: one email, to the member.
	if sent[0].To != "dee@example.org" || !strings.Contains(sent[0].HTML, `href="mailto:treasurer@example.org"`) {
		t.Errorf("recipient and the Treasurer's address in the text: %+v", sent[0])
	}
	if !strings.Contains(sent[0].HTML, "<strong>£12</strong>") || !strings.Contains(sent[0].HTML, "<li>bring a torch</li>") || strings.Contains(sent[0].HTML, "<script>") {
		t.Errorf("the information in the HTML email: %s", sent[0].HTML)
	}
	// The other emails are answered by the dive manager alone.
	e.confirm(t, trip+"/bookings/"+itoa(e.bookingOf(4).ID)+"/deposit", ada, url.Values{"paid_on": {"20/10/2026"}})
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	for _, m := range e.fs.sent()[1:] {
		if len(m.ReplyToAlso) != 0 || strings.Contains(m.Text, "Gas fills") {
			t.Errorf("%q should go back to the dive manager only, without the acceptance information", m.Subject)
		}
	}
}

// A member sees their own places once the programme is released, and a
// dive manager their trips; the website's "spaces left" follows the
// bookings.
func TestMyTripsAndSpacesLeft(t *testing.T) {
	e := newTripEnv(t)
	ada, dee := e.fa.session("ada@example.org"), e.fa.session("dee@example.org")
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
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
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"approved"}})
	_, pub := e.api(t, "/api/programmes/dive/2027", "")
	if !pub.Events[0].Full || pub.Events[0].Spaces != nil {
		t.Errorf("a full trip in the public view: %+v", pub.Events[0])
	}
	e.confirm(t, trip+"/bookings/"+itoa(e.bookingOf(4).ID)+"/deposit", ada, url.Values{"paid_on": {"01/10/2026"}})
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

// The Treasurer sees who to write to about a payment, on the trip and on
// the confirmation page, and has none of the dive manager's actions.
func TestTreasurerOnATrip(t *testing.T) {
	e := newTripEnv(t)
	ada, tess := e.fa.session("ada@example.org"), e.fa.session("tess@example.org")
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	dee, eli := e.bookingOf(4), e.bookingOf(5)
	deposit := trip + "/bookings/" + itoa(dee.ID) + "/deposit"
	page := e.do(t, "POST", deposit, tess, url.Values{"paid_on": {"20/10/2026"}}).Body.String()
	for _, want := range []string{"Dee Diver &lt;dee@example.org&gt;", "Ada Anchor &lt;ada@example.org&gt;", "Your place is confirmed"} {
		if !strings.Contains(page, want) {
			t.Errorf("the Treasurer's confirmation page lacks %q", want)
		}
	}
	e.confirm(t, deposit, ada, url.Values{"paid_on": {"20/10/2026"}})
	body := e.do(t, "GET", trip, tess, nil).Body.String()
	for _, want := range []string{`href="mailto:dee@example.org"`, `href="mailto:eli@example.org"`, "paid 20/10/2026", "recorded by ada@example.org"} {
		if !strings.Contains(body, want) {
			t.Errorf("the Treasurer's trip page lacks %q", want)
		}
	}
	// Eli's membership ends before the trip: a warning for the dive manager, not for the Treasurer.
	if strings.Contains(body, "Clidive membership ends") || !strings.Contains(e.do(t, "GET", trip, ada, nil).Body.String(), "Clidive membership ends 31 Mar 2027") {
		t.Error("membership warnings are for the dive manager only")
	}
	for path, form := range map[string]url.Values{
		trip + "/bookings/" + itoa(eli.ID) + "/status": {"to": {"approved"}},
		trip + "/bookings/" + itoa(dee.ID) + "/status": {"to": {"cancelled"}},
		trip + "/bookings/" + itoa(eli.ID) + "/move":   {"dir": {"up"}},
	} {
		if w := e.do(t, "POST", path, tess, form); w.Code != 403 {
			t.Errorf("Treasurer POST %s: %d", path, w.Code)
		}
	}
	if eli.Status != programmes.StatusWaitlist || dee.Status != programmes.StatusApproved {
		t.Error("a refused request changed a booking")
	}
	// The Treasurer may resend the deposit email, with confirmation.
	sent := len(e.fs.sent())
	if w := e.confirm(t, trip+"/bookings/"+itoa(dee.ID)+"/email", tess, url.Values{"email": {"paid"}}); w.Code != 303 || len(e.fs.sent()) != sent+1 {
		t.Errorf("Treasurer resending the deposit email: %d", w.Code)
	}
}

// The dive manager of one trip has no way into another's, by any route.
func TestAnotherTripsDiveManager(t *testing.T) {
	e := newTripEnv(t)
	ada, bob := e.fa.session("ada@example.org"), e.fa.session("bob@example.org")
	// Bob (member 2) manages trip 13; Ada's trip is 11.
	e.fp.events = append(e.fp.events, programmes.Event{ID: 13, ProgrammeID: 1, StartsOn: day(2027, 6, 1).Time, Title: "Bob's trip",
		Spaces: nid(5), Deposit: pounds(t, "50"), OrganiserMemberID: nid(2)})
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"waitlist"}})
	dee, eli := itoa(e.bookingOf(4).ID), itoa(e.bookingOf(5).ID)
	if w := e.do(t, "GET", "/trips/13", bob, nil); w.Code != 200 {
		t.Fatalf("Bob on his own trip: %d", w.Code)
	}
	audit, emails := len(e.fp.audit), len(e.fs.sent())
	for path, form := range map[string]url.Values{
		// straight at Ada's trip: not his
		"/trips/11":                              nil,
		"/trips/11/bookings/" + dee + "/status":  {"to": {"cancelled"}},
		"/trips/11/bookings/" + dee + "/deposit": {"paid_on": {"20/10/2026"}},
		"/trips/11/bookings/" + dee + "/email":   {"email": {"approved"}},
		"/trips/11/bookings/" + eli + "/move":    {"dir": {"up"}},
		// Ada's bookings through his own trip: not there
		"/trips/13/bookings/" + dee + "/status":  {"to": {"cancelled"}},
		"/trips/13/bookings/" + dee + "/deposit": {"paid_on": {"20/10/2026"}},
		"/trips/13/bookings/" + dee + "/email":   {"email": {"approved"}},
		"/trips/13/bookings/" + eli + "/move":    {"dir": {"up"}},
	} {
		method, want := "POST", 404
		if form == nil {
			method = "GET"
		}
		if strings.HasPrefix(path, "/trips/11") {
			want = 403
		}
		w := e.do(t, method, path, bob, form)
		if w.Code != want || strings.Contains(w.Body.String(), "dee@example.org") {
			t.Errorf("Bob %s %s: %d, want %d", method, path, w.Code, want)
		}
	}
	if len(e.fp.audit) != audit || len(e.fs.sent()) != emails {
		t.Errorf("Bob changed or sent something: %v", e.fp.audit[audit:])
	}
}

// What the review found: spaces through the programme form, a second
// acceptance that says nothing about emails, a member accepted again with
// their deposit on record, trips without a deposit, and cancelled trips.
func TestBookingEdgeCases(t *testing.T) {
	e := newTripEnv(t)
	ada, dora := e.fa.session("ada@example.org"), e.fa.session("dora@example.org")
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Dee Diver"}, "as": {"approved"}})
	e.confirm(t, trip+"/bookings", ada, url.Values{"member": {"Eli Eel"}, "as": {"approved"}})
	dee := e.bookingOf(4)
	status, deposit := trip+"/bookings/"+itoa(dee.ID)+"/status", trip+"/bookings/"+itoa(dee.ID)+"/deposit"

	// The Diving Officer's trip form cannot cut the spaces below the two accepted.
	form := url.Values{"starts_on": {"09/10/2027"}, "title": {"Wrecks"}, "location": {"Spain"}, "deposit_code": {"27SPAIN"}, "deposit": {"200"}, "cost": {"350"},
		"organiser": {"Ada Anchor"}, "spaces": {"1"}}
	if w := e.do(t, "POST", "/admin/programmes/dive/2027/events/11", dora, form); w.Code != 422 || e.fp.event(11).Spaces.Int64 != 2 ||
		!strings.Contains(w.Body.String(), "already accepted") {
		t.Errorf("programme form cutting the spaces: %d, spaces %d", w.Code, e.fp.event(11).Spaces.Int64)
	}

	// Accepting someone already accepted (a double click) claims no email.
	sent := len(e.fs.sent())
	if w := e.do(t, "POST", status, ada, url.Values{"to": {"approved"}}); w.Header().Get("Location") != "/trips/11?flash=booking-unchanged" || len(e.fs.sent()) != sent {
		t.Errorf("accepting twice: %d %q", w.Code, w.Header().Get("Location"))
	}

	// Paid, back to the wait list, accepted again: the email does not ask for the deposit twice.
	e.confirm(t, deposit, ada, url.Values{"paid_on": {"20/10/2026"}})
	e.confirm(t, status, ada, url.Values{"to": {"waitlist"}})
	page := e.do(t, "POST", status, ada, url.Values{"to": {"approved"}}).Body.String()
	if !strings.Contains(page, "already on record, so your place is confirmed") || strings.Contains(page, "Your place is not secured yet") ||
		strings.Contains(page, "please pay your deposit") {
		t.Error("re-accepting a paid member must not ask for the deposit again")
	}

	// A member archived since their booking was cancelled cannot be brought back.
	e.do(t, "POST", status, ada, url.Values{"to": {"cancelled"}})
	e.fm.members[4].DeletedAt = day(2026, 10, 1)
	if w := e.confirm(t, status, ada, url.Values{"to": {"waitlist"}}); w.Code != 422 || dee.Status != programmes.StatusCancelled {
		t.Errorf("bringing back an archived member: %d", w.Code)
	}

	// A trip without a deposit: nothing to record, and no "awaiting deposit".
	e.fp.events[0].Deposit = members.Money{}
	eli := e.bookingOf(5)
	if w := e.confirm(t, trip+"/bookings/"+itoa(eli.ID)+"/deposit", ada, url.Values{"paid_on": {"20/10/2026"}}); w.Code != 422 || eli.Paid() {
		t.Errorf("deposit on a trip without one: %d", w.Code)
	}
	if body := e.do(t, "GET", trip, ada, nil).Body.String(); strings.Contains(body, "awaiting deposit</span>") || !strings.Contains(body, "no deposit for this trip") {
		t.Error("a trip without a deposit should not show members as awaiting one")
	}
	e.fp.events[0].Deposit = pounds(t, "200")

	// A cancelled trip: no new deposits, no emails, nobody accepted.
	e.fp.events[0].CancelledAt = day(2026, 10, 20)
	sent = len(e.fs.sent())
	for path, form := range map[string]url.Values{
		trip + "/bookings/" + itoa(eli.ID) + "/deposit": {"paid_on": {"20/10/2026"}},
		trip + "/bookings/" + itoa(eli.ID) + "/email":   {"email": {"approved"}},
		trip + "/bookings": {"member": {"Fay Fin"}, "as": {"waitlist"}},
	} {
		if w := e.confirm(t, path, ada, form); w.Code != 422 {
			t.Errorf("cancelled trip, POST %s: %d", path, w.Code)
		}
	}
	if eli.Paid() || len(e.fs.sent()) != sent || e.bookingOf(6) != nil {
		t.Error("something happened on a cancelled trip")
	}

	// A kind that takes no bookings has no trip pages.
	e.fp.progs = append(e.fp.progs, programmes.Programme{ID: 2, KindSlug: "training", Year: 2027, Title: "Training programme 2027"})
	e.fp.events = append(e.fp.events, programmes.Event{ID: 20, ProgrammeID: 2, StartsOn: day(2027, 2, 1).Time, Title: "Ocean Diver"})
	if w := e.do(t, "GET", "/trips/20", e.fa.session("admin@example.org"), nil); w.Code != 404 {
		t.Errorf("a course is not a trip: %d", w.Code)
	}
}
