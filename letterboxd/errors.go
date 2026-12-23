package letterboxd

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
)

// maxSolverMessage is how much of FlareSolverr's own error message an error
// repeats, enough for "Error solving the challenge. Timeout after 60.0 seconds."
const maxSolverMessage = 200

// transportError is a failed HTTP exchange. Its text leaves out what the
// server sent: the HTTP libraries quote what they cannot parse, which can be a
// Set-Cookie header with the session cookie, and errors end up in the log.
type transportError struct {
	text string
	err  error
}

func (e *transportError) Error() string { return e.text }
func (e *transportError) Unwrap() error { return e.err }

// safeTransportError describes err in words the server had no part in.
func safeTransportError(err error) error {
	// The URL a *url.Error adds may carry a FlareSolverr password or secret path.
	var urlErr *url.Error
	for errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	for _, own := range []error{
		errTooManyRedirects, errCrossOriginTarget, errBodyLimit,
		errSolverTooManyRedirects, errSolverCrossOrigin, errSolverAnswerLimit,
	} {
		if errors.Is(err, own) {
			return own
		}
	}
	var (
		netErr      net.Error
		opErr       *net.OpError
		invalidCert x509.CertificateInvalidError
		unknownCA   x509.UnknownAuthorityError
		wrongHost   x509.HostnameError
	)
	text := ""
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		text = "timed out"
	case errors.As(err, &opErr):
		text = opErr.Error()
	case errors.As(err, &invalidCert), errors.As(err, &unknownCA), errors.As(err, &wrongHost):
		text = "the server's TLS certificate could not be verified"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		text = "the server closed the connection"
	default:
		text = fmt.Sprintf("the answer was not valid HTTP (%T)", err)
	}
	return &transportError{text: text, err: err}
}
