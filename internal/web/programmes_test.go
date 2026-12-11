package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// fakeProgrammes is an in-memory ProgrammeStore. Organisers come from fm.
type fakeProgrammes struct {
	mu     sync.Mutex
	kinds  []programmes.Kind
	progs  []programmes.Programme
	events []programmes.Event
	// bookings and settings (see the end of this file)
	bookings []*programmes.Booking
	settings map[string]string
	next     int64
	audit    []string
	fm       *fakeMembers
}

func newFakeProgrammes(fm *fakeMembers) *fakeProgrammes {
	return &fakeProgrammes{fm: fm, next: 100, kinds: []programmes.Kind{
		{Slug: "dive", Name: "Dive programme", EventLabel: "Trip", OrganiserLabel: "Dive manager", PageURL: "https://www.example.org/diving/dive-programme/", UsesGrade: true, UsesBookings: true, UsesDeposit: true, UsesChecks: true},
		{Slug: "training", Name: "Training programme", EventLabel: "Course", OrganiserLabel: "Contact"},
	}}
}

func (f *fakeProgrammes) log(a members.Actor, action string) {
	f.audit = append(f.audit, a.Label+" "+action)
}

func (f *fakeProgrammes) Kinds(context.Context) ([]programmes.Kind, error) { return f.kinds, nil }

func (f *fakeProgrammes) Kind(_ context.Context, slug string) (*programmes.Kind, error) {
	for i := range f.kinds {
		if f.kinds[i].Slug == slug {
			return &f.kinds[i], nil
		}
	}
	return nil, programmes.ErrNotFound
}

func (f *fakeProgrammes) ListProgrammes(context.Context) ([]programmes.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []programmes.Summary
	for _, p := range f.progs {
		n := 0
		for _, e := range f.events {
			if e.ProgrammeID == p.ID && !e.Cancelled() {
				n++
			}
		}
		out = append(out, programmes.Summary{Programme: p, Events: n})
	}
	return out, nil
}

func (f *fakeProgrammes) find(kind string, year int) *programmes.Programme {
	for i := range f.progs {
		if f.progs[i].KindSlug == kind && f.progs[i].Year == year {
			return &f.progs[i]
		}
	}
	return nil
}

func (f *fakeProgrammes) Programme(_ context.Context, kind string, year int) (*programmes.Programme, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.find(kind, year); p != nil {
		c := *p
		return &c, nil
	}
	return nil, programmes.ErrNotFound
}

func (f *fakeProgrammes) LatestReleased(_ context.Context, kind string, now time.Time) (*programmes.Programme, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var best *programmes.Programme
	for i := range f.progs {
		if p := &f.progs[i]; p.KindSlug == kind && p.Released(now) && (best == nil || p.Year > best.Year) {
			best = p
		}
	}
	if best == nil {
		return nil, programmes.ErrNotFound
	}
	c := *best
	return &c, nil
}

func (f *fakeProgrammes) CreateProgramme(_ context.Context, a members.Actor, p *programmes.Programme, copyFrom int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.find(p.KindSlug, p.Year) != nil {
		return 0, programmes.ErrExists
	}
	f.next++
	p.ID = f.next
	copied := 0
	if src := f.find(p.KindSlug, copyFrom); src != nil {
		for _, e := range slices.Clone(f.events) {
			if e.ProgrammeID == src.ID && !e.Cancelled() {
				c := e.CopyForYear(src.Year, p.Year)
				f.next++
				c.ID, c.ProgrammeID = f.next, p.ID
				f.events = append(f.events, c)
				copied++
			}
		}
	}
	f.progs = append(f.progs, *p)
	f.log(a, programmes.ActionProgrammeCreate)
	return copied, nil
}

func (f *fakeProgrammes) byID(id int64) *programmes.Programme {
	for i := range f.progs {
		if f.progs[i].ID == id {
			return &f.progs[i]
		}
	}
	return nil
}

func (f *fakeProgrammes) UpdateProgramme(_ context.Context, a members.Actor, p *programmes.Programme) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.byID(p.ID)
	if old == nil {
		return programmes.ErrNotFound
	}
	old.Title, old.Intro, old.MembersNotes, old.PublishAt = p.Title, p.Intro, p.MembersNotes, p.PublishAt
	f.log(a, programmes.ActionProgrammeUpdate)
	return nil
}

func (f *fakeProgrammes) SetPublished(_ context.Context, a members.Actor, id int64, publish bool, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.byID(id)
	if p == nil {
		return programmes.ErrNotFound
	}
	if publish {
		p.PublishedAt = sql.NullTime{Time: now, Valid: true}
		f.log(a, programmes.ActionProgrammePublish)
	} else {
		p.PublishedAt, p.PublishAt = sql.NullTime{}, sql.NullTime{}
		f.log(a, programmes.ActionProgrammeUnpublish)
	}
	return nil
}

// withOrganiser fills the read-only organiser fields and booking counts
// like the store's query.
func (f *fakeProgrammes) withOrganiser(e programmes.Event) programmes.Event {
	e.OrganiserName, e.OrganiserEmail = "", ""
	e.Booked, e.Waiting = f.counts(e.ID)
	if e.OrganiserMemberID.Valid {
		f.fm.mu.Lock()
		if m, ok := f.fm.members[e.OrganiserMemberID.Int64]; ok {
			e.OrganiserName, e.OrganiserEmail = m.FullName(), m.Email1
		}
		f.fm.mu.Unlock()
	}
	return e
}

func (f *fakeProgrammes) Events(_ context.Context, programmeID int64) ([]programmes.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []programmes.Event
	for _, e := range f.events {
		if e.ProgrammeID == programmeID {
			out = append(out, f.withOrganiser(e))
		}
	}
	slices.SortFunc(out, func(a, b programmes.Event) int { return a.StartsOn.Compare(b.StartsOn) })
	return out, nil
}

func (f *fakeProgrammes) event(id int64) *programmes.Event {
	for i := range f.events {
		if f.events[i].ID == id {
			return &f.events[i]
		}
	}
	return nil
}

func (f *fakeProgrammes) Event(_ context.Context, id int64) (*programmes.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.event(id); e != nil {
		c := f.withOrganiser(*e)
		return &c, nil
	}
	return nil, programmes.ErrNotFound
}

func (f *fakeProgrammes) codeTaken(code string, except int64) bool {
	return code != "" && slices.ContainsFunc(f.events, func(e programmes.Event) bool { return e.DepositCode == code && e.ID != except })
}

func (f *fakeProgrammes) CreateEvent(_ context.Context, a members.Actor, e *programmes.Event, suggest bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.byID(e.ProgrammeID)
	if p == nil {
		return programmes.ErrNotFound
	}
	if suggest && e.DepositCode == "" {
		e.DepositCode = programmes.SuggestCode(p.Year, e.Location)
		if f.codeTaken(e.DepositCode, 0) {
			e.DepositCode += "2"
		}
	}
	if f.codeTaken(e.DepositCode, 0) {
		return programmes.ErrCodeTaken
	}
	f.next++
	e.ID = f.next
	f.events = append(f.events, *e)
	f.log(a, programmes.ActionEventCreate)
	return nil
}

func (f *fakeProgrammes) UpdateEvent(_ context.Context, a members.Actor, e *programmes.Event) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old := f.event(e.ID)
	if old == nil {
		return programmes.ErrNotFound
	}
	if booked, _ := f.counts(e.ID); e.Spaces.Valid && e.Spaces.Int64 < booked {
		return programmes.ErrBelowBooked
	}
	if f.codeTaken(e.DepositCode, e.ID) {
		return programmes.ErrCodeTaken
	}
	*old = *e
	f.log(a, programmes.ActionEventUpdate)
	return nil
}

func (f *fakeProgrammes) SetEventCancelled(_ context.Context, a members.Actor, id int64, cancel bool, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.event(id)
	if e == nil {
		return programmes.ErrNotFound
	}
	e.CancelledAt = sql.NullTime{Time: now, Valid: cancel}
	f.log(a, map[bool]string{true: programmes.ActionEventCancel, false: programmes.ActionEventRestore}[cancel])
	return nil
}

func (f *fakeProgrammes) Organisers(context.Context) ([]programmes.Organiser, error) {
	f.fm.mu.Lock()
	defer f.fm.mu.Unlock()
	var out []programmes.Organiser
	for _, m := range f.fm.members {
		if !m.Archived() {
			out = append(out, programmes.Organiser{ID: m.ID, Name: m.FullName()})
		}
	}
	slices.SortFunc(out, func(a, b programmes.Organiser) int { return strings.Compare(a.Name, b.Name) })
	programmes.DistinctNames(out)
	return out, nil
}

const apiToken = "test-programme-api-token-0123456789abcdef"

type progEnv struct {
	*env
	fp  *fakeProgrammes
	now time.Time // the server's clock; tests move it
}

// newProgEnv adds a Diving Officer (dora, member 1's colleague) and an
// unreleased 2027 dive programme with two trips, one cancelled.
func newProgEnv(t *testing.T) *progEnv {
	t.Helper()
	pe := &progEnv{now: fixedNow}
	pe.env = newEnv(t, "", func(o *Options) {
		pe.fp = newFakeProgrammes(o.Members.(*fakeMembers))
		o.Programmes, o.ProgrammeAPIToken = pe.fp, apiToken
		o.Now = func() time.Time { return pe.now }
	})
	pe.fa.addUser("dora@example.org", "", 1, auth.RoleMember, auth.RoleDivingOfficer)
	pe.fp.progs = []programmes.Programme{{ID: 1, KindSlug: "dive", Year: 2027, Title: "Dive programme 2027",
		Intro: "Welcome to 2027.", MembersNotes: "Pay the Treasurer with the deposit code."}}
	pe.fp.events = []programmes.Event{
		{ID: 11, ProgrammeID: 1, StartsOn: day(2027, 10, 9).Time, EndsOn: day(2027, 10, 11), Title: "Wrecks and pinnacles", Location: "Spain",
			Grade: "SD", Spaces: nid(10), Cost: pounds(t, "350"), Deposit: pounds(t, "200"), DepositCode: "27SPAIN",
			Details: "Cabo de Palos.", OrganiserMemberID: nid(1)},
		{ID: 12, ProgrammeID: 1, StartsOn: day(2027, 3, 6).Time, Title: "Shakedown", Location: "Stoney Cove", Grade: "All",
			Spaces: nid(12), Cost: pounds(t, "45.50"), DepositCode: "27STONEY", CancelledAt: day(2027, 1, 5)},
	}
	return pe
}

func pounds(t *testing.T, s string) members.Money {
	t.Helper()
	m, err := members.ParseMoney(s)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestProgrammePermissions(t *testing.T) {
	e := newProgEnv(t)
	pages := []string{"/admin/programmes", "/admin/programmes/dive/2027", "/admin/programmes/dive/2027/preview",
		"/admin/programmes/dive/2027/preview?view=public", "/admin/programmes/dive/2027/events/new", "/admin/programmes/dive/2027/events/11",
		"/admin/programmes/dive/2027/programme.pdf"}
	for who, want := range map[string]int{"ada@example.org": 403, "manager@example.org": 403, "dora@example.org": 200, "admin@example.org": 200} {
		s := e.fa.session(who)
		for _, path := range pages {
			if w := e.do(t, "GET", path, s, nil); w.Code != want {
				t.Errorf("%s GET %s: %d, want %d", who, path, w.Code, want)
			}
		}
	}
	member := e.fa.session("ada@example.org")
	for _, path := range []string{"/admin/programmes", "/admin/programmes/dive/2027", "/admin/programmes/dive/2027/release",
		"/admin/programmes/dive/2027/events", "/admin/programmes/dive/2027/events/11", "/admin/programmes/dive/2027/events/11/cancel"} {
		if w := e.do(t, "POST", path, member, url.Values{"action": {"publish"}, "kind": {"dive"}, "year": {"2028"}}); w.Code != 403 {
			t.Errorf("member POST %s: %d", path, w.Code)
		}
	}
	if w := e.do(t, "GET", "/admin/programmes", "", nil); w.Code != 303 {
		t.Errorf("visitor: %d", w.Code)
	}
	if len(e.fp.audit) != 0 || len(e.fp.progs) != 1 || e.fp.progs[0].PublishedAt.Valid {
		t.Errorf("no mutation expected: %v", e.fp.audit)
	}
}

// The Diving Officer manages the dive programme only: another kind needs
// its own permission, which admins have.
func TestProgrammeKindPermission(t *testing.T) {
	e := newProgEnv(t)
	e.fp.progs = append(e.fp.progs, programmes.Programme{ID: 2, KindSlug: "training", Year: 2027, Title: "Training programme 2027"})
	dora, admin := e.fa.session("dora@example.org"), e.fa.session("admin@example.org")
	if w := e.do(t, "GET", "/admin/programmes/training/2027", dora, nil); w.Code != 403 {
		t.Errorf("diving officer on training: %d", w.Code)
	}
	if w := e.do(t, "POST", "/admin/programmes/training/2027/release", dora, url.Values{"action": {"publish"}}); w.Code != 403 || e.fp.progs[1].PublishedAt.Valid {
		t.Errorf("diving officer releasing training: %d", w.Code)
	}
	if w := e.do(t, "POST", "/admin/programmes", dora, url.Values{"kind": {"training"}, "year": {"2028"}}); w.Code != 403 || len(e.fp.progs) != 2 {
		t.Errorf("diving officer creating training: %d", w.Code)
	}
	w := e.do(t, "GET", "/admin/programmes", dora, nil)
	body := w.Body.String()
	if !strings.Contains(body, `href="/admin/programmes/dive/2027"`) || strings.Contains(body, `href="/admin/programmes/training/2027"`) ||
		strings.Contains(body, `<option value="training"`) {
		t.Error("the list should link and offer only the kinds the viewer manages")
	}
	if w := e.do(t, "GET", "/admin/programmes/training/2027", admin, nil); w.Code != 200 {
		t.Errorf("admin on training: %d", w.Code)
	}
	// A course form has no grade, spaces or deposit fields.
	w = e.do(t, "GET", "/admin/programmes/training/2027/events/new", admin, nil)
	for _, field := range []string{`name="grade"`, `name="spaces"`, `name="deposit"`, `name="deposit_code"`} {
		if strings.Contains(w.Body.String(), field) {
			t.Errorf("training form has %s", field)
		}
	}
	for _, p := range []string{"/admin/programmes/nosuch/2027", "/admin/programmes/dive/2031", "/admin/programmes/dive/2027/events/999"} {
		if w := e.do(t, "GET", p, admin, nil); w.Code != 404 {
			t.Errorf("GET %s: %d", p, w.Code)
		}
	}
}

// A Diving Officer who is not on the committee gets the sidebar, lands on
// the programmes and is not offered the member pages.
func TestDivingOfficerShell(t *testing.T) {
	e := newProgEnv(t)
	dora := e.fa.session("dora@example.org")
	if w := e.do(t, "GET", "/", dora, nil); w.Header().Get("Location") != "/admin/programmes" {
		t.Errorf("home: %q", w.Header().Get("Location"))
	}
	body := e.do(t, "GET", "/admin/programmes", dora, nil).Body.String()
	if !strings.Contains(body, "Diving officer") || !strings.Contains(body, `href="/admin/programmes" aria-current="page"`) {
		t.Error("sidebar should show the role and the active Programmes entry")
	}
	if strings.Contains(body, `href="/admin/members"`) || strings.Contains(body, "Search members") {
		t.Error("the Diving Officer has no access to the member list")
	}
	w := e.do(t, "GET", "/admin/members", dora, nil)
	if w.Code != 403 || strings.Contains(w.Body.String(), "Back to the member list") {
		t.Errorf("member list: %d", w.Code)
	}
}

func TestProgrammeCreateAndCopy(t *testing.T) {
	e := newProgEnv(t)
	dora := e.fa.session("dora@example.org")
	post := func(form url.Values) *httptest.ResponseRecorder {
		return e.do(t, "POST", "/admin/programmes", dora, form)
	}
	if w := post(url.Values{"kind": {"dive"}, "year": {"2027"}}); w.Code != 422 || !strings.Contains(w.Body.String(), "already a dive programme for 2027") {
		t.Errorf("duplicate: %d", w.Code)
	}
	for _, year := range []string{"", "27", "next", "1999"} {
		if w := post(url.Values{"kind": {"dive"}, "year": {year}}); w.Code != 422 {
			t.Errorf("year %q: %d", year, w.Code)
		}
	}
	w := post(url.Values{"kind": {"dive"}, "year": {"2028"}, "copy": {"1"}})
	if w.Code != 303 || w.Header().Get("Location") != "/admin/programmes/dive/2028?flash=prog-copied" {
		t.Fatalf("create: %d %q", w.Code, w.Header().Get("Location"))
	}
	p := e.fp.find("dive", 2028)
	if p == nil || p.Title != "Dive programme 2028" || p.Released(e.now.AddDate(5, 0, 0)) {
		t.Fatalf("new programme: %+v", p)
	}
	evs, _ := e.fp.Events(t.Context(), p.ID)
	if len(evs) != 1 || evs[0].DepositCode != "28SPAIN" || evs[0].StartsOn.Weekday() != time.Saturday || evs[0].StartsOn.Year() != 2028 ||
		evs[0].OrganiserMemberID.Int64 != 1 {
		t.Errorf("copied events (the cancelled one is left out): %+v", evs)
	}
	// Without a previous year there is nothing to copy, and that is fine.
	if w := post(url.Values{"kind": {"dive"}, "year": {"2035"}, "copy": {"1"}}); w.Header().Get("Location") != "/admin/programmes/dive/2035?flash=prog-created" {
		t.Errorf("copy without a previous year: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestEventCreateEditCancel(t *testing.T) {
	e := newProgEnv(t)
	dora := e.fa.session("dora@example.org")
	const base = "/admin/programmes/dive/2027/events"
	valid := func() url.Values {
		return url.Values{"starts_on": {"22/05/2027"}, "ends_on": {"23/05/2027"}, "title": {"Scenic reefs"}, "location": {"Swanage"},
			"grade": {"OD"}, "spaces": {"8"}, "cost": {"£90"}, "deposit": {"45"}, "details": {"Line one\r\nLine two"}, "organiser": {" bob  buoy "}}
	}
	for field, bad := range map[string]string{"starts_on": "22/05/2028", "ends_on": "01/05/2027", "title": " ", "grade": "Hero", "spaces": "lots",
		"cost": "ninety", "deposit": "100", "deposit_code": "27SPAIN", "organiser": "Cy Current"} { // archived
		f := valid()
		f.Set(field, bad)
		w := e.do(t, "POST", base, dora, f)
		if w.Code != 422 || !strings.Contains(w.Body.String(), `id="`+field+`"`) || !strings.Contains(w.Body.String(), "is-invalid") {
			t.Errorf("bad %s: %d", field, w.Code)
		}
	}
	if len(e.fp.events) != 2 {
		t.Fatalf("invalid forms created events: %d", len(e.fp.events))
	}
	w := e.do(t, "POST", base, dora, valid())
	if w.Code != 303 || !strings.HasPrefix(w.Header().Get("Location"), "/admin/programmes/dive/2027?flash=event-created#event-") {
		t.Fatalf("create: %d %q %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	ev := e.fp.events[2]
	if ev.DepositCode != "27SWANAGE" || ev.Spaces.Int64 != 8 || ev.Cost.Pence != 9000 || ev.Deposit.Pence != 4500 ||
		ev.OrganiserMemberID.Int64 != 2 || ev.Details != "Line one\nLine two" || !ev.EndsOn.Valid {
		t.Errorf("created event: %+v", ev)
	}
	path := base + "/" + itoa(ev.ID)
	body := e.do(t, "GET", path, dora, nil).Body.String()
	if !strings.Contains(body, `value="22/05/2027"`) || !strings.Contains(body, `value="23/05/2027"`) || strings.Contains(body, `type="date"`) {
		t.Error("dates should be shown as dd/mm/yyyy in plain text fields")
	}
	if !strings.Contains(body, `value="27SWANAGE"`) || !strings.Contains(body, `name="organiser" list="organiser-list" value="Bob Buoy"`) ||
		!strings.Contains(body, `<option value="Ada Anchor"></option>`) || strings.Contains(body, "Cy Current") {
		t.Error("edit form should show the stored values and offer current members only")
	}
	f := valid()
	f.Set("ends_on", "22/5/2027") // same day: stored as a single day
	f.Set("spaces", "")
	f.Set("deposit_code", "27swan")
	f.Set("organiser", "")
	if w := e.do(t, "POST", path, dora, f); w.Code != 303 {
		t.Fatalf("update: %d %s", w.Code, w.Body)
	}
	ev = e.fp.events[2]
	if ev.EndsOn.Valid || ev.Spaces.Valid || ev.DepositCode != "27SWAN" || ev.OrganiserMemberID.Valid {
		t.Errorf("updated event: %+v", ev)
	}
	// An event of another programme is not reachable through this one.
	e.fp.progs = append(e.fp.progs, programmes.Programme{ID: 2, KindSlug: "dive", Year: 2028, Title: "Dive programme 2028"})
	if w := e.do(t, "POST", "/admin/programmes/dive/2028/events/"+itoa(ev.ID)+"/cancel", dora, url.Values{}); w.Code != 404 {
		t.Errorf("event through another programme: %d", w.Code)
	}
	if w := e.do(t, "POST", path+"/cancel", dora, url.Values{}); w.Code != 303 || !e.fp.events[2].Cancelled() {
		t.Errorf("cancel: %d", w.Code)
	}
	if w := e.do(t, "POST", path+"/restore", dora, url.Values{}); w.Code != 303 || e.fp.events[2].Cancelled() {
		t.Errorf("restore: %d", w.Code)
	}
}

func TestProgrammeSettingsAndRelease(t *testing.T) {
	e := newProgEnv(t)
	dora := e.fa.session("dora@example.org")
	const path = "/admin/programmes/dive/2027"
	form := url.Values{"title": {"Dive programme 2027"}, "intro": {"Hello"}, "members_notes": {"Pay up"}, "publish_at": {"05/12/2026 20:30"}}
	if w := e.do(t, "POST", path, dora, form); w.Code != 303 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	p := e.fp.find("dive", 2027)
	// 20:30 in London in December is 20:30 UTC; in July it would be 19:30.
	if want := time.Date(2026, 12, 5, 20, 30, 0, 0, time.UTC); !p.PublishAt.Time.Equal(want) || p.Intro != "Hello" {
		t.Fatalf("publish_at %v, want %v", p.PublishAt.Time, want)
	}
	form.Set("publish_at", "1/7/2027  20:30")
	e.do(t, "POST", path, dora, form)
	if want := time.Date(2027, 7, 1, 19, 30, 0, 0, time.UTC); !e.fp.find("dive", 2027).PublishAt.Time.Equal(want) {
		t.Errorf("summer time: %v", e.fp.find("dive", 2027).PublishAt.Time)
	}
	body := e.do(t, "GET", path, dora, nil).Body.String()
	if !strings.Contains(body, `value="01/07/2027 20:30"`) || !strings.Contains(body, "Scheduled") || !strings.Contains(body, "Thu 1 Jul 2027 20:30") {
		t.Error("the page should show the timed release in club time")
	}
	for field, f := range map[string]url.Values{"title": {"title": {""}}, "publish_at": {"title": {"x"}, "publish_at": {"tomorrow"}}} {
		if w := e.do(t, "POST", path, dora, f); w.Code != 422 || !strings.Contains(w.Body.String(), `id="`+field+`-error"`) {
			t.Errorf("bad %s: %d", field, w.Code)
		}
	}
	if w := e.do(t, "POST", path+"/release", dora, url.Values{"action": {"explode"}}); w.Code != 400 {
		t.Errorf("unknown action: %d", w.Code)
	}
	if w := e.do(t, "POST", path+"/release", dora, url.Values{"action": {"publish"}}); w.Code != 303 || !e.fp.find("dive", 2027).Released(e.now) {
		t.Errorf("publish now: %d", w.Code)
	}
	if body := e.do(t, "GET", path, dora, nil).Body.String(); !strings.Contains(body, "Released") || !strings.Contains(body, "Unpublish") {
		t.Error("released page")
	}
	// Unpublishing also clears the timer, or it would release itself again.
	e.do(t, "POST", path+"/release", dora, url.Values{"action": {"unpublish"}})
	if p := e.fp.find("dive", 2027); p.PublishAt.Valid || p.Released(e.now.AddDate(2, 0, 0)) {
		t.Errorf("unpublish: %+v", p)
	}
}

func (e *progEnv) api(t *testing.T, path, token string) (*httptest.ResponseRecorder, apiProgramme) {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	var out apiProgramme
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v in %s", path, err, w.Body)
		}
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" && strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("%s: Cache-Control %q", path, cc)
	}
	return w, out
}

// Before its release a programme is indistinguishable from one that does
// not exist, with or without the token and whoever is signed in.
func TestProgrammeAPIReleaseGate(t *testing.T) {
	e := newProgEnv(t)
	hidden := func(when string) {
		t.Helper()
		for _, path := range []string{"/api/programmes/dive/2027", "/api/programmes/dive/current", "/api/programmes/dive/2027?preview=1"} {
			for _, token := range []string{"", apiToken} {
				if path == "/api/programmes/dive/2027?preview=1" && token != "" {
					continue // the one sanctioned way in, tested below
				}
				w, _ := e.api(t, path, token)
				missing, _ := e.api(t, "/api/programmes/dive/2031", token)
				if w.Code != 404 || w.Body.String() != missing.Body.String() {
					t.Errorf("%s: GET %s (token %t): %d %s", when, path, token != "", w.Code, w.Body)
				}
				if strings.Contains(w.Body.String(), "Spain") || strings.Contains(w.Body.String(), "2027") {
					t.Errorf("%s: %s leaks: %s", when, path, w.Body)
				}
			}
		}
		// A signed-in Diving Officer's browser gets nothing more from the API.
		if w := e.do(t, "GET", "/api/programmes/dive/2027?preview=1", e.fa.session("dora@example.org"), nil); w.Code != 404 {
			t.Errorf("%s: session cookie opened the API: %d", when, w.Code)
		}
	}
	hidden("draft")

	party := time.Date(2026, 12, 5, 20, 30, 0, 0, time.UTC)
	e.fp.progs[0].PublishAt = sql.NullTime{Time: party, Valid: true}
	e.now = party.Add(-time.Second)
	hidden("a second before the timed release")

	// The website's preview for the Diving Officer: token and preview=1.
	w, out := e.api(t, "/api/programmes/dive/2027?preview=1", apiToken)
	if w.Code != 200 || out.Released || out.ReleasedAt != "" || out.View != "members" || len(out.Events) != 1 {
		t.Fatalf("preview: %d %+v", w.Code, out)
	}

	e.now = party
	for _, path := range []string{"/api/programmes/dive/2027", "/api/programmes/dive/current"} {
		w, out := e.api(t, path, "")
		if w.Code != 200 || !out.Released || out.Year != 2027 || out.ReleasedAt != "2026-12-05T20:30:00Z" {
			t.Errorf("at the release time: GET %s: %d %+v", path, w.Code, out)
		}
	}

	e.fp.progs[0].PublishAt = sql.NullTime{}
	hidden("timer cleared")
	e.fp.progs[0].PublishedAt = sql.NullTime{Time: e.now, Valid: true}
	if w, _ := e.api(t, "/api/programmes/dive/2027", ""); w.Code != 200 {
		t.Errorf("published now: %d", w.Code)
	}
}

func TestProgrammeAPIViews(t *testing.T) {
	e := newProgEnv(t)
	e.fp.progs[0].PublishedAt = sql.NullTime{Time: fixedNow, Valid: true}

	w, pub := e.api(t, "/api/programmes/dive/2027", "")
	if w.Code != 200 || pub.View != "public" || pub.Intro != "Welcome to 2027." || pub.Kind.OrganiserLabel != "Dive manager" || !pub.Kind.UsesDeposit {
		t.Fatalf("public: %d %+v", w.Code, pub)
	}
	// Members-only data must not be in the public answer in any form.
	for _, secret := range []string{"ada@example.org", "27SPAIN", "27STONEY", "350", "200", "45.50", "Treasurer", "spaces", "deposit_code", "members_notes", "email"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Errorf("public view contains %q: %s", secret, w.Body)
		}
	}
	// The cancelled Shakedown is off the programme, in every view.
	if len(pub.Events) != 1 || strings.Contains(w.Body.String(), "Shakedown") || strings.Contains(w.Body.String(), "cancelled") {
		t.Fatalf("public events: %s", w.Body)
	}
	if ev := pub.Events[0]; ev.StartsOn != "2027-10-09" || ev.EndsOn != "2027-10-11" || ev.Location != "Spain" || ev.Grade != "SD" ||
		ev.Details != "Cabo de Palos." || ev.Organiser == nil || ev.Organiser.Name != "Ada Anchor" || ev.Full {
		t.Errorf("public event: %+v", ev)
	}

	w, mem := e.api(t, "/api/programmes/dive/2027", apiToken)
	if w.Code != 200 || mem.View != "members" || mem.MembersNotes != "Pay the Treasurer with the deposit code." {
		t.Fatalf("members: %d %+v", w.Code, mem)
	}
	if len(mem.Events) != 1 || strings.Contains(w.Body.String(), "Shakedown") {
		t.Fatalf("members events: %s", w.Body)
	}
	ev := mem.Events[0]
	if ev.Organiser.Email != "ada@example.org" || *ev.Spaces != 10 || *ev.SpacesLeft != 10 || ev.Cost != "350.00" || ev.Deposit != "200.00" || ev.DepositCode != "27SPAIN" {
		t.Errorf("members event: %+v", ev)
	}

	for name, header := range map[string]string{"wrong token": "Bearer " + apiToken + "x", "empty token": "Bearer ", "basic": "Basic " + apiToken, "bare": apiToken} {
		r := httptest.NewRequest("GET", "/api/programmes/dive/2027", nil)
		r.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != 401 || strings.Contains(w.Body.String(), "Spain") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/api/programmes/nosuch/2027", "/api/programmes/dive/27", "/api/programmes/training/current"} {
		if w, _ := e.api(t, path, apiToken); w.Code != 404 {
			t.Errorf("GET %s: %d", path, w.Code)
		}
	}
	if w := e.do(t, "POST", "/api/programmes/dive/2027", "", url.Values{}); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
}

// Without PROGRAMME_API_TOKEN no token is accepted: the members view and
// previews are simply unavailable.
func TestProgrammeAPIWithoutToken(t *testing.T) {
	var fp *fakeProgrammes
	e := newEnv(t, "", func(o *Options) {
		fp = newFakeProgrammes(o.Members.(*fakeMembers))
		o.Programmes = fp
	})
	fp.progs = []programmes.Programme{{ID: 1, KindSlug: "dive", Year: 2027, Title: "Dive programme 2027", PublishedAt: day(2026, 1, 1)}}
	for header, want := range map[string]int{"": 200, "Bearer ": 401, "Bearer x": 401} {
		r := httptest.NewRequest("GET", "/api/programmes/dive/2027", nil)
		if header != "" {
			r.Header.Set("Authorization", header)
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), `"members"`) {
			t.Errorf("Authorization %q: %d %s", header, w.Code, w.Body)
		}
	}
}

// Without a programme store the routes do not exist.
func TestProgrammeRoutesOff(t *testing.T) {
	e := newEnv(t, "")
	if w := e.do(t, "GET", "/api/programmes/dive/current", "", nil); w.Code != 404 {
		t.Errorf("api: %d", w.Code)
	}
	if w := e.do(t, "GET", "/admin/programmes", e.fa.session("admin@example.org"), nil); w.Code != 403 && w.Code != 404 {
		t.Errorf("admin: %d", w.Code)
	}
}

func TestAccessGrantsDivingOfficer(t *testing.T) {
	e := newProgEnv(t)
	admin := e.fa.session("admin@example.org")
	w := e.do(t, "POST", "/admin/members/2/access", admin, url.Values{"access": {"member"}, "diving_officer": {"1"}, "action": {"save"}})
	if w.Code != 303 || !slices.Contains(e.fa.users["bob@example.org"].p.Roles, auth.RoleDivingOfficer) {
		t.Fatalf("grant: %d %v", w.Code, e.fa.users["bob@example.org"].p.Roles)
	}
	if body := e.do(t, "GET", "/admin/members/2", admin, nil).Body.String(); !strings.Contains(body, `name="diving_officer" value="1" checked`) {
		t.Error("the access card should show the Diving officer box ticked")
	}
	e.do(t, "POST", "/admin/members/2/access", admin, url.Values{"access": {"member"}, "action": {"save"}})
	if slices.Contains(e.fa.users["bob@example.org"].p.Roles, auth.RoleDivingOfficer) {
		t.Error("unticking should revoke the role")
	}
}

// The dive manager is picked by name. Members who share a name are told
// apart by their member number, and a manager archived since stays on the
// trip when it is saved again.
func TestEventOrganiserByName(t *testing.T) {
	e := newProgEnv(t)
	dora := e.fa.session("dora@example.org")
	e.fm.add(members.Member{ID: 7, FirstName: "Bob", LastName: "Buoy", Email1: "bob2@example.org"})
	const path = "/admin/programmes/dive/2027/events/11"
	form := func(organiser string) url.Values {
		return url.Values{"starts_on": {"2027-10-09"}, "title": {"Wrecks"}, "location": {"Spain"}, "deposit_code": {"27SPAIN"}, "organiser": {organiser}}
	}
	body := e.do(t, "GET", path, dora, nil).Body.String()
	if !strings.Contains(body, `<option value="Bob Buoy (member 2)"></option>`) || !strings.Contains(body, `<option value="Bob Buoy (member 7)"></option>`) {
		t.Error("namesakes should be listed with their member numbers")
	}
	if w := e.do(t, "POST", path, dora, form("Bob Buoy")); w.Code != 422 || !strings.Contains(w.Body.String(), `value="Bob Buoy"`) {
		t.Errorf("ambiguous name: %d", w.Code)
	}
	if w := e.do(t, "POST", path, dora, form("Bob Buoy (member 7)")); w.Code != 303 || e.fp.event(11).OrganiserMemberID.Int64 != 7 {
		t.Errorf("namesake by number: %d %+v", w.Code, e.fp.event(11).OrganiserMemberID)
	}
	// Member 3 is archived: not offered, but kept where already assigned.
	e.fp.event(11).OrganiserMemberID = nid(3)
	body = e.do(t, "GET", path, dora, nil).Body.String()
	if !strings.Contains(body, `value="Cy Current (archived)"`) {
		t.Error("an archived organiser should still be shown on their trip")
	}
	if w := e.do(t, "POST", path, dora, form("Cy Current (archived)")); w.Code != 303 || e.fp.event(11).OrganiserMemberID.Int64 != 3 {
		t.Errorf("saving with the archived organiser: %d", w.Code)
	}
	if w := e.do(t, "POST", path, dora, form("")); w.Code != 303 || e.fp.event(11).OrganiserMemberID.Valid {
		t.Errorf("clearing the organiser: %d", w.Code)
	}
}

// Dates are British: 05/12 is 5 December, never 12 May.
func TestUKDates(t *testing.T) {
	for in, want := range map[string]string{"05/12/2027": "2027-12-05", "5/12/2027": "2027-12-05", "31/01/2027": "2027-01-31", "2027-12-05": "2027-12-05", " 09/10/2027 ": "2027-10-09"} {
		got, err := parseUKDate(in)
		if err != nil || members.FormatDate(got) != want {
			t.Errorf("parseUKDate(%q) = %s %v, want %s", in, members.FormatDate(got), err, want)
		}
	}
	for _, in := range []string{"12/31/2027", "31/02/2027", "05/12/27", "tomorrow", "05-12-2027"} {
		if got, err := parseUKDate(in); err == nil {
			t.Errorf("parseUKDate(%q) accepted as %s", in, members.FormatDate(got))
		}
	}
	if got, err := parseUKDate(""); err != nil || got.Valid {
		t.Error("an empty date is no date")
	}
	e := newProgEnv(t)
	for in, want := range map[string]time.Time{
		"05/12/2026 20:30": time.Date(2026, 12, 5, 20, 30, 0, 0, time.UTC),
		"2026-12-05T20:30": time.Date(2026, 12, 5, 20, 30, 0, 0, time.UTC),
		"01/07/2027 09:05": time.Date(2027, 7, 1, 8, 5, 0, 0, time.UTC), // BST
	} {
		if got, err := parseUKDateTime(in, e.s.opt.Location); err != nil || !got.Equal(want) {
			t.Errorf("parseUKDateTime(%q) = %v %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"05/12/2026", "12/31/2026 20:30", "05/12/2026 8pm", "05/12/2026 25:00"} {
		if _, err := parseUKDateTime(in, e.s.opt.Location); err == nil {
			t.Errorf("parseUKDateTime(%q) accepted", in)
		}
	}
}

// A cancelled trip is taken off the programme: the API and the preview no
// longer show it, the administration list shows it only when asked to
// (?cancelled=1), and restoring it brings it back.
func TestCancelledTripIsHidden(t *testing.T) {
	e := newProgEnv(t)
	e.fp.progs[0].PublishedAt = sql.NullTime{Time: fixedNow, Valid: true}
	dora := e.fa.session("dora@example.org")
	const path = "/admin/programmes/dive/2027"
	shown := func(what string) (api, preview, list bool) {
		t.Helper()
		_, pub := e.api(t, "/api/programmes/dive/2027", "")
		_, mem := e.api(t, "/api/programmes/dive/2027?preview=1", apiToken)
		has := func(p apiProgramme) bool {
			return slices.ContainsFunc(p.Events, func(ev apiEvent) bool { return ev.Title == what })
		}
		if has(pub) != has(mem) {
			t.Fatalf("%s: public and members views disagree", what)
		}
		pv := strings.Contains(e.do(t, "GET", path+"/preview", dora, nil).Body.String(), what) ||
			strings.Contains(e.do(t, "GET", path+"/preview?view=public", dora, nil).Body.String(), what)
		return has(pub), pv, strings.Contains(e.do(t, "GET", path, dora, nil).Body.String(), what)
	}
	withCancelled := func() string { return e.do(t, "GET", path+"?cancelled=1", dora, nil).Body.String() }
	if api, preview, list := shown("Shakedown"); api || preview || list {
		t.Errorf("cancelled trip: api %v, preview %v, admin list %v", api, preview, list)
	}
	// The list offers to show the cancelled trip, and to hide it again.
	if body := e.do(t, "GET", path, dora, nil).Body.String(); !strings.Contains(body, `href="`+path+`" aria-current="true">On the programme (1)</a>`) ||
		!strings.Contains(body, `href="`+path+`?cancelled=1">Including cancelled (2)</a>`) {
		t.Error("the list does not offer to show the cancelled trip")
	}
	if body := withCancelled(); !strings.Contains(body, "Shakedown") || !strings.Contains(body, "cancelled, hidden") ||
		!strings.Contains(body, "Wrecks and pinnacles") || !strings.Contains(body, `href="`+path+`">On the programme (1)</a>`) ||
		!strings.Contains(body, `href="`+path+`?cancelled=1" aria-current="true">Including cancelled (2)</a>`) {
		t.Error("the list with the cancelled trips")
	}
	if api, preview, list := shown("Wrecks and pinnacles"); !api || !preview || !list {
		t.Errorf("active trip: api %v, preview %v, admin list %v", api, preview, list)
	}
	if w := e.do(t, "POST", path+"/events/11/cancel", dora, url.Values{}); w.Code != 303 || w.Header().Get("Location") != path+"?flash=event-cancelled" {
		t.Fatalf("cancel: %d %s", w.Code, w.Header().Get("Location"))
	}
	if api, preview, list := shown("Wrecks and pinnacles"); api || preview || list {
		t.Errorf("after cancelling: api %v, preview %v, admin list %v", api, preview, list)
	}
	if body := e.do(t, "GET", path, dora, nil).Body.String(); !strings.Contains(body, "every trip is cancelled") || !strings.Contains(body, "Including cancelled (2)") {
		t.Error("a list with only cancelled trips should say so and offer to show them")
	}
	if !strings.Contains(withCancelled(), "Wrecks and pinnacles") {
		t.Error("the cancelled trip is not in the list with the cancelled trips")
	}
	if _, pub := e.api(t, "/api/programmes/dive/2027", ""); len(pub.Events) != 0 {
		t.Errorf("a programme with every trip cancelled should be empty, not missing: %+v", pub.Events)
	}
	if w := e.do(t, "POST", path+"/events/12/restore", dora, url.Values{}); w.Header().Get("Location") != path+"?flash=event-restored#event-12" {
		t.Errorf("restore goes to %s", w.Header().Get("Location"))
	}
	if api, preview, list := shown("Shakedown"); !api || !preview || !list {
		t.Errorf("restored trip: api %v, preview %v, admin list %v", api, preview, list)
	}
}

// The texts are Markdown: the API carries them as typed and rendered, the
// preview shows them rendered, and typed HTML never comes through.
func TestProgrammeMarkdown(t *testing.T) {
	e := newProgEnv(t)
	e.fp.progs[0].PublishedAt = sql.NullTime{Time: fixedNow, Valid: true}
	e.fp.progs[0].Intro = "Welcome to **2027**.\n\n<script>alert(1)</script>"
	e.fp.progs[0].MembersNotes = "Read the [Booking Policy](https://www.clidive.org/policy.pdf)."
	e.fp.events[0].Details = "Bring:\n\n- a torch\n- <b>lunch</b>"

	w, pub := e.api(t, "/api/programmes/dive/2027", "")
	if pub.IntroHTML != "<p>Welcome to <strong>2027</strong>.</p>" || pub.Intro != e.fp.progs[0].Intro {
		t.Errorf("intro: %q / %q", pub.IntroHTML, pub.Intro)
	}
	if strings.Contains(pub.IntroHTML+pub.Events[0].DetailsHTML, "<script") || strings.Contains(pub.Events[0].DetailsHTML, "<b>") {
		t.Errorf("typed HTML came through: %s", w.Body)
	}
	if want := "<ul>\n<li>a torch</li>\n<li>lunch</li>\n</ul>"; !strings.HasSuffix(pub.Events[0].DetailsHTML, want) {
		t.Errorf("details: %q", pub.Events[0].DetailsHTML)
	}
	if strings.Contains(w.Body.String(), "Booking Policy") || strings.Contains(w.Body.String(), "members_notes") {
		t.Errorf("the public view carries the notes for members: %s", w.Body)
	}
	_, mem := e.api(t, "/api/programmes/dive/2027", apiToken)
	if mem.MembersNotesHTML != `<p>Read the <a href="https://www.clidive.org/policy.pdf">Booking Policy</a>.</p>` {
		t.Errorf("notes: %q", mem.MembersNotesHTML)
	}
	dora := e.fa.session("dora@example.org")
	body := e.do(t, "GET", "/admin/programmes/dive/2027/preview", dora, nil).Body.String()
	for _, want := range []string{"<strong>2027</strong>", `<a href="https://www.clidive.org/policy.pdf">Booking Policy</a>`, "<li>a torch</li>"} {
		if !strings.Contains(body, want) {
			t.Errorf("preview lacks %s", want)
		}
	}
	if strings.Contains(body, "alert(1)") && strings.Contains(body, "<script>alert") {
		t.Error("preview runs typed HTML")
	}
	public := e.do(t, "GET", "/admin/programmes/dive/2027/preview?view=public", dora, nil).Body.String()
	if strings.Contains(public, "Booking Policy") || !strings.Contains(public, "<strong>2027</strong>") {
		t.Error("public preview: intro rendered, no notes for members")
	}
}

// The programme as a PDF (members' copy or public version), and the link to
// the year on the website.
func TestProgrammePDFAndSiteLink(t *testing.T) {
	e := newProgEnv(t)
	dora := e.fa.session("dora@example.org")
	const path = "/admin/programmes/dive/2027"
	w := e.do(t, "GET", path+"/programme.pdf", dora, nil)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/pdf" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="dive-programme-2027.pdf"` || !strings.HasPrefix(w.Body.String(), "%PDF-") {
		t.Fatalf("members' PDF: %d %v", w.Code, w.Header())
	}
	pub := e.do(t, "GET", path+"/programme.pdf?view=public", dora, nil)
	if pub.Code != 200 || pub.Header().Get("Content-Disposition") != `attachment; filename="dive-programme-2027-public.pdf"` ||
		!strings.HasPrefix(pub.Body.String(), "%PDF-") || pub.Body.String() == w.Body.String() {
		t.Errorf("public PDF: %d %v", pub.Code, pub.Header())
	}
	if w := e.do(t, "GET", "/admin/programmes/dive/2030/programme.pdf", dora, nil); w.Code != 404 {
		t.Errorf("PDF of a year without a programme: %d", w.Code)
	}
	const site = `href="https://www.example.org/diving/dive-programme/?programme=2027" target="_blank" rel="noopener"`
	body := e.do(t, "GET", path, dora, nil).Body.String()
	if !strings.Contains(body, site) || !strings.Contains(body, `href="`+path+`/programme.pdf"`) {
		t.Error("the programme page lacks the website link or the PDF button")
	}
	if body := e.do(t, "GET", path+"/preview", dora, nil).Body.String(); !strings.Contains(body, site) || !strings.Contains(body, `href="`+path+`/programme.pdf"`) {
		t.Error("the members preview lacks the website link or its PDF")
	}
	if body := e.do(t, "GET", path+"/preview?view=public", dora, nil).Body.String(); !strings.Contains(body, `href="`+path+`/programme.pdf?view=public"`) {
		t.Error("the public preview lacks its PDF")
	}
	// A kind without a page on the website has no link.
	e.fp.kinds[0].PageURL = ""
	if body := e.do(t, "GET", path, dora, nil).Body.String(); strings.Contains(body, "On the website") {
		t.Error("a kind without a website page shows the link")
	}
}

// ---- Bookings on the fake store (it mirrors programmes.Store) ----

func (f *fakeProgrammes) counts(eventID int64) (booked, waiting int64) {
	for _, b := range f.bookings {
		if b.EventID == eventID && b.Status == programmes.StatusApproved {
			booked++
		} else if b.EventID == eventID && b.Status == programmes.StatusWaitlist {
			waiting++
		}
	}
	return
}

func (f *fakeProgrammes) usesBookings(kind string) bool {
	return slices.ContainsFunc(f.kinds, func(k programmes.Kind) bool { return k.Slug == kind && k.UsesBookings })
}

func (f *fakeProgrammes) tripOf(e programmes.Event) programmes.Trip {
	e = f.withOrganiser(e)
	e.Booked, e.Waiting = f.counts(e.ID)
	p := f.byID(e.ProgrammeID)
	return programmes.Trip{Event: e, KindSlug: p.KindSlug, Year: p.Year}
}

func (f *fakeProgrammes) Trips(_ context.Context, organiser int64, from time.Time) ([]programmes.Trip, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []programmes.Trip
	for _, e := range f.events {
		p := f.byID(e.ProgrammeID)
		if p == nil || !f.usesBookings(p.KindSlug) || e.Cancelled() || e.LastDay().Before(from) || (organiser != 0 && e.OrganiserMemberID.Int64 != organiser) {
			continue
		}
		out = append(out, f.tripOf(e))
	}
	slices.SortFunc(out, func(a, b programmes.Trip) int { return a.StartsOn.Compare(b.StartsOn) })
	return out, nil
}

func (f *fakeProgrammes) Trip(_ context.Context, id int64) (*programmes.Trip, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.event(id)
	if e == nil {
		return nil, programmes.ErrNotFound
	}
	t := f.tripOf(*e)
	return &t, nil
}

func (f *fakeProgrammes) withMember(b programmes.Booking) programmes.Booking {
	f.fm.mu.Lock()
	defer f.fm.mu.Unlock()
	if m, ok := f.fm.members[b.MemberID]; ok {
		b.MemberName, b.MemberEmail = m.FullName(), m.Email1
		b.MembershipExpiry, b.BSACMemberID, b.BSACRenewalDue = m.MembershipExpiry, m.BSACMemberID, m.BSACRenewalDue
	}
	return b
}

func (f *fakeProgrammes) Bookings(_ context.Context, eventID int64) ([]programmes.Booking, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []programmes.Booking
	for _, b := range f.bookings {
		if b.EventID == eventID {
			out = append(out, f.withMember(*b))
		}
	}
	rank := map[string]int{programmes.StatusApproved: 0, programmes.StatusWaitlist: 1, programmes.StatusCancelled: 2}
	slices.SortStableFunc(out, func(a, b programmes.Booking) int {
		if c := rank[a.Status] - rank[b.Status]; c != 0 {
			return c
		}
		return int(a.WaitlistPosition.Int64 - b.WaitlistPosition.Int64)
	})
	return out, nil
}

func (f *fakeProgrammes) booking(id int64) *programmes.Booking {
	for _, b := range f.bookings {
		if b.ID == id {
			return b
		}
	}
	return nil
}

func (f *fakeProgrammes) Booking(_ context.Context, id int64) (*programmes.Booking, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.booking(id); b != nil {
		c := f.withMember(*b)
		return &c, nil
	}
	return nil, programmes.ErrNotFound
}

func (f *fakeProgrammes) full(eventID int64) bool {
	e := f.event(eventID)
	booked, _ := f.counts(eventID)
	return e.Spaces.Valid && booked >= e.Spaces.Int64
}

func (f *fakeProgrammes) renumber(eventID int64) {
	var list []*programmes.Booking
	for _, b := range f.bookings {
		if b.EventID == eventID && b.Status == programmes.StatusWaitlist {
			list = append(list, b)
		}
	}
	slices.SortStableFunc(list, func(a, b *programmes.Booking) int { return int(a.WaitlistPosition.Int64 - b.WaitlistPosition.Int64) })
	for i, b := range list {
		b.WaitlistPosition = nid(int64(i + 1))
	}
}

func (f *fakeProgrammes) setStatus(b *programmes.Booking, to string, a members.Actor, now time.Time) error {
	if to == programmes.StatusApproved && b.Status != programmes.StatusApproved && f.full(b.EventID) {
		return programmes.ErrFull
	}
	b.Status, b.WaitlistPosition, b.ApprovedAt, b.ApprovedBy, b.WaitlistedAt = to, sql.NullInt64{}, sql.NullTime{}, "", sql.NullTime{}
	switch to {
	case programmes.StatusApproved:
		b.ApprovedAt, b.ApprovedBy = sql.NullTime{Time: now, Valid: true}, a.Label
	case programmes.StatusWaitlist:
		b.WaitlistPosition = nid(1 << 20) // last, then renumbered
		b.WaitlistedAt = sql.NullTime{Time: now, Valid: true}
	}
	f.renumber(b.EventID)
	return nil
}

func (f *fakeProgrammes) AddBooking(_ context.Context, a members.Actor, eventID, memberID int64, status, note string, now time.Time) (*programmes.Booking, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.event(eventID); e == nil {
		return nil, programmes.ErrNotFound
	} else if e.Cancelled() {
		return nil, programmes.ErrEventClosed
	}
	f.fm.mu.Lock()
	m, ok := f.fm.members[memberID]
	current := ok && !m.Archived()
	f.fm.mu.Unlock()
	if !current {
		return nil, programmes.ErrNoMember
	}
	var b *programmes.Booking
	for _, x := range f.bookings {
		if x.EventID == eventID && x.MemberID == memberID {
			b = x
		}
	}
	if b != nil && b.Status != programmes.StatusCancelled {
		return nil, programmes.ErrAlreadyBooked
	}
	if status == programmes.StatusApproved && f.full(eventID) {
		return nil, programmes.ErrFull
	}
	if b == nil {
		f.next++
		b = &programmes.Booking{ID: f.next, EventID: eventID, MemberID: memberID, Status: programmes.StatusCancelled}
		f.bookings = append(f.bookings, b)
	}
	b.Note = note
	if err := f.setStatus(b, status, a, now); err != nil {
		return nil, err
	}
	f.log(a, programmes.ActionBookingAdd+" "+status)
	c := f.withMember(*b)
	return &c, nil
}

func (f *fakeProgrammes) SetBookingStatus(_ context.Context, a members.Actor, eventID, id int64, status string, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.booking(id)
	if b == nil || b.EventID != eventID {
		return false, programmes.ErrNotFound
	}
	if b.Status == status {
		return false, nil
	}
	if f.event(eventID).Cancelled() && status != programmes.StatusCancelled {
		return false, programmes.ErrEventClosed
	}
	if b.Status == programmes.StatusCancelled {
		f.fm.mu.Lock()
		m, ok := f.fm.members[b.MemberID]
		gone := !ok || m.Archived()
		f.fm.mu.Unlock()
		if gone {
			return false, programmes.ErrNoMember
		}
	}
	if err := f.setStatus(b, status, a, now); err != nil {
		return false, err
	}
	f.log(a, programmes.ActionBookingStatus+" "+status)
	return true, nil
}

func (f *fakeProgrammes) MoveWaitlist(_ context.Context, a members.Actor, eventID, id int64, up bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.booking(id)
	if b == nil || b.EventID != eventID {
		return programmes.ErrNotFound
	}
	if b.Status != programmes.StatusWaitlist {
		return nil
	}
	other := b.WaitlistPosition.Int64 + 1
	if up {
		other = b.WaitlistPosition.Int64 - 1
	}
	for _, x := range f.bookings {
		if x.EventID == b.EventID && x.Status == programmes.StatusWaitlist && x.WaitlistPosition.Int64 == other {
			x.WaitlistPosition, b.WaitlistPosition = b.WaitlistPosition, x.WaitlistPosition
			f.log(a, programmes.ActionBookingMove)
			break
		}
	}
	return nil
}

func (f *fakeProgrammes) SetDeposit(_ context.Context, a members.Actor, id int64, paidOn sql.NullTime, now time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.booking(id)
	if b == nil {
		return false, programmes.ErrNotFound
	}
	if b.Status != programmes.StatusApproved && paidOn.Valid {
		return false, programmes.ErrNotApproved
	}
	if members.FormatDate(b.DepositPaidOn) == members.FormatDate(paidOn) {
		return false, nil // unchanged: nothing written, as in the store
	}
	first := paidOn.Valid && !b.DepositPaidOn.Valid
	b.DepositPaidOn, b.DepositMarkedBy = paidOn, a.Label
	f.log(a, programmes.ActionBookingDeposit)
	return first, nil
}

func (f *fakeProgrammes) SetSpaces(_ context.Context, a members.Actor, eventID int64, spaces sql.NullInt64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if booked, _ := f.counts(eventID); spaces.Valid && spaces.Int64 < booked {
		return programmes.ErrBelowBooked
	}
	f.event(eventID).Spaces = spaces
	f.log(a, programmes.ActionEventSpaces)
	return nil
}

func (f *fakeProgrammes) SetDetails(_ context.Context, a members.Actor, eventID int64, details string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := f.event(eventID)
	if e.Details == details {
		return nil // unchanged: nothing written, as in the store
	}
	e.Details = details
	f.log(a, programmes.ActionEventUpdate)
	return nil
}

func (f *fakeProgrammes) MemberBookings(_ context.Context, memberID int64, from, now time.Time) ([]programmes.MemberBooking, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []programmes.MemberBooking
	for _, b := range f.bookings {
		e := f.event(b.EventID)
		p := f.byID(e.ProgrammeID)
		if b.MemberID != memberID || b.Status == programmes.StatusCancelled || e.Cancelled() || e.LastDay().Before(from) || !p.Released(now) {
			continue
		}
		out = append(out, programmes.MemberBooking{Booking: f.withMember(*b), Trip: f.tripOf(*e)})
	}
	return out, nil
}

func (f *fakeProgrammes) MarkEmailed(_ context.Context, id int64, which string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.booking(id)
	if b == nil {
		return programmes.ErrNotFound
	}
	switch which {
	case programmes.EmailApproved:
		b.ApprovedEmailAt = sql.NullTime{Time: now, Valid: true}
	case programmes.EmailPaid:
		b.PaidEmailAt = sql.NullTime{Time: now, Valid: true}
	case programmes.EmailWaitlist:
		b.WaitlistEmailAt = sql.NullTime{Time: now, Valid: true}
	}
	return nil
}

func (f *fakeProgrammes) Setting(_ context.Context, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settings[name], nil
}

func (f *fakeProgrammes) SetSetting(_ context.Context, a members.Actor, name, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.settings == nil {
		f.settings = map[string]string{}
	}
	f.settings[name] = value
	f.log(a, programmes.ActionSetting)
	return nil
}
