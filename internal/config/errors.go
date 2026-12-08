package config

// A validation error carries only a constant reason and the parameter name for
// diagnostics. Its wrapped error remains available to normal error inspection;
// no parameter value or arbitrary Error() string is offered to logging.
type validationError struct {
	parameter string
	code      string
	cause     error
}

func parameterError(parameter, code string, cause error) error {
	return &validationError{parameter: parameter, code: code, cause: cause}
}
func (e *validationError) Error() string               { return e.cause.Error() }
func (e *validationError) Unwrap() error               { return e.cause }
func (e *validationError) DiagnosticCode() string      { return e.code }
func (e *validationError) DiagnosticParameter() string { return e.parameter }
