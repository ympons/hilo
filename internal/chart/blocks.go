package chart

import (
	"regexp"
	"sort"
	"strings"
)

const separator = "---\n"

var (
	rxSeparator = regexp.MustCompile(`(?m)^---\n`)
	rxComment   = regexp.MustCompile(`#[^\n]+`)
)

func blank(s string) bool { return strings.Trim(s, " \t\n\v\f\r\x00") == "" }

// ensureSeparator prefixes s with a document separator unless it is blank
// or already starts with one.
func ensureSeparator(s string) string {
	if blank(s) || strings.HasPrefix(s, separator) {
		return s
	}
	return separator + s
}

// removeEmptyBlocks drops documents that hold only comments and whitespace.
func removeEmptyBlocks(s string) string {
	var keep []string
	for _, b := range rxSeparator.Split(s, -1) {
		if !blank(rxComment.ReplaceAllString(b, "")) {
			keep = append(keep, b)
		}
	}
	return ensureSeparator(strings.Join(keep, separator))
}

// concat joins pieces the way the chart's template files are assembled.
func concat(pieces []string) string {
	var b strings.Builder
	for _, p := range pieces {
		b.WriteString(ensureSeparator(p))
		b.WriteByte('\n')
	}
	return b.String()
}

func sortStrings(s []string) { sort.Strings(s) }
