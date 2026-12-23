package claudecode

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/arjenschwarz/orbit/internal/agents"
)

func init() {
	agents.RegisterClassifier("claude-code", NewClassifier)
}

// Classifier implements agents.ErrorClassifier for Claude Code.
type Classifier struct{}

// usageLimit matches a usage limit whatever it is named after: a period, a
// session or a model. The name is kept short so that the words cannot be found
// in two unrelated sentences.
var usageLimit = regexp.MustCompile(`(?i)hit your (?:[\w.-]+ ){0,3}limit`)

// usageReset matches "resets <time>" with an optional date before the time and
// an optional "(<timezone>)" after it.
// Time formats: "3am", "3:00am", "12:30pm", "3 am", "3:00 am"
// Date formats: "Dec 25 at 8pm", "Dec 25, 8pm", "December 25 8pm"
var usageReset = regexp.MustCompile(
	`(?i)resets?\s+(?:([a-z]{3})[a-z]*\.?\s+(\d{1,2}),?\s+(?:at\s+)?)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)(?:\s*\(([^)]+)\))?`)

// NewClassifier creates a new Claude Code error classifier.
func NewClassifier() agents.ErrorClassifier {
	return &Classifier{}
}

// Classify examines error output and classifies it by type.
func (c *Classifier) Classify(exitCode int, stderr, stdout string, errMsgs []string) *agents.ClassifiedError {
	// Combine all error sources for pattern matching
	combined := stderr + stdout + strings.Join(errMsgs, " ")
	combinedLower := strings.ToLower(combined)

	// Check for session/usage limits - must check before regular rate limits.
	// Example messages:
	//   "You've hit your limit · resets 3am (Australia/Melbourne)"
	//   "You've hit your session limit · resets 4pm (Australia/Melbourne)"
	//   "You've hit your limit · resets 3am"
	//   "You've hit your 5-hour limit · resets 7:20am (Australia/Melbourne)"
	//   "You've hit your Fable limit · resets Dec 25 at 8pm (Australia/Melbourne)"
	if usageLimit.MatchString(combined) {
		waitDuration := parseUsageLimitReset(combined)
		if waitDuration > 0 {
			return agents.NewRateLimitWaitError("claude-code", waitDuration)
		}
	}

	// Check for rate limiting
	if agents.MatchesRateLimit(combinedLower) {
		return agents.NewRateLimitError("claude-code", combinedLower)
	}

	// Check for authentication errors (fatal)
	if agents.MatchesAuthError(combinedLower, "not authenticated", "authentication") {
		return agents.NewAuthError("claude-code")
	}

	// Check for session-related errors
	if agents.MatchesSessionInvalid(combinedLower, "no such session") {
		return agents.NewSessionInvalidError("claude-code")
	}

	// Check for connection errors (retryable)
	if agents.MatchesConnectionError(combinedLower) {
		return agents.NewConnectionError("claude-code")
	}

	// Check for API overload (retryable)
	if agents.MatchesOverload(combinedLower) {
		return agents.NewOverloadError("claude-code")
	}

	return agents.NewUnknownError("claude-code", errMsgs, stderr, stdout)
}

// parseUsageLimitReset parses the reset time from usage limit messages.
// Example messages:
//   - "You've hit your limit · resets 3am (Australia/Melbourne)"
//   - "You've hit your limit · resets 3am"
//   - "You've hit your Fable limit · resets Dec 25 at 8pm (Australia/Melbourne)"
//
// When no timezone is specified, defaults to the system's local timezone.
// Returns the duration to wait until the reset time, or 0 if parsing fails.
func parseUsageLimitReset(msg string) time.Duration {
	return usageLimitResetFrom(msg, time.Now())
}

func usageLimitResetFrom(msg string, now time.Time) time.Duration {
	matches := usageReset.FindStringSubmatch(msg)
	if matches == nil {
		return 0
	}

	monthStr := matches[1]
	dayStr := matches[2]
	hourStr := matches[3]
	minuteStr := matches[4]
	ampm := strings.ToLower(matches[5])

	hour, err := strconv.Atoi(hourStr)
	if err != nil {
		return 0
	}

	minute := 0
	if minuteStr != "" {
		minute, err = strconv.Atoi(minuteStr)
		if err != nil {
			return 0
		}
	}

	// Convert 12-hour to 24-hour format
	if ampm == "pm" && hour != 12 {
		hour += 12
	} else if ampm == "am" && hour == 12 {
		hour = 0
	}

	// Load the timezone, defaulting to local time when not specified.
	// matches[6] is "" when the optional timezone group didn't match.
	var loc *time.Location
	tzName := matches[6]

	if tzName != "" {
		loc, err = time.LoadLocation(tzName)
		if err != nil {
			// Try common timezone abbreviations
			loc = parseTimezoneAbbrev(tzName)
			if loc == nil {
				return 0
			}
		}
	} else {
		// No timezone specified — assume local time, as Claude CLI most likely
		// displays the reset time in the user's local timezone.
		loc = time.Local
	}

	now = now.In(loc)
	var resetTime time.Time
	if monthStr != "" {
		date, err := time.Parse("Jan 2", monthStr+" "+dayStr)
		if err != nil {
			return 0
		}
		resetTime = time.Date(now.Year(), date.Month(), date.Day(), hour, minute, 0, 0, loc)
		// The message names no year, so a date that is long gone is next year's.
		// One that has only just passed is over, and nothing is left to wait for.
		if now.Sub(resetTime) > 48*time.Hour {
			resetTime = time.Date(now.Year()+1, date.Month(), date.Day(), hour, minute, 0, 0, loc)
		} else if resetTime.Before(now) {
			resetTime = now
		}
	} else {
		resetTime = time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
		// If reset time is in the past, it's for tomorrow
		if resetTime.Before(now) {
			resetTime = resetTime.Add(24 * time.Hour)
		}
	}

	// Add a small buffer (1 minute) to ensure we're past the reset
	waitDuration := resetTime.Sub(now) + time.Minute

	return waitDuration
}

// parseTimezoneAbbrev attempts to parse common timezone abbreviations.
// Returns nil if the abbreviation is not recognized.
func parseTimezoneAbbrev(abbrev string) *time.Location {
	// Common timezone mappings
	abbrevMap := map[string]string{
		"pst":  "America/Los_Angeles",
		"pdt":  "America/Los_Angeles",
		"mst":  "America/Denver",
		"mdt":  "America/Denver",
		"cst":  "America/Chicago",
		"cdt":  "America/Chicago",
		"est":  "America/New_York",
		"edt":  "America/New_York",
		"gmt":  "UTC",
		"bst":  "Europe/London",
		"utc":  "UTC",
		"aest": "Australia/Sydney",
		"aedt": "Australia/Sydney",
		"acst": "Australia/Adelaide",
		"acdt": "Australia/Adelaide",
		"awst": "Australia/Perth",
		"jst":  "Asia/Tokyo",
		"kst":  "Asia/Seoul",
		"cet":  "Europe/Paris",
		"cest": "Europe/Paris",
	}

	if tzName, ok := abbrevMap[strings.ToLower(abbrev)]; ok {
		loc, err := time.LoadLocation(tzName)
		if err == nil {
			return loc
		}
	}
	return nil
}
