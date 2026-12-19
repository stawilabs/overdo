package repository

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	pgUniqueViolation = "23505"
	columnUserID      = "user_id"
)

// IsNotFound reports whether err means the row does not exist.
func IsNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// IsUniqueViolation reports whether err is a unique-constraint violation.
func IsUniqueViolation(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation
}

// IsUniqueViolationOn reports whether err violates the named unique constraint
// or index, so callers can tell one unique index from another.
func IsUniqueViolationOn(err error, constraint string) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == constraint
	}
	return IsUniqueViolation(err) && strings.Contains(err.Error(), constraint)
}

// ErrConflict means a conditional write lost to a concurrent writer.
var ErrConflict = errors.New("repository: concurrent modification")

// ErrLeaseLost means a write needed a lease or claim that has passed to someone
// else. It is an ErrConflict.
var ErrLeaseLost = fmt.Errorf("%w: the lease was lost", ErrConflict)
