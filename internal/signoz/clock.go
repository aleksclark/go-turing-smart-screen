package signoz

import "time"

// Clock provides the current time. Tests inject a frozen or stepped clock.
type Clock interface {
	Now() time.Time
}

// SystemClock uses the real wall clock.
type SystemClock struct{}

// Now returns the current time.
func (SystemClock) Now() time.Time { return time.Now() }

// FrozenClock always returns T.
type FrozenClock struct {
	T time.Time
}

// Now returns the frozen time.
func (c FrozenClock) Now() time.Time { return c.T }

// SteppedClock is a mutable clock for tests.
type SteppedClock struct {
	T time.Time
}

// Now returns the current stepped time.
func (c *SteppedClock) Now() time.Time { return c.T }

// Advance moves the clock forward by d.
func (c *SteppedClock) Advance(d time.Duration) { c.T = c.T.Add(d) }
