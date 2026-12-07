package modelrun

import (
	"errors"
	"regexp"
	"sync"
	"time"
)

// A plan that is used up stays used up for hours, and a CLI can take a minute
// to give up on it: later calls in this process skip the route for a while.
const usedUpFor = 15 * time.Minute

var (
	usedUp       sync.Map // route -> time it may be tried again
	quotaPattern = regexp.MustCompile(`(?i)limit exhausted|usage limit|quota|insufficient (balance|credits)`)
	// A limit that lifts by itself in minutes is a throttle, whatever it calls itself.
	momentaryPattern = regexp.MustCompile(`(?i)per (minute|second)|\b[rt]pm\b|(retry|resets?)( again)? (after|in) \d+(\.\d+)? ?(ms|s|sec|secs|seconds?|m|min|mins|minutes?)\b`)
)

// NoteFailure records a route whose plan is used up. A momentary throttle
// does not count.
func NoteFailure(r Route, err error) {
	var f *Failure
	if errors.As(err, &f) && (f.Status == 402 || f.Kind == "capacity" && quotaPattern.MatchString(f.Message) && !momentaryPattern.MatchString(f.Message)) {
		usedUp.Store(r.key(), time.Now().Add(usedUpFor))
	}
}

// UsedUp reports whether a route's plan was found used up a short while ago.
func UsedUp(r Route) bool {
	until, ok := usedUp.Load(r.key())
	return ok && time.Now().Before(until.(time.Time))
}

// key names everything Same compares.
func (r Route) key() [5]string {
	return [5]string{r.Runner, r.Provider, r.Model, r.Effort, r.Profile}
}
