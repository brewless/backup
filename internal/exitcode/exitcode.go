// Package exitcode holds the exit codes of the contract ("The image and its commands").
package exitcode

const (
	OK      = 0 // success
	Partial = 2 // at least one item failed
	Failed  = 3 // the run failed
	Refused = 4 // overlap guard, bad plan, version too new, expired request
	Config  = 5 // missing variable or secret
)

// Error carries an exit code through the call stack.
type Error struct {
	Code int
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// With wraps err with an exit code.
func With(code int, err error) error { return &Error{Code: code, Err: err} }
