package provider

import (
	"context"
	"regexp"
	"strings"
	"sync/atomic"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/hashicorp/go-hclog"

	"github.com/bulderi/silo-plugin-letterboxd/letterboxd"
)

const (
	// ConnectionUsernameKey is the flattened connection-config field the host
	// passes to ExchangeAPIKey: config key "account", field "username".
	ConnectionUsernameKey = "account.username"

	// SettingFlareSolverr is the server-wide setting that names a FlareSolverr
	// service, in its SettingFlareSolverrURL field.
	SettingFlareSolverr    = "flaresolverr"
	SettingFlareSolverrURL = "url"

	attrUsername = "username"
	tokenType    = "letterboxd-session"
)

// usernamePattern is what can be a Letterboxd username. It keeps an email
// address, a pasted URL, or a dot segment out of the watchlist path.
var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// sessions owns connection authentication, credential protobuf encoding,
// FlareSolverr configuration, Letterboxd client creation, and cookie rotation.
type sessions struct {
	baseURL string
	// solver is the FlareSolverr service from the plugin's settings, or nil.
	solver   atomic.Pointer[letterboxd.FlareSolverr]
	throttle *letterboxd.Throttle
	logger   hclog.Logger
}

func newSessions(baseURL string, throttle *letterboxd.Throttle, logger hclog.Logger) *sessions {
	return &sessions{baseURL: baseURL, throttle: throttle, logger: logger}
}

// configure applies the plugin's server-wide settings, which Silo sends when
// the plugin starts and restarts it to change.
func (s *sessions) configure(entries []*pluginv1.ConfigEntry) {
	var raw string
	for _, entry := range entries {
		if entry.GetKey() == SettingFlareSolverr {
			raw, _ = entry.GetValue().AsMap()[SettingFlareSolverrURL].(string)
		}
	}
	s.solver.Store(nil)
	if raw == "" {
		return
	}
	solver, err := letterboxd.NewFlareSolverr(raw)
	if err != nil {
		// A failed start would stop every sync, not just challenged pages.
		s.logger.Warn("FlareSolverr setting ignored", "error", err)
		return
	}
	s.solver.Store(solver)
	s.logger.Info("letterboxd challenges go through FlareSolverr")
}

// connect validates a username and remember-me cookie, verifies with
// Letterboxd that the cookie belongs to that username, and returns the
// credential bundle and account description to store.
func (s *sessions) connect(ctx context.Context, req *pluginv1.WatchSyncExchangeAPIKeyRequest) *pluginv1.WatchSyncCredentialResponse {
	invalid := func(message string) *pluginv1.WatchSyncCredentialResponse {
		return &pluginv1.WatchSyncCredentialResponse{
			Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, message),
		}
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
	client, err := s.newClient()
	if err != nil {
		s.logger.Warn("letterboxd connection failed", "error", err)
		return &pluginv1.WatchSyncCredentialResponse{Fault: faultFor(err)}
	}
	// Accept a cookie only if the site says it is signed in as this username.
	// Reads go to the typed username's list while writes go to the cookie
	// owner's, so a mismatch would make films added in Silo look removed from
	// the list that is read.
	client.SetSession(letterboxd.Session{Remember: cookie})
	owner, err := client.IsSignedInAs(ctx, username)
	if err != nil {
		s.logger.Warn("letterboxd connection failed", "error", err)
		return &pluginv1.WatchSyncCredentialResponse{Fault: faultFor(err)}
	}
	if !owner {
		s.logger.Warn("letterboxd connection failed", "error", "the cookie is not signed in as this username")
		return &pluginv1.WatchSyncCredentialResponse{
			Fault: newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
				"That cookie is not signed in as this Letterboxd username. Check the username and copy the cookie again."),
		}
	}
	creds := credentials{username: username, session: client.Session()}
	s.logger.Info("letterboxd account connected", "username", creds.username)
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: creds.proto(),
		Account:     accountProto(creds.username),
	}
}

// refresh returns what the connection has: a cookie has nothing to renew with,
// and a dead one shows when a read or write is refused.
func (s *sessions) refresh(authCtx *pluginv1.WatchSyncAuthenticatedContext) *pluginv1.WatchSyncCredentialResponse {
	stored, ok := decodeCredentials(authCtx)
	if !ok {
		return &pluginv1.WatchSyncCredentialResponse{Fault: reconnectFault()}
	}
	return &pluginv1.WatchSyncCredentialResponse{
		Credentials: stored.proto(),
		Account:     accountProto(stored.username),
	}
}

// account reports the connected member from the stored credentials.
func (s *sessions) account(authCtx *pluginv1.WatchSyncAuthenticatedContext) *pluginv1.WatchSyncGetAccountResponse {
	creds, ok := decodeCredentials(authCtx)
	if !ok {
		return &pluginv1.WatchSyncGetAccountResponse{Fault: reconnectFault()}
	}
	return &pluginv1.WatchSyncGetAccountResponse{Account: accountProto(creds.username)}
}

// session is one RPC's signed-in client for a connection.
type session struct {
	username string
	client   *letterboxd.Client
	original letterboxd.Session
}

// open builds a signed-in Letterboxd client for one RPC from the host's
// credential bundle.
func (s *sessions) open(authCtx *pluginv1.WatchSyncAuthenticatedContext) (*session, *pluginv1.WatchSyncFault) {
	creds, ok := decodeCredentials(authCtx)
	if !ok {
		return nil, reconnectFault()
	}
	client, err := s.newClient()
	if err != nil {
		return nil, faultFor(err)
	}
	client.SetSession(creds.session)
	return &session{username: creds.username, client: client, original: creds.session}, nil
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

func (s *sessions) newClient() (*letterboxd.Client, error) {
	return letterboxd.New(letterboxd.Options{
		BaseURL: s.baseURL, Throttle: s.throttle, FlareSolverr: s.solver.Load(),
		Solved: func(path string) { s.logger.Info("letterboxd page loaded through FlareSolverr", "path", path) },
	})
}

// credentials is the stored form of a connection: the member's username,
// which is what list URLs use, and the session cookies. The host stores it
// encrypted in the connection's credential bundle.
type credentials struct {
	username string
	session  letterboxd.Session
}

// decodeCredentials reads the stored credential bundle. ok is false when the
// bundle is missing the username or the cookies, which means the connection
// predates the plugin or was damaged; the user has to reconnect.
func decodeCredentials(ctx *pluginv1.WatchSyncAuthenticatedContext) (credentials, bool) {
	stored := ctx.GetCredentials()
	attrs := stored.GetSecretAttributes()
	username := strings.TrimSpace(attrs[attrUsername])
	current, remember := stored.GetAccessToken(), stored.GetRefreshToken()
	if current == remember {
		// proto stored the remember-me cookie twice; there is no session cookie.
		current = ""
	}
	if username == "" || (current == "" && remember == "") {
		return credentials{}, false
	}
	return credentials{
		username: username,
		session: letterboxd.Session{
			Current:  current,
			Remember: remember,
		},
	}, true
}

// proto builds the bundle the host persists. The access token is the session
// cookie and the refresh token the remember-me cookie. Silo refuses a bundle
// without an access token and the site sets no session cookie for a request
// carrying only the remember-me cookie, so that cookie then fills both fields.
func (c credentials) proto() *pluginv1.WatchSyncCredentials {
	attrs := map[string]string{attrUsername: c.username}
	access := c.session.Current
	if access == "" {
		access = c.session.Remember
	}
	return &pluginv1.WatchSyncCredentials{
		AccessToken:      access,
		RefreshToken:     c.session.Remember,
		TokenType:        tokenType,
		SecretAttributes: attrs,
	}
}

func accountProto(username string) *pluginv1.WatchSyncAccount {
	return &pluginv1.WatchSyncAccount{
		ExternalSubject: strings.ToLower(username),
		Username:        username,
		DisplayName:     username,
		ProfileUrl:      letterboxd.DefaultBaseURL + "/" + strings.ToLower(username) + "/",
	}
}

func reconnectFault() *pluginv1.WatchSyncFault {
	return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
		"The Letterboxd connection is missing its sign-in details; connect Letterboxd again.")
}
