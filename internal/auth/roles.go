// Package auth implements login identities, roles and permissions, password
// hashing, sessions and CSRF tokens.
//
// Authentication is deliberately separate from the member record: a user is
// a login identity keyed by email which may link to a member row. Users
// sign in with a password, or members with a single-use link emailed to
// their primary address (Store.RequestLoginLink and Store.LoginWithToken).
// Either way the session carries all of the user's roles.
package auth

import (
	"slices"

	"github.com/clidive410/membership/internal/members"
)

// Role is a named set of permissions, stored in user_roles.
type Role string

// Roles (seeded in the roles table).
const (
	RoleAdmin             Role = "admin"              // committee
	RoleMembershipManager Role = "membership_manager" // type/expiry/BSAC/payments, mailing lists, qualifications
	RoleMember            Role = "member"             // signed-in club member (own record, read-only)
	// RoleEditor is a website editor. It grants nothing in the portal
	// beyond what any signed-in user has (their own record, members-level
	// documents); relying parties such as WordPress map it to their editor
	// role.
	RoleEditor Role = "editor"
	// RoleDivingOfficer creates, edits and releases the dive programme and
	// assigns the dive manager of each trip. A dive manager is not a role:
	// it is the member assigned to a trip.
	RoleDivingOfficer Role = "diving_officer"
	// RoleTreasurer sees every trip's bookings and marks deposits as paid.
	// It gives no access to member records.
	RoleTreasurer Role = "treasurer"
)

// AllRoles lists the known roles.
var AllRoles = []Role{RoleAdmin, RoleMembershipManager, RoleDivingOfficer, RoleTreasurer, RoleEditor, RoleMember}

// ValidRole reports whether r is a known role.
func ValidRole(r Role) bool { return slices.Contains(AllRoles, r) }

// Permission is a single capability checked by route middleware.
type Permission string

// Permissions.
const (
	PermViewMembers     Permission = "members.view"
	PermCreateMembers   Permission = "members.create"
	PermArchiveMembers  Permission = "members.archive"
	PermEditPersonal    Permission = "members.edit.personal"
	PermEditClub        Permission = "members.edit.club"
	PermEditMembership  Permission = "members.edit.membership"
	PermRecordPayments  Permission = "payments.record"
	PermExport          Permission = "members.export"
	PermEmailLists      Permission = "members.emaillists"
	PermViewAudit       Permission = "audit.view"
	PermManageUsers     Permission = "users.manage"       // portal logins and roles
	PermEditOwnPersonal Permission = "self.edit.personal" // future member self-service
	PermViewDocuments   Permission = "documents.view"     // members-level documents (signed in)
	PermManageDocuments Permission = "documents.manage"   // document library administration
	// PermViewProgrammes opens the programme administration pages; what
	// can be changed there is decided per kind (CanManageProgramme).
	PermViewProgrammes Permission = "programmes.view"
	// PermManageProgrammes manages the programmes of every kind.
	PermManageProgrammes Permission = "programmes.manage"
)

// Trips (events that take bookings). A trip's dive manager needs none of
// these: their rights come from being assigned to it (CanRunEvent).
const (
	// PermViewTrips lists every trip and opens every trip's bookings.
	PermViewTrips Permission = "trips.view"
	// PermMarkDeposits records deposits as paid on any trip.
	PermMarkDeposits Permission = "trips.deposits"
	// PermEditPaymentDetails edits the bank details quoted to members.
	PermEditPaymentDetails Permission = "trips.payment_details"
)

// PermManageProgrammeKind is the permission to manage the programmes of
// one kind (programme_kinds.slug), e.g. "programmes.manage.dive". A new
// kind's officer role gets its permission in rolePermissions.
func PermManageProgrammeKind(kind string) Permission {
	return PermManageProgrammes + Permission("."+kind)
}

var rolePermissions = map[Role][]Permission{
	RoleAdmin: {PermViewMembers, PermCreateMembers, PermArchiveMembers, PermEditPersonal, PermEditClub,
		PermEditMembership, PermRecordPayments, PermExport, PermEmailLists, PermViewAudit, PermManageUsers, PermEditOwnPersonal,
		PermViewDocuments, PermManageDocuments, PermViewProgrammes, PermManageProgrammes,
		PermViewTrips, PermMarkDeposits, PermEditPaymentDetails},
	RoleDivingOfficer: {PermViewDocuments, PermViewProgrammes, PermManageProgrammeKind("dive"),
		PermViewTrips, PermMarkDeposits, PermEditPaymentDetails},
	RoleTreasurer: {PermViewDocuments, PermViewTrips, PermMarkDeposits, PermEditPaymentDetails},
	RoleMembershipManager: {PermViewMembers, PermCreateMembers, PermEditClub, PermEditMembership, PermRecordPayments, PermViewAudit,
		PermViewDocuments, PermManageDocuments},
	RoleMember: {PermEditOwnPersonal, PermViewDocuments},
	RoleEditor: {PermViewDocuments},
}

// Principal is the authenticated user of a request.
type Principal struct {
	UserID   int64
	Email    string
	MemberID int64 // 0 when the user has no member row (e.g. some admins)
	Roles    []Role
	// AuthMethod is how the session was started (LoginMethodPassword or
	// LoginMethodMagicLink), for the audit log only: it never affects
	// Roles.
	AuthMethod string
}

// Can reports whether any of the principal's roles grants p.
func (p *Principal) Can(perm Permission) bool {
	if p == nil {
		return false
	}
	for _, r := range p.Roles {
		if slices.Contains(rolePermissions[r], perm) {
			return true
		}
	}
	return false
}

// CanManageProgramme reports whether the principal may create, edit and
// release programmes of this kind.
func (p *Principal) CanManageProgramme(kind string) bool {
	return p.Can(PermManageProgrammes) || p.Can(PermManageProgrammeKind(kind))
}

// CanRunEvent reports whether the principal may do what an event's
// organiser (the dive manager of a trip) does: manage its bookings, wait
// list, spaces and deposits and see its checks and emergency contacts.
// That is the member assigned as organiser (organiserMemberID, 0 when
// nobody is) and everyone who manages programmes of the kind, so the
// Diving Officer and admins can always step in on any trip.
func (p *Principal) CanRunEvent(kind string, organiserMemberID int64) bool {
	if p == nil {
		return false
	}
	return p.CanManageProgramme(kind) || (p.MemberID != 0 && p.MemberID == organiserMemberID)
}

// IsCommittee reports whether the principal has a committee role.
func (p *Principal) IsCommittee() bool {
	return p.HasRole(RoleAdmin) || p.HasRole(RoleMembershipManager)
}

// HasRole reports whether the principal has role r.
func (p *Principal) HasRole(r Role) bool { return p != nil && slices.Contains(p.Roles, r) }

// Actor returns the audit-log actor for this principal.
func (p *Principal) Actor() members.Actor {
	return members.Actor{UserID: p.UserID, Label: p.Email}
}

// EditableGroups returns the member field groups the principal may edit on
// any member record through the admin UI.
func (p *Principal) EditableGroups() []members.FieldGroup {
	var g []members.FieldGroup
	if p.Can(PermEditPersonal) {
		g = append(g, members.GroupPersonal)
	}
	if p.Can(PermEditClub) {
		g = append(g, members.GroupClub)
	}
	if p.Can(PermEditMembership) {
		g = append(g, members.GroupMembership)
	}
	return g
}

// SelfEditableGroups returns the groups a member may edit on their own
// record (future self-service): never type/expiry/BSAC fields.
func (p *Principal) SelfEditableGroups() []members.FieldGroup {
	if p.Can(PermEditOwnPersonal) {
		return []members.FieldGroup{members.GroupPersonal}
	}
	return nil
}
