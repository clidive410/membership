package mailchimp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/clidive410/membership/internal/members"
)

// Tags kept by the sync, one per mailing. Active members have both.
const (
	TagSiren  = "Siren"
	TagActive = "Active Members"
)

var managedTags = []string{TagSiren, TagActive}

// groups says who gets which tags, as filters of the portal's member list. An
// address of several members gets the tags of them all.
var groups = []struct {
	tags   []string
	filter members.Filter
}{
	// Exactly the default member list, /admin/members?status=current.
	{[]string{TagSiren, TagActive}, members.Filter{Status: members.StatusCurrent}},
	{[]string{TagSiren}, members.Filter{Status: members.StatusNotArchived, TypeID: members.TypeSocial}},
	{[]string{TagSiren}, members.Filter{Status: members.StatusNotArchived, TypeID: members.TypeHonorary}},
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
	DryRun  bool // read both sides and count, change nothing
}

// Result counts addresses, not members: a member may use two for mailing.
type Result struct {
	Siren, Active   int // addresses that should have each tag
	Added           int // contacts created
	Tagged          int // contacts given a tag, the new ones included
	Untagged        int // contacts that only lost a tag
	SkippedArchived int // archived in Mailchimp: left alone
	Failed          int // refused by Mailchimp
}

func (r Result) String() string {
	return fmt.Sprintf("Siren addresses: %d\nActive Members addresses: %d\nadded: %d\ntagged: %d\nuntagged: %d\nskipped (archived in Mailchimp): %d\nrefused by Mailchimp: %d",
		r.Siren, r.Active, r.Added, r.Tagged, r.Untagged, r.SkippedArchived, r.Failed)
}

type target struct {
	memberID            int64
	email               string
	firstName, lastName string
	tags                []string
}

// targets returns the addresses to tag, keyed by lower-cased address. As in
// the portal's email lists, an address counts only when it is ticked for
// mailing.
func (s *Syncer) targets(ctx context.Context) (map[string]target, error) {
	out := map[string]target{}
	for _, g := range groups {
		list, err := s.Members.ListMembers(ctx, g.filter)
		if err != nil {
			return nil, err
		}
		for i := range list {
			m := &list[i]
			for _, e := range []struct {
				addr string
				use  bool
			}{{m.Email1, m.Email1Use}, {m.Email2, m.Email2Use}} {
				addr := strings.TrimSpace(e.addr)
				key := strings.ToLower(addr)
				if !e.use || !members.LooksLikeEmail(addr) {
					continue
				}
				t, known := out[key]
				if !known {
					t = target{memberID: m.ID, email: addr, firstName: m.FirstName, lastName: m.LastName}
				}
				for _, tag := range g.tags {
					if !slices.Contains(t.tags, tag) {
						t.tags = append(t.tags, tag)
					}
				}
				out[key] = t
			}
		}
	}
	return out, nil
}

// Run brings the audience up to date. It never changes the subscription of a
// contact that is already there, and never removes a contact. Running it
// again changes nothing, so a run that stopped half-way is completed by the
// next one.
func (s *Syncer) Run(ctx context.Context) (Result, error) {
	want, err := s.targets(ctx)
	if err != nil {
		return Result{}, err
	}
	return s.apply(ctx, want)
}

func (s *Syncer) apply(ctx context.Context, want map[string]target) (Result, error) {
	var res Result
	want = maps.Clone(want) // addresses are crossed off below
	for _, t := range want {
		res.Siren++
		if slices.Contains(t.tags, TagActive) {
			res.Active++
		}
	}
	if res.Active == 0 {
		// An empty or broken database must not strip the tags from everyone.
		return res, errors.New("no current member has an address for mailing; not touching Mailchimp")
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
		t := want[key] // no tags when the address is nobody's in groups
		delete(want, key)
		var add, remove []string
		for _, tag := range managedTags {
			has, wanted := slices.Contains(c.Tags, tag), slices.Contains(t.tags, tag)
			if wanted && !has {
				add = append(add, tag)
			} else if has && !wanted {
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
			if ok, err := s.accepted(&res, t.memberID, s.Client.SetTags(ctx, t.email, t.tags, nil)); err != nil {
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

// How often RunOnChange does what.
const (
	checkEvery = 5 * time.Minute // compare the members with the last sync; does not contact Mailchimp
	syncEvery  = 24 * time.Hour  // sync even without a change, to undo edits made in Mailchimp
	retryAfter = time.Hour       // wait after a sync that failed
)

// schedule remembers the last sync, to decide when the next one is due.
type schedule struct {
	synced   map[string]target // nil until a sync succeeds
	syncedAt time.Time
	failedAt time.Time // zero when the last sync succeeded
}

func (s *schedule) due(now time.Time, want map[string]target) bool {
	if !s.failedAt.IsZero() {
		return now.Sub(s.failedAt) >= retryAfter
	}
	return s.synced == nil || now.Sub(s.syncedAt) >= syncEvery ||
		!maps.EqualFunc(want, s.synced, func(a, b target) bool { return slices.Equal(a.tags, b.tags) })
}

func (s *schedule) done(now time.Time, want map[string]target, err error) {
	if err != nil {
		s.failedAt = now
		return
	}
	s.synced, s.syncedAt, s.failedAt = want, now, time.Time{}
}

// RunOnChange syncs now, soon after the addresses or their tags change, and
// once a day, until ctx is done. It compares the result of the member
// queries, so it notices a change however it was made. Failures are logged.
func (s *Syncer) RunOnChange(ctx context.Context) {
	var sched schedule
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		want, err := s.targets(ctx)
		if err != nil && ctx.Err() == nil {
			s.Log.Error("mailchimp: reading the members failed", "err", err)
		} else if err == nil && sched.due(time.Now(), want) {
			res, err := s.apply(ctx, want)
			if ctx.Err() != nil {
				return
			}
			sched.done(time.Now(), want, err)
			args := []any{"siren", res.Siren, "active", res.Active, "added", res.Added, "tagged", res.Tagged,
				"untagged", res.Untagged, "skipped_archived", res.SkippedArchived, "refused", res.Failed}
			if err != nil {
				s.Log.Error("mailchimp: sync failed", append(args, "err", err)...)
			} else {
				s.Log.Info("mailchimp: synced", args...)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
