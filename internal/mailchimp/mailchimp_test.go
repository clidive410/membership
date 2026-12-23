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

var today = time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)

func date(y int, m time.Month, d int) sql.NullTime {
	return sql.NullTime{Time: time.Date(y, m, d, 0, 0, 0, 0, time.UTC), Valid: true}
}

func member(id, typeID int64, email string) members.Member {
	return members.Member{ID: id, FirstName: "First" + strconv.FormatInt(id, 10), LastName: "Last", Email1: email, Email1Use: true,
		TypeID: sql.NullInt64{Int64: typeID, Valid: typeID != 0}}
}

func TestTagFor(t *testing.T) {
	past, future := date(2026, 12, 22), date(2027, 3, 31)
	for _, tc := range []struct {
		name   string
		typeID int64
		expiry sql.NullTime
		want   string
	}{
		{"annual", members.TypeAnnual, future, TagActive},
		{"annual, last day", members.TypeAnnual, date(2026, 12, 23), TagActive},
		{"annual, expired", members.TypeAnnual, past, ""},
		{"three month", members.TypeThreeMonth, future, TagActive},
		{"standing order, old expiry", members.TypeStandingOrder, past, TagActive},
		{"no type, no expiry", 0, sql.NullTime{}, TagActive},
		{"social", members.TypeSocial, sql.NullTime{}, TagSocial},
		{"social, expired", members.TypeSocial, past, ""},
		{"honorary", members.TypeHonorary, sql.NullTime{}, TagSocial},
		{"lapsed", members.TypeLapsed, future, ""},
	} {
		m := member(1, tc.typeID, "a@example.org")
		m.MembershipExpiry = tc.expiry
		if got := TagFor(&m, today); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		m.DeletedAt = past
		if got := TagFor(&m, today); got != "" {
			t.Errorf("%s, archived: %q", tc.name, got)
		}
	}
}

func TestTargets(t *testing.T) {
	couple := member(1, members.TypeSocial, "Shared@example.org")
	couple.Email2, couple.Email2Use = "second@example.org", true
	unticked := member(3, members.TypeAnnual, "unticked@example.org")
	unticked.Email1Use = false
	got := targets([]members.Member{couple, member(2, members.TypeAnnual, "shared@example.org"), unticked,
		member(4, members.TypeSocial, "SHARED@example.org"), member(5, members.TypeAnnual, "not an address")}, today)
	if len(got) != 2 || got["shared@example.org"].tag != TagActive || got["shared@example.org"].memberID != 2 ||
		got["second@example.org"].tag != TagSocial {
		t.Errorf("targets = %+v", got)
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

type memberList []members.Member

func (l memberList) ListMembers(context.Context, members.Filter) ([]members.Member, error) {
	return l, nil
}

func newSync(t *testing.T, list ...members.Member) (*fakeAPI, *Syncer, *bytes.Buffer) {
	t.Helper()
	api := &fakeAPI{contacts: map[string]*Contact{}}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	var log bytes.Buffer
	return api, &Syncer{Members: memberList(list), Log: slog.New(slog.NewTextHandler(&log, nil)), Now: func() time.Time { return today },
		Client: &Client{BaseURL: srv.URL, APIKey: "secret-us1", AudienceID: "aud", HTTP: srv.Client()}}, &log
}

func TestRun(t *testing.T) {
	api, s, _ := newSync(t,
		member(1, members.TypeAnnual, "new@example.org"),
		member(2, members.TypeSocial, "social@example.org"),
		member(3, members.TypeAnnual, "Known@example.org"),
		member(4, members.TypeAnnual, "left-list@example.org"),
		member(5, members.TypeAnnual, "archived@example.org"),
		member(6, members.TypeHonorary, "was-active@example.org"),
		member(7, members.TypeLapsed, "lapsed@example.org"))
	api.add("known@example.org", "subscribed", "Newsletter")
	api.add("left-list@example.org", "unsubscribed")
	api.add("archived@example.org", statusArchived)
	api.add("was-active@example.org", "subscribed", TagActive, "Boat")
	api.add("lapsed@example.org", "subscribed", "Newsletter", TagActive)
	api.add("stranger@example.org", "subscribed", "Newsletter")
	want := Result{Active: 4, Social: 2, Added: 2, Tagged: 5, Untagged: 1, SkippedArchived: 1}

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
		"new@example.org":        {Status: "subscribed", Tags: []string{TagActive}},
		"social@example.org":     {Status: "subscribed", Tags: []string{TagSocial}},
		"known@example.org":      {Status: "subscribed", Tags: []string{"Newsletter", TagActive}},
		"left-list@example.org":  {Status: "unsubscribed", Tags: []string{TagActive}},
		"archived@example.org":   {Status: statusArchived},
		"was-active@example.org": {Status: "subscribed", Tags: []string{"Boat", TagSocial}},
		"lapsed@example.org":     {Status: "subscribed", Tags: []string{"Newsletter"}},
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
