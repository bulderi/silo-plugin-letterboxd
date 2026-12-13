package letterboxd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// solverTimeout is how long FlareSolverr may spend on one page when the
// context sets no earlier deadline.
const solverTimeout = 60 * time.Second

// FlareSolverr loads pages in a real browser through a FlareSolverr service
// (https://github.com/FlareSolverr/FlareSolverr). It is for a server whose IP
// address Cloudflare keeps challenging, and only when the plugin's settings
// name one. The browser is signed out: a request carries none of the member's
// cookies.
type FlareSolverr struct {
	endpoint string
	http     *http.Client
}

// NewFlareSolverr takes the service's address, such as
// http://flaresolverr:8191, with or without its /v1 endpoint path.
func NewFlareSolverr(raw string) (*FlareSolverr, error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimRight(raw, "/"), "/v1"))
	// The error leaves out the address, which may carry a password.
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("FlareSolverr URL is not an http(s) address")
	}
	base := *u
	// The service gets at most solverTimeout per page; the rest is for its answer,
	// so a service that hangs cannot stall a call that has no deadline.
	hc := &http.Client{
		Timeout: solverTimeout + 15*time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("flaresolverr stopped after %d redirects", maxRedirects)
			}
			if !sameOrigin(&base, req.URL) {
				return errors.New("flaresolverr redirected to another site")
			}
			return nil
		},
	}
	return &FlareSolverr{endpoint: u.String() + "/v1", http: hc}, nil
}

type solverAnswer struct {
	Status   string `json:"status"`
	Message  string `json:"message"`
	Solution struct {
		URL      string `json:"url"`
		Status   int    `json:"status"`
		Response string `json:"response"`
	} `json:"solution"`
}

// get loads pageURL and returns the page's status, final URL, and markup.
func (f *FlareSolverr) get(ctx context.Context, pageURL string) (int, *url.URL, []byte, error) {
	timeout := solverTimeout
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < timeout {
		timeout = time.Until(deadline)
	}
	if timeout <= 0 {
		return 0, nil, nil, context.DeadlineExceeded
	}
	payload, err := json.Marshal(map[string]any{
		"cmd": "request.get", "url": pageURL, "maxTimeout": timeout.Milliseconds(),
	})
	if err != nil {
		return 0, nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, errors.New("flaresolverr request could not be built")
	}
	req.Header.Set("content-type", "application/json")
	resp, err := f.http.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, nil, nil, ctxErr
		}
		// Unwrap *url.Error so f.endpoint (which may carry credentials or a
		// secret path prefix) never appears in logs or returned errors.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return 0, nil, nil, fmt.Errorf("flaresolverr: %w", urlErr.Err)
		}
		return 0, nil, nil, fmt.Errorf("flaresolverr: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The markup arrives escaped inside JSON, so allow for some growth.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*maxBodyBytes+1))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("read flaresolverr answer: %w", err)
	}
	if len(raw) > 2*maxBodyBytes {
		return 0, nil, nil, errors.New("flaresolverr answer exceeded size limit")
	}
	var answer solverAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return 0, nil, nil, fmt.Errorf("flaresolverr answered %d without JSON", resp.StatusCode)
	}
	if answer.Status != "ok" {
		return 0, nil, nil, fmt.Errorf("flaresolverr: %s", answer.Message)
	}
	if len(answer.Solution.Response) > maxBodyBytes {
		return 0, nil, nil, errors.New("flaresolverr page exceeded size limit")
	}
	final, err := url.Parse(answer.Solution.URL)
	if err != nil {
		return 0, nil, nil, errors.New("flaresolverr answered without a page URL")
	}
	return answer.Solution.Status, final, []byte(answer.Solution.Response), nil
}

// getPage is get for a page that reads the same signed out, such as a
// public list or a film page. When Cloudflare challenges the client and a
// FlareSolverr service is set, the page is loaded through it instead.
func (c *Client) getPage(ctx context.Context, path string, follow bool) (response, error) {
	resp, err := c.get(ctx, path, follow)
	if c.solver == nil || !errors.Is(err, ErrChallenge) {
		return resp, err
	}
	return c.solve(ctx, path, follow)
}

// solve loads a page through FlareSolverr and maps the answer through the
// same origin, challenge, rate-limit, and status pipeline as direct requests.
func (c *Client) solve(ctx context.Context, path string, follow bool) (response, error) {
	if err := c.throttle.wait(ctx); err != nil {
		return response{}, err
	}
	status, final, body, err := c.solver.get(ctx, c.abs(path))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return response{}, ctxErr
		}
		// The challenge still stands, so the caller backs off as it would
		// without FlareSolverr.
		return response{}, fmt.Errorf("%w; FlareSolverr failed: %w", ErrChallenge, err)
	}
	// The browser follows redirects; the client follows them only when asked
	// and never off the site.
	if !sameOrigin(c.base, final) {
		return response{}, errors.New("letterboxd redirected to another site")
	}
	if !follow && final.EscapedPath() != path && final.Path != path {
		return response{}, &StatusError{Method: http.MethodGet, Path: path, Status: http.StatusFound}
	}
	raw, err := classifyResponse(status, body, final.Path, "", false)
	if err != nil {
		return response{}, err
	}
	resp, err := checkStatus(http.MethodGet, path, raw, ErrForbidden, false)
	if err == nil && c.solved != nil {
		c.solved(path)
	}
	return resp, err
}
