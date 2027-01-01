package media

import (
	"net/url"
	"strings"
	"unicode"
)

// redactedError keeps the sanitized message visible while preserving unwrap for
// errors.Is/As and callers that inspect the underlying error.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactURL keeps scheme://host/path and drops the query, fragment and
// userinfo. Signed media URLs carry their credential in the query string.
func redactURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return redactClean(cutSignedTail(trimmed))
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return redactClean(parsed.String())
}

// redactErrorText replaces the raw signed URL in a transport or policy error
// message with its redacted form.
func redactErrorText(err error, rawURL string) string {
	if err == nil {
		return ""
	}
	message := err.Error()
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return message
	}
	return strings.ReplaceAll(message, trimmed, redactURL(trimmed))
}

func cutSignedTail(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		return raw[:i]
	}
	return raw
}

func redactClean(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value)
}
