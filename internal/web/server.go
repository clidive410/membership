// Package web serves the admin (committee) UI, the login flow, the health
// endpoint and the /auth/verify endpoint used by Caddy forward_auth.
package web

import (
	"context"
	"embed"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"

	"github.com/clidive410/membership/internal/auth"
	"github.com/clidive410/membership/internal/documents"
	"github.com/clidive410/membership/internal/idp"
	"github.com/clidive410/membership/internal/mail"
	"github.com/clidive410/membership/internal/members"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

// MemberStore is the subset of *members.Store used by the handlers.
type MemberStore interface {
	ListTypes(ctx context.Context) ([]members.MembershipType, error)
	ListMembers(ctx context.Context, f members.Filter) ([]members.Member, error)
	GetMember(ctx context.Context, id int64) (*members.Member, error)
	CreateMember(ctx context.Context, a members.Actor, m *members.Member) (int64, error)
	UpdateMember(ctx context.Context, a members.Actor, m *members.Member) error
	ArchiveMember(ctx context.Context, a members.Actor, id int64) error
	RestoreMember(ctx context.Context, a members.Actor, id int64) error
	ListPayments(ctx context.Context, memberID int64) ([]members.Payment, error)
	AddPayment(ctx context.Context, a members.Actor, p *members.Payment) error
	DeletePayment(ctx context.Context, a members.Actor, memberID, paymentID int64) error
	RecordBulkPayment(ctx context.Context, a members.Actor, ids []int64, bp members.BulkPayment) (int, error)
	EmailList(ctx context.Context, list members.MailingList, excludeLapsed bool) ([]string, error)
	ListAudit(ctx context.Context, memberID int64, limit int) ([]members.AuditEntry, error)
	Ping(ctx context.Context) error
}

// AuthStore is the subset of *auth.Store used by the handlers.
type AuthStore interface {
	Authenticate(ctx context.Context, email, password string) (*auth.Principal, error)
	CreateSession(ctx context.Context, userID int64, method string, ttl time.Duration) (string, error)
	LookupSession(ctx context.Context, token string) (*auth.Principal, error)
	DeleteSession(ctx context.Context, token string) error
	// Logout ends a session and revokes the OpenID Connect tokens issued
	// while it was signed in.
	Logout(ctx context.Context, token string) error
	RequestLoginLink(ctx context.Context, email string, ttl time.Duration) (*auth.LoginLink, error)
	LoginWithToken(ctx context.Context, token string) (*auth.Principal, error)
	VerifySession(ctx context.Context, token string) (*auth.SessionStatus, error)

	// Password reset (committee and password users).
	RequestPasswordReset(ctx context.Context, email string, ttl time.Duration) (*auth.LoginLink, error)
	PasswordResetEmail(ctx context.Context, token string) (string, error)
	ResetPassword(ctx context.Context, token, password string) (*auth.Principal, error)

	// Portal access management (admins).
	ListUsers(ctx context.Context) ([]auth.User, error)
	GetUser(ctx context.Context, id int64) (*auth.User, error)
	UserForMember(ctx context.Context, memberID int64, email string) (*auth.User, error)
	SetAccess(ctx context.Context, a members.Actor, req auth.AccessRequest) (*auth.AccessResult, error)
	InviteUser(ctx context.Context, a members.Actor, req auth.InviteRequest) (*auth.Invite, error)
}

// Options configures a Server.
type Options struct {
	Members       MemberStore
	Auth          AuthStore
	Log           *slog.Logger
	SessionSecret []byte
	BasePath      string // e.g. "/membership", "" for root
	CookieSecure  bool
	CookieDomain  string
	// TrustedProxies are CIDR prefixes of reverse proxies (e.g. Caddy)
	// whose X-Forwarded-For entries are believed. Empty: the TCP peer is
	// the client.
	TrustedProxies []netip.Prefix
	SessionTTL     time.Duration // password sessions (committee), default 12h
	// MemberSessionTTL is the lifetime of sessions started from an emailed
	// sign-in link, default 30 days.
	MemberSessionTTL time.Duration
	// PublicURL is the public base URL (BASE_URL, including any path
	// prefix) used in emailed links. Default http://localhost:8080.
	PublicURL *url.URL
	// LoginReturnURL is the optional default destination after a member
	// signs in; absolute next= URLs must share its scheme and host.
	LoginReturnURL *url.URL
	// Mailer sends sign-in links; nil means mail.Unconfigured.
	Mailer mail.Sender
	// OIDC, when set, serves the OpenID Connect provider endpoints
	// (/.well-known/openid-configuration and /oauth/...).
	OIDC *idp.Provider
	// Documents, when set, serves the document library (/documents and
	// /admin/documents) with files under DocumentFiles.Dir.
	Documents     DocumentStore
	DocumentFiles documents.Files
	// MaxUploadBytes limits document uploads, default 50 MB.
	MaxUploadBytes int64
	// Programmes, when set, serves the programme administration
	// (/admin/programmes) and the programme API (/api/programmes).
	Programmes ProgrammeStore
	// ProgrammeAPIToken is the bearer token that unlocks the members view
	// and previews of the programme API. Empty: public view only.
	ProgrammeAPIToken string
	// Location is the club's time zone, in which release times are
	// entered and shown. Default Europe/London.
	Location *time.Location
	Now      func() time.Time
}

// Server holds the HTTP handlers.
type Server struct {
	opt     Options
	csrf    auth.CSRF
	limiter *limiter // failed password logins
	// Sign-in link requests, counted whether or not the email matches.
	linkByIP, linkByEmail *limiter
	// Password reset requests, with the same limits.
	resetByIP, resetByEmail *limiter
	// OIDC token and revocation requests per client and address, and
	// failed ones per address.
	tokenByClient, tokenFailures *limiter
	pages                        map[string]*pageTemplate
	// Background sign-in link work (lookup, token, email), so that the
	// response time does not reveal whether an address belongs to a member.
	bg      sync.WaitGroup
	sendSem chan struct{}
}

// New builds a Server; it panics if the embedded templates do not parse.
func New(opt Options) *Server {
	if opt.Log == nil {
		opt.Log = slog.New(slog.DiscardHandler)
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.SessionTTL == 0 {
		opt.SessionTTL = 12 * time.Hour
	}
	if opt.MemberSessionTTL == 0 {
		opt.MemberSessionTTL = 30 * 24 * time.Hour
	}
	if opt.Location == nil {
		loc, err := time.LoadLocation("Europe/London")
		if err != nil {
			opt.Log.Error("no time zone data for Europe/London; using UTC", "err", err)
			loc = time.UTC
		}
		opt.Location = loc
	}
	if opt.Mailer == nil {
		opt.Mailer = mail.Unconfigured{}
	}
	opt.BasePath = strings.TrimRight(opt.BasePath, "/")
	if opt.PublicURL == nil {
		opt.PublicURL = &url.URL{Scheme: "http", Host: "localhost:8080", Path: opt.BasePath}
	}
	s := &Server{
		opt:           opt,
		csrf:          auth.CSRF{Secret: opt.SessionSecret},
		limiter:       newLimiter(10, 15*time.Minute),
		linkByIP:      newLimiter(linkRequestsPerIP, 15*time.Minute),
		linkByEmail:   newLimiter(linkRequestsPerEmail, 15*time.Minute),
		resetByIP:     newLimiter(linkRequestsPerIP, 15*time.Minute),
		resetByEmail:  newLimiter(linkRequestsPerEmail, 15*time.Minute),
		tokenByClient: newLimiter(tokenRequestsPerClientIP, time.Minute),
		tokenFailures: newLimiter(tokenFailuresPerIP, 15*time.Minute),
		sendSem:       make(chan struct{}, maxPendingLinks),
	}
	s.pages = mustParseTemplates(opt.BasePath, opt.Location)
	return s
}

// requestTimeout bounds the time a handler may take; the request context
// (and with it any database query) is cancelled after it. It is shorter
// than the http.Server WriteTimeout so the client still gets an answer.
const requestTimeout = 30 * time.Second

// Handler returns the root HTTP handler with all middleware applied.
func (s *Server) Handler() http.Handler {
	r := mux.NewRouter()
	get := func(path string, h http.HandlerFunc) *mux.Route {
		// net/http "GET" patterns also answered HEAD; keep that.
		return r.HandleFunc(path, h).Methods(http.MethodGet, http.MethodHead)
	}

	get("/healthz", s.handleHealth)
	get("/auth/verify", s.handleVerify)
	r.PathPrefix("/static/").Methods(http.MethodGet, http.MethodHead).Handler(staticHandler())

	get("/login", s.handleLoginForm)
	r.HandleFunc("/login", s.handleLogin).Methods(http.MethodPost)
	r.HandleFunc("/login/link", s.handleLoginLink).Methods(http.MethodPost)
	// GET only: HEAD would spend the single-use token without signing in.
	r.HandleFunc("/login/verify", s.handleLoginVerify).Methods(http.MethodGet)
	r.HandleFunc("/logout", s.handleLogout).Methods(http.MethodPost)
	get("/password/forgot", s.handleForgotForm)
	r.HandleFunc("/password/forgot", s.handleForgot).Methods(http.MethodPost)
	get("/password/reset", s.handleResetForm) // does not spend the token
	r.HandleFunc("/password/reset", s.handleReset).Methods(http.MethodPost)
	get("/", s.handleHome)

	// Member pages: any signed-in user; the handler shows their own record.
	r.Handle("/me", s.requireSignIn(http.HandlerFunc(s.handleMe))).Methods(http.MethodGet, http.MethodHead)

	// Admin UI (committee and membership managers). Every route names the
	// permission it needs (see internal/auth/roles.go); the subrouter's
	// middleware enforces sign-in and that permission.
	admin := r.PathPrefix("/admin").Subrouter()
	perms := map[*mux.Route]auth.Permission{}
	route := func(method, path string, perm auth.Permission, h http.HandlerFunc) {
		methods := []string{method}
		if method == http.MethodGet {
			methods = append(methods, http.MethodHead)
		}
		perms[admin.HandleFunc(path, h).Methods(methods...)] = perm
	}
	route("GET", "/members", auth.PermViewMembers, s.handleMemberList)
	route("GET", "/members/new", auth.PermCreateMembers, s.handleMemberNew) // before /members/{id}
	route("POST", "/members", auth.PermCreateMembers, s.handleMemberCreate)
	route("GET", "/members/{id}", auth.PermViewMembers, s.handleMemberShow)
	route("POST", "/members/{id}", auth.PermViewMembers, s.handleMemberUpdate)
	route("POST", "/members/{id}/archive", auth.PermArchiveMembers, s.handleMemberArchive)
	route("POST", "/members/{id}/restore", auth.PermArchiveMembers, s.handleMemberRestore)
	route("POST", "/members/{id}/payments", auth.PermRecordPayments, s.handlePaymentAdd)
	route("POST", "/members/{id}/payments/{pid}/delete", auth.PermRecordPayments, s.handlePaymentDelete)
	route("GET", "/payments", auth.PermRecordPayments, s.handleBulkPaymentForm)
	route("POST", "/payments", auth.PermRecordPayments, s.handleBulkPayment)
	route("GET", "/export.csv", auth.PermExport, s.handleExportCSV)
	route("GET", "/emails", auth.PermEmailLists, s.handleEmailLists)
	route("GET", "/emails.txt", auth.PermEmailLists, s.handleEmailListText)
	route("POST", "/members/{id}/access", auth.PermManageUsers, s.handleMemberAccess)
	route("GET", "/users", auth.PermManageUsers, s.handleUserList)
	route("POST", "/users", auth.PermManageUsers, s.handleUserInvite)
	route("POST", "/users/{uid}/access", auth.PermManageUsers, s.handleUserAccess)
	if s.opt.Documents != nil {
		s.documentRoutes(r, route)
	}
	if s.opt.Programmes != nil {
		s.programmeRoutes(r, route)
		s.tripRoutes(r)
	}
	admin.Use(s.requireSignIn, s.requirePermission(perms))

	if s.oidcEnabled() {
		s.oidcRoutes(r)
	}

	// Extension point: member self-service editing (POST /me) will be
	// guarded by auth.PermEditOwnPersonal and apply only
	// Principal.SelfEditableGroups().

	// The chain below wraps the whole router (not router.Use), so it also
	// applies to 404 and 405 responses. Outermost first.
	return chain(r,
		requestID,
		s.logRequests,
		s.recoverPanics,
		s.clientIP,
		s.timeout(requestTimeout),
		s.stripBase,
		securityHeaders,
		s.loadSession,
		s.crossOriginProtection().Handler,
		s.checkCSRF,
	)
}

// crossOriginProtection rejects cross-origin unsafe requests from
// browsers, except on the OIDC endpoints that relying parties use.
func (s *Server) crossOriginProtection() *http.CrossOriginProtection {
	cop := http.NewCrossOriginProtection()
	if s.oidcEnabled() {
		for _, p := range oidcCSRFExempt {
			cop.AddInsecureBypassPattern(p)
		}
	}
	return cop
}

// chain wraps h in middleware, the first being the outermost.
func chain(h http.Handler, mw ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
	}
	return h
}

// staticHandler serves the embedded stylesheets and icons. Vendored files are
// immutable for a given version, so browsers may cache them for a day.
func staticHandler() http.Handler {
	fs := http.FileServerFS(staticFS)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		fs.ServeHTTP(w, r)
	})
}

// url prefixes an absolute in-app path with the base path.
func (s *Server) url(p string) string { return s.opt.BasePath + p }

func (s *Server) stripBase(next http.Handler) http.Handler {
	base := s.opt.BasePath
	if base == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == base {
			http.Redirect(w, r, base+"/", http.StatusMovedPermanently)
			return
		}
		if !strings.HasPrefix(r.URL.Path, base+"/") {
			http.NotFound(w, r)
			return
		}
		http.StripPrefix(base, next).ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.opt.Members.Ping(ctx); err != nil {
		s.opt.Log.Warn("health check failed", "err", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("database unavailable\n"))
		return
	}
	w.Write([]byte("ok\n"))
}

// Wait blocks until background sign-in link sends have finished or ctx is
// done. Call it after http.Server.Shutdown.
func (s *Server) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handleHome sends each kind of user to their start page.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	dest := "/login"
	switch {
	case p.Can(auth.PermViewMembers):
		dest = "/admin/members"
	case p.Can(auth.PermViewProgrammes) && s.opt.Programmes != nil:
		dest = "/admin/programmes"
	case p.Can(auth.PermViewTrips) && s.opt.Programmes != nil:
		dest = "/trips"
	case p != nil && p.MemberID != 0:
		dest = "/me"
	case p != nil && s.opt.Documents != nil:
		dest = "/documents"
	}
	http.Redirect(w, r, s.url(dest), http.StatusSeeOther)
}

// Headers set by /auth/verify (see README "/auth/verify").
const (
	headerMember       = "X-Clidive-Member"
	headerMemberStatus = "X-Clidive-Member-Status"
	headerMemberID     = "X-Clidive-Member-Id"
)

// verifyPath is answered without loading the full session (see loadSession).
const verifyPath = "/auth/verify"

// handleVerify is for Caddy forward_auth. It always answers 200 with an
// empty body, never sets a cookie and never redirects. It costs one query
// (auth.Store.VerifySession) and no template.
//
// For a valid session of a user with the member role and a linked,
// non-archived member, or of a committee user signed in with a password, it
// sets:
//
//	X-Clidive-Member: 1
//	X-Clidive-Member-Status: active | expired
//	X-Clidive-Member-Id: <members.id>   (only when a member row is linked)
//
// "expired" means the linked member's Clidive expiry date is before today;
// committee users without a member row count as active. Otherwise none of
// the headers is set.
func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Vary", "Cookie")
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		st, err := s.opt.Auth.VerifySession(r.Context(), c.Value)
		if err != nil {
			s.opt.Log.Error("verify: looking up session", "err", err)
		} else if status, ok := verifyStatus(st, s.opt.Now()); ok {
			h.Set(headerMember, "1")
			h.Set(headerMemberStatus, status)
			if st.MemberID != 0 {
				h.Set(headerMemberID, strconv.FormatInt(st.MemberID, 10))
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

// verifyStatus decides the forward_auth answer for a session.
func verifyStatus(st *auth.SessionStatus, now time.Time) (string, bool) {
	switch {
	case st == nil:
		return "", false
	case st.MemberID != 0 && (st.Member || st.Committee):
		m := members.Member{MembershipExpiry: st.Expiry}
		if m.Expired(now) {
			return "expired", true
		}
		return "active", true
	case st.Committee:
		return "active", true
	}
	return "", false
}
