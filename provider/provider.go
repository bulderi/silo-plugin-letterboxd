// Package provider implements Silo's watch_sync_provider.v1 capability for a
// Letterboxd watchlist, ratings, and diary: movies only, both directions.
package provider

import (
	"context"
	"errors"
	"fmt"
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

	pageBudget time.Duration
	now        func() time.Time
	sessions   *sessions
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
		pageBudget: budget,
		now:        now,
		sessions:   newSessions(opts.BaseURL, opts.Throttle, logger),
		traversals: newListTraversals(30*time.Minute, opts.Store, films, location, now, logger),
		writes:     newEventApplier(opts.Store, films, location, now, logger),
	}
}

// Configure applies the plugin's server-wide settings, which Silo sends when
// the plugin starts and restarts it to change.
func (p *Provider) Configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	p.sessions.configure(entries)
	return nil
}

// ExchangeAPIKey connects an account: the connection config carries the
// username, the API-key field carries the browser's remember-me cookie. The
// site's sign-in page sits behind a Cloudflare challenge, so a new connection
// never goes through it.
func (p *Provider) ExchangeAPIKey(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	return p.sessions.connect(ctx, req), nil
}

// RefreshCredentials returns what the connection has: a cookie has nothing to
// renew with, and a dead one shows when a read or write is refused.
func (p *Provider) RefreshCredentials(_ context.Context, req *pluginv1.WatchSyncRefreshCredentialsRequest) (*pluginv1.WatchSyncCredentialResponse, error) {
	return p.sessions.refresh(req.GetContext()), nil
}

// GetAccount reports the connected member from the stored credentials.
func (p *Provider) GetAccount(_ context.Context, req *pluginv1.WatchSyncGetAccountRequest) (*pluginv1.WatchSyncGetAccountResponse, error) {
	return p.sessions.account(req.GetContext()), nil
}

// ListRemoteState returns the watchlist, ratings, or diary over one or more
// budgeted host pages.
func (p *Provider) ListRemoteState(ctx context.Context, req *pluginv1.WatchSyncListRemoteStateRequest) (*pluginv1.WatchSyncListRemoteStateResponse, error) {
	kind, ok := listKind(req.GetStateKinds())
	if !ok {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST,
			"Letterboxd sync provides the watchlist, ratings, and diary, one at a time.")}, nil
	}
	sess, fault := p.sessions.open(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncListRemoteStateResponse{Fault: fault}, nil
	}

	step, err := p.traversals.step(ctx, traversalRequest{
		username:  sess.username,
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
	sess, fault := p.sessions.open(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncApplyEventsResponse{Fault: fault}, nil
	}
	results, batchFault := p.writes.applyBatch(ctx, writeBatch{
		username: sess.username,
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

// errCookieInvalid is a cookie connection the site no longer accepts.
var errCookieInvalid = fmt.Errorf("letterboxd did not accept the cookie: %w", letterboxd.ErrSignedOut)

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
