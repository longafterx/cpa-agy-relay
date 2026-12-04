package agy

import "errors"

// Error codes CLIProxyAPI's routing and cooldown pipeline recognizes (pluginabi.ErrorCode*).
const (
	// errorCodeRequestScoped marks a failure caused by the request itself: no cooldown, no credential rotation.
	CodeRequestScoped = "request_scoped"
	// errorCodeModelNotFound cools only the requested model as unsupported.
	errorCodeModelNotFound = "model_not_found"
)

type Error struct {
	Code              string
	Message           string
	HTTPStatus        int
	Retryable         bool
	RetryAfterSeconds int
}

func (e *Error) Error() string { return e.Message }

func AsError(err error) *Error {
	if err == nil {
		return &Error{Code: "plugin_error", Message: "unknown error", HTTPStatus: 500}
	}
	var pe *Error
	if errors.As(err, &pe) {
		return pe
	}
	return &Error{Code: "plugin_error", Message: err.Error(), HTTPStatus: 500}
}

func NewError(code, message string, status int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status}
}

func newRetryableError(code, message string, status int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status, Retryable: true}
}
