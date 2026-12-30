// Package instant is a time as the store keeps it: in UTC, to the second.
//
// Every TIMESTAMPTZ column reads and writes through these types, so a writer
// that hands one a time with a fraction still stores whole seconds. A keyset
// cursor read back at second precision then matches the row it came from.
package instant

import (
	"database/sql/driver"
	"fmt"
	"time"
)

// Instant is a time a TIMESTAMPTZ column holds.
type Instant struct{ time.Time }

// Of is t as the store keeps it.
func Of(t time.Time) Instant {
	return Instant{t.UTC().Truncate(time.Second)}
}

// Value is the time in UTC, truncated to the second.
func (i Instant) Value() (driver.Value, error) {
	return i.UTC().Truncate(time.Second), nil
}

// Scan reads a time the database sent.
func (i *Instant) Scan(src any) error {
	t, ok := src.(time.Time)
	if !ok {
		return fmt.Errorf("an instant reads a time, not %T", src)
	}
	i.Time = t.UTC()
	return nil
}

// Null is an Instant a column may hold as NULL. Its fields are sql.NullTime's.
type Null struct {
	Time  time.Time
	Valid bool
}

// NullOf is t as a column that may be NULL holds it.
func NullOf(t time.Time) Null {
	return Null{Time: t.UTC().Truncate(time.Second), Valid: true}
}

// Value is NULL, or the time in UTC truncated to the second.
func (n Null) Value() (driver.Value, error) {
	if !n.Valid {
		return nil, nil
	}
	return n.Time.UTC().Truncate(time.Second), nil
}

// Scan reads NULL or a time the database sent.
func (n *Null) Scan(src any) error {
	if src == nil {
		*n = Null{}
		return nil
	}
	t, ok := src.(time.Time)
	if !ok {
		return fmt.Errorf("an instant reads a time, not %T", src)
	}
	*n = Null{Time: t.UTC(), Valid: true}
	return nil
}
