package web

import (
	"net/http"
	"strings"

	"github.com/clidive410/membership/internal/members"
)

type emailsData struct {
	Lists         any
	List          members.MailingList
	Label         string
	ExcludeLapsed bool
	Emails        []string
	Joined        string
}

func (s *Server) emailListArgs(r *http.Request) (members.MailingList, string, bool, bool) {
	list := members.MailingList(r.URL.Query().Get("list"))
	if list == "" {
		list = members.ListAll
	}
	for _, l := range members.MailingLists {
		if l.Key == list {
			return list, l.Label, r.URL.Query().Get("exclude_lapsed") != "", true
		}
	}
	return list, "", false, false
}

// handleEmailLists replaces the legacy `email-all-auto` view and adds one
// list per mailing flag.
func (s *Server) handleEmailLists(w http.ResponseWriter, r *http.Request) {
	list, label, excl, ok := s.emailListArgs(r)
	if !ok {
		s.renderError(w, r, http.StatusNotFound, "No such mailing list.")
		return
	}
	emails, err := s.opt.Members.EmailList(r.Context(), list, excl)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "emails", "Email lists", emailsData{
		Lists: members.MailingLists, List: list, Label: label, ExcludeLapsed: excl,
		Emails: emails, Joined: strings.Join(emails, "; "),
	})
}

func (s *Server) handleEmailListText(w http.ResponseWriter, r *http.Request) {
	list, _, excl, ok := s.emailListArgs(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	emails, err := s.opt.Members.EmailList(r.Context(), list, excl)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="clidive-emails-`+string(list)+`.txt"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(strings.Join(emails, "\n") + "\n"))
}
