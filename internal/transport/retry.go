package transport

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RetryAfterError preserves the server's earliest permitted retry across
// wrapped errors. No response headers or peer text are logged.
type RetryAfterError struct {
	Err       error
	NotBefore time.Time
}

func (e *RetryAfterError) Error() string { return e.Err.Error() }
func (e *RetryAfterError) Unwrap() error { return e.Err }

// WithRetryAfter accepts HTTP dates and nonnegative delay-seconds.
func WithRetryAfter(err error, header string) error {
	value := strings.TrimSpace(header)
	if value == "" {
		return err
	}
	if date, parseErr := http.ParseTime(value); parseErr == nil {
		return &RetryAfterError{Err: err, NotBefore: date}
	}
	if strings.Trim(value, "0123456789") != "" {
		return err
	}
	seconds, parseErr := strconv.ParseUint(value, 10, 64)
	if parseErr != nil || seconds > uint64(math.MaxInt64/int64(time.Second)) {
		// An unrepresentable hint must not stall recovery indefinitely.
		return err
	}
	delay := time.Duration(seconds) * time.Second
	return &RetryAfterError{Err: err, NotBefore: time.Now().Add(delay)}
}
