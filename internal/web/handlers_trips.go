package web

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/mail"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// Trips are the programme events that take bookings. A trip's page is for
// its dive manager, who needs no role: the rights come from being assigned
// to the trip (auth.Principal.CanRunEvent, which the Diving Officer and
// admins also pass). The Treasurer sees every trip, with the members' email
// addresses (to chase a wrong or missing payment), and records deposits;
// accepting, cancelling and the membership warnings are not theirs.
//
// Every action that emails a member (accepting them, putting them on the
// wait list, recording their deposit, resending an email) first shows the
// email and asks for confirmation (confirmEmail), where its text can be
// reworded or the email left out. The portal has no JavaScript, so the
// confirmation is a page: the same form posted again with the email's digest.

func (s *Server) tripRoutes(r *mux.Router) {
	page := func(method, path string, h http.HandlerFunc) {
		methods := []string{method}
		if method == http.MethodGet {
			methods = append(methods, http.MethodHead)
		}
		r.Handle(path, s.requireSignIn(h)).Methods(methods...)
	}
	const trip, booking = "/trips/{id:[0-9]+}", "/trips/{id:[0-9]+}/bookings/{bid:[0-9]+}"
	page("GET", "/trips", s.handleTripList)
	page("GET", "/trips/payment-details", s.handlePaymentDetails)
	page("POST", "/trips/payment-details", s.handlePaymentDetailsSave)
	page("GET", trip, s.handleTripShow)
	page("POST", trip+"/spaces", s.handleTripSpaces)
	page("POST", trip+"/details", s.handleTripDetails)
	page("POST", trip+"/bookings", s.handleBookingAdd)
	page("POST", booking+"/status", s.handleBookingStatus)
	page("POST", booking+"/move", s.handleBookingMove)
	page("POST", booking+"/deposit", s.handleBookingDeposit)
	page("POST", booking+"/email", s.handleBookingEmail)
}

// tripAccess is what the viewer may do on one trip.
type tripAccess struct {
	Run      bool // the dive manager's rights: bookings, wait list, spaces, details, emails
	Deposits bool // record deposits
}

func (s *Server) forbidden(w http.ResponseWriter, r *http.Request) {
	s.renderError(w, r, http.StatusForbidden, "You do not have permission to do this.")
}

// loadTrip resolves the route's trip and what the viewer may do on it. It
// answers the request itself when the viewer may not even see the trip.
func (s *Server) loadTrip(w http.ResponseWriter, r *http.Request) (*programmes.Trip, *programmes.Kind, tripAccess, bool) {
	p := principalFrom(r.Context())
	id, _ := pathID(r, "id")
	t, err := s.opt.Programmes.Trip(r.Context(), id)
	var kind *programmes.Kind
	if err == nil {
		kind, err = s.opt.Programmes.Kind(r.Context(), t.KindSlug)
	}
	if errors.Is(err, programmes.ErrNotFound) || (err == nil && !kind.UsesBookings) {
		s.renderError(w, r, http.StatusNotFound, "No such trip.")
		return nil, nil, tripAccess{}, false
	} else if err != nil {
		s.serverError(w, r, err)
		return nil, nil, tripAccess{}, false
	}
	run := p.CanRunEvent(t.KindSlug, t.OrganiserMemberID.Int64)
	acc := tripAccess{Run: run, Deposits: run || p.Can(auth.PermMarkDeposits)}
	if !run && !p.Can(auth.PermViewTrips) {
		s.opt.Log.Warn("permission denied", "user_id", p.UserID, "trip", t.ID, "path", r.URL.Path)
		s.forbidden(w, r)
		return nil, nil, tripAccess{}, false
	}
	return t, kind, acc, true
}

// loadBooking resolves the route's booking {bid} on the trip.
func (s *Server) loadBooking(w http.ResponseWriter, r *http.Request, t *programmes.Trip) (*programmes.Booking, bool) {
	id, _ := pathID(r, "bid")
	b, err := s.opt.Programmes.Booking(r.Context(), id)
	if errors.Is(err, programmes.ErrNotFound) || (err == nil && b.EventID != t.ID) {
		s.renderError(w, r, http.StatusNotFound, "No such booking.")
		return nil, false
	} else if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	return b, true
}

// tripHasDeposit reports whether the trip asks for a deposit.
func tripHasDeposit(t *programmes.Trip) bool { return t.Deposit.Valid && t.Deposit.Pence > 0 }

func tripPath(id int64) string { return "/trips/" + strconv.FormatInt(id, 10) }

func (s *Server) tripRedirect(w http.ResponseWriter, r *http.Request, t *programmes.Trip, flash string) {
	http.Redirect(w, r, s.url(tripPath(t.ID))+"?flash="+flash, http.StatusSeeOther)
}

// today is the current day in club time, at midnight UTC like stored dates.
func (s *Server) today() time.Time {
	y, m, d := s.opt.Now().In(s.opt.Location).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// ---- List ----

type tripListData struct {
	Trips []programmes.Trip
	All   bool // every trip (Diving Officer, Treasurer, admin), else the viewer's own
}

func (s *Server) handleTripList(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	d := tripListData{All: p.Can(auth.PermViewTrips)}
	if !d.All && p.MemberID == 0 {
		s.forbidden(w, r)
		return
	}
	organiser := p.MemberID
	if d.All {
		organiser = 0
	}
	var err error
	if d.Trips, err = s.opt.Programmes.Trips(r.Context(), organiser, s.today()); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "trips", "Trips", d)
}

// ---- One trip ----

type bookingRow struct {
	B          programmes.Booking
	Issues     []string // membership problems, for the dive manager
	DaysUnpaid int
}

type tripData struct {
	T                            *programmes.Trip
	Kind                         *programmes.Kind
	Access                       tripAccess
	Path                         string
	Approved, Waiting, Cancelled []bookingRow
	Paid                         int
	Members                      []programmes.Organiser // who can be added
	// AddSelf is the viewer's member id when they are this trip's dive
	// manager and are neither accepted nor on its wait list: the page then
	// says so and offers to add them. 0 otherwise. Only the dive manager is
	// told; it is not the Diving Officer's job to chase.
	AddSelf           int64
	Today             string // dd/mm/yyyy
	PaymentDetailsSet bool
	HasDeposit        bool // the trip asks for a deposit
	Form              url.Values
	Error             string
}

func (s *Server) renderTrip(w http.ResponseWriter, r *http.Request, status int, t *programmes.Trip, kind *programmes.Kind, acc tripAccess, form url.Values, errMsg string) {
	bookings, err := s.opt.Programmes.Bookings(r.Context(), t.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := tripData{T: t, Kind: kind, Access: acc, Path: s.url(tripPath(t.ID)), Today: s.today().Format(ukDateLayout), Form: form, Error: errMsg,
		HasDeposit: tripHasDeposit(t)}
	if d.Form == nil {
		d.Form = url.Values{}
	}
	now := s.opt.Now()
	for i := range bookings {
		row := bookingRow{B: bookings[i], DaysUnpaid: bookings[i].DaysUnpaid(now)}
		if acc.Run {
			row.Issues = bookings[i].MembershipIssues(t.LastDay())
		}
		switch bookings[i].Status {
		case programmes.StatusApproved:
			d.Approved = append(d.Approved, row)
			if bookings[i].Paid() {
				d.Paid++
			}
		case programmes.StatusWaitlist:
			d.Waiting = append(d.Waiting, row)
		case programmes.StatusCancelled:
			d.Cancelled = append(d.Cancelled, row)
		}
	}
	if acc.Run {
		all, err := s.opt.Programmes.Organisers(r.Context())
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		// Offer the members who are not on the trip already.
		on := map[int64]bool{}
		for i := range bookings {
			if bookings[i].Status != programmes.StatusCancelled {
				on[bookings[i].MemberID] = true
			}
		}
		d.Members = slices.DeleteFunc(all, func(o programmes.Organiser) bool { return on[o.ID] })
		if id := t.OrganiserMemberID; id.Valid && id.Int64 == principalFrom(r.Context()).MemberID && !t.Cancelled() &&
			slices.ContainsFunc(d.Members, func(o programmes.Organiser) bool { return o.ID == id.Int64 }) {
			d.AddSelf = id.Int64
		}
		details, err := s.opt.Programmes.Setting(r.Context(), programmes.SettingPaymentDetails)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.PaymentDetailsSet = strings.TrimSpace(details) != ""
	}
	s.render(w, r, status, "trip", tripName(&t.Event), d)
}

func (s *Server) handleTripShow(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	s.renderTrip(w, r, http.StatusOK, t, kind, acc, nil, "")
}

func (s *Server) handleTripSpaces(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	if !acc.Run {
		s.forbidden(w, r)
		return
	}
	var spaces sql.NullInt64
	if v := strings.TrimSpace(r.PostForm.Get("spaces")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 || n > 999 {
			s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, r.PostForm, "Spaces must be a whole number between 0 and 999, or empty for no limit.")
			return
		}
		spaces = sql.NullInt64{Int64: n, Valid: true}
	}
	err := s.opt.Programmes.SetSpaces(r.Context(), principalFrom(r.Context()).Actor(), t.ID, spaces)
	switch {
	case errors.Is(err, programmes.ErrBelowBooked):
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, r.PostForm,
			"There are already "+strconv.FormatInt(t.Booked, 10)+" accepted on this trip. Move someone to the wait list first.")
	case err != nil:
		s.serverError(w, r, err)
	default:
		s.tripRedirect(w, r, t, "trip-spaces")
	}
}

// handleTripDetails saves the trip's details text, the one field of the
// programme that its dive manager may edit; the rest is the Diving Officer's.
func (s *Server) handleTripDetails(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	if !acc.Run {
		s.forbidden(w, r)
		return
	}
	details := cleanText(r.PostForm.Get("details"))
	if len(details) > programmes.MaxDetailsLen {
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, r.PostForm, "The details are too long.")
		return
	}
	if err := s.opt.Programmes.SetDetails(r.Context(), principalFrom(r.Context()).Actor(), t.ID, details); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.tripRedirect(w, r, t, "trip-details")
}

// ---- Confirming an email ----

type confirmData struct {
	T      *programmes.Trip
	Path   string // the trip page
	Action string // form action (in-app URL)
	What   string // what will happen, e.g. "Accept Bea Diver on this trip"
	Button string // e.g. "Accept and send the email"
	// Skip labels the button that does the same without sending an email,
	// e.g. "Accept without an email"; "" when the email is all there is to do.
	Skip    string
	Msg     mail.Message
	Text    string     // the message as it is in the box: Msg.Text, or the user's own wording
	ToName  string     // the member's name
	Digest  string     // of Msg: posted back as "confirm"
	Fields  url.Values // the posted fields, to post again
	Warning string
	Error   string
}

// maxEmailText is the longest message a user may write on the confirmation
// page, in bytes. The longest standard email is about 4,000.
const maxEmailText = 20000

// emailPlan is the answer of the confirmation page: the email to send, or
// none because the user chose to send none (skipped) or because there was
// nothing to confirm (the member has no email address).
type emailPlan struct {
	msg     *mail.Message
	skipped bool
}

// emailDigest identifies an email's recipient and words. The confirmation
// page posts it back, so that what is sent is what was shown.
func emailDigest(m mail.Message) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{m.To, m.ReplyTo, m.ReplyToName, m.Subject, m.Text, m.HTML}, m.ReplyToAlso...), "\x00")))
	return hex.EncodeToString(sum[:12])
}

// confirmEmail reports whether the posted form answers the confirmation
// page for exactly this email, and with what: the email to send, which is
// msg or msg with the user's own wording, or, when skip is offered, no
// email at all. If not, it renders the confirmation page: what will happen,
// the email with its text in a box to edit, and the same form to post again
// with the email's digest as "confirm".
//
// The digest is of the standard email, so one that has changed since it was
// shown (the payment details were edited, say) is shown again rather than
// sent unseen, with or without the user's changes. skip is the label of the
// button that sends nothing; "" offers none.
//
// A reworded email is sent as plain text only: the HTML alternative of the
// standard email would no longer say the same.
func (s *Server) confirmEmail(w http.ResponseWriter, r *http.Request, t *programmes.Trip, toName, what, button, skip, warning string, msg mail.Message) (emailPlan, bool) {
	digest, got := emailDigest(msg), r.PostForm.Get("confirm")
	text, errMsg := msg.Text, ""
	if got == digest {
		if skip != "" && r.PostForm.Get("email_action") == "skip" {
			return emailPlan{skipped: true}, true
		}
		edited, posted := r.PostForm["email_text"]
		if !posted || cleanText(edited[0]) == cleanText(msg.Text) {
			return emailPlan{msg: &msg}, true
		}
		switch text = cleanText(edited[0]); {
		case text == "":
			errMsg = "The message is empty. Write it, or cancel."
			if skip != "" {
				errMsg = "The message is empty. Write it, or use the button that sends no email."
			}
		case len(text) > maxEmailText:
			errMsg = "The message is too long."
		case !utf8.ValidString(text) || strings.ContainsRune(text, 0):
			errMsg = "The message has characters that cannot be sent. Please type it again."
		default:
			msg.Text, msg.HTML = text+"\n", ""
			// Not the address: it is personal data. The "booking email sent"
			// line that follows a successful send names the booking.
			s.opt.Log.Info("booking email reworded on the confirmation page", "trip", t.ID, "by", principalFrom(r.Context()).UserID)
			return emailPlan{msg: &msg}, true
		}
	} else if got != "" {
		warning = strings.TrimSpace("This email has changed since you were shown it, so any change you made to it has been dropped. Please read it again before sending. " + warning)
	}
	fields := url.Values{}
	for k, v := range r.PostForm {
		if k != "csrf_token" && k != "confirm" && k != "email_text" && k != "email_action" {
			fields[k] = v
		}
	}
	status := http.StatusOK
	if errMsg != "" {
		status = http.StatusUnprocessableEntity
	}
	s.render(w, r, status, "tripconfirm", "Confirm", confirmData{T: t, Path: s.url(tripPath(t.ID)), Action: s.url(r.URL.Path),
		What: what, Button: button, Skip: skip, Msg: msg, Text: text, ToName: toName, Digest: digest, Fields: fields, Warning: warning, Error: errMsg})
	return emailPlan{}, false
}

// sendBookingEmail sends one of the booking emails and records it. It
// returns a flash suffix: "" when sent, "-noemail" when the email failed
// (the change itself is already saved).
func (s *Server) sendBookingEmail(r *http.Request, t *programmes.Trip, b *programmes.Booking, which string, msg mail.Message) string {
	if err := s.opt.Mailer.Send(r.Context(), msg); err != nil {
		s.opt.Log.Error("booking email failed", "trip", t.ID, "booking", b.ID, "email", which, "err", err)
		return "-noemail"
	}
	// The email is out: failing to note it must not read as "not sent".
	if err := s.opt.Programmes.MarkEmailed(r.Context(), b.ID, which, s.opt.Now()); err != nil {
		s.opt.Log.Error("booking email sent but not recorded", "trip", t.ID, "booking", b.ID, "email", which, "err", err)
	}
	s.opt.Log.Info("booking email sent", "trip", t.ID, "booking", b.ID, "email", which, "by", principalFrom(r.Context()).UserID)
	return ""
}

// tripEmailSettings loads what the committee has set for the trip emails.
func (s *Server) tripEmailSettings(r *http.Request) (set tripEmailSettings, err error) {
	for name, dst := range map[string]*string{programmes.SettingPaymentDetails: &set.PaymentDetails,
		programmes.SettingTreasurerEmail: &set.TreasurerEmail, programmes.SettingAcceptedNotes: &set.Notes} {
		if *dst, err = s.opt.Programmes.Setting(r.Context(), name); err != nil {
			return set, err
		}
	}
	return set, nil
}

// bookingMessage renders a booking email with the club's payment details.
// warning is set when the email will lack something the member needs.
func (s *Server) bookingMessage(r *http.Request, which string, t *programmes.Trip, b *programmes.Booking) (msg mail.Message, warning string, err error) {
	set, err := s.tripEmailSettings(r)
	if err != nil {
		return msg, "", err
	}
	if which == programmes.EmailApproved && strings.TrimSpace(set.PaymentDetails) == "" && t.Deposit.Valid && t.Deposit.Pence > 0 {
		warning = "The club's payment details are not set, so this email cannot tell the member how to pay."
	}
	msg, err = tripMessage(which, t, b, set)
	return msg, warning, err
}

// ---- Bookings ----

func (s *Server) handleBookingAdd(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	if !acc.Run {
		s.forbidden(w, r)
		return
	}
	fail := func(msg string) { s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, r.PostForm, msg) }
	status := r.PostForm.Get("as")
	if status != programmes.StatusApproved && status != programmes.StatusWaitlist {
		fail("Choose whether to accept the member or put them on the wait list.")
		return
	}
	all, err := s.opt.Programmes.Organisers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// The member is picked by name in the form, or named by id by the
	// button that adds the trip's dive manager.
	name := strings.Join(strings.Fields(r.PostForm.Get("member")), " ")
	i := slices.IndexFunc(all, func(o programmes.Organiser) bool { return strings.EqualFold(o.Name, name) })
	if v := r.PostForm.Get("member_id"); v != "" {
		id, _ := strconv.ParseInt(v, 10, 64)
		i = slices.IndexFunc(all, func(o programmes.Organiser) bool { return o.ID == id })
	}
	if i < 0 {
		fail("Start typing a name and pick the member from the suggestions.")
		return
	}
	memberID := all[i].ID
	note := strings.TrimSpace(r.PostForm.Get("note"))
	if len(note) > 255 {
		fail("The note is too long.")
		return
	}
	if status == programmes.StatusApproved && t.Availability().Full() {
		fail("The trip is full. Raise the number of spaces, or put the member on the wait list.")
		return
	}
	// Refuse what cannot work before asking to confirm an email for it.
	existing, err := s.opt.Programmes.Bookings(r.Context(), t.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if slices.ContainsFunc(existing, func(b programmes.Booking) bool {
		return b.MemberID == memberID && b.Status != programmes.StatusCancelled
	}) {
		fail(all[i].Name + " is already on this trip.")
		return
	}
	if t.Cancelled() {
		fail("This trip is cancelled.")
		return
	}
	actor := principalFrom(r.Context()).Actor()
	// Either way the member is emailed with the booking: show the email first.
	var plan emailPlan // what the dive manager chose on the confirmation page
	which, what, button, skip := programmes.EmailApproved, "Accept %s on this trip", "Accept and send the email", "Accept without an email"
	if status == programmes.StatusWaitlist {
		which, what, button, skip = programmes.EmailWaitlist, "Put %s on the wait list", "Add to the wait list and send the email", "Add to the wait list without an email"
	}
	m, err := s.opt.Members.GetMember(r.Context(), memberID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	preview := &programmes.Booking{EventID: t.ID, MemberID: m.ID, MemberName: m.FullName(), MemberEmail: m.Email1, Status: programmes.StatusCancelled,
		MembershipExpiry: m.MembershipExpiry, BSACMemberID: m.BSACMemberID, BSACRenewalDue: m.BSACRenewalDue}
	if preview.MemberEmail != "" {
		msg, warning, err := s.bookingMessage(r, which, t, preview)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		var ok bool
		if plan, ok = s.confirmEmail(w, r, t, preview.MemberName, strings.Replace(what, "%s", preview.MemberName, 1), button, skip, warning, msg); !ok {
			return
		}
	}
	b, err := s.opt.Programmes.AddBooking(r.Context(), actor, t.ID, memberID, status, note, s.opt.Now())
	switch {
	case errors.Is(err, programmes.ErrFull):
		fail("The trip is full. Raise the number of spaces, or put the member on the wait list.")
	case errors.Is(err, programmes.ErrAlreadyBooked):
		fail(all[i].Name + " is already on this trip.")
	case errors.Is(err, programmes.ErrNoMember), errors.Is(err, programmes.ErrEventClosed):
		fail("This member cannot be added to this trip.")
	case err != nil:
		s.serverError(w, r, err)
	case status == programmes.StatusWaitlist:
		s.tripRedirect(w, r, t, "booking-waitlisted"+s.emailConfirmed(r, t, b, programmes.EmailWaitlist, plan))
	default:
		s.tripRedirect(w, r, t, "booking-approved"+s.emailConfirmed(r, t, b, programmes.EmailApproved, plan))
	}
}

// emailConfirmed sends the email that was confirmed for a booking that
// has just been accepted or put on the wait list, and returns the flash
// suffix. Without one nothing is sent: the dive manager chose to send
// none, or the member had no email address when the dive manager was asked.
func (s *Server) emailConfirmed(r *http.Request, t *programmes.Trip, b *programmes.Booking, which string, plan emailPlan) string {
	switch {
	case plan.skipped:
		return "-skipped"
	case plan.msg == nil:
		return "-noaddress"
	}
	return s.sendBookingEmail(r, t, b, which, *plan.msg)
}

// handleBookingStatus accepts a booking from the wait list (to=approved),
// moves it (back) to the wait list, both of which email the member after
// confirmation, or cancels it, which emails nobody.
func (s *Server) handleBookingStatus(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	if !acc.Run {
		s.forbidden(w, r)
		return
	}
	b, ok := s.loadBooking(w, r, t)
	if !ok {
		return
	}
	to := r.PostForm.Get("to")
	if to != programmes.StatusApproved && to != programmes.StatusWaitlist && to != programmes.StatusCancelled {
		s.renderError(w, r, http.StatusBadRequest, "Unknown action.")
		return
	}
	full := "The trip is full. Raise the number of spaces before accepting " + b.MemberName + "."
	approving := to == programmes.StatusApproved && b.Status != programmes.StatusApproved
	var plan emailPlan
	if approving {
		if t.Availability().Full() {
			s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, full)
			return
		}
		if b.MemberEmail != "" {
			preview := *b
			preview.Status = programmes.StatusApproved
			msg, warning, err := s.bookingMessage(r, programmes.EmailApproved, t, &preview)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			var ok bool
			if plan, ok = s.confirmEmail(w, r, t, b.MemberName, "Accept "+b.MemberName+" on this trip", "Accept and send the email", "Accept without an email", warning, msg); !ok {
				return
			}
		}
	}
	// Moving someone to the wait list (back from accepted, or from
	// cancelled) tells them too.
	waitlisting := to == programmes.StatusWaitlist && b.Status != programmes.StatusWaitlist
	if waitlisting && b.MemberEmail != "" && !t.Cancelled() {
		msg, _, err := s.bookingMessage(r, programmes.EmailWaitlist, t, b)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		var ok bool
		if plan, ok = s.confirmEmail(w, r, t, b.MemberName, "Move "+b.MemberName+" to the wait list", "Move and send the email", "Move without an email", "", msg); !ok {
			return
		}
	}
	changed, err := s.opt.Programmes.SetBookingStatus(r.Context(), principalFrom(r.Context()).Actor(), t.ID, b.ID, to, s.opt.Now())
	switch {
	case errors.Is(err, programmes.ErrFull):
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, full)
		return
	case errors.Is(err, programmes.ErrEventClosed):
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, "This trip is cancelled.")
		return
	case errors.Is(err, programmes.ErrNoMember):
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, b.MemberName+" is no longer a current member.")
		return
	case errors.Is(err, programmes.ErrNotFound):
		s.renderError(w, r, http.StatusNotFound, "No such booking.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	if !changed {
		s.tripRedirect(w, r, t, "booking-unchanged") // a double submit: say nothing about emails
		return
	}
	flash := map[string]string{programmes.StatusApproved: "booking-approved", programmes.StatusWaitlist: "booking-waitlisted",
		programmes.StatusCancelled: "booking-cancelled"}[to]
	switch {
	case approving:
		flash += s.emailConfirmed(r, t, b, programmes.EmailApproved, plan)
	case waitlisting:
		flash += s.emailConfirmed(r, t, b, programmes.EmailWaitlist, plan)
	}
	s.tripRedirect(w, r, t, flash)
}

func (s *Server) handleBookingMove(w http.ResponseWriter, r *http.Request) {
	t, _, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	if !acc.Run {
		s.forbidden(w, r)
		return
	}
	b, ok := s.loadBooking(w, r, t)
	if !ok {
		return
	}
	dir := r.PostForm.Get("dir")
	if dir != "up" && dir != "down" {
		s.renderError(w, r, http.StatusBadRequest, "Unknown action.")
		return
	}
	if err := s.opt.Programmes.MoveWaitlist(r.Context(), principalFrom(r.Context()).Actor(), t.ID, b.ID, dir == "up"); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, s.url(tripPath(t.ID))+"#waitlist", http.StatusSeeOther)
}

// handleBookingDeposit records a deposit (paid_on, dd/mm/yyyy) or, with
// action=clear, removes the record.
func (s *Server) handleBookingDeposit(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	if !acc.Deposits {
		s.forbidden(w, r)
		return
	}
	b, ok := s.loadBooking(w, r, t)
	if !ok {
		return
	}
	actor := principalFrom(r.Context()).Actor()
	if r.PostForm.Get("action") == "clear" {
		if _, err := s.opt.Programmes.SetDeposit(r.Context(), actor, b.ID, sql.NullTime{}, s.opt.Now()); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.tripRedirect(w, r, t, "deposit-cleared")
		return
	}
	fail := func(msg string) { s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, msg) }
	paidOn, err := parseUKDate(r.PostForm.Get("paid_on"))
	switch {
	case err != nil || !paidOn.Valid:
		fail("Enter the date of the payment as dd/mm/yyyy.")
		return
	case paidOn.Time.After(s.today()):
		fail("The date of the payment cannot be in the future.")
		return
	case b.Status != programmes.StatusApproved:
		fail("A deposit can only be recorded for a member who is accepted on the trip.")
		return
	case t.Cancelled():
		fail("This trip is cancelled.")
		return
	case !tripHasDeposit(t):
		fail("This trip has no deposit. The Diving Officer sets the deposit on the programme.")
		return
	}
	first := !b.Paid()
	var plan emailPlan
	if first && b.MemberEmail != "" {
		msg, _, err := s.bookingMessage(r, programmes.EmailPaid, t, b)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		var ok bool
		if plan, ok = s.confirmEmail(w, r, t, b.MemberName, "Record the deposit of "+b.MemberName+", paid on "+paidOn.Time.Format(ukDateLayout),
			"Record and send the email", "Record without an email", "", msg); !ok {
			return
		}
	}
	nowPaid, err := s.opt.Programmes.SetDeposit(r.Context(), actor, b.ID, paidOn, s.opt.Now())
	switch {
	case errors.Is(err, programmes.ErrNotApproved):
		fail("A deposit can only be recorded for a member who is accepted on the trip.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	flash := "deposit-updated"
	if nowPaid {
		// Only the email that was shown and confirmed is sent.
		switch {
		case plan.msg != nil:
			flash = "deposit-paid" + s.sendBookingEmail(r, t, b, programmes.EmailPaid, *plan.msg)
		case plan.skipped:
			flash = "deposit-paid-skipped"
		case b.MemberEmail == "":
			flash = "deposit-paid-noaddress"
		default:
			flash = "deposit-paid-noemail"
		}
	}
	s.tripRedirect(w, r, t, flash)
}

// handleBookingEmail sends one of the booking's emails again.
func (s *Server) handleBookingEmail(w http.ResponseWriter, r *http.Request) {
	t, kind, acc, ok := s.loadTrip(w, r)
	if !ok {
		return
	}
	b, ok := s.loadBooking(w, r, t)
	if !ok {
		return
	}
	which := r.PostForm.Get("email")
	allowed := (which == programmes.EmailApproved && acc.Run) || (which == programmes.EmailPaid && acc.Deposits)
	if which != programmes.EmailApproved && which != programmes.EmailPaid {
		s.renderError(w, r, http.StatusBadRequest, "Unknown email.")
		return
	}
	if !allowed {
		s.forbidden(w, r)
		return
	}
	fail := func(msg string) { s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, msg) }
	switch {
	case t.Cancelled():
		fail("This trip is cancelled.")
		return
	case b.Status != programmes.StatusApproved:
		fail(b.MemberName + " is not accepted on this trip.")
		return
	case which == programmes.EmailPaid && !b.Paid():
		fail("No deposit is recorded for " + b.MemberName + ".")
		return
	case b.MemberEmail == "":
		fail(b.MemberName + " has no email address on record.")
		return
	}
	msg, warning, err := s.bookingMessage(r, which, t, b)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Sending is all this does, so there is nothing to do "without an email".
	plan, ok := s.confirmEmail(w, r, t, b.MemberName, "Send this email to "+b.MemberName+" again", "Send the email", "", warning, msg)
	if !ok {
		return
	}
	s.tripRedirect(w, r, t, "email-sent"+s.sendBookingEmail(r, t, b, which, *plan.msg))
}

// ---- Payment details ----

type paymentDetailsData struct {
	Set          tripEmailSettings
	DefaultNotes string
	Error        string
}

func (s *Server) handlePaymentDetails(w http.ResponseWriter, r *http.Request) {
	if !principalFrom(r.Context()).Can(auth.PermEditPaymentDetails) {
		s.forbidden(w, r)
		return
	}
	set, err := s.tripEmailSettings(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "paymentdetails", "Trip emails", paymentDetailsData{Set: set, DefaultNotes: DefaultAcceptedNotes})
}

func (s *Server) handlePaymentDetailsSave(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if !p.Can(auth.PermEditPaymentDetails) {
		s.forbidden(w, r)
		return
	}
	set := tripEmailSettings{PaymentDetails: cleanText(r.PostForm.Get("value")), TreasurerEmail: members.NormalizeEmail(r.PostForm.Get("treasurer_email")),
		Notes: cleanText(r.PostForm.Get("notes"))}
	msg := ""
	switch {
	case len(set.PaymentDetails) > 2000:
		msg = "The payment details are too long."
	case len(set.Notes) > 10000:
		msg = "The information for accepted members is too long."
	case set.TreasurerEmail != "" && (!members.LooksLikeEmail(set.TreasurerEmail) || len(set.TreasurerEmail) > 254):
		msg = "The Treasurer's address does not look like an email address."
	}
	if msg != "" {
		s.render(w, r, http.StatusUnprocessableEntity, "paymentdetails", "Trip emails", paymentDetailsData{Set: set, DefaultNotes: DefaultAcceptedNotes, Error: msg})
		return
	}
	// The standard text typed back unchanged is "no text of our own".
	if set.Notes == DefaultAcceptedNotes {
		set.Notes = ""
	}
	current, err := s.tripEmailSettings(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, f := range []struct{ name, old, new string }{{programmes.SettingPaymentDetails, current.PaymentDetails, set.PaymentDetails},
		{programmes.SettingTreasurerEmail, current.TreasurerEmail, set.TreasurerEmail}, {programmes.SettingAcceptedNotes, current.Notes, set.Notes}} {
		if f.old == f.new {
			continue
		}
		if err := s.opt.Programmes.SetSetting(r.Context(), p.Actor(), f.name, f.new); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	http.Redirect(w, r, s.url("/trips/payment-details")+"?flash=payment-details-saved", http.StatusSeeOther)
}
