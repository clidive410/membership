package programmes

import (
	"bytes"
	"compress/zlib"
	"database/sql"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/clidive410/membership/internal/members"
)

func pdfFixture(t *testing.T, events int) PDF {
	t.Helper()
	money := func(s string) members.Money {
		m, err := members.ParseMoney(s)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	d := PDF{
		Kind: &Kind{Slug: "dive", Name: "Dive programme", EventLabel: "Trip", OrganiserLabel: "Dive manager", UsesGrade: true, UsesBookings: true, UsesDeposit: true},
		Programme: &Programme{Year: 2027, Title: "Dive programme 2027", Intro: "Welcome to the **2027** season.\n\n- Book early\n- Pay the deposit",
			MembersNotes: "Pay to the club account. See [the policy](https://example.org/policy)."},
		Members: true, Draft: true, Generated: time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC),
	}
	for i := range events {
		start := time.Date(2027, 3, 1+i*7, 0, 0, 0, 0, time.UTC)
		d.Events = append(d.Events, Event{ID: int64(i + 1), StartsOn: start, EndsOn: sql.NullTime{Time: start.AddDate(0, 0, 1), Valid: i%2 == 0},
			Title: "Wreck diving weekend", Location: "Swanage", Grade: "SD", Spaces: sql.NullInt64{Int64: 10, Valid: true}, Booked: 3,
			Cost: money("180"), Deposit: money("60"), DepositCode: "27SWANAGE" + string(rune('A'+i%26)), OrganiserName: "Cara Dupré", OrganiserEmail: "cara@example.org",
			StatusNote: "Trip full", Details: "Two days from a hardboat. **Nitrox available.**\nBring a DSMB — and £5 for parking."})
	}
	return d
}

// pdfText returns the content of a PDF's page streams, inflated: the text of the
// pages is in there as it was written: in the code page of the core fonts,
// with a backslash before each bracket.
func pdfText(t *testing.T, doc []byte) string {
	t.Helper()
	var out bytes.Buffer
	for _, m := range regexp.MustCompile(`(?s)[^d]stream\n(.*?)\nendstream`).FindAllSubmatch(doc, -1) {
		zr, err := zlib.NewReader(bytes.NewReader(m[1]))
		if err != nil {
			continue
		}
		if b, _ := io.ReadAll(zr); bytes.Contains(b, []byte(")Tj")) { // a page, not the logo's pixels
			out.Write(b)
		}
	}
	return out.String()
}

func TestSitePreviewURL(t *testing.T) {
	for slug, want := range map[string]string{
		"dive":     "https://www.clidive.org/diving/dive-programme/?programme=2027",
		"training": "https://www.clidive.org/training/training-programme/?programme=2027",
		"social":   "",
	} {
		if got := (&Kind{Slug: slug}).SitePreviewURL(2027); got != want {
			t.Errorf("SitePreviewURL(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestWritePDF(t *testing.T) {
	var members, public, empty, long bytes.Buffer
	d := pdfFixture(t, 3)
	if err := WritePDF(&members, d); err != nil {
		t.Fatal(err)
	}
	d.Members, d.Draft = false, false
	if err := WritePDF(&public, d); err != nil {
		t.Fatal(err)
	}
	if err := WritePDF(&empty, pdfFixture(t, 0)); err != nil {
		t.Fatal(err)
	}
	// Many trips and a very long text: more than one page, no error.
	d = pdfFixture(t, 60)
	d.Events[0].Details = strings.Repeat("A long line of details that wraps. ", 280)
	if err := WritePDF(&long, d); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*bytes.Buffer{"members": &members, "public": &public, "empty": &empty, "long": &long} {
		if !bytes.HasPrefix(b.Bytes(), []byte("%PDF-")) || !bytes.Contains(b.Bytes(), []byte("%%EOF")) {
			t.Errorf("%s: not a PDF document (%d bytes)", name, b.Len())
		}
	}
	// The members' copy has what only members see; the public version has none of it.
	mem, pub := pdfText(t, members.Bytes()), pdfText(t, public.Bytes())
	for _, s := range []string{"Dive programme 2027", "Wreck diving weekend", "Swanage", "Trip full", "Nitrox available.", "Cara Dupr\xe9", "Welcome to the 2027 season."} {
		if !strings.Contains(mem, s) || !strings.Contains(pub, s) {
			t.Errorf("%q should be in both versions", s)
		}
	}
	for _, s := range []string{"cara@example.org", "27SWANAGEA", "\xa3180 \\(\xa360\\)", "(Spaces)", "(10)", "Notes for members", `the policy \(https://example.org/policy\)`, "DRAFT"} {
		if !strings.Contains(mem, s) {
			t.Errorf("the members' copy lacks %q", s)
		}
		if strings.Contains(pub, s) {
			t.Errorf("the public version has %q", s)
		}
	}
	if !bytes.Contains(members.Bytes(), []byte("/Subtype /Image")) || !bytes.Contains(public.Bytes(), []byte("/Subtype /Image")) {
		t.Error("both versions carry the logo")
	}
	if strings.Contains(mem, "7 of 10") || strings.Contains(mem, "Spaces left") {
		t.Error("the PDF has the spaces of a trip, not the spaces left")
	}
	if strings.Contains(mem, "**") || !strings.Contains(pub, "Public version") {
		t.Error("Markdown markers must not be printed, and the public version says what it is")
	}
	pages := func(b *bytes.Buffer) int { return bytes.Count(b.Bytes(), []byte("/Type /Page\n")) }
	if pages(&members) != 1 || pages(&long) < 3 {
		t.Errorf("pages: members %d, long %d", pages(&members), pages(&long))
	}
	// The same input gives the same document.
	var again bytes.Buffer
	if err := WritePDF(&again, pdfFixture(t, 3)); err != nil || !bytes.Equal(again.Bytes(), members.Bytes()) {
		t.Errorf("the PDF is not reproducible: %v", err)
	}
	if dir := os.Getenv("PDF_TEST_OUT"); dir != "" { // to look at the result
		for name, b := range map[string]*bytes.Buffer{"members": &members, "public": &public, "empty": &empty, "long": &long} {
			if err := os.WriteFile(dir+"/"+name+".pdf", b.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
