// Package provider implements Silo's watch_sync_provider.v1 capability for a
// Letterboxd watchlist and ratings: movies only, both directions.
package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/hashicorp/go-hclog"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	itemKeyPrefix = "letterboxd:"

	// challengeBackoff is how long the host pauses a connection after
	// Cloudflare shows a challenge.
	challengeBackoff = time.Hour
	// deadlineHeadroom leaves time to answer before the host's RPC deadline.
	deadlineHeadroom = 30 * time.Second
)

// SettingFlareSolverr is the server-wide setting that names a FlareSolverr
// service, in its SettingFlareSolverrURL field.
const (
	SettingFlareSolverr    = "flaresolverr"
	SettingFlareSolverrURL = "url"
)

// usernamePattern is what can be a Letterboxd username. It keeps an email
// address, a pasted URL, or a dot segment out of the watchlist path.
var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Options configures a Provider.
type Options struct {
	// BaseURL overrides https://letterboxd.com (tests).
	BaseURL string
	// Throttle spaces out every request the plugin makes.
	Throttle *letterboxd.Throttle
	// Store persists the film cache; nil keeps it in memory.
	Store StateStore
	// PageBudget is how long one ListRemoteState page may spend fetching film
	// pages before it hands what it has to the host.
	PageBudget time.Duration
	Logger     hclog.Logger
	Now        func() time.Time
	// Location dates diary entries; nil uses the process's time zone (TZ).
	Location *time.Location
}

// Provider is the WatchSyncProvider server.
type Provider struct {
	pluginv1.UnimplementedWatchSyncProviderServer

	baseURL string
	// solver is the FlareSolverr service from the plugin's settings, or nil.
	solver     atomic.Pointer[letterboxd.FlareSolverr]
	throttle   *letterboxd.Throttle
	pageBudget time.Duration
	logger     hclog.Logger
	now        func() time.Time
	films      *filmCatalog
	traversals *listTraversals
	writes     *eventApplier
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
	films := newFilmCatalog(opts.Store, now, logger)
	return &Provider{
		baseURL:    opts.BaseURL,
		throttle:   opts.Throttle,
		pageBudget: budget,
		logger:     logger,
		now:        now,
		films:      films,
		traversals: newListTraversals(30*time.Minute, opts.Store, films, location, now, logger),
		writes:     newEventApplier(opts.Store, films, location, now, logger),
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

func (p *Provider) newClient() (*letterboxd.Client, error) {
	return letterboxd.New(letterboxd.Options{
		BaseURL: p.baseURL, Throttle: p.throttle, FlareSolverr: p.solver.Load(),
		Solved: func(path string) { p.logger.Info("letterboxd page loaded through FlareSolverr", "path", path) },
	})
}

// ExchangeAPIKey connects an account: the connection config carries the
// username, the API-key field carries the browser's remember-me cookie. The
// site's sign-in page sits behind a Cloudflare challenge, so a new connection
// never goes through it.
func (p *Provider) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	invalid := func(message string) (*pluginv1.WatchSyncCredentialResponse, error) {
		return &pluginv1.WatchSyncCredentialResponse{Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, message)}, nil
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
	creds, err := p.connectWithCookie(ctx, username, cookie)
	if err != nil {
		p.logger.Warn("letterboxd connection failed", "error", err)
		return &pluginv1.WatchSyncCredentialResponse{Fault: faultFor(err)}, nil
	}
	p.logger.Info("letterboxd account connected", "username", creds.username)
	return &pluginv1.WatchSyncCredentialResponse{Credentials: creds.proto(), Account: accountProto(creds.username)}, nil
}

// connectWithCookie accepts a cookie only if the site says it is signed in as
// this username. Reads go to the typed username's list while writes go to the
// cookie owner's, so a mismatch would make films added in Silo look removed
// from the list that is read.
func (p *Provider) connectWithCookie(ctx context.Context, username, cookie string) (credentials, error) {
	client, err := p.newClient()
	if err != nil {
		return credentials{}, err
	}
	client.SetSession(letterboxd.Session{Remember: cookie})
	owner, err := client.IsSignedInAs(ctx, username)
	if err != nil {
		return credentials{}, err
	}
	if !owner {
		return credentials{}, errCookieNotOwner
	}
	return credentials{username: username, session: client.Session()}, nil
}

// RefreshCredentials returns what the connection has: a cookie has nothing to
// renew with, and a dead one shows when a read or write is refused.
func (p *Provider) RefreshCredentials(_ context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	stored, ok := credentialsFromContext(req.GetContext())
	if !ok {
		return &pluginv1.WatchSyncCredentialResponse{Fault: reconnectFault()}, nil
	}
	return &pluginv1.WatchSyncCredentialResponse{Credentials: stored.proto(), Account: accountProto(stored.username)}, nil
}

// GetAccount reports the connected member from the stored credentials.
func (p *Provider) GetAccount(_ context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	creds, ok := credentialsFromContext(req.GetContext())
	if !ok {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: reconnectFault()}, nil
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: accountProto(creds.username)}, nil
}

// session is one RPC's signed-in client for a connection.
type session struct {
	client   *letterboxd.Client
	creds    credentials
	original letterboxd.Session
}

func (p *Provider) openSession(authCtx *pluginv1.WatchSyncAuthenticatedContext) (*session, *pluginv1.WatchSyncFault) {
	creds, ok := credentialsFromContext(authCtx)
	if !ok {
		return nil, reconnectFault()
	}
	client, err := p.newClient()
	if err != nil {
		return nil, faultFor(err)
	}
	client.SetSession(creds.session)
	return &session{client: client, creds: creds, original: creds.session}, nil
}

// updated returns the credentials to persist when the site rotated the
// session cookie; nil when nothing changed.
func (s *session) updated() *pluginv1.WatchSyncCredentials {
	current := s.client.Session()
	if current == s.original || (current.Current == "" && current.Remember == "") {
		return nil
	}
	creds := s.creds
	creds.session = current
	return creds.proto()
}

// ListRemoteState returns the watchlist, ratings, or diary over one or more
// budgeted host pages.
func (p *Provider) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	kind, ok := listKind(req.GetStateKinds())
	if !ok {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"Letterboxd sync provides the watchlist, ratings, and diary, one at a time.")}, nil
	}
	sess, fault := p.openSession(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}

	step, err := p.traversals.step(ctx, traversalRequest{
		username:  sess.creds.username,
		kind:      kind,
		pageToken: req.GetPageToken(),
		cursor:    req.GetCursor(),
		deadline:  p.pageDeadline(ctx, p.now()),
		client:    sess.client,
	})
	if errors.Is(err, errTraversalExpired) {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"The Letterboxd "+kind.String()+" read expired before Silo finished it; the next sync starts over.")}, nil
	}
	if err != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: faultFor(err), UpdatedCredentials: sess.updated()}, nil
	}
	return &pluginv1.WatchSyncListRemoteStateResponse{
		Items:              step.items,
		CompleteSnapshot:   step.completeSnapshot,
		NextPageToken:      step.nextPageToken,
		NextCursor:         step.nextCursor,
		UpdatedCredentials: sess.updated(),
		Warnings:           step.warnings,
	}, nil
}

// ApplyEvents changes the Letterboxd watchlist, ratings, and diary.
func (p *Provider) ApplyEvents(ctx context.Context, req *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	sess, fault := p.openSession(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	results, batchFault := p.writes.applyBatch(ctx, writeBatch{
		username: sess.creds.username,
		client:   sess.client,
		// A host without connection settings sends none, which is the
		// default: off.
		logPlays: req.GetContext().GetConnectionSettings()[SettingLogPlays] == "true",
		events:   req.GetEvents(),
	})
	if batchFault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: batchFault, UpdatedCredentials: sess.updated()}, nil
	}
	return &pluginv1.WatchSyncApplyEventsResponse{Results: results, UpdatedCredentials: sess.updated()}, nil
}

var (
	// errCookieInvalid is a cookie connection the site no longer accepts.
	errCookieInvalid = fmt.Errorf("letterboxd did not accept the cookie: %w", letterboxd.ErrSignedOut)
	// errCookieNotOwner is a new cookie that is dead or another member's.
	errCookieNotOwner = errors.New("the cookie is not signed in as this username")
)

func (p *Provider) pageDeadline(ctx context.Context, started time.Time) time.Time {
	deadline := started.Add(p.pageBudget)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		if limit := ctxDeadline.Add(-deadlineHeadroom); limit.Before(deadline) {
			deadline = limit
		}
	}
	return deadline
}

// listKind is the one list a ListRemoteState request asks for.
func listKind(kinds []pluginv1.WatchSyncRemoteStateKind) (letterboxd.ListKind, bool) {
	if len(kinds) != 1 {
		return 0, false
	}
	switch kinds[0] {
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHLIST:
		return letterboxd.ListWatchlist, true
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_RATING:
		return letterboxd.ListRatings, true
	case pluginv1.WatchSyncRemoteStateKind_WATCH_SYNC_REMOTE_STATE_KIND_WATCHED:
		return letterboxd.ListDiary, true
	default:
		return 0, false
	}
}

func newFault(code pluginv1.WatchSyncFaultCode, message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: code, SafeMessage: message}
}

func reconnectFault() *pluginv1.WatchSyncFault {
	return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		"The Letterboxd connection is missing its sign-in details; connect Letterboxd again.")
}

// faultFor maps an error to a fault whose message is safe to show: it never
// includes page contents or cookies.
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
	case errors.Is(err, errCookieNotOwner):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			"That cookie is not signed in as this Letterboxd username. Check the username and copy the cookie again.")
	case errors.Is(err, errCookieInvalid):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			"Letterboxd does not accept this cookie; connect Letterboxd again with a new one.")
	case errors.Is(err, letterboxd.ErrSignedOut):
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			"Could not stay signed in to Letterboxd; connect Letterboxd again.")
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
	default:
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY,
			"Letterboxd could not be reached; the sync will be retried.")
	}
}
