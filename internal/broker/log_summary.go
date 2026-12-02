package broker

import (
	"regexp"
	"strings"
)

// Only fixed integer counters cross the Broker boundary. No log text,
// identifiers, URLs or exception messages are returned.
type operationalLogSummary struct {
	Lines int `json:"lines"`
	Error int `json:"error"`
	Warn  int `json:"warn"`
	Other int `json:"other"`
}

var operationalError = regexp.MustCompile(`(?i)\b(error|fatal|panic|critical)\b`)
var operationalWarn = regexp.MustCompile(`(?i)\b(warn|warning)\b`)

func summarizeOperationalLogs(raw string) operationalLogSummary {
	var out operationalLogSummary
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if out.Lines == 30 {
			break
		}
		out.Lines++
		switch {
		case operationalError.MatchString(line):
			out.Error++
		case operationalWarn.MatchString(line):
			out.Warn++
		default:
			out.Other++
		}
	}
	return out
}
