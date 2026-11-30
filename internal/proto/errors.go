package proto

import "fmt"

// Code is a machine-readable error category. Codes are stable across protocol
// versions; new codes may be added and receivers treat unknown codes as
// CodeInternal.
type Code string

const (
	CodeBadRequest      Code = "bad_request"      // malformed frame or invalid arguments
	CodeUnsupported     Code = "unsupported"      // unknown method or feature
	CodeVersionMismatch Code = "version_mismatch" // no common protocol version
	CodeUnauthorized    Code = "unauthorized"     // handshake or permission failure
	CodeNotFound        Code = "not_found"        // node, job, file or handle does not exist
	CodeDenied          Code = "denied"           // refused by node policy (e.g. elevation off)
	CodeTimeout         Code = "timeout"
	CodeCancelled       Code = "cancelled"
	CodeUnavailable     Code = "unavailable" // node offline or busy; safe to retry
	CodeInternal        Code = "internal"
)

// Error is the error carried by a KindError frame. It also implements the Go
// error interface so it can be returned and matched with errors.As.
type Error struct {
	Code      Code   `json:"code"`
	Message   string `json:"msg,omitempty"`
	Retryable bool   `json:"retry,omitempty"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return string(e.Code)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Errorf builds an Error with a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}
