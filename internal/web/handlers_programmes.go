package web

import (
	"bytes"
	"context"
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
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// ProgrammeStore is the subset of *programmes.Store used by the handlers.
type ProgrammeStore interface {
	Kinds(ctx context.Context) ([]programmes.Kind, error)
	Kind(ctx context.Context, slug string) (*programmes.Kind, error)
	ListProgrammes(ctx context.Context) ([]programmes.Summary, error)
	Programme(ctx context.Context, kind string, year int) (*programmes.Programme, error)
	LatestReleased(ctx context.Context, kind string, now time.Time) (*programmes.Programme, error)
	CreateProgramme(ctx context.Context, a members.Actor, p *programmes.Programme, copyFromYear int) (int, error)
	UpdateProgramme(ctx context.Context, a members.Actor, p *programmes.Programme) error
	SetPublished(ctx context.Context, a members.Actor, id int64, publish bool, now time.Time) error
	Events(ctx context.Context, programmeID int64) ([]programmes.Event, error)
	Event(ctx context.Context, id int64) (*programmes.Event, error)
	CreateEvent(ctx context.Context, a members.Actor, e *programmes.Event, suggestCode bool) error
	UpdateEvent(ctx context.Context, a members.Actor, e *programmes.Event) error
	SetEventCancelled(ctx context.Context, a members.Actor, id int64, cancel bool, now time.Time) error
	Organisers(ctx context.Context) ([]programmes.Organiser, error)

	// Trips: bookings on events (see handlers_trips.go).
	Trips(ctx context.Context, organiserMemberID int64, from time.Time) ([]programmes.Trip, error)
	Trip(ctx context.Context, eventID int64) (*programmes.Trip, error)
	Bookings(ctx context.Context, eventID int64) ([]programmes.Booking, error)
	Booking(ctx context.Context, id int64) (*programmes.Booking, error)
	AddBooking(ctx context.Context, a members.Actor, eventID, memberID int64, status, note string, now time.Time) (*programmes.Booking, error)
	SetBookingStatus(ctx context.Context, a members.Actor, eventID, bookingID int64, status string, now time.Time) (bool, error)
	MoveWaitlist(ctx context.Context, a members.Actor, eventID, bookingID int64, up bool) error
	SetDeposit(ctx context.Context, a members.Actor, bookingID int64, paidOn sql.NullTime, now time.Time) (bool, error)
	SetSpaces(ctx context.Context, a members.Actor, eventID int64, spaces sql.NullInt64) error
	SetDetails(ctx context.Context, a members.Actor, eventID int64, details string) error
	MemberBookings(ctx context.Context, memberID int64, from, now time.Time) ([]programmes.MemberBooking, error)
	MarkEmailed(ctx context.Context, bookingID int64, which string, now time.Time) error
	Setting(ctx context.Context, name string) (string, error)
	SetSetting(ctx context.Context, a members.Actor, name, value string) error
}

// Dates on the programme pages are typed and shown the British way,
// dd/mm/yyyy. The fields are plain text inputs: a browser's own date
// picker follows the computer's language settings and shows mm/dd/yyyy on
// one set to US English, whatever the page says.
const (
	ukDateLayout     = "02/01/2006"
	ukDateTimeLayout = "02/01/2006 15:04"
)

// parseUKDate parses dd/mm/yyyy (d/m/yyyy and ISO yyyy-mm-dd are accepted
// too); "" yields NULL.
func parseUKDate(s string) (sql.NullTime, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullTime{}, nil
	}
	for _, layout := range []string{"2/1/2006", members.DateLayout} {
		if t, err := time.Parse(layout, s); err == nil {
			return sql.NullTime{Time: t, Valid: true}, nil
		}
	}
	return sql.NullTime{}, errors.New("not a date")
}

// parseUKDateTime parses "dd/mm/yyyy hh:mm" in loc (the ISO form
// "yyyy-mm-ddThh:mm" is accepted too).
func parseUKDateTime(s string, loc *time.Location) (time.Time, error) {
	s = strings.Join(strings.Fields(s), " ")
	for _, layout := range []string{"2/1/2006 15:04", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("not a date and time")
}

func (s *Server) programmeRoutes(r *mux.Router, route func(method, path string, perm auth.Permission, h http.HandlerFunc)) {
	// For the club website, server to server (see handleProgrammeAPI).
	const kindRE = "{kind:[a-z][a-z0-9-]*}"
	r.HandleFunc("/api/programmes/"+kindRE+"/{year:current|[0-9]{4}}", s.handleProgrammeAPI).Methods(http.MethodGet, http.MethodHead)

	// The route permission opens the pages; each handler then checks the
	// kind (Principal.CanManageProgramme).
	v := auth.PermViewProgrammes
	const one = "/programmes/" + kindRE + "/{year:[0-9]{4}}"
	route("GET", "/programmes", v, s.handleProgrammeList)
	route("POST", "/programmes", v, s.handleProgrammeCreate)
	route("GET", one, v, s.handleProgrammeShow)
	route("POST", one, v, s.handleProgrammeUpdate)
	route("POST", one+"/release", v, s.handleProgrammeRelease)
	route("GET", one+"/preview", v, s.handleProgrammePreview)
	route("GET", one+"/programme.pdf", v, s.handleProgrammePDF)
	route("GET", one+"/events/new", v, s.handleEventNew)
	route("POST", one+"/events", v, s.handleEventCreate)
	route("GET", one+"/events/{id:[0-9]+}", v, s.handleEventEdit)
	route("POST", one+"/events/{id:[0-9]+}", v, s.handleEventUpdate)
	route("POST", one+"/events/{id:[0-9]+}/{action:cancel|restore}", v, s.handleEventCancel)
}

// programmeState says where a programme is in its release.
type programmeState struct {
	Released  bool
	Scheduled bool   // not released yet, timed release set
	At        string // release time in club time, "" for a draft
}

func (s *Server) stateOf(p *programmes.Programme) programmeState {
	now := s.opt.Now()
	st := programmeState{Released: p.Released(now)}
	st.Scheduled = !st.Released && p.PublishAt.Valid
	if at := p.ReleasedAt(); at.Valid {
		st.At = at.Time.In(s.opt.Location).Format("Mon 2 Jan 2006 15:04")
	}
	return st
}

func programmePath(p *programmes.Programme) string {
	return "/admin/programmes/" + p.KindSlug + "/" + strconv.Itoa(p.Year)
}

// ---- List and create ----

type programmeRow struct {
	P       programmes.Summary
	Kind    programmes.Kind
	State   programmeState
	CanEdit bool
}

type programmesData struct {
	Rows     []programmeRow
	Kinds    []programmes.Kind // kinds the viewer may create
	NextYear int
	Form     url.Values
	Error    string
}

func (s *Server) programmesData(r *http.Request) (programmesData, error) {
	p := principalFrom(r.Context())
	d := programmesData{NextYear: s.opt.Now().In(s.opt.Location).Year() + 1, Form: url.Values{}}
	kinds, err := s.opt.Programmes.Kinds(r.Context())
	if err != nil {
		return d, err
	}
	byKind := map[string]programmes.Kind{}
	for _, k := range kinds {
		byKind[k.Slug] = k
		if p.CanManageProgramme(k.Slug) {
			d.Kinds = append(d.Kinds, k)
		}
	}
	list, err := s.opt.Programmes.ListProgrammes(r.Context())
	if err != nil {
		return d, err
	}
	for i := range list {
		d.Rows = append(d.Rows, programmeRow{P: list[i], Kind: byKind[list[i].KindSlug], State: s.stateOf(&list[i].Programme),
			CanEdit: p.CanManageProgramme(list[i].KindSlug)})
	}
	return d, nil
}

func (s *Server) handleProgrammeList(w http.ResponseWriter, r *http.Request) {
	d, err := s.programmesData(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "programmes", "Programmes", d)
}

func (s *Server) handleProgrammeCreate(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	fail := func(msg string) {
		d, err := s.programmesData(r)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Form, d.Error = r.PostForm, msg
		s.render(w, r, http.StatusUnprocessableEntity, "programmes", "Programmes", d)
	}
	kind, err := s.opt.Programmes.Kind(r.Context(), r.PostForm.Get("kind"))
	if errors.Is(err, programmes.ErrNotFound) {
		fail("Choose a kind of programme.")
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !p.CanManageProgramme(kind.Slug) {
		s.renderError(w, r, http.StatusForbidden, "You do not have permission to do this.")
		return
	}
	year, err := strconv.Atoi(strings.TrimSpace(r.PostForm.Get("year")))
	if err != nil || !programmes.ValidYear(year) {
		fail("Enter a year, e.g. " + strconv.Itoa(s.opt.Now().Year()+1) + ".")
		return
	}
	np := &programmes.Programme{KindSlug: kind.Slug, Year: year, Title: programmes.DefaultTitle(kind, year)}
	copyFrom := 0
	if r.PostForm.Get("copy") == "1" {
		if _, err := s.opt.Programmes.Programme(r.Context(), kind.Slug, year-1); err == nil {
			copyFrom = year - 1
		} else if !errors.Is(err, programmes.ErrNotFound) {
			s.serverError(w, r, err)
			return
		}
	}
	switch _, err := s.opt.Programmes.CreateProgramme(r.Context(), p.Actor(), np, copyFrom); {
	case errors.Is(err, programmes.ErrExists):
		fail("There is already a " + strings.ToLower(kind.Name) + " for " + strconv.Itoa(year) + ".")
	case err != nil:
		s.serverError(w, r, err)
	default:
		flash := "prog-created"
		if copyFrom != 0 {
			flash = "prog-copied"
		}
		http.Redirect(w, r, s.url(programmePath(np))+"?flash="+flash, http.StatusSeeOther)
	}
}

// ---- One programme ----

// loadProgramme resolves the {kind} and {year} of the route and checks that
// the viewer may manage that kind. It answers the request itself when it
// returns false.
func (s *Server) loadProgramme(w http.ResponseWriter, r *http.Request) (*programmes.Kind, *programmes.Programme, bool) {
	vars := mux.Vars(r)
	kind, err := s.opt.Programmes.Kind(r.Context(), vars["kind"])
	if errors.Is(err, programmes.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, "No such programme.")
		return nil, nil, false
	} else if err != nil {
		s.serverError(w, r, err)
		return nil, nil, false
	}
	if p := principalFrom(r.Context()); !p.CanManageProgramme(kind.Slug) {
		s.opt.Log.Warn("permission denied", "user_id", p.UserID, "kind", kind.Slug, "path", r.URL.Path)
		s.renderError(w, r, http.StatusForbidden, "You do not have permission to manage the "+strings.ToLower(kind.Name)+".")
		return nil, nil, false
	}
	year, _ := strconv.Atoi(vars["year"])
	prog, err := s.opt.Programmes.Programme(r.Context(), kind.Slug, year)
	if errors.Is(err, programmes.ErrNotFound) {
		s.renderError(w, r, http.StatusNotFound, "No such programme.")
		return nil, nil, false
	} else if err != nil {
		s.serverError(w, r, err)
		return nil, nil, false
	}
	return kind, prog, true
}

type programmeData struct {
	Kind      *programmes.Kind
	P         *programmes.Programme
	Path      string // in-app path of this programme
	SiteURL   string // this year on the website, "" when the kind has no page there
	State     programmeState
	PublishAt string             // "dd/mm/yyyy hh:mm", club time
	Zone      string             // name of the club time zone
	Events    []programmes.Event // without the cancelled ones unless ShowCancelled
	Active    int                // events not cancelled
	Cancelled int                // cancelled events
	Total     int                // Active + Cancelled
	// ShowCancelled lists the cancelled events too (?cancelled=1). They
	// are left out by default: they are off the programme.
	ShowCancelled bool
	Errors        map[string]string
}

func (s *Server) renderProgramme(w http.ResponseWriter, r *http.Request, status int, kind *programmes.Kind, p *programmes.Programme, publishAt string, errs map[string]string) {
	events, err := s.opt.Programmes.Events(r.Context(), p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := programmeData{Kind: kind, P: p, Path: s.url(programmePath(p)), SiteURL: kind.SitePreviewURL(p.Year), State: s.stateOf(p), PublishAt: publishAt,
		Zone: s.opt.Location.String(), ShowCancelled: r.URL.Query().Get("cancelled") == "1", Errors: errs}
	for i := range events {
		if events[i].Cancelled() {
			d.Cancelled++
		} else {
			d.Active++
		}
	}
	d.Total = len(events)
	if !d.ShowCancelled {
		events = slices.DeleteFunc(events, func(e programmes.Event) bool { return e.Cancelled() })
	}
	d.Events = events
	s.render(w, r, status, "programme", p.Title, d)
}

func (s *Server) handleProgrammeShow(w http.ResponseWriter, r *http.Request) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	at := ""
	if p.PublishAt.Valid {
		at = p.PublishAt.Time.In(s.opt.Location).Format(ukDateTimeLayout)
	}
	s.renderProgramme(w, r, http.StatusOK, kind, p, at, nil)
}

func (s *Server) handleProgrammeUpdate(w http.ResponseWriter, r *http.Request) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	f := r.PostForm
	p.Title = strings.TrimSpace(f.Get("title"))
	p.Intro = cleanText(f.Get("intro"))
	p.MembersNotes = cleanText(f.Get("members_notes"))
	errs := p.Validate()
	for field, v := range map[string]string{"intro": p.Intro, "members_notes": p.MembersNotes} {
		if len(v) > 20000 {
			errs[field] = "This is too long."
		}
	}
	at := strings.TrimSpace(f.Get("publish_at"))
	p.PublishAt = sql.NullTime{}
	if at != "" {
		t, err := parseUKDateTime(at, s.opt.Location)
		if err != nil {
			errs["publish_at"] = "Enter a date and time as dd/mm/yyyy hh:mm, e.g. 05/12/2026 20:30."
		} else {
			p.PublishAt = sql.NullTime{Time: t.UTC(), Valid: true}
		}
	}
	if len(errs) > 0 {
		s.renderProgramme(w, r, http.StatusUnprocessableEntity, kind, p, at, errs)
		return
	}
	if err := s.opt.Programmes.UpdateProgramme(r.Context(), principalFrom(r.Context()).Actor(), p); err != nil {
		s.serverError(w, r, err)
		return
	}
	http.Redirect(w, r, s.url(programmePath(p))+"?flash=prog-saved", http.StatusSeeOther)
}

// handleProgrammeRelease is the "Publish now" and "Unpublish" buttons.
func (s *Server) handleProgrammeRelease(w http.ResponseWriter, r *http.Request) {
	_, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	var publish bool
	switch r.PostForm.Get("action") {
	case "publish":
		publish = true
	case "unpublish":
	default:
		s.renderError(w, r, http.StatusBadRequest, "Unknown action.")
		return
	}
	actor := principalFrom(r.Context())
	if err := s.opt.Programmes.SetPublished(r.Context(), actor.Actor(), p.ID, publish, s.opt.Now()); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.opt.Log.Info("programme release changed", "kind", p.KindSlug, "year", p.Year, "published", publish, "by", actor.UserID)
	flash := "prog-unpublished"
	if publish {
		flash = "prog-published"
	}
	http.Redirect(w, r, s.url(programmePath(p))+"?flash="+flash, http.StatusSeeOther)
}

type previewData struct {
	Kind    *programmes.Kind
	P       *programmes.Programme
	Path    string
	SiteURL string // this year on the website, "" when the kind has no page there
	State   programmeState
	Members bool // the members view; false: what the public sees
	Events  []programmes.Event
}

// handleProgrammePreview shows the programme as the website will, before or
// after its release: ?view=public for visitors, otherwise for members.
func (s *Server) handleProgrammePreview(w http.ResponseWriter, r *http.Request) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	events, err := s.opt.Programmes.Events(r.Context(), p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Like the website, the preview leaves out cancelled events.
	events = slices.DeleteFunc(events, func(e programmes.Event) bool { return e.Cancelled() })
	s.render(w, r, http.StatusOK, "programmepreview", p.Title, previewData{Kind: kind, P: p, Path: s.url(programmePath(p)),
		SiteURL: kind.SitePreviewURL(p.Year), State: s.stateOf(p), Members: r.URL.Query().Get("view") != "public", Events: events})
}

// handleProgrammePDF downloads the programme as a PDF document: what the
// preview shows, ?view=public for the public version, otherwise the
// members' copy. A programme that is not released yet is marked as a draft.
func (s *Server) handleProgrammePDF(w http.ResponseWriter, r *http.Request) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	events, err := s.opt.Programmes.Events(r.Context(), p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	events = slices.DeleteFunc(events, func(e programmes.Event) bool { return e.Cancelled() })
	members := r.URL.Query().Get("view") != "public"
	now := s.opt.Now()
	var buf bytes.Buffer
	if err := programmes.WritePDF(&buf, programmes.PDF{Kind: kind, Programme: p, Events: events, Members: members,
		Draft: !p.Released(now), Generated: now.In(s.opt.Location)}); err != nil {
		s.serverError(w, r, err)
		return
	}
	name := kind.Slug + "-programme-" + strconv.Itoa(p.Year)
	if !members {
		name += "-public"
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.pdf"`)
	w.Header().Set("Cache-Control", "no-store")
	buf.WriteTo(w)
}

// ---- Events ----

type eventData struct {
	Kind       *programmes.Kind
	P          *programmes.Programme
	Path       string
	E          *programmes.Event
	New        bool
	Form       url.Values
	Errors     map[string]string
	Grades     []string
	Organisers []programmes.Organiser
}

// eventForm fills the form values from an event.
func eventForm(e *programmes.Event) url.Values {
	f := url.Values{}
	if !e.StartsOn.IsZero() {
		f.Set("starts_on", e.StartsOn.Format(ukDateLayout))
	}
	if e.EndsOn.Valid {
		f.Set("ends_on", e.EndsOn.Time.Format(ukDateLayout))
	}
	f.Set("title", e.Title)
	f.Set("location", e.Location)
	f.Set("grade", e.Grade)
	if e.Spaces.Valid {
		f.Set("spaces", strconv.FormatInt(e.Spaces.Int64, 10))
	}
	f.Set("cost", e.Cost.String())
	f.Set("deposit", e.Deposit.String())
	f.Set("cost_note", e.CostNote)
	f.Set("deposit_code", e.DepositCode)
	f.Set("details", e.Details)
	f.Set("status_note", e.StatusNote)
	return f
}

// cleanText trims a multi-line field and normalises its line endings.
func cleanText(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

// organiserChoices returns the members who may organise e: the current
// members and, so that saving does not drop them, e's present organiser
// when that member has been archived since.
func organiserChoices(current []programmes.Organiser, e *programmes.Event) []programmes.Organiser {
	id := e.OrganiserMemberID
	if !id.Valid || slices.ContainsFunc(current, func(o programmes.Organiser) bool { return o.ID == id.Int64 }) {
		return current
	}
	return append(slices.Clone(current), programmes.Organiser{ID: id.Int64, Name: strings.TrimSpace(e.OrganiserName + " (archived)")})
}

// organiserName is the name the form shows for the event's organiser.
func organiserName(choices []programmes.Organiser, id sql.NullInt64) string {
	for _, o := range choices {
		if id.Valid && o.ID == id.Int64 {
			return o.Name
		}
	}
	return ""
}

// parseEvent reads the event form into e and validates it. organisers are
// the members who may be chosen (organiserChoices), picked by name.
func parseEvent(f url.Values, e *programmes.Event, kind *programmes.Kind, year int, organisers []programmes.Organiser) map[string]string {
	parseErrs := map[string]string{}
	date := func(field string) sql.NullTime {
		t, err := parseUKDate(f.Get(field))
		if err != nil {
			parseErrs[field] = "Enter a date as dd/mm/yyyy."
		}
		return t
	}
	money := func(field string) members.Money {
		m, err := members.ParseMoney(f.Get(field))
		if err != nil {
			parseErrs[field] = "Enter an amount in pounds, e.g. 350 or 45.50."
		}
		return m
	}
	e.StartsOn = date("starts_on").Time
	e.EndsOn = date("ends_on")
	if e.EndsOn.Valid && e.EndsOn.Time.Equal(e.StartsOn) {
		e.EndsOn = sql.NullTime{} // a single day
	}
	e.Title, e.Location, e.Grade = f.Get("title"), f.Get("location"), f.Get("grade")
	e.CostNote, e.DepositCode, e.StatusNote = f.Get("cost_note"), f.Get("deposit_code"), f.Get("status_note")
	e.Details = cleanText(f.Get("details"))
	e.Cost, e.Deposit = money("cost"), money("deposit")
	e.Spaces = sql.NullInt64{}
	if v := strings.TrimSpace(f.Get("spaces")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			parseErrs["spaces"] = "Enter a whole number."
		}
		e.Spaces = sql.NullInt64{Int64: n, Valid: err == nil}
	}
	e.OrganiserMemberID = sql.NullInt64{}
	if v := strings.Join(strings.Fields(f.Get("organiser")), " "); v != "" {
		i := slices.IndexFunc(organisers, func(o programmes.Organiser) bool { return strings.EqualFold(o.Name, v) })
		if i < 0 {
			parseErrs["organiser"] = "Start typing a name and pick the member from the suggestions."
		} else {
			e.OrganiserMemberID = sql.NullInt64{Int64: organisers[i].ID, Valid: true}
		}
	}
	e.Normalize(kind)
	errs := e.Validate(kind, year)
	for k, v := range parseErrs {
		errs[k] = v
	}
	return errs
}

func (s *Server) renderEvent(w http.ResponseWriter, r *http.Request, status int, kind *programmes.Kind, p *programmes.Programme, e *programmes.Event, form url.Values, errs map[string]string) {
	organisers, err := s.opt.Programmes.Organisers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	organisers = organiserChoices(organisers, e)
	if form == nil {
		form = eventForm(e)
		form.Set("organiser", organiserName(organisers, e.OrganiserMemberID))
	}
	title := "New " + strings.ToLower(kind.EventLabel)
	if e.ID != 0 {
		title = e.Title
	}
	s.render(w, r, status, "programmeevent", title, eventData{Kind: kind, P: p, Path: s.url(programmePath(p)), E: e, New: e.ID == 0,
		Form: form, Errors: errs, Grades: programmes.Grades, Organisers: organisers})
}

func (s *Server) handleEventNew(w http.ResponseWriter, r *http.Request) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	s.renderEvent(w, r, http.StatusOK, kind, p, &programmes.Event{ProgrammeID: p.ID}, url.Values{}, nil)
}

func (s *Server) handleEventCreate(w http.ResponseWriter, r *http.Request) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return
	}
	organisers, err := s.opt.Programmes.Organisers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	e := &programmes.Event{ProgrammeID: p.ID}
	errs := parseEvent(r.PostForm, e, kind, p.Year, organisers)
	e.OrganiserName = "" // not joined yet; the form keeps what was typed
	if len(errs) == 0 {
		err := s.opt.Programmes.CreateEvent(r.Context(), principalFrom(r.Context()).Actor(), e, kind.UsesDeposit)
		switch {
		case errors.Is(err, programmes.ErrCodeTaken):
			errs["deposit_code"] = "Another " + strings.ToLower(kind.EventLabel) + " already uses this code."
		case err != nil:
			s.serverError(w, r, err)
			return
		}
	}
	if len(errs) > 0 {
		e.ID = 0
		s.renderEvent(w, r, http.StatusUnprocessableEntity, kind, p, e, r.PostForm, errs)
		return
	}
	http.Redirect(w, r, s.url(programmePath(p))+"?flash=event-created#event-"+strconv.FormatInt(e.ID, 10), http.StatusSeeOther)
}

// loadEvent resolves the route's programme and its event {id}.
func (s *Server) loadEvent(w http.ResponseWriter, r *http.Request) (*programmes.Kind, *programmes.Programme, *programmes.Event, bool) {
	kind, p, ok := s.loadProgramme(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	id, _ := pathID(r, "id")
	e, err := s.opt.Programmes.Event(r.Context(), id)
	if errors.Is(err, programmes.ErrNotFound) || (err == nil && e.ProgrammeID != p.ID) {
		s.renderError(w, r, http.StatusNotFound, "No such "+strings.ToLower(kind.EventLabel)+".")
		return nil, nil, nil, false
	} else if err != nil {
		s.serverError(w, r, err)
		return nil, nil, nil, false
	}
	return kind, p, e, true
}

func (s *Server) handleEventEdit(w http.ResponseWriter, r *http.Request) {
	kind, p, e, ok := s.loadEvent(w, r)
	if !ok {
		return
	}
	s.renderEvent(w, r, http.StatusOK, kind, p, e, nil, nil)
}

func (s *Server) handleEventUpdate(w http.ResponseWriter, r *http.Request) {
	kind, p, e, ok := s.loadEvent(w, r)
	if !ok {
		return
	}
	organisers, err := s.opt.Programmes.Organisers(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	errs := parseEvent(r.PostForm, e, kind, p.Year, organiserChoices(organisers, e))
	if len(errs) == 0 {
		err := s.opt.Programmes.UpdateEvent(r.Context(), principalFrom(r.Context()).Actor(), e)
		switch {
		case errors.Is(err, programmes.ErrBelowBooked):
			errs["spaces"] = "More members than that are already accepted. Move someone to the wait list first."
		case errors.Is(err, programmes.ErrCodeTaken):
			errs["deposit_code"] = "Another " + strings.ToLower(kind.EventLabel) + " already uses this code."
		case err != nil:
			s.serverError(w, r, err)
			return
		}
	}
	if len(errs) > 0 {
		s.renderEvent(w, r, http.StatusUnprocessableEntity, kind, p, e, r.PostForm, errs)
		return
	}
	http.Redirect(w, r, s.url(programmePath(p))+"?flash=event-saved"+inList(e), http.StatusSeeOther)
}

func (s *Server) handleEventCancel(w http.ResponseWriter, r *http.Request) {
	_, p, e, ok := s.loadEvent(w, r)
	if !ok {
		return
	}
	cancel := mux.Vars(r)["action"] == "cancel"
	if err := s.opt.Programmes.SetEventCancelled(r.Context(), principalFrom(r.Context()).Actor(), e.ID, cancel, s.opt.Now()); err != nil {
		s.serverError(w, r, err)
		return
	}
	if cancel {
		// The list leaves it out now, so there is no row to go to.
		http.Redirect(w, r, s.url(programmePath(p))+"?flash=event-cancelled", http.StatusSeeOther)
		return
	}
	e.CancelledAt = sql.NullTime{}
	http.Redirect(w, r, s.url(programmePath(p))+"?flash=event-restored"+inList(e), http.StatusSeeOther)
}

// inList is the end of a programme page's address that goes to e's row:
// a cancelled event is listed only with cancelled=1.
func inList(e *programmes.Event) string {
	q := ""
	if e.Cancelled() {
		q = "&cancelled=1"
	}
	return q + "#event-" + strconv.FormatInt(e.ID, 10)
}
