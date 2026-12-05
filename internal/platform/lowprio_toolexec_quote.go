package platform

import "strings"

// QuoteGoToolexecArg formats exePath as a single-element cmd/go -toolexec
// value parsed by cmd/internal/quoted.Split. Double-quoted fields in
// quoted.Split perform no backslash unescaping, preserving Windows separators
// as well as spaces and single quotes. Paths containing double quotes or
// newlines cannot be represented safely and return "".
func QuoteGoToolexecArg(exePath string) string {
	if exePath == "" || strings.ContainsAny(exePath, "\"\r\n") {
		return ""
	}
	if strings.ContainsAny(exePath, " \t'") {
		return `"` + exePath + `"`
	}
	return exePath
}

func lowPriorityToolexecDisabled(raw string) bool {
	v := strings.TrimSpace(raw)
	return v == "0" || strings.EqualFold(v, "off") || strings.EqualFold(v, "false")
}
