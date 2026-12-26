// Package provider implements Silo's watch_sync_provider.v1 capability for a
// Letterboxd watchlist, ratings, and diary: movies only, both directions.
package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/hashicorp/go-hclog"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	// ConnectionUsernameKey is the flattened connection-config field the host
	// passes to ExchangeAPIKey: config key "account", field "username".
	ConnectionUsernameKey = "account.username"

	// SettingFlareSolverr is the server-wide setting that names a FlareSolverr
	// instance, in its SettingFlareSolverrURL field.
	SettingFlareSolverr    = "flaresolverr"
	SettingFlareSolverrURL = "url"

	// SettingLogPlays is the connection setting that turns diary logging on.
	// Silo turns watched export on for every connection by default, and a
	// diary entry is public and cannot be removed by the plugin, so the
	// plugin logs plays only when the profile switches this on.
	SettingLogPlays = "log_plays_in_diary"

	itemKeyPrefix = "letterboxd:"
	attrUsername  = "username"
	tokenType     = "letterboxd-session" //nolint:gosec // G101: WatchSyncToken type label, not a credential

	// challengeBackoff is how long the host pauses a connection after
	// Cloudflare shows a challenge.
	challengeBackoff = time.Hour
	// deadlineHeadroom leaves time to answer before the host's RPC deadline.
	deadlineHeadroom = 30 * time.Second
	// readTTL is how long an idle multi-page read stays resumable.
	readTTL = 30 * time.Minute
	// sessionTTL is how long calls may share a client and its CSRF cookie.
	sessionTTL = 30 * time.Minute
)

var (
	// usernamePattern is what can be a Letterboxd username. It keeps an email
	// address, a pasted URL, or a dot segment out of list paths.
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

	// errCookieInvalid is a cookie connection the site no longer accepts.
	errCookieInvalid = fmt.Errorf("letterboxd did not accept the cookie: %w", letterboxd.ErrSignedOut)
	// errFilmPageMissing is a listed film whose page answers 404. Leaving the
	// film out of a complete snapshot would make Silo remove it, so the read
	// fails instead unless an older lookup of the film is cached.
	errFilmPageMissing = errors.New("a listed film's page was not found")
	// errWriteRefused is a write the site refused while the account may still
	// be valid, so only that event retries unless the end-of-batch probe proves
	// the cookie died.
	errWriteRefused = errors.New("letterboxd refused the change")
	// errDiaryRead is a day's diary page that answered 404.
	errDiaryRead = errors.New("letterboxd diary day page was not found")
)

// StateStore is the host's per-installation key/value store (runtime host
// instance state). Keys are at most 256 bytes, values at most 256 KiB, and an
// installation holds at most 256 keys.
type StateStore interface {
	Read(ctx context.Context, key string) ([]byte, bool, error)
	Write(ctx context.Context, key string, value []byte) error
}

// Options configures a Provider.
type Options struct {
	// BaseURL overrides https://letterboxd.com (tests).
	BaseURL string
	// RequestInterval spaces out every request the plugin makes across all
	// connected accounts; zero disables throttling (tests).
	RequestInterval time.Duration
	// Store persists the film cache, watchlist snapshots, and diary state. With
	// nil, films and diary state stay in memory and every watchlist read is full.
	Store StateStore
	// PageBudget is how long one ListRemoteState page may spend reading pages
	// and fetching films before it hands what it has to the host.
	PageBudget time.Duration
	Logger     hclog.Logger
	Now        func() time.Time
	// Location dates diary entries; nil uses the process's time zone (TZ).
	Location *time.Location
}

// Provider is the WatchSyncProvider server.
type Provider struct {
	pluginv1.UnimplementedWatchSyncProviderServer

	baseURL    string
	throttle   *letterboxd.Throttle
	solver     atomic.Pointer[letterboxd.FlareSolverr]
	pageBudget time.Duration
	now        func() time.Time
	location   *time.Location
	logger     hclog.Logger

	films      *filmCatalog
	watchlists watchlistCache
	accounts   *accountStore

	mu    sync.Mutex
	reads map[string]*listRead
	// idle holds each account's session between calls, by username. Reusing one
	// saves the next call a TLS handshake and loading a page for a CSRF cookie.
	idle map[string]*session
	// diaryLocks holds a lock per account, by lower-case username; see lockDiary.
	diaryLocks map[string]chan struct{}
}

// New creates a Provider.
func New(opts Options) *Provider {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	budget := opts.PageBudget
	if budget <= 0 {
		budget = 60 * time.Second
	}
	location := opts.Location
	if location == nil {
		location = time.Local
	}
	var throttle *letterboxd.Throttle
	if opts.RequestInterval > 0 {
		throttle = letterboxd.NewThrottle(opts.RequestInterval)
	}
	return &Provider{
		baseURL:    opts.BaseURL,
		throttle:   throttle,
		pageBudget: budget,
		now:        now,
		location:   location,
		logger:     logger,
		films:      newFilmCatalog(opts.Store, now, logger),
		watchlists: watchlistCache{store: opts.Store, now: now},
		accounts:   &accountStore{store: opts.Store, now: now},
		reads:      map[string]*listRead{},
		idle:       map[string]*session{},
		diaryLocks: map[string]chan struct{}{},
	}
}

// Configure applies the plugin's server-wide settings, which Silo sends when
// the plugin starts and restarts it to change.
func (p *Provider) Configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	var raw string
	for _, entry := range entries {
		if entry.GetKey() == SettingFlareSolverr {
			raw, _ = entry.GetValue().AsMap()[SettingFlareSolverrURL].(string)
		}
	}
	p.solver.Store(nil)
	p.mu.Lock()
	clear(p.idle) // their clients have the old setting
	p.mu.Unlock()
	if raw == "" {
		return nil
	}
	solver, err := letterboxd.NewFlareSolverr(raw)
	if err != nil {
		// A failed start would stop every sync, not just challenged pages.
		p.logger.Warn("FlareSolverr setting ignored", "error", err)
		return nil
	}
	p.solver.Store(solver)
	p.logger.Info("letterboxd challenges go through FlareSolverr")
	return nil
}

// ExchangeAPIKey connects an account: the connection config carries the
// username, the API-key field carries the browser's remember-me cookie. The
// site's sign-in page sits behind a Cloudflare challenge, so a new connection
// never goes through it.
func (p *Provider) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	invalid := func(message string) (*pluginv1.WatchSyncCredentialResponse, error) {
		return &pluginv1.WatchSyncCredentialResponse{
			Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, message),
		}, nil
	}
	username := strings.TrimSpace(req.GetProviderConfig().GetValues()[ConnectionUsernameKey])
	if username == "" || strings.TrimSpace(req.GetApiKey()) == "" {
		return invalid("Enter your Letterboxd username and the value of your letterboxd.user cookie.")
	}
	if !usernamePattern.MatchString(username) {
		return invalid("Enter your Letterboxd username as it appears in your profile address, not your email address.")
	}
	cookie, ok := letterboxd.ParseRememberCookie(req.GetApiKey())
	if !ok {
		return invalid("That is not a cookie value. Paste only the value of the letterboxd.user cookie.")
	}
	client, err := p.newClient()
	if err != nil {
		p.logger.Warn("letterboxd connection failed", "error", err)
		return &pluginv1.WatchSyncCredentialResponse{Fault: faultFor(err)}, nil
	}
	// Accept a cookie only if the site says it is signed in as this username.
	// Reads go to the typed username's list while writes go to the cookie
	// owner's, so a mismatch would make films added in Silo look removed from
	// the list that is read.
	client.SetSession(letterboxd.Session{Remember: cookie})
	owner, err := client.IsSignedInAs(ctx, username)
	if err != nil {
		p.logger.Warn("letterboxd connection failed", "error", err)
		return &pluginv1.WatchSyncCredentialResponse{Fault: faultFor(err)}, nil
	}
	if !owner {
		p.logger.Warn("letterboxd connection failed", "error", "the cookie is not signed in as this username")
		return &pluginv1.WatchSyncCredentialResponse{
			Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
				"That cookie is not signed in as this Letterboxd username. Check the username and copy the cookie again."),
		}, nil
	}
	creds := credentials{username: username, session: client.Session()}
	p.logger.Info("letterboxd account connected", "username", creds.username)
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: creds.proto(),
		Account:     accountProto(creds.username),
	}, nil
}

// RefreshCredentials returns what the connection has: a cookie has nothing to
// renew with, and a dead one shows when a read or write is refused.
func (p *Provider) RefreshCredentials(_ context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	stored, ok := decodeCredentials(req.GetContext())
	if !ok {
		return &pluginv1.WatchSyncCredentialResponse{Fault: reconnectFault()}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: stored.proto(),
		Account:     accountProto(stored.username),
	}, nil
}

// GetAccount reports the connected member from the stored credentials.
func (p *Provider) GetAccount(_ context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	creds, ok := decodeCredentials(req.GetContext())
	if !ok {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: reconnectFault()}, nil
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: accountProto(creds.username)}, nil
}

// session is a connection's signed-in client. One call uses it at a time.
type session struct {
	username string
	client   *letterboxd.Client
	created  time.Time
	original letterboxd.Session
	// reused is whether an earlier call already used the client.
	reused bool
}

func (p *Provider) openSession(authCtx *pluginv1.WatchSyncAuthenticatedContext) (*session, *pluginv1.WatchSyncFault) {
	creds, ok := decodeCredentials(authCtx)
	if !ok {
		return nil, reconnectFault()
	}
	p.mu.Lock()
	sess, ok := p.idle[creds.username]
	delete(p.idle, creds.username)
	p.mu.Unlock()
	if ok && sess.client.Session() == creds.session && p.now().Sub(sess.created) < sessionTTL {
		sess.original, sess.reused = creds.session, true
		return sess, nil
	}
	sess = &session{username: creds.username, original: creds.session}
	if err := p.connect(sess, creds.session); err != nil {
		return nil, faultFor(err)
	}
	return sess, nil
}

// connect gives sess a new client with these cookies.
func (p *Provider) connect(sess *session, cookies letterboxd.Session) error {
	client, err := p.newClient()
	if err != nil {
		return err
	}
	client.SetSession(cookies)
	sess.client, sess.created, sess.reused = client, p.now(), false
	return nil
}

// keep saves the session for the account's next call, and forgets it once it is
// too old to reuse: it holds the member's cookies, and a disconnected account
// makes no more calls. Only a call the site answered normally keeps its
// session, so one that failed is followed by a clean start.
func (p *Provider) keep(sess *session) {
	left := sess.created.Add(sessionTTL).Sub(p.now())
	if left <= 0 {
		return
	}
	p.mu.Lock()
	p.idle[sess.username] = sess
	p.mu.Unlock()
	time.AfterFunc(left, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.idle[sess.username] == sess {
			delete(p.idle, sess.username)
		}
	})
}

// lockDiary waits until no other call is adding a diary entry for the account.
// Silo can send one play in two calls at once, and two profiles can share an
// account: both calls would find the film missing from the diary and log it.
// The wait leaves deadlineHeadroom, so the caller can still log the play or
// answer Silo in time.
func (p *Provider) lockDiary(ctx context.Context, username string) (unlock func(), err error) {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-deadlineHeadroom))
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := strings.ToLower(username)
	p.mu.Lock()
	lock, ok := p.diaryLocks[key]
	if !ok {
		lock = make(chan struct{}, 1)
		p.diaryLocks[key] = lock
	}
	p.mu.Unlock()
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// updated returns the credentials to persist when the site rotated the
// session cookie; nil when nothing changed.
func (s *session) updated() *pluginv1.WatchSyncCredentials {
	current := s.client.Session()
	if current == s.original || (current.Current == "" && current.Remember == "") {
		return nil
	}
	return credentials{username: s.username, session: current}.proto()
}

func (p *Provider) newClient() (*letterboxd.Client, error) {
	return letterboxd.New(letterboxd.Options{
		BaseURL:      p.baseURL,
		Throttle:     p.throttle,
		FlareSolverr: p.solver.Load(),
		Solved:       func(path string) { p.logger.Info("letterboxd page loaded through FlareSolverr", "path", path) },
	})
}

func (p *Provider) pageDeadline(ctx context.Context, started time.Time) time.Time {
	deadline := started.Add(p.pageBudget)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		if limit := ctxDeadline.Add(-deadlineHeadroom); limit.Before(deadline) {
			deadline = limit
		}
	}
	return deadline
}

// credentials is the stored form of a connection: the member's username,
// which is what list URLs use, and the session cookies. The host stores it
// encrypted in the connection's credential bundle.
type credentials struct {
	username string
	session  letterboxd.Session
}

func decodeCredentials(ctx *pluginv1.WatchSyncAuthenticatedContext) (credentials, bool) {
	stored := ctx.GetCredentials()
	username := strings.TrimSpace(stored.GetSecretAttributes()[attrUsername])
	current, remember := stored.GetAccessToken(), stored.GetRefreshToken()
	if current == remember {
		// proto stored the remember-me cookie twice; there is no session cookie.
		current = ""
	}
	if !usernamePattern.MatchString(username) || (current == "" && remember == "") {
		return credentials{}, false
	}
	return credentials{
		username: username,
		session:  letterboxd.Session{Current: current, Remember: remember},
	}, true
}

// proto builds the bundle the host persists. The access token is the session
// cookie and the refresh token the remember-me cookie. Silo refuses a bundle
// without an access token and the site sets no session cookie for a request
// carrying only the remember-me cookie, so that cookie then fills both fields.
func (c credentials) proto() *pluginv1.WatchSyncCredentials {
	access := c.session.Current
	if access == "" {
		access = c.session.Remember
	}
	return &pluginv1.WatchSyncCredentials{
		AccessToken:      access,
		RefreshToken:     c.session.Remember,
		TokenType:        tokenType,
		SecretAttributes: map[string]string{attrUsername: c.username},
	}
}

func accountProto(username string) *pluginv1.WatchSyncAccount {
	lower := strings.ToLower(username)
	return &pluginv1.WatchSyncAccount{
		ExternalSubject: lower,
		Username:        username,
		DisplayName:     username,
		ProfileUrl:      letterboxd.DefaultBaseURL + "/" + lower + "/",
	}
}

func newFault(code pluginv1.WatchSyncFaultCode, message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: code, SafeMessage: message}
}

func reconnectFault() *pluginv1.WatchSyncFault {
	return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		"The Letterboxd connection is missing its sign-in details; connect Letterboxd again.")
}

// faultFor maps any internal or Letterboxd error to a host-safe fault whose
// message never includes page contents or cookies.
func faultFor(err error) *pluginv1.WatchSyncFault {
	var rateLimit *letterboxd.RateLimitError
	switch {
	case errors.Is(err, letterboxd.ErrChallenge):
		return &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
			SafeMessage: "Letterboxd is showing a Cloudflare check; sync is paused for an hour.",
			RetryAfter:  durationpb.New(challengeBackoff),
		}
	case errors.As(err, &rateLimit):
		return &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED,
			SafeMessage: "Letterboxd is rate limiting requests.",
			RetryAfter:  durationpb.New(rateLimit.RetryAfter),
		}
	case errors.Is(err, errCookieInvalid):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			"Letterboxd does not accept this cookie; connect Letterboxd again with a new one.")
	case errors.Is(err, letterboxd.ErrForbidden):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED,
			"Letterboxd denied access to the list.")
	case errors.Is(err, letterboxd.ErrNotFound):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT,
			"The Letterboxd member or page was not found.")
	case errors.Is(err, errFilmPageMissing):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"A film on a Letterboxd list could not be read; the sync will be retried.")
	case errors.Is(err, letterboxd.ErrIncompleteList):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"The Letterboxd list changed while it was read; the sync will be retried.")
	case errors.Is(err, letterboxd.ErrUnexpectedPage):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"Letterboxd returned a page the plugin could not read; its layout may have changed.")
	case errors.Is(err, errWriteRefused):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"Letterboxd refused this change; it will be retried.")
	case errors.Is(err, errDiaryRead):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"The Letterboxd diary page for the play's date was not found; the play will be retried.")
	default:
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"Letterboxd could not be reached; the sync will be retried.")
	}
}
