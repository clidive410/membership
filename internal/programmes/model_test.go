package programmes

import (
	"database/sql"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/members"
)

func d(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 0, 0, 0, 0, time.UTC) }

func nt(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: true} }

var dive = &Kind{Slug: "dive", Name: "Dive programme", EventLabel: "Trip", OrganiserLabel: "Dive manager",
	UsesGrade: true, UsesBookings: true, UsesDeposit: true, UsesChecks: true}

var training = &Kind{Slug: "training", Name: "Training programme", EventLabel: "Course", OrganiserLabel: "Contact"}

func TestReleased(t *testing.T) {
	party := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		p    Programme
		now  time.Time
		want bool
	}{
		"draft":                 {Programme{}, party, false},
		"before the timer":      {Programme{PublishAt: nt(party)}, party.Add(-time.Second), false},
		"at the timer":          {Programme{PublishAt: nt(party)}, party, true},
		"after the timer":       {Programme{PublishAt: nt(party)}, party.Add(time.Hour), true},
		"published now":         {Programme{PublishedAt: nt(party.Add(-time.Hour))}, party.Add(-time.Minute), true},
		"published, timer late": {Programme{PublishAt: nt(party), PublishedAt: nt(party.Add(-time.Hour))}, party.Add(-time.Minute), true},
	} {
		if got := c.p.Released(c.now); got != c.want {
			t.Errorf("%s: Released = %v, want %v", name, got, c.want)
		}
	}
	p := Programme{PublishAt: nt(party), PublishedAt: nt(party.Add(time.Hour))}
	if at := p.ReleasedAt(); !at.Time.Equal(party) {
		t.Errorf("ReleasedAt = %v, want the earlier time", at.Time)
	}
	if at := (&Programme{}).ReleasedAt(); at.Valid {
		t.Error("a draft has no release time")
	}
}

func TestShiftToYear(t *testing.T) {
	for _, c := range []struct{ in, want time.Time }{
		{d(2026, 10, 10), d(2027, 10, 9)},  // Saturday to Saturday
		{d(2026, 5, 23), d(2027, 5, 22)},   // Saturday
		{d(2026, 1, 1), d(2027, 1, 7)},     // Thursday: 31 Dec 2026 would leave the year
		{d(2026, 12, 31), d(2027, 12, 30)}, // Thursday
		{d(2024, 2, 29), d(2025, 2, 27)},   // leap day, Thursday
		{d(2027, 3, 6), d(2027, 3, 6)},     // same year
	} {
		got := ShiftToYear(c.in, c.want.Year())
		if !got.Equal(c.want) {
			t.Errorf("ShiftToYear(%s) = %s, want %s", c.in.Format("Mon 2006-01-02"), got.Format("Mon 2006-01-02"), c.want.Format("Mon 2006-01-02"))
		}
		if got.Weekday() != c.in.Weekday() {
			t.Errorf("ShiftToYear(%s) changed the weekday to %s", c.in.Format("Mon 2006-01-02"), got.Weekday())
		}
	}
}

func TestCopyForYear(t *testing.T) {
	e := Event{ID: 7, ProgrammeID: 3, StartsOn: d(2026, 10, 10), EndsOn: nt(d(2026, 10, 12)), Title: "Wrecks", Location: "Spain",
		Grade: "SD", Spaces: sql.NullInt64{Int64: 10, Valid: true}, DepositCode: "26SPAIN", StatusNote: "Trip full",
		OrganiserMemberID: sql.NullInt64{Int64: 5, Valid: true}, CancelledAt: nt(d(2026, 9, 1))}
	c := e.CopyForYear(2026, 2027)
	if c.ID != 0 || c.ProgrammeID != 0 || c.StatusNote != "" || c.CancelledAt.Valid {
		t.Errorf("identity, note or cancellation copied: %+v", c)
	}
	if !c.StartsOn.Equal(d(2027, 10, 9)) || !c.EndsOn.Time.Equal(d(2027, 10, 11)) {
		t.Errorf("dates: %s to %s", c.StartsOn, c.EndsOn.Time)
	}
	if c.DepositCode != "27SPAIN" || c.Title != "Wrecks" || c.Spaces.Int64 != 10 || c.OrganiserMemberID.Int64 != 5 {
		t.Errorf("fields: %+v", c)
	}
}

func TestCodes(t *testing.T) {
	for in, want := range map[string]string{"Spain": "27SPAIN", "Cabo de Palos, Spain": "27CABODEPALO", "St. Abbs": "27STABBS", "  ": "", "Égypte": "27GYPTE"} {
		if got := SuggestCode(2027, in); got != want {
			t.Errorf("SuggestCode(%q) = %q, want %q", in, got, want)
		}
	}
	for _, c := range []struct{ in, want string }{{"26SPAIN", "27SPAIN"}, {"SPAIN", ""}, {"26", ""}, {"", ""}} {
		if got := RecodeForYear(c.in, 2026, 2027); got != c.want {
			t.Errorf("RecodeForYear(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func money(s string) members.Money {
	m, err := members.ParseMoney(s)
	if err != nil {
		panic(err)
	}
	return m
}

func TestEventValidate(t *testing.T) {
	ok := Event{StartsOn: d(2027, 6, 5), EndsOn: nt(d(2027, 6, 6)), Title: "Wrecks", Location: "Plymouth", Grade: "SD+",
		Spaces: sql.NullInt64{Int64: 12, Valid: true}, Cost: money("350"), Deposit: money("100"), DepositCode: "27PLYMOUTH"}
	if errs := ok.Validate(dive, 2027); len(errs) != 0 {
		t.Fatalf("valid event: %v", errs)
	}
	for field, change := range map[string]func(*Event){
		"starts_on":    func(e *Event) { e.StartsOn = d(2026, 6, 5) },
		"ends_on":      func(e *Event) { e.EndsOn = nt(d(2027, 6, 4)) },
		"title":        func(e *Event) { e.Title = "" },
		"grade":        func(e *Event) { e.Grade = "Expert" },
		"spaces":       func(e *Event) { e.Spaces.Int64 = 1000 },
		"cost":         func(e *Event) { e.Cost, e.Deposit = money("-1"), members.Money{} },
		"deposit":      func(e *Event) { e.Deposit = money("400") },
		"deposit_code": func(e *Event) { e.DepositCode = "27 SPAIN" },
	} {
		e := ok
		change(&e)
		if errs := e.Validate(dive, 2027); errs[field] == "" || len(errs) != 1 {
			t.Errorf("%s: errors %v", field, errs)
		}
	}
	if errs := (&Event{}).Validate(dive, 2027); errs["starts_on"] == "" || errs["title"] == "" {
		t.Errorf("empty event: %v", errs)
	}
}

// A kind's unused fields are cleared, so a training course never stores a
// grade, spaces or deposit, and its end date may be missing.
func TestNormalizeByKind(t *testing.T) {
	e := Event{StartsOn: d(2027, 1, 14), Title: " Ocean Diver ", Grade: "OD", Spaces: sql.NullInt64{Int64: 8, Valid: true},
		Cost: money("90"), CostNote: " plus BSAC membership ", Deposit: money("50"), DepositCode: " 27od "}
	c := e
	c.Normalize(training)
	if c.Grade != "" || c.Spaces.Valid || c.Deposit.Valid || c.DepositCode != "" {
		t.Errorf("training keeps dive fields: %+v", c)
	}
	if c.Title != "Ocean Diver" || c.CostNote != "plus BSAC membership" || !c.Cost.Valid {
		t.Errorf("training loses its own fields: %+v", c)
	}
	if errs := c.Validate(training, 2027); len(errs) != 0 {
		t.Errorf("course without end date: %v", errs)
	}
	c = e
	c.Normalize(dive)
	if c.Grade != "OD" || c.DepositCode != "27OD" || !c.Spaces.Valid {
		t.Errorf("dive: %+v", c)
	}
}

func TestAvailability(t *testing.T) {
	if a := (Availability{}); a.Left().Valid || a.Full() {
		t.Error("no limit: never full")
	}
	a := Availability{Spaces: sql.NullInt64{Int64: 10, Valid: true}, Booked: 4}
	if a.Left().Int64 != 6 || a.Full() {
		t.Errorf("left %d", a.Left().Int64)
	}
	a.Booked = 12
	if a.Left().Int64 != 0 || !a.Full() {
		t.Errorf("overbooked: left %d", a.Left().Int64)
	}
}
