package web

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/mail"
	"github.com/clidive410/membership/internal/programmes"
)

// Trips are the programme events that take bookings. A trip's page is for
// its dive manager, who needs no role: the rights come from being assigned
// to the trip (auth.Principal.CanRunEvent, which the Diving Officer and
// admins also pass). The Treasurer sees every trip and records deposits,
// and nothing else.
//
// Every action that emails a member (accepting them, recording their
// deposit, resending either email) first shows the email and asks for
// confirmation (confirmEmail). The portal has no JavaScript, so the
// confirmation is a page: the same form posted again with confirm=1.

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
	page("POST", trip+"/bookings", s.handleBookingAdd)
	page("POST", booking+"/status", s.handleBookingStatus)
	page("POST", booking+"/move", s.handleBookingMove)
	page("POST", booking+"/deposit", s.handleBookingDeposit)
	page("POST", booking+"/email", s.handleBookingEmail)
}

// tripAccess is what the viewer may do on one trip.
type tripAccess struct {
	Run      bool // the dive manager's rights: bookings, wait list, spaces, emails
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
	Today                        string                 // dd/mm/yyyy
	PaymentDetailsSet            bool
	Form                         url.Values
	Error                        string
}

func (s *Server) renderTrip(w http.ResponseWriter, r *http.Request, status int, t *programmes.Trip, kind *programmes.Kind, acc tripAccess, form url.Values, errMsg string) {
	bookings, err := s.opt.Programmes.Bookings(r.Context(), t.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := tripData{T: t, Kind: kind, Access: acc, Path: s.url(tripPath(t.ID)), Today: s.today().Format(ukDateLayout), Form: form, Error: errMsg}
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

// ---- Confirming an email ----

type confirmData struct {
	T       *programmes.Trip
	Path    string // the trip page
	Action  string // form action (in-app URL)
	What    string // what will happen, e.g. "Accept Bea Diver on this trip"
	Button  string // e.g. "Accept and send the email"
	Msg     mail.Message
	Fields  url.Values // the posted fields, to post again
	Warning string
}

// confirmEmail reports whether the posted form has been confirmed. If not,
// it renders the confirmation page: what will happen, the email exactly as
// it will be sent, and the same form to post again with confirm=1.
func (s *Server) confirmEmail(w http.ResponseWriter, r *http.Request, t *programmes.Trip, what, button, warning string, msg mail.Message) bool {
	if r.PostForm.Get("confirm") == "1" {
		return true
	}
	fields := url.Values{}
	for k, v := range r.PostForm {
		if k != "csrf_token" && k != "confirm" {
			fields[k] = v
		}
	}
	s.render(w, r, http.StatusOK, "tripconfirm", "Confirm", confirmData{T: t, Path: s.url(tripPath(t.ID)), Action: s.url(r.URL.Path),
		What: what, Button: button, Msg: msg, Fields: fields, Warning: warning})
	return false
}

// sendBookingEmail sends one of the booking emails and records it. It
// returns a flash suffix: "" when sent, "-noemail" when the email failed
// (the change itself is already saved).
func (s *Server) sendBookingEmail(r *http.Request, t *programmes.Trip, b *programmes.Booking, which string, msg mail.Message) string {
	err := s.opt.Mailer.Send(r.Context(), msg)
	if err == nil {
		err = s.opt.Programmes.MarkEmailed(r.Context(), b.ID, which, s.opt.Now())
	}
	if err != nil {
		s.opt.Log.Error("booking email failed", "trip", t.ID, "booking", b.ID, "email", which, "err", err)
		return "-noemail"
	}
	s.opt.Log.Info("booking email sent", "trip", t.ID, "booking", b.ID, "email", which, "by", principalFrom(r.Context()).UserID)
	return ""
}

// bookingMessage renders a booking email with the club's payment details.
// warning is set when the email will lack something the member needs.
func (s *Server) bookingMessage(r *http.Request, which string, t *programmes.Trip, b *programmes.Booking) (msg mail.Message, warning string, err error) {
	details, err := s.opt.Programmes.Setting(r.Context(), programmes.SettingPaymentDetails)
	if err != nil {
		return msg, "", err
	}
	if which == programmes.EmailApproved && strings.TrimSpace(details) == "" && t.Deposit.Valid && t.Deposit.Pence > 0 {
		warning = "The club's payment details are not set, so this email cannot tell the member how to pay."
	}
	msg, err = tripMessage(which, t, b, details)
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
	name := strings.Join(strings.Fields(r.PostForm.Get("member")), " ")
	i := slices.IndexFunc(all, func(o programmes.Organiser) bool { return strings.EqualFold(o.Name, name) })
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
	actor := principalFrom(r.Context()).Actor()
	if status == programmes.StatusApproved {
		// The email goes out with the booking: show it first.
		m, err := s.opt.Members.GetMember(r.Context(), memberID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		preview := &programmes.Booking{EventID: t.ID, MemberID: m.ID, MemberName: m.FullName(), MemberEmail: m.Email1, Status: status,
			MembershipExpiry: m.MembershipExpiry, BSACMemberID: m.BSACMemberID, BSACRenewalDue: m.BSACRenewalDue}
		if preview.MemberEmail != "" {
			msg, warning, err := s.bookingMessage(r, programmes.EmailApproved, t, preview)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
			if !s.confirmEmail(w, r, t, "Accept "+preview.MemberName+" on this trip", "Accept and send the email", warning, msg) {
				return
			}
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
		s.tripRedirect(w, r, t, "booking-waitlisted")
	default:
		s.tripRedirect(w, r, t, "booking-approved"+s.emailApproved(r, t, b))
	}
}

// emailApproved sends the "accepted" email for a booking that has just
// been approved and returns the flash suffix ("-nomail" when the member has
// no email address).
func (s *Server) emailApproved(r *http.Request, t *programmes.Trip, b *programmes.Booking) string {
	if b.MemberEmail == "" {
		return "-noaddress"
	}
	msg, _, err := s.bookingMessage(r, programmes.EmailApproved, t, b)
	if err != nil {
		s.opt.Log.Error("booking email failed", "trip", t.ID, "booking", b.ID, "err", err)
		return "-noemail"
	}
	return s.sendBookingEmail(r, t, b, programmes.EmailApproved, msg)
}

// handleBookingStatus accepts a booking from the wait list (to=approved),
// moves it back to the wait list or cancels it.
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
			if !s.confirmEmail(w, r, t, "Accept "+b.MemberName+" on this trip", "Accept and send the email", warning, msg) {
				return
			}
		}
	}
	changed, err := s.opt.Programmes.SetBookingStatus(r.Context(), principalFrom(r.Context()).Actor(), b.ID, to, s.opt.Now())
	switch {
	case errors.Is(err, programmes.ErrFull):
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, full)
		return
	case errors.Is(err, programmes.ErrEventClosed):
		s.renderTrip(w, r, http.StatusUnprocessableEntity, t, kind, acc, nil, "This trip is cancelled.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	flash := map[string]string{programmes.StatusApproved: "booking-approved", programmes.StatusWaitlist: "booking-waitlisted",
		programmes.StatusCancelled: "booking-cancelled"}[to]
	if changed && approving {
		if nb, err := s.opt.Programmes.Booking(r.Context(), b.ID); err == nil {
			flash += s.emailApproved(r, t, nb)
		}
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
	if err := s.opt.Programmes.MoveWaitlist(r.Context(), principalFrom(r.Context()).Actor(), b.ID, dir == "up"); err != nil {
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
	}
	first := !b.Paid()
	if first && b.MemberEmail != "" {
		msg, _, err := s.bookingMessage(r, programmes.EmailPaid, t, b)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if !s.confirmEmail(w, r, t, "Record the deposit of "+b.MemberName+", paid on "+paidOn.Time.Format(ukDateLayout),
			"Record and send the email", "", msg) {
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
	flash := "deposit-paid"
	if nowPaid {
		if b.MemberEmail == "" {
			flash += "-noaddress"
		} else if msg, _, err := s.bookingMessage(r, programmes.EmailPaid, t, b); err != nil {
			flash += "-noemail"
		} else {
			flash += s.sendBookingEmail(r, t, b, programmes.EmailPaid, msg)
		}
	} else {
		flash = "deposit-updated"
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
	if !s.confirmEmail(w, r, t, "Send this email to "+b.MemberName+" again", "Send the email", warning, msg) {
		return
	}
	s.tripRedirect(w, r, t, "email-sent"+s.sendBookingEmail(r, t, b, which, msg))
}

// ---- Payment details ----

type paymentDetailsData struct {
	Value string
}

func (s *Server) handlePaymentDetails(w http.ResponseWriter, r *http.Request) {
	if !principalFrom(r.Context()).Can(auth.PermEditPaymentDetails) {
		s.forbidden(w, r)
		return
	}
	v, err := s.opt.Programmes.Setting(r.Context(), programmes.SettingPaymentDetails)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "paymentdetails", "Payment details", paymentDetailsData{Value: v})
}

func (s *Server) handlePaymentDetailsSave(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if !p.Can(auth.PermEditPaymentDetails) {
		s.forbidden(w, r)
		return
	}
	v := cleanText(r.PostForm.Get("value"))
	if len(v) > 2000 {
		s.renderError(w, r, http.StatusUnprocessableEntity, "The text is too long.")
		return
	}
	if err := s.opt.Programmes.SetSetting(r.Context(), p.Actor(), programmes.SettingPaymentDetails, v); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, s.url("/trips/payment-details")+"?flash=payment-details-saved", http.StatusSeeOther)
}
