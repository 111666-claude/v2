// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package validator // import "miniflux.app/v2/internal/validator"

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
)

// Search expression fields accepted by the web search page and the entry API.
//
// They are a restricted subset of the field names used by the existing
// filter-rule grammar (see IsValidFilterRules in filter.go). The search
// feature only exposes title and tag matching: every other Field=Regex term
// is rejected instead of being silently interpreted as a full-text keyword,
// so an invalid expression can never degrade into an unrestricted search.
const (
	SearchFieldEntryTitle = "EntryTitle"
	SearchFieldEntryTag   = "EntryTag"

	// maxSearchQueryLength bounds the whole search query before parsing.
	maxSearchQueryLength = 2048

	// maxSearchRegexLength bounds a single user supplied regular expression.
	maxSearchRegexLength = 256

	// maxSearchRegexRepeat bounds explicit repetition counters (for example
	// {0,100000}) so a pattern cannot request an enormous expansion.
	maxSearchRegexRepeat = 1000
)

// SearchExpression is one validated Field=RegularExpression condition extracted
// from a search query. All extracted expressions are combined with the
// residual full-text keywords using AND semantics, both in the list query and
// in the total count query.
type SearchExpression struct {
	Field   string
	Pattern string
}

// ParseSearchQuery splits a search query into a residual full-text keyword
// string and a restricted set of field filter expressions.
//
// The expression syntax reuses the existing filter-rule grammar:
//
//	EntryTitle=<regular expression>
//	EntryTag=<regular expression>
//
// Expressions and plain keywords may be mixed in any order, separated by
// whitespace. A pattern containing whitespace may be wrapped in single or
// double quotes. For example:
//
//	FPGA EntryTag=hardware
//	EntryTitle="FPGA design"
//
// Terms that do not look like Field=Pattern expressions are collected as
// full-text keywords and keep the legacy websearch_to_tsquery behavior.
//
// The function returns an error (before any database access) when the query
// is too long, when a Field=Pattern term uses a field outside the allowlist,
// or when a pattern is empty, syntactically invalid or too expensive to
// evaluate safely.
func ParseSearchQuery(query string) (string, []SearchExpression, error) {
	if len(query) > maxSearchQueryLength {
		return "", nil, fmt.Errorf("search query is too long (maximum %d characters)", maxSearchQueryLength)
	}

	keywords := make([]string, 0)
	expressions := make([]SearchExpression, 0)

	for _, token := range tokenizeSearchQuery(query) {
		field, pattern, isExpression := splitSearchExpression(token)
		if !isExpression {
			keywords = append(keywords, token)
			continue
		}

		if !IsAllowedSearchField(field) {
			return "", nil, fmt.Errorf(
				"invalid search filter field %q: only %s and %s filter expressions are supported",
				field, SearchFieldEntryTitle, SearchFieldEntryTag,
			)
		}

		pattern = unquoteSearchPattern(pattern)
		if err := ValidateSearchRegex(pattern); err != nil {
			return "", nil, fmt.Errorf("invalid %s filter expression: %w", field, err)
		}

		expressions = append(expressions, SearchExpression{Field: field, Pattern: pattern})
	}

	return strings.Join(keywords, " "), expressions, nil
}

// IsAllowedSearchField reports whether field is part of the restricted search
// expression allowlist.
func IsAllowedSearchField(field string) bool {
	switch field {
	case SearchFieldEntryTitle, SearchFieldEntryTag:
		return true
	default:
		return false
	}
}

// ValidateSearchRegex verifies that a search expression pattern is a syntactically
// valid RE2 regular expression and does not contain shapes that could make the
// database regex engine evaluate it at excessive cost. It must be called before
// the pattern is sent to the database.
func ValidateSearchRegex(pattern string) error {
	if pattern == "" {
		return errors.New("regular expression must not be empty")
	}

	if len(pattern) > maxSearchRegexLength {
		return fmt.Errorf("regular expression is too long (%d bytes, maximum %d bytes)", len(pattern), maxSearchRegexLength)
	}

	if _, err := regexp.Compile(pattern); err != nil {
		return err
	}

	if costly, reason := findCostlyRegexShape(pattern); costly {
		return fmt.Errorf("regular expression rejected as too expensive: %s", reason)
	}

	return nil
}

// tokenizeSearchQuery splits the query on whitespace while honoring quoted
// segments so that a pattern such as EntryTitle="hello world" stays in one
// token. Quote characters are retained in the token and removed later by
// unquoteSearchPattern.
func tokenizeSearchQuery(query string) []string {
	tokens := make([]string, 0)
	var builder strings.Builder
	var quote rune

	flush := func() {
		if builder.Len() > 0 {
			tokens = append(tokens, builder.String())
			builder.Reset()
		}
	}

	for _, r := range query {
		switch {
		case quote != 0:
			builder.WriteRune(r)
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
			builder.WriteRune(r)
		case unicode.IsSpace(r):
			flush()
		default:
			builder.WriteRune(r)
		}
	}

	flush()
	return tokens
}

// splitSearchExpression reports whether token has the Field=Pattern shape with
// an identifier field name. Field names are the existing camel-case filter
// field identifiers (EntryTitle, EntryTag, ...).
func splitSearchExpression(token string) (field, pattern string, ok bool) {
	eq := strings.IndexByte(token, '=')
	if eq <= 0 {
		return "", "", false
	}

	field = token[:eq]
	if !isSearchFieldIdentifier(field) {
		return "", "", false
	}

	return field, token[eq+1:], true
}

func isSearchFieldIdentifier(field string) bool {
	if field == "" {
		return false
	}
	for i, r := range field {
		if i == 0 {
			if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r == '_') {
				return false
			}
			continue
		}
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	return true
}

// unquoteSearchPattern removes one pair of surrounding matching quotes added
// by the query tokenizer.
func unquoteSearchPattern(pattern string) string {
	if len(pattern) >= 2 {
		first, last := pattern[0], pattern[len(pattern)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			return pattern[1 : len(pattern)-1]
		}
	}
	return pattern
}

// findCostlyRegexShape inspects the parsed regular expression for constructs
// known to trigger catastrophic backtracking in backtracking regex engines
// (such as PostgreSQL's ARE engine) and for oversized repetition bounds.
//
// Go's own regexp engine is RE2 based and linear-time, but the same pattern is
// executed by PostgreSQL, so the static guard deliberately rejects nested
// quantifiers and huge counters before the query reaches the database.
func findCostlyRegexShape(pattern string) (bool, string) {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// Syntax errors are reported by regexp.Compile above.
		return false, ""
	}
	return regexpTreeIsCostly(re)
}

func regexpTreeIsCostly(re *syntax.Regexp) (bool, string) {
	if re == nil {
		return false, ""
	}

	if re.Op == syntax.OpRepeat {
		if re.Min > maxSearchRegexRepeat || re.Max > maxSearchRegexRepeat {
			return true, fmt.Sprintf("repetition bound exceeds the limit of %d", maxSearchRegexRepeat)
		}
	}

	// A quantifier applied to a subtree that already contains a quantifier
	// (for example (a+)+, (.*)* or ([a-z]*)?) is the classic ReDoS shape.
	if isRegexQuantifier(re.Op) && len(re.Sub) == 1 && regexpSubtreeContainsQuantifier(re.Sub[0]) {
		return true, "nested quantifiers can cause catastrophic backtracking"
	}

	for _, sub := range re.Sub {
		if costly, reason := regexpTreeIsCostly(sub); costly {
			return true, reason
		}
	}

	return false, ""
}

func isRegexQuantifier(op syntax.Op) bool {
	switch op {
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		return true
	default:
		return false
	}
}

func regexpSubtreeContainsQuantifier(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	if isRegexQuantifier(re.Op) {
		return true
	}
	for _, sub := range re.Sub {
		if regexpSubtreeContainsQuantifier(sub) {
			return true
		}
	}
	return false
}
