package integration

import (
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/mailchimp"
	"github.com/clidive410/membership/internal/members"
)

// TestMailchimpTags checks who gets which tag against the real member list.
func TestMailchimpTags(t *testing.T) {
	f := setup(t)
	f.importOnce(t) // for the membership types; the imported members are archived below
	store := members.NewStore(f.app)
	actor := members.Actor{Label: "test"}
	for _, id := range []int64{101, 103} {
		if err := store.ArchiveMember(f.ctx, actor, id); err != nil {
			t.Fatal(err)
		}
	}
	past := sql.NullTime{Time: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
	add := func(email string, typeID int64, expiry sql.NullTime) {
		t.Helper()
		if _, err := store.CreateMember(f.ctx, actor, &members.Member{FirstName: "Test", LastName: "Member", Email1: email, Email1Use: true,
			TypeID: sql.NullInt64{Int64: typeID, Valid: typeID != 0}, MembershipExpiry: expiry}); err != nil {
			t.Fatal(err)
		}
	}
	add("annual@example.org", members.TypeAnnual, sql.NullTime{})
	add("expired@example.org", members.TypeAnnual, past)
	add("standing@example.org", members.TypeStandingOrder, past)
	add("month@example.org", members.TypeThreeMonth, sql.NullTime{})
	add("lapsed@example.org", members.TypeLapsed, past)
	add("untyped@example.org", 0, sql.NullTime{})
	add("social@example.org", members.TypeSocial, past)
	add("honorary@example.org", members.TypeHonorary, sql.NullTime{})

	// An empty audience that records the address and tags of each new contact.
	got, emails := map[string][]string{}, map[string]string{} // got: addresses by tag
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			var in struct {
				Email string `json:"email_address"`
			}
			json.NewDecoder(r.Body).Decode(&in)
			emails[r.URL.Path] = in.Email
		case http.MethodPost:
			var in struct{ Tags []struct{ Name string } }
			json.NewDecoder(r.Body).Decode(&in)
			for _, tag := range in.Tags {
				got[tag.Name] = append(got[tag.Name], emails[strings.TrimSuffix(r.URL.Path, "/tags")])
			}
		}
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	s := &mailchimp.Syncer{Members: store, Log: slog.New(slog.DiscardHandler),
		Client: &mailchimp.Client{BaseURL: srv.URL, APIKey: "k", AudienceID: "a", HTTP: srv.Client()}}
	if _, err := s.Run(f.ctx); err != nil {
		t.Fatal(err)
	}

	var current []string
	list, err := store.ListMembers(f.ctx, members.Filter{Status: members.ParseStatus("current")})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		current = append(current, m.Email1)
	}
	slices.Sort(current)
	for _, l := range got {
		slices.Sort(l)
	}
	if len(current) != 6 || !slices.Equal(got[mailchimp.TagActive], current) {
		t.Errorf("active: %v, member list: %v", got[mailchimp.TagActive], current)
	}
	siren := append(current, "honorary@example.org", "social@example.org")
	slices.Sort(siren)
	if !slices.Equal(got[mailchimp.TagSiren], siren) {
		t.Errorf("siren: %v, want %v", got[mailchimp.TagSiren], siren)
	}
}
