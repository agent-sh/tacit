package modelrun

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A plan that is used up stays used up for hours, and a CLI can take a minute
// to give up on it: later calls in this process skip the route for a while.
const usedUpFor = 15 * time.Minute

var (
	usedUp       sync.Map // route -> time it may be tried again
	quotaPattern = regexp.MustCompile(`(?i)limit exhausted|usage limit|quota|insufficient (balance|credits)`)
	ratePattern  = regexp.MustCompile(`(?i)per (minute|second)|\b[rt]pm\b`)
	retryPattern = regexp.MustCompile(`(?i)(?:retry|resets?)(?: again)? (?:after|in) (\d+(?:\.\d+)?) ?(ms|milliseconds?|s|secs?|seconds?|m|mins?|minutes?)\b`)
)

// NoteFailure records a route whose plan is used up. A momentary throttle
// does not count.
func NoteFailure(r Route, err error) {
	var f *Failure
	if errors.As(err, &f) && (f.Status == 402 || f.Kind == "capacity" && quotaPattern.MatchString(f.Message) && !momentary(f.Message)) {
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

// momentary reports a limit that lifts by itself sooner than a route would be
// skipped: a throttle, whatever it calls itself.
func momentary(message string) bool {
	if ratePattern.MatchString(message) {
		return true
	}
	m := retryPattern.FindStringSubmatch(message)
	if m == nil {
		return false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	unit := time.Second
	switch u := strings.ToLower(m[2]); {
	case u == "ms" || strings.HasPrefix(u, "milli"):
		unit = time.Millisecond
	case strings.HasPrefix(u, "m"):
		unit = time.Minute
	}
	return err == nil && n*float64(unit) < float64(usedUpFor)
}
