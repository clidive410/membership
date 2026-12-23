package mailchimp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/clidive410/membership/internal/members"
)

// Tags kept by the sync. A contact has at most one of them.
const (
	TagActive = "Active Members"
	TagSocial = "Social and Honorary Members"
)

var managedTags = []string{TagActive, TagSocial}

// TagFor returns the tag of a member, or "" for someone who is not a current
// member: archived, of the Lapsed type, or with an expiry date in the past.
// The expiry date of standing-order members is ignored, because it is not
// kept up to date while they go on paying.
func TagFor(m *members.Member, today time.Time) string {
	typeID := m.TypeID.Int64 // 0 when no type is set
	if m.Archived() || typeID == members.TypeLapsed || (typeID != members.TypeStandingOrder && m.Expired(today)) {
		return ""
	}
	if typeID == members.TypeSocial || typeID == members.TypeHonorary {
		return TagSocial
	}
	return TagActive
}

// MemberLister is the part of members.Store the sync reads.
type MemberLister interface {
	ListMembers(ctx context.Context, f members.Filter) ([]members.Member, error)
}

// Syncer copies the current members to the Mailchimp audience.
type Syncer struct {
	Members MemberLister
	Client  *Client
	Log     *slog.Logger
	Now     func() time.Time
	DryRun  bool // read both sides and count, change nothing
}

// Result counts addresses, not members: a member may use two for mailing.
type Result struct {
	Active, Social  int // addresses that should have each tag
	Added           int // contacts created
	Tagged          int // contacts given a tag, the new ones included
	Untagged        int // contacts that only lost a tag
	SkippedArchived int // archived in Mailchimp: left alone
	Failed          int // refused by Mailchimp
}

func (r Result) String() string {
	return fmt.Sprintf("active addresses: %d\nsocial and honorary addresses: %d\nadded: %d\ntagged: %d\nuntagged: %d\nskipped (archived in Mailchimp): %d\nrefused by Mailchimp: %d",
		r.Active, r.Social, r.Added, r.Tagged, r.Untagged, r.SkippedArchived, r.Failed)
}

type target struct {
	memberID            int64
	email               string
	firstName, lastName string
	tag                 string
}

// targets returns the addresses to tag, keyed by lower-cased address. As in
// the portal's email lists, an address counts only when it is ticked for
// mailing. For an address of several members, TagActive wins.
func targets(list []members.Member, today time.Time) map[string]target {
	out := map[string]target{}
	for i := range list {
		m := &list[i]
		tag := TagFor(m, today)
		if tag == "" {
			continue
		}
		for _, e := range []struct {
			addr string
			use  bool
		}{{m.Email1, m.Email1Use}, {m.Email2, m.Email2Use}} {
			addr := strings.TrimSpace(e.addr)
			if !e.use || !members.LooksLikeEmail(addr) {
				continue
			}
			key := strings.ToLower(addr)
			if old, ok := out[key]; ok && (old.tag == TagActive || tag == old.tag) {
				continue
			}
			out[key] = target{memberID: m.ID, email: addr, firstName: m.FirstName, lastName: m.LastName, tag: tag}
		}
	}
	return out
}

// Run brings the audience up to date. It never changes the subscription of a
// contact that is already there, and never removes a contact. Running it
// again changes nothing, so a run that stopped half-way is completed by the
// next one.
func (s *Syncer) Run(ctx context.Context) (Result, error) {
	var res Result
	list, err := s.Members.ListMembers(ctx, members.Filter{Status: members.StatusNotArchived})
	if err != nil {
		return res, err
	}
	want := targets(list, s.Now())
	if len(want) == 0 {
		// An empty or broken database must not strip the tags from everyone.
		return res, errors.New("no current member has an address for mailing; not touching Mailchimp")
	}
	for _, t := range want {
		if t.tag == TagActive {
			res.Active++
		} else {
			res.Social++
		}
	}

	contacts, err := s.Client.Contacts(ctx, "")
	if err != nil {
		return res, fmt.Errorf("listing contacts: %w", err)
	}
	// Asked for separately: the default listing is not documented to have them.
	archived, err := s.Client.Contacts(ctx, statusArchived)
	if err != nil {
		return res, fmt.Errorf("listing archived contacts: %w", err)
	}
	for _, c := range archived {
		key := strings.ToLower(c.Email)
		if _, ok := want[key]; ok {
			res.SkippedArchived++
			delete(want, key)
		}
	}

	for _, c := range contacts {
		if c.Status == statusArchived {
			continue
		}
		key := strings.ToLower(c.Email)
		t := want[key] // no tag when the address is not a current member's
		delete(want, key)
		var add, remove []string
		for _, tag := range managedTags {
			has := slices.Contains(c.Tags, tag)
			if tag == t.tag && !has {
				add = append(add, tag)
			} else if tag != t.tag && has {
				remove = append(remove, tag)
			}
		}
		if len(add)+len(remove) == 0 {
			continue
		}
		if !s.DryRun {
			if ok, err := s.accepted(&res, t.memberID, s.Client.SetTags(ctx, c.Email, add, remove)); err != nil {
				return res, err
			} else if !ok {
				continue
			}
		}
		if len(add) > 0 {
			res.Tagged++
		} else {
			res.Untagged++
		}
	}

	for _, t := range want { // what is left is not in the audience
		if !s.DryRun {
			if ok, err := s.accepted(&res, t.memberID, s.Client.Add(ctx, t.email, t.firstName, t.lastName)); err != nil {
				return res, err
			} else if !ok {
				continue
			}
		}
		res.Added++
		if !s.DryRun {
			if ok, err := s.accepted(&res, t.memberID, s.Client.SetTags(ctx, t.email, []string{t.tag}, nil)); err != nil {
				return res, err
			} else if !ok {
				continue
			}
		}
		res.Tagged++
	}
	return res, nil
}

// accepted sorts out the answer to a change. A refusal of this one contact
// is counted and logged (member id only, never the address) and the sync
// goes on; any other error stops it.
func (s *Syncer) accepted(res *Result, memberID int64, err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.aboutContact() {
		res.Failed++
		s.Log.Warn("mailchimp: contact refused", "member_id", memberID, "err", err)
		return false, nil
	}
	return false, err
}

// RunEvery syncs now and then at every interval, until ctx is done.
// Failures are logged; the next run tries again.
func (s *Syncer) RunEvery(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		res, err := s.Run(ctx)
		if ctx.Err() != nil {
			return
		}
		args := []any{"active", res.Active, "social", res.Social, "added", res.Added, "tagged", res.Tagged,
			"untagged", res.Untagged, "skipped_archived", res.SkippedArchived, "refused", res.Failed}
		if err != nil {
			s.Log.Error("mailchimp: sync failed", append(args, "err", err)...)
		} else {
			s.Log.Info("mailchimp: synced", args...)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
