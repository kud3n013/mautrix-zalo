package zalolib

import (
	"errors"
	"fmt"
)

var (
	// ErrProtocolUnavailable means a chat operation has no wire format in the
	// open zalo-for-linux tree. Callers must fail closed and must not invent
	// a request.
	ErrProtocolUnavailable = errors.New("zalo: protocol unavailable")

	// ErrUnsupported means the operation is out of scope for this package
	// even where the desktop tree shows a neighboring feature (calls, media
	// upload, recall retention, BinNet encode).
	ErrUnsupported = errors.New("zalo: unsupported")

	// ErrInvalid means a value failed a check the desktop source actually
	// performs, or a check that refuses float-rounded message ids.
	ErrInvalid = errors.New("zalo: invalid")

	// ErrNotFound means the persistence store has no record for the account.
	ErrNotFound = errors.New("zalo: not found")

	// ErrCookieDerivedKey means a bridge store was keyed with SessionKey.
	// The desktop cache does that; the bridge store must not.
	ErrCookieDerivedKey = errors.New("zalo: store key must not be derived from zpw_sek")

	// ErrRecallPlaceholder means the body is the desktop's already-recalled
	// stand-in, not original content.
	ErrRecallPlaceholder = errors.New("zalo: recall placeholder")
)

// OpError is a failed zalolib operation. Unwrap yields ErrProtocolUnavailable,
// ErrUnsupported, or another sentinel.
type OpError struct {
	Op  string
	Err error
}

func (e *OpError) Error() string {
	if e == nil {
		return "zalo: <nil>"
	}
	return "zalo: " + e.Op + ": " + e.Err.Error()
}

func (e *OpError) Unwrap() error { return e.Err }

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

func protocolUnavailable(op string) error {
	return &OpError{Op: op, Err: ErrProtocolUnavailable}
}

func unsupported(op string) error {
	return &OpError{Op: op, Err: ErrUnsupported}
}
