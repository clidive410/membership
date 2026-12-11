package programmes

import (
	"bytes"
	_ "embed" // the logo
	"io"
	"strconv"
	"strings"
	"time"

	"codeberg.org/go-pdf/fpdf"

	"github.com/clidive410/membership/internal/members"
)

// PDF is a programme to print: what the Preview page shows, as a document.
type PDF struct {
	Kind      *Kind
	Programme *Programme
	Events    []Event // in order; cancelled ones are left out
	// Members adds what only members see: spaces, costs, deposit
	// codes, the organisers' email addresses and the notes for members.
	Members   bool
	Draft     bool      // not released yet: the document says so
	Generated time.Time // in club time, printed in the footer
}

// pdfLogo is the club's logo, black on its yellow as in the website's
// header, printed in the top right corner of the first page. It is made
// from the club's master artwork (clidive_black_master.jpg in
// CLIDIVE-LOGOS.zip, 1038 by 354 pixels at 300 dpi), so it prints sharp.
//
//go:embed clidive-logo.png
var pdfLogo []byte

// Page geometry and type sizes, in millimetres and points.
const (
	pdfMargin   = 12.0
	pdfPad      = 1.5 // inside a table cell, left and right
	pdfBody     = 9.0
	pdfSmall    = 8.0
	pdfLine     = 4.4 // line height of pdfBody
	pdfLineS    = 3.9 // line height of pdfSmall
	pdfRowGap   = 1.6 // above and below the text of a table row
	pdfFooterAt = 9.0 // from the bottom edge
	pdfLogoW    = 36.0
	pdfLogoH    = pdfLogoW * 354 / 1038
)

type pdfColumn struct {
	title string
	width float64 // 0: takes what is left
	align string  // "L" or "R"
	bold  bool
	text  func(e *Event) string
	sub   func(e *Event) string // smaller grey text under it; nil for none
}

func pdfDate(t time.Time) string { return t.Format("Mon 2 Jan 2006") }

func pdfPounds(m members.Money) string {
	if !m.Valid {
		return ""
	}
	return "£" + strings.TrimSuffix(m.String(), ".00")
}

// columns are what fits across a portrait page: the location goes under the
// title, and the organiser under the row (see organiser).
func (d *PDF) columns() []pdfColumn {
	k := d.Kind
	cols := []pdfColumn{
		{title: "Dates", width: 34, align: "L", text: func(e *Event) string {
			if e.EndsOn.Valid {
				return pdfDate(e.StartsOn) + "\nto " + pdfDate(e.EndsOn.Time)
			}
			return pdfDate(e.StartsOn)
		}},
		{title: k.EventLabel, align: "L", bold: true, text: func(e *Event) string { return e.Title }, sub: func(e *Event) string { return e.Location }},
	}
	if k.UsesGrade {
		cols = append(cols, pdfColumn{title: "Grade", width: 13, align: "L", text: func(e *Event) string { return e.Grade }})
	}
	if !d.Members {
		return cols
	}
	if k.UsesBookings {
		// The spaces the trip has, not those left: a printed copy would
		// soon be wrong about the bookings.
		cols = append(cols, pdfColumn{title: "Spaces", width: 16, align: "R", text: func(e *Event) string {
			if !e.Spaces.Valid {
				return ""
			}
			return strconv.FormatInt(e.Spaces.Int64, 10)
		}})
	}
	cost := "Cost"
	if k.UsesDeposit {
		cost = "Cost (deposit)"
	}
	cols = append(cols, pdfColumn{title: cost, width: 27, align: "R", text: func(e *Event) string {
		s := pdfPounds(e.Cost)
		if k.UsesDeposit && e.Deposit.Valid {
			s += " (" + pdfPounds(e.Deposit) + ")"
		}
		return s
	}, sub: func(e *Event) string { return e.CostNote }})
	if k.UsesDeposit {
		cols = append(cols, pdfColumn{title: "Deposit code", width: 28, align: "L", text: func(e *Event) string { return e.DepositCode }})
	}
	return cols
}

// organiser is the line under a row that names the event's organiser, with
// the email address in the members' copy; "" when nobody is assigned.
func (d *PDF) organiser(e *Event) string {
	if e.OrganiserName == "" {
		return ""
	}
	s := d.Kind.OrganiserLabel + ": " + e.OrganiserName
	if d.Members && e.OrganiserEmail != "" {
		s += " · " + e.OrganiserEmail
	}
	return s
}

// pdfWriter lays text out on A4 portrait pages, breaking pages itself so
// that a table can repeat its header.
type pdfWriter struct {
	*fpdf.Fpdf
	tr     func(string) string // UTF-8 to the core fonts' code page
	width  float64             // between the margins
	bottom float64             // text must end above this
	onPage func()              // after a page break inside a table
	style  string              // the current font, to restore after onPage
	size   float64
	grey   int
}

// font sets the style ("" or "B"), size and grey level (0 is black) of the text.
func (p *pdfWriter) font(style string, size float64, grey int) {
	p.style, p.size, p.grey = style, size, grey
	p.SetFont("Helvetica", style, size)
	p.SetTextColor(grey, grey, grey)
}

// lines wraps text to w with the current font. The text is translated to
// the code page first, so each result is ready to print.
func (p *pdfWriter) lines(text string, w float64) []string {
	var out []string
	for _, para := range strings.Split(strings.ReplaceAll(text, "\t", " "), "\n") {
		split := p.SplitLines([]byte(p.tr(para)), w)
		if len(split) == 0 {
			out = append(out, "")
		}
		for _, l := range split {
			out = append(out, string(l))
		}
	}
	return out
}

// room starts a new page when h does not fit on this one.
func (p *pdfWriter) room(h float64) {
	if p.GetY()+h > p.bottom {
		p.AddPage()
		if p.onPage != nil {
			style, size, grey := p.style, p.size, p.grey
			p.onPage()
			p.font(style, size, grey)
		}
	}
}

// block prints text across the page from indent, line by line, so that a
// long text continues on the next page.
func (p *pdfWriter) block(text string, indent, size, lineH float64, grey int) {
	p.font("", size, grey)
	for _, l := range p.lines(text, p.width-indent) {
		p.room(lineH)
		p.SetX(pdfMargin + indent)
		p.CellFormat(p.width-indent, lineH, l, "", 1, "L", false, 0, "")
	}
}

// WritePDF writes the programme as a PDF document.
func WritePDF(w io.Writer, d PDF) error {
	doc := fpdf.New("P", "mm", "A4", "")
	pageW, pageH := doc.GetPageSize()
	p := &pdfWriter{Fpdf: doc, tr: doc.UnicodeTranslatorFromDescriptor(""), width: pageW - 2*pdfMargin, bottom: pageH - pdfMargin - 4}
	p.SetMargins(pdfMargin, pdfMargin, pdfMargin)
	p.SetAutoPageBreak(false, 0)
	p.SetCellMargin(pdfPad)
	p.SetCatalogSort(true)
	p.SetCreationDate(d.Generated)
	p.SetModificationDate(d.Generated)
	p.SetTitle(d.Programme.Title, true)
	p.SetCreator("Clidive membership portal", true)
	p.AliasNbPages("")

	audience := "Public version"
	if d.Members {
		audience = "Members' copy"
	}
	if d.Draft {
		audience += " · draft, not released"
	}
	p.SetFooterFunc(func() {
		p.SetY(pageH - pdfFooterAt)
		p.SetFont("Helvetica", "", 7.5) // AddPage restores the font and colour after the footer
		p.SetTextColor(110, 110, 110)
		left := d.Programme.Title + " · " + audience + " · as of " + d.Generated.Format("2 Jan 2006 15:04")
		p.CellFormat(p.width-30, 4, p.tr(left), "", 0, "L", false, 0, "")
		p.CellFormat(30, 4, "Page "+strconv.Itoa(p.PageNo())+" of {nb}", "", 0, "R", false, 0, "")
	})

	p.AddPage()
	logo := fpdf.ImageOptions{ImageType: "PNG"}
	p.RegisterImageOptionsReader("logo", logo, bytes.NewReader(pdfLogo))
	p.ImageOptions("logo", pageW-pdfMargin-pdfLogoW, pdfMargin, pdfLogoW, pdfLogoH, false, logo, 0, "")
	p.font("B", 18, 0)
	p.SetY(pdfMargin + (pdfLogoH-9)/2)
	for _, l := range p.lines(d.Programme.Title, p.width-pdfLogoW-4) { // beside the logo
		p.CellFormat(p.width-pdfLogoW-4, 9, l, "", 1, "L", false, 0, "")
	}
	p.SetY(max(p.GetY(), pdfMargin+pdfLogoH) + 2)
	note := "Public version: without spaces, costs, deposit codes or email addresses."
	if d.Members {
		note = "Members' copy: it has costs, deposit codes and email addresses. Please keep it within the club."
	}
	if d.Draft {
		note = "DRAFT: this programme is not released yet and may change. " + note
	}
	p.block(note, 0, pdfSmall, pdfLineS, 110)
	p.Ln(2)
	if intro := PlainText(d.Programme.Intro); intro != "" {
		p.block(intro, 0, pdfBody, pdfLine, 0)
		p.Ln(3)
	}

	cols := d.columns()
	rest := p.width
	for _, c := range cols {
		rest -= c.width
	}
	for i := range cols {
		if cols[i].width == 0 {
			cols[i].width = rest
		}
	}
	header := func() {
		p.font("B", pdfSmall, 0)
		p.SetFillColor(238, 240, 243)
		for _, c := range cols {
			p.CellFormat(c.width, 6.5, p.tr(c.title), "", 0, c.align, true, 0, "")
		}
		p.Ln(6.5)
	}
	rule := func() {
		p.SetDrawColor(200, 204, 210)
		p.SetLineWidth(0.2)
		p.Line(pdfMargin, p.GetY(), pdfMargin+p.width, p.GetY())
	}

	if len(d.Events) == 0 {
		p.block("Nothing on this programme yet.", 0, pdfBody, pdfLine, 110)
	} else {
		p.room(6.5 + 3*pdfLine)
		header()
		p.onPage = header
	}
	for i := range d.Events {
		e := &d.Events[i]
		// The cells of the row, wrapped, and the row's height.
		type cell struct{ main, sub []string }
		cells := make([]cell, len(cols))
		height := pdfLine
		for j, c := range cols {
			style := ""
			if c.bold {
				style = "B"
			}
			p.font(style, pdfBody, 0)
			if t := c.text(e); t != "" {
				cells[j].main = p.lines(t, c.width)
			}
			if c.sub != nil && c.sub(e) != "" {
				p.font("", pdfSmall, 90)
				cells[j].sub = p.lines(c.sub(e), c.width)
			}
			height = max(height, float64(len(cells[j].main))*pdfLine+float64(len(cells[j].sub))*pdfLineS)
		}
		// Under the row, from the column of the title: the status note, the
		// organiser and the details, which so have the width a long text needs.
		type under struct {
			text  string
			style string
			grey  int
		}
		var unders []under
		for _, u := range []under{{e.StatusNote, "B", 0}, {d.organiser(e), "", 0}, {PlainText(e.Details), "", 90}} {
			if u.text != "" {
				unders = append(unders, u)
			}
		}
		keep := 0.0 // keep the row with the start of what is under it
		if len(unders) > 0 {
			keep = 2 * pdfLineS
		}
		p.room(2*pdfRowGap + height + keep)
		top := p.GetY() + pdfRowGap
		x := pdfMargin
		for j, c := range cols {
			y := top
			style := ""
			if c.bold {
				style = "B"
			}
			p.font(style, pdfBody, 0)
			for _, l := range cells[j].main {
				p.SetXY(x, y)
				p.CellFormat(c.width, pdfLine, l, "", 0, c.align, false, 0, "")
				y += pdfLine
			}
			p.font("", pdfSmall, 90)
			for _, l := range cells[j].sub {
				p.SetXY(x, y)
				p.CellFormat(c.width, pdfLineS, l, "", 0, c.align, false, 0, "")
				y += pdfLineS
			}
			x += c.width
		}
		p.SetXY(pdfMargin, top+height)
		indent := cols[0].width
		for _, u := range unders {
			p.font(u.style, pdfSmall, u.grey)
			for _, l := range p.lines(u.text, p.width-indent) {
				p.room(pdfLineS)
				p.SetX(pdfMargin + indent)
				p.CellFormat(p.width-indent, pdfLineS, l, "", 1, "L", false, 0, "")
			}
		}
		p.SetY(p.GetY() + pdfRowGap)
		rule()
	}
	p.onPage = nil

	if notes := PlainText(d.Programme.MembersNotes); d.Members && notes != "" {
		p.Ln(5)
		p.room(6 + 3*pdfLine)
		p.font("B", 11, 0)
		p.CellFormat(p.width, 6, "Notes for members", "", 1, "L", false, 0, "")
		p.block(notes, 0, pdfBody, pdfLine, 0)
	}
	return p.Output(w)
}
