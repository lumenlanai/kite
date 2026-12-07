package notify

import (
	"errors"
	"net/http"

	"github.com/go-sql-driver/mysql"
)

// RequestError carries the stable HTTP status and notification error code.
type RequestError struct {
	Status int
	Code   string
}

func (e *RequestError) Error() string { return e.Code }

func Unavailable() error {
	return &RequestError{http.StatusServiceUnavailable, "notify.unavailable"}
}

func RetryableTransaction(err error) bool {
	var failure *mysql.MySQLError
	return errors.As(err, &failure) && (failure.Number == 1213 || failure.Number == 1205)
}
