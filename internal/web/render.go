package web

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/documents"
	"github.com/clidive410/membership/internal/members"
	"github.com/clidive410/membership/internal/programmes"
)

// docAccessLabels names the document access levels in the UI.
var docAccessLabels = map[documents.Access]string{
	documents.Public: "Everyone (public)", documents.Members: "Members (signed in)",
	documents.Committee: "Committee only", documents.Inherit: "Same as folder",
}

// formatBytes renders a file size: 512 B, 3.4 kB, 12.0 MB.
func formatBytes(n int64) string {
	switch {
	case n < 1000:
		return strconv.FormatInt(n, 10) + " B"
	case n < 1000*1000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + " kB"
	}
	return strconv.FormatFloat(float64(n)/1000/1000, 'f', 1, 64) + " MB"
}

type pageTemplate struct{ t *template.Template }

var pageNames = []string{"login", "linksent", "forgot", "reset", "users", "me", "members", "member", "payments", "emails", "error", "consent", "endsession", "documents", "docadmin", "doccategory", "document",
	"programmes", "programme", "programmeevent", "programmepreview",
	"trips", "trip", "tripconfirm", "paymentdetails"}

// typeColors maps the legacy membership type ids to badge colours; unknown
// types fall back to the default badge.
var typeColors = map[int64]string{
	members.TypeAnnual: "green", members.TypeStandingOrder: "blue", members.TypeSocial: "purple",
	members.TypeHonorary: "yellow", members.TypeThreeMonth: "cyan",
	members.TypeLapsed: "secondary",
}

// icons holds the vendored Tabler icons, ready to inline (see icon).
var icons = loadIcons()

// assetVersions maps embedded static paths (e.g. "/static/style.css") to a
// short content hash, so that links can carry ?v= and the day-long
// Cache-Control on /static/ never serves a stale file after a deploy.
var assetVersions = loadAssetVersions()

func loadAssetVersions() map[string]string {
	out := map[string]string{}
	err := fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(staticFS, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out["/"+p] = hex.EncodeToString(sum[:4])
		return nil
	})
	if err != nil {
		panic(err)
	}
	return out
}

// asset returns the in-app URL of an embedded static file with a content
// hash query string. It panics on an unknown path so that a typo fails the
// template tests rather than production.
func asset(base, p string) string {
	v, ok := assetVersions[p]
	if !ok {
		panic("unknown static asset " + p)
	}
	return base + p + "?v=" + v
}

func loadIcons() map[string]template.HTML {
	const dir = "static/vendor/tabler-icons/outline"
	entries, err := fs.ReadDir(staticFS, dir)
	if err != nil {
		panic(err)
	}
	out := map[string]template.HTML{}
	for _, e := range entries {
		b, err := fs.ReadFile(staticFS, dir+"/"+e.Name())
		if err != nil {
			panic(err)
		}
		svg := strings.Join(strings.Fields(string(b)), " ")
		svg = strings.Replace(svg, "<svg ", `<svg aria-hidden="true" focusable="false" `, 1)
		svg = strings.ReplaceAll(svg, "> <", "><")
		out[strings.TrimSuffix(e.Name(), ".svg")] = template.HTML(svg) // vendored, trusted markup
	}
	return out
}

// icon returns the inline SVG of a vendored icon. It panics on an unknown
// name so that a typo fails the template tests rather than rendering nothing.
func icon(name string) template.HTML {
	svg, ok := icons[name]
	if !ok {
		panic("unknown icon " + name)
	}
	return svg
}

// dict builds a map for passing several values to a sub-template.
func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, fmt.Errorf("dict: odd number of arguments")
	}
	m := make(map[string]any, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok {
			return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
		}
		m[k] = kv[i+1]
	}
	return m, nil
}

func mustParseTemplates(base string, loc *time.Location) map[string]*pageTemplate {
	funcs := template.FuncMap{
		"url":   func(p string) string { return base + p },
		"asset": func(p string) string { return asset(base, p) },
		"date":  members.FormatDate,
		"dateTime": func(t sql.NullTime) string {
			if !t.Valid {
				return ""
			}
			return t.Time.Format("2006-01-02 15:04")
		},
		"ukdate": func(t sql.NullTime) string {
			if !t.Valid {
				return ""
			}
			return t.Time.Format("02/01/2006")
		},
		"query": func(kv ...string) template.URL {
			v := url.Values{}
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i+1] != "" {
					v.Set(kv[i], kv[i+1])
				}
			}
			if len(v) == 0 {
				return ""
			}
			return template.URL("?" + v.Encode())
		},
		"itoa":       func(i int64) string { return strconv.FormatInt(i, 10) },
		"permit":     func(p *auth.Principal, perm string) bool { return p.Can(auth.Permission(perm)) },
		"icon":       icon,
		"accessName": func(a auth.Access) string { return accessName(a) },
		"dict":       dict,
		"list":       func(v ...string) []string { return v },
		// typeColor picks a Tabler badge colour for a membership type.
		"typeColor": func(id sql.NullInt64) string {
			if !id.Valid {
				return "secondary"
			}
			return typeColors[id.Int64]
		},
		"roleLabel": func(p *auth.Principal) string {
			switch {
			case p.HasRole(auth.RoleAdmin):
				return roleName(auth.RoleAdmin)
			case p.HasRole(auth.RoleMembershipManager):
				return roleName(auth.RoleMembershipManager)
			case p.HasRole(auth.RoleDivingOfficer):
				return roleName(auth.RoleDivingOfficer)
			case p.HasRole(auth.RoleTreasurer):
				return roleName(auth.RoleTreasurer)
			case p.HasRole(auth.RoleEditor) && !p.HasRole(auth.RoleMember):
				return roleName(auth.RoleEditor)
			}
			return roleName(auth.RoleMember)
		},
		"roleName": roleName,
		"lower":    strings.ToLower,
		// clubDate formats a moment as its day in club time, dd/mm/yyyy ("" when NULL).
		"clubDate": func(t sql.NullTime) string {
			if !t.Valid {
				return ""
			}
			return t.Time.In(loc).Format("02/01/2006")
		},
		// ukday formats a day as dd/mm/yyyy.
		"ukday":     func(t time.Time) string { return t.Format("02/01/2006") },
		"tripName":  tripName,
		"tripDates": func(e programmes.Event) string { return tripDates(&e) },
		// markdown renders a programme text (see programmes.RenderMarkdown).
		"markdown": programmes.RenderMarkdown,
		// ifElse picks one of two values.
		"ifElse": func(cond bool, yes, no any) any {
			if cond {
				return yes
			}
			return no
		},
		// dayDate formats a day as "Sat 10 Oct 2027".
		"dayDate": func(t time.Time) string { return t.Format("Mon 2 Jan 2006") },
		// emailRows is the height of the box that shows an email's text:
		// its lines and some more for those that wrap, within limits.
		"emailRows": func(text string) int { return min(max(strings.Count(text, "\n")+6, 12), 40) },
		// pounds formats an amount as "£350" or "£45.50"; "" when not set.
		"pounds": func(m members.Money) string {
			if !m.Valid {
				return ""
			}
			return "£" + strings.TrimSuffix(m.String(), ".00")
		},
		"bytes":     formatBytes,
		"docAccess": func(a documents.Access) string { return docAccessLabels[a] },
		"initials": func(email string) string {
			if email == "" {
				return "?"
			}
			return strings.ToUpper(email[:1])
		},
	}
	pages := map[string]*pageTemplate{}
	for _, name := range pageNames {
		t := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html", "templates/"+name+".html"))
		pages[name] = &pageTemplate{t: t}
	}
	return pages
}

// page is the data passed to every template.
type page struct {
	Title     string
	Nav       string // active sidebar entry
	Status    int
	P         *auth.Principal
	CSRF      string
	Flash     string
	FlashErr  string // error flash (fixed message, see flashErrors)
	FlashInfo string // neutral flash (fixed message, see flashInfos)
	Base      string
	Data      any
	FormError string
}

// Shell reports whether to show the admin layout (sidebar, top bar). Other
// signed-in users (members) get a slim top bar; visitors a centred page.
func (p page) Shell() bool {
	return p.P.Can(auth.PermViewMembers) || p.P.Can(auth.PermViewProgrammes) || p.P.Can(auth.PermViewTrips)
}

// flashes are fixed messages selected by a ?flash= key, so no user input is
// ever reflected.
var flashes = map[string]string{
	"created":               "Member created.",
	"saved":                 "Member saved.",
	"unchanged":             "No changes to save.",
	"archived":              "Member archived. They no longer receive mailing-list emails; you can restore them below.",
	"restored":              "Member restored.",
	"payment":               "Payment recorded.",
	"payment-deleted":       "Payment deleted.",
	"loggedout":             "You have been signed out.",
	"password-set":          "Your password has been set.",
	"access-saved":          "Portal access updated.",
	"access-revoked":        "Portal access removed: the login is disabled and signed out everywhere.",
	"invite-sent":           "Invitation emailed: it carries a link to set a password, valid for 7 days.",
	"trip-spaces":           "Number of spaces saved.",
	"trip-details":          "Details saved. The programme shows them straight away.",
	"booking-unchanged":     "Nothing changed: this was already done.",
	"booking-waitlisted":    "On the wait list, and the email telling them so has been sent.",
	"booking-cancelled":     "Booking cancelled. No email was sent; a recorded deposit stays on record.",
	"booking-approved":      "Accepted, and the email asking for the deposit has been sent.",
	"deposit-paid":          "Deposit recorded, and the email confirming the place has been sent.",
	"deposit-updated":       "Deposit date changed. No email was sent.",
	"deposit-cleared":       "Deposit record removed. No email was sent.",
	"email-sent":            "Email sent.",
	"payment-details-saved": "Saved. Every email sent to a member accepted from now on uses it.",
	"prog-created":          "Programme created. It stays hidden until you release it.",
	"prog-copied":           "Programme created with the previous year's events, moved to the same weekdays. Check the dates, organisers and deposit codes. It stays hidden until you release it.",
	"prog-saved":            "Programme saved.",
	"prog-published":        "The programme is released: the website now shows it.",
	"prog-unpublished":      "The programme is withdrawn from the website and its timed release is cleared.",
	"event-created":         "Added to the programme.",
	"event-saved":           "Saved.",
	"event-cancelled":       "Cancelled: it is no longer shown on the programme. To restore it, choose \"Including cancelled\" in this list.",
	"event-restored":        "Restored.",
	"cat-created":           "Folder created.",
	"cat-saved":             "Folder saved.",
	"cat-archived":          "Folder archived: it and everything in it are hidden from the library.",
	"cat-restored":          "Folder restored.",
	"doc-uploaded":          "Document uploaded.",
	"doc-saved":             "Document saved.",
	"doc-replaced":          "File replaced.",
	"doc-archived":          "Document archived: it is hidden from the library; the file is kept.",
	"doc-restored":          "Document restored.",
}

// flashInfos are fixed messages selected by ?flash= for an outcome that is
// neither a plain success nor a failure: the change was saved and, as chosen
// or because there is no address to write to, no email was sent.
var flashInfos = map[string]string{
	"booking-approved-skipped":     "Accepted. No email was sent, as you chose. To send it later, use \"Send again\" on the booking.",
	"booking-waitlisted-skipped":   "On the wait list. No email was sent, as you chose.",
	"deposit-paid-skipped":         "Deposit recorded. No email was sent, as you chose. To send it later, use \"Send again\" on the booking.",
	"booking-approved-noaddress":   "Accepted. No email was sent: this member has no email address on record.",
	"booking-waitlisted-noaddress": "On the wait list. No email was sent: this member has no email address on record.",
	"deposit-paid-noaddress":       "Deposit recorded. No email was sent: this member has no email address on record.",
}

// flashErrors are fixed error messages selected by ?flash=: something failed.
var flashErrors = map[string]string{
	"booking-waitlisted-noemail": "On the wait list, but the email could not be sent. Check the mail settings and tell the member yourself.",
	"booking-approved-noemail":   "Accepted, but the email could not be sent. Check the mail settings, then use \"Send again\" on the booking.",
	"deposit-paid-noemail":       "Deposit recorded, but the email could not be sent. Use \"Send again\" on the booking.",
	"email-sent-noemail":         "The email could not be sent. Check the mail settings and try again.",
	"self-lockout":               "You cannot remove your own admin access. Ask another admin to change it.",
	"choose-role":                "Choose a role before sending an invitation.",
	"link-conflict":              "This login or member record is already linked to another one. Fix the link with `membership user link` first.",
	"no-email":                   "This member has no primary email address, so they cannot have a login.",
	"bad-email":                  "Please enter a valid email address.",
	"invite-failed":              "The access was saved, but the invitation email could not be sent. Check the mail settings and try again.",
}

// navFor maps a page template to its sidebar entry.
var navFor = map[string]string{"users": "users", "members": "members", "member": "members", "payments": "payments", "emails": "emails", "me": "me",
	"documents": "documents", "docadmin": "documents", "doccategory": "documents", "document": "documents",
	"programmes": "programmes", "programme": "programmes", "programmeevent": "programmes", "programmepreview": "programmes",
	"trips": "trips", "trip": "trips", "tripconfirm": "trips", "paymentdetails": "trips"}

func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name, title string, data any) {
	pg := page{
		Title:     title,
		Nav:       navFor[name],
		Status:    status,
		P:         principalFrom(r.Context()),
		CSRF:      s.csrfToken(w, r),
		Flash:     flashes[r.URL.Query().Get("flash")],
		FlashErr:  flashErrors[r.URL.Query().Get("flash")],
		FlashInfo: flashInfos[r.URL.Query().Get("flash")],
		Base:      s.opt.BasePath,
		Data:      data,
	}
	if d, ok := data.(memberData); ok && d.New {
		pg.Nav = "new"
	}
	if d, ok := data.(loginData); ok {
		s.allowLoginRedirect(r.Context(), w, d.Next) // signing in may end at an OIDC client
		if ret := s.opt.LoginReturnURL; ret != nil {
			// ... or at LOGIN_RETURN_URL: the password form redirects there.
			allowFormAction(w, ret.Scheme+"://"+ret.Host)
		}
	}
	if name == "payments" {
		if n, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil && r.URL.Query().Get("flash") == "bulk" {
			pg.Flash = fmt.Sprintf("Payment recorded for %d member(s).", n)
		}
	}
	var buf bytes.Buffer
	if err := s.pages[name].t.Execute(&buf, pg); err != nil {
		s.opt.Log.Error("rendering template", "template", name, "err", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, r, status, "error", http.StatusText(status), msg)
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.opt.Log.Error("internal error", "path", r.URL.Path, "err", err)
	s.renderError(w, r, http.StatusInternalServerError, "Something went wrong. Please try again.")
}
