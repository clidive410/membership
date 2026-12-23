package mailchimp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/members"
)

func member(id, typeID int64, email string) members.Member {
	return members.Member{ID: id, FirstName: "First" + strconv.FormatInt(id, 10), LastName: "Last", Email1: email, Email1Use: true,
		TypeID: sql.NullInt64{Int64: typeID, Valid: typeID != 0}}
}

func TestTargets(t *testing.T) {
	couple := member(1, members.TypeSocial, "Shared@example.org")
	couple.Email2, couple.Email2Use = "second@example.org", true
	unticked := member(3, members.TypeAnnual, "unticked@example.org")
	unticked.Email1Use = false
	s := &Syncer{Members: memberList{couple, member(2, members.TypeAnnual, "shared@example.org"), unticked,
		member(4, members.TypeHonorary, "SHARED@example.org"), member(5, members.TypeAnnual, "not an address")}}
	got, err := s.targets(t.Context())
	if err != nil || len(got) != 2 || got["shared@example.org"].memberID != 2 ||
		!slices.Equal(got["shared@example.org"].tags, []string{TagSiren, TagActive}) ||
		!slices.Equal(got["second@example.org"].tags, []string{TagSiren}) {
		t.Errorf("targets = %+v, %v", got, err)
	}
}

func TestNewClient(t *testing.T) {
	c, err := NewClient("0123abc-us21", "aud")
	if err != nil || c.BaseURL != "https://us21.api.mailchimp.com/3.0" {
		t.Errorf("%+v, %v", c, err)
	}
	for _, key := range []string{"", "0123abc", "0123abc-", "0123abc-evil.example.org/", "0123abc-us21\n"} {
		if _, err := NewClient(key, "aud"); err == nil {
			t.Errorf("key %q accepted", key)
		} else if key != "" && strings.Contains(err.Error(), key) {
			t.Errorf("the error quotes the key: %v", err)
		}
	}
}

// fakeAPI is an in-memory audience, keyed by contact path.
type fakeAPI struct {
	contacts map[string]*Contact
	refuse   string // address whose changes answer 400
	status   int    // when set, every change answers this
	writes   int
}

func (f *fakeAPI) add(email, status string, tags ...string) {
	f.contacts[contactPath(email)] = &Contact{Email: email, Status: status, Tags: tags}
}

func (f *fakeAPI) get(email string) *Contact { return f.contacts[contactPath(email)] }

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer secret-us1" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/lists/aud")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodGet && path == "/members" {
		f.list(w, r)
		return
	}
	f.writes++
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	path, isTags := strings.CutSuffix(path, "/tags")
	if f.refuse != "" && path == contactPath(f.refuse) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"title": "Invalid Resource", "detail": f.refuse + " looks fake"})
		return
	}
	if isTags {
		var in struct {
			Tags []struct{ Name, Status string }
		}
		json.NewDecoder(r.Body).Decode(&in)
		c := f.contacts[path]
		if c == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for _, t := range in.Tags {
			c.Tags = slices.DeleteFunc(c.Tags, func(s string) bool { return s == t.Name })
			if t.Status == "active" {
				c.Tags = append(c.Tags, t.Name)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var in struct {
		Email  string `json:"email_address"`
		Status string `json:"status_if_new"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	if f.contacts[path] == nil {
		f.contacts[path] = &Contact{Email: in.Email, Status: in.Status}
	}
	w.Write([]byte("{}"))
}

func (f *fakeAPI) list(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	var all []map[string]any
	for _, c := range f.contacts {
		if (status == "") == (c.Status == statusArchived) {
			continue
		}
		tags := []map[string]string{}
		for _, t := range c.Tags {
			tags = append(tags, map[string]string{"name": t})
		}
		all = append(all, map[string]any{"email_address": c.Email, "status": c.Status, "tags": tags})
	}
	slices.SortFunc(all, func(a, b map[string]any) int {
		return strings.Compare(a["email_address"].(string), b["email_address"].(string))
	})
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	page := all[min(offset, len(all)):min(offset+2, len(all))] // small pages, to test paging
	json.NewEncoder(w).Encode(map[string]any{"members": page, "total_items": len(all)})
}

// memberList answers the filters in groups. The real ones, in SQL, are
// covered by TestMailchimpTags in internal/integration.
type memberList []members.Member

func (l memberList) ListMembers(_ context.Context, f members.Filter) ([]members.Member, error) {
	var out []members.Member
	for _, m := range l {
		social := m.TypeID.Int64 == members.TypeSocial || m.TypeID.Int64 == members.TypeHonorary
		if !m.Archived() && (f.TypeID == m.TypeID.Int64 || f.TypeID == 0 && f.Status == members.StatusCurrent && !social) {
			out = append(out, m)
		}
	}
	return out, nil
}

func newSync(t *testing.T, list ...members.Member) (*fakeAPI, *Syncer, *bytes.Buffer) {
	t.Helper()
	api := &fakeAPI{contacts: map[string]*Contact{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	var log bytes.Buffer
	return api, &Syncer{Members: memberList(list), Log: slog.New(slog.NewTextHandler(&log, nil)),
		Client: &Client{BaseURL: srv.URL, APIKey: "secret-us1", AudienceID: "aud", HTTP: srv.Client()}}, &log
}

func TestRun(t *testing.T) {
	left := member(7, members.TypeAnnual, "left-club@example.org")
	left.DeletedAt = sql.NullTime{Time: time.Now(), Valid: true}
	api, s, _ := newSync(t,
		member(1, members.TypeAnnual, "new@example.org"),
		member(2, members.TypeSocial, "social@example.org"),
		member(3, members.TypeAnnual, "Known@example.org"),
		member(4, members.TypeAnnual, "left-list@example.org"),
		member(5, members.TypeAnnual, "archived@example.org"),
		member(6, members.TypeHonorary, "was-active@example.org"),
		left)
	api.add("known@example.org", "subscribed", "Newsletter")
	api.add("left-list@example.org", "unsubscribed")
	api.add("archived@example.org", statusArchived)
	api.add("was-active@example.org", "subscribed", TagSiren, TagActive, "Boat")
	api.add("left-club@example.org", "subscribed", "Newsletter", TagSiren, TagActive)
	api.add("stranger@example.org", "subscribed", "Newsletter")
	want := Result{Siren: 6, Active: 4, Added: 2, Tagged: 4, Untagged: 2, SkippedArchived: 1}

	s.DryRun = true
	if res, err := s.Run(t.Context()); err != nil || res != want {
		t.Errorf("dry run: %+v, %v", res, err)
	}
	if api.writes != 0 {
		t.Fatalf("dry run made %d changes", api.writes)
	}

	s.DryRun = false
	if res, err := s.Run(t.Context()); err != nil || res != want {
		t.Errorf("run: %+v, %v", res, err)
	}
	for email, want := range map[string]Contact{
		"new@example.org":        {Status: "subscribed", Tags: []string{TagSiren, TagActive}},
		"social@example.org":     {Status: "subscribed", Tags: []string{TagSiren}},
		"known@example.org":      {Status: "subscribed", Tags: []string{"Newsletter", TagSiren, TagActive}},
		"left-list@example.org":  {Status: "unsubscribed", Tags: []string{TagSiren, TagActive}},
		"archived@example.org":   {Status: statusArchived},
		"was-active@example.org": {Status: "subscribed", Tags: []string{TagSiren, "Boat"}},
		"left-club@example.org":  {Status: "subscribed", Tags: []string{"Newsletter"}},
		"stranger@example.org":   {Status: "subscribed", Tags: []string{"Newsletter"}},
	} {
		if c := api.get(email); c == nil || c.Status != want.Status || !slices.Equal(c.Tags, want.Tags) {
			t.Errorf("%s: %+v, want %+v", email, c, want)
		}
	}

	api.writes = 0
	if _, err := s.Run(t.Context()); err != nil || api.writes != 0 {
		t.Errorf("second run: %d changes, %v", api.writes, err)
	}
}

func TestRunRefusedContact(t *testing.T) {
	api, s, log := newSync(t, member(1, members.TypeAnnual, "bad@example.org"), member(2, members.TypeAnnual, "good@example.org"))
	api.refuse = "bad@example.org"
	res, err := s.Run(t.Context())
	if err != nil || res.Failed != 1 || res.Added != 1 || api.get("good@example.org") == nil {
		t.Errorf("%+v, %v", res, err)
	}
	if l := log.String(); !strings.Contains(l, "member_id=1") || strings.Contains(l, "@example.org") {
		t.Errorf("log: %s", l)
	}
}

func TestRunStops(t *testing.T) {
	api, s, _ := newSync(t, member(1, members.TypeAnnual, "a@example.org"), member(2, members.TypeAnnual, "b@example.org"))
	api.status = http.StatusTooManyRequests
	if _, err := s.Run(t.Context()); err == nil || api.writes != 1 {
		t.Errorf("rate limited: %d changes tried, %v", api.writes, err)
	}

	// No members at all: a broken database, not a club without members.
	api, s, _ = newSync(t)
	api.add("a@example.org", "subscribed", TagActive)
	if _, err := s.Run(t.Context()); err == nil || api.writes != 0 {
		t.Errorf("no members: %d changes, %v", api.writes, err)
	}
}

func TestSchedule(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return now.Add(d) }
	siren := map[string]target{"a@example.org": {tags: []string{TagSiren}}}
	both := map[string]target{"a@example.org": {tags: []string{TagSiren, TagActive}}}
	other := map[string]target{"b@example.org": {tags: []string{TagSiren}}}
	renamed := map[string]target{"a@example.org": {firstName: "New", tags: []string{TagSiren}}}
	check := func(name string, s *schedule, when time.Duration, members map[string]target, want bool) {
		t.Helper()
		if got := s.due(at(when), members); got != want {
			t.Errorf("%s: due = %v", name, got)
		}
	}

	var s schedule
	check("at start", &s, 0, siren, true)
	s.done(now, siren, nil)
	check("no change", &s, checkEvery, siren, false)
	check("only a name changed", &s, checkEvery, renamed, false)
	check("tag changed", &s, checkEvery, both, true)
	check("address changed", &s, checkEvery, other, true)
	check("a day later", &s, syncEvery, siren, true)

	s.done(at(checkEvery), both, context.DeadlineExceeded)
	check("just failed", &s, 2*checkEvery, both, false)
	check("failed, changed back", &s, 2*checkEvery, siren, false)
	check("retry", &s, checkEvery+retryAfter, siren, true) // even unchanged: the failed sync may have done a part
	s.done(at(checkEvery+retryAfter), siren, nil)
	check("after the retry", &s, 2*checkEvery+retryAfter, siren, false)
}

func TestApplyKeepsTargets(t *testing.T) {
	_, s, _ := newSync(t, member(1, members.TypeAnnual, "a@example.org"))
	want, err := s.targets(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.apply(t.Context(), want); err != nil || len(want) != 1 {
		t.Errorf("%d targets left, %v", len(want), err) // the schedule compares with them later
	}
}

func TestNetworkErrorHidesContact(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // connections are refused
	c := &Client{BaseURL: srv.URL, APIKey: "secret-us1", AudienceID: "aud", HTTP: srv.Client()}
	err := c.SetTags(t.Context(), "a@example.org", []string{TagSiren}, nil)
	if err == nil || strings.Contains(err.Error(), "/members/") || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v", err)
	}
}
