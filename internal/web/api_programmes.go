package web

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// The programme API, read by the club website server to server:
//
//	GET /api/programmes/{kind}/{year}      one year, e.g. /api/programmes/dive/2027
//	GET /api/programmes/{kind}/current     the latest released year
//
// Without credentials it answers with the public view: dates, title,
// location, grade, organiser name, details. With
// "Authorization: Bearer <PROGRAMME_API_TOKEN>" it answers with the members
// view, which adds spaces, costs, deposit codes, organiser emails and the
// members' notes. The website asks for the view its visitor may see; the
// token never reaches a browser.
//
// A programme that is not released is 404 in both views, exactly like one
// that does not exist, so nothing about it can leak before its release.
// Cancelled events are left out: they exist only in the administration pages.
// The one exception is ?preview=1 with the token, which the website sends
// only for the people who may see a programme early.

type apiKind struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	EventLabel     string `json:"event_label"`
	OrganiserLabel string `json:"organiser_label"`
	UsesGrade      bool   `json:"uses_grade"`
	UsesBookings   bool   `json:"uses_bookings"`
	UsesDeposit    bool   `json:"uses_deposit"`
}

type apiOrganiser struct {
	Name  string `json:"name"`
	Email string `json:"email,omitempty"` // members view
}

type apiEvent struct {
	ID          int64         `json:"id"`
	StartsOn    string        `json:"starts_on"`         // YYYY-MM-DD
	EndsOn      string        `json:"ends_on,omitempty"` // YYYY-MM-DD
	Title       string        `json:"title"`
	Location    string        `json:"location"`
	Grade       string        `json:"grade,omitempty"`
	Details     string        `json:"details"`      // as typed (Markdown)
	DetailsHTML string        `json:"details_html"` // rendered, safe to output
	StatusNote  string        `json:"status_note,omitempty"`
	Full        bool          `json:"full"`
	Organiser   *apiOrganiser `json:"organiser,omitempty"`
	// Members view only.
	Spaces      *int64 `json:"spaces,omitempty"`
	SpacesLeft  *int64 `json:"spaces_left,omitempty"`
	Cost        string `json:"cost,omitempty"`    // pounds, e.g. "350.00"
	Deposit     string `json:"deposit,omitempty"` // pounds
	CostNote    string `json:"cost_note,omitempty"`
	DepositCode string `json:"deposit_code,omitempty"`
}

type apiProgramme struct {
	Kind       apiKind `json:"kind"`
	Year       int     `json:"year"`
	Title      string  `json:"title"`
	View       string  `json:"view"` // "public" or "members"
	Released   bool    `json:"released"`
	ReleasedAt string  `json:"released_at,omitempty"` // RFC 3339, UTC
	Intro      string  `json:"intro"`                 // as typed (Markdown)
	IntroHTML  string  `json:"intro_html"`            // rendered, safe to output
	// Members view only.
	MembersNotes     string     `json:"members_notes,omitempty"`
	MembersNotesHTML string     `json:"members_notes_html,omitempty"`
	Events           []apiEvent `json:"events"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// apiMembersView reports whether the request carries the API token. ok is
// false when it carries credentials that are not the token.
func (s *Server) apiMembersView(r *http.Request) (members, ok bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return false, true
	}
	token, found := strings.CutPrefix(h, "Bearer ")
	want := s.opt.ProgrammeAPIToken
	if !found || want == "" || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(want)) != 1 {
		return false, false
	}
	return true, true
}

func int64Ptr(n int64) *int64 { return &n }

func apiEventOf(e *programmes.Event, kind *programmes.Kind, membersView bool) apiEvent {
	av := e.Availability()
	out := apiEvent{ID: e.ID, StartsOn: e.StartsOn.Format(members.DateLayout), EndsOn: members.FormatDate(e.EndsOn), Title: e.Title,
		Location: e.Location, Grade: e.Grade, Details: e.Details, DetailsHTML: string(programmes.RenderMarkdown(e.Details)),
		StatusNote: e.StatusNote,
		Full:       kind.UsesBookings && av.Full()}
	if e.OrganiserMemberID.Valid {
		out.Organiser = &apiOrganiser{Name: e.OrganiserName}
	}
	if !membersView {
		return out
	}
	if out.Organiser != nil {
		out.Organiser.Email = e.OrganiserEmail
	}
	if kind.UsesBookings && e.Spaces.Valid {
		out.Spaces, out.SpacesLeft = int64Ptr(e.Spaces.Int64), int64Ptr(av.Left().Int64)
	}
	out.Cost, out.CostNote = e.Cost.String(), e.CostNote
	if kind.UsesDeposit {
		out.Deposit, out.DepositCode = e.Deposit.String(), e.DepositCode
	}
	return out
}

func (s *Server) handleProgrammeAPI(w http.ResponseWriter, r *http.Request) {
	membersView, ok := s.apiMembersView(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="programmes"`)
		apiError(w, http.StatusUnauthorized, "invalid token")
		return
	}
	notFound := func() { apiError(w, http.StatusNotFound, "not found") }
	fail := func(err error) {
		s.opt.Log.Error("programme API", "path", r.URL.Path, "err", err)
		apiError(w, http.StatusInternalServerError, "internal error")
	}
	vars, now := mux.Vars(r), s.opt.Now()
	kind, err := s.opt.Programmes.Kind(r.Context(), vars["kind"])
	if errors.Is(err, programmes.ErrNotFound) {
		notFound()
		return
	} else if err != nil {
		fail(err)
		return
	}
	var p *programmes.Programme
	if vars["year"] == "current" {
		p, err = s.opt.Programmes.LatestReleased(r.Context(), kind.Slug, now)
	} else {
		year, _ := strconv.Atoi(vars["year"])
		p, err = s.opt.Programmes.Programme(r.Context(), kind.Slug, year)
	}
	if errors.Is(err, programmes.ErrNotFound) {
		notFound()
		return
	} else if err != nil {
		fail(err)
		return
	}
	released := p.Released(now)
	if preview := membersView && r.URL.Query().Get("preview") == "1"; !released && !preview {
		notFound()
		return
	}
	events, err := s.opt.Programmes.Events(r.Context(), p.ID)
	if err != nil {
		fail(err)
		return
	}
	out := apiProgramme{
		Kind: apiKind{Slug: kind.Slug, Name: kind.Name, EventLabel: kind.EventLabel, OrganiserLabel: kind.OrganiserLabel,
			UsesGrade: kind.UsesGrade, UsesBookings: kind.UsesBookings, UsesDeposit: kind.UsesDeposit},
		Year: p.Year, Title: p.Title, View: "public", Released: released, Intro: p.Intro,
		IntroHTML: string(programmes.RenderMarkdown(p.Intro)), Events: []apiEvent{},
	}
	if at := p.ReleasedAt(); released && at.Valid {
		out.ReleasedAt = at.Time.UTC().Format(time.RFC3339)
	}
	if membersView {
		out.View, out.MembersNotes = "members", p.MembersNotes
		out.MembersNotesHTML = string(programmes.RenderMarkdown(p.MembersNotes))
	}
	for i := range events {
		if events[i].Cancelled() {
			continue // a cancelled event is off the programme, in both views and in previews
		}
		out.Events = append(out.Events, apiEventOf(&events[i], kind, membersView))
	}
	writeJSON(w, http.StatusOK, out)
}
