// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package validator

import (
	"strings"
	"testing"
)

func TestParseSearchQueryPlainKeywordUnchanged(t *testing.T) {
	keyword, expressions, err := ParseSearchQuery("FPGA")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if keyword != "FPGA" {
		t.Fatalf("keyword = %q, want %q", keyword, "FPGA")
	}
	if len(expressions) != 0 {
		t.Fatalf("expected no expressions, got %+v", expressions)
	}
}

func TestParseSearchQueryEmpty(t *testing.T) {
	keyword, expressions, err := ParseSearchQuery("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if keyword != "" || len(expressions) != 0 {
		t.Fatalf("expected empty result, got keyword=%q exprs=%+v", keyword, expressions)
	}
}

func TestParseSearchQueryTitleExpression(t *testing.T) {
	keyword, expressions, err := ParseSearchQuery("EntryTitle=FPGA")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if keyword != "" {
		t.Fatalf("expected empty keyword, got %q", keyword)
	}
	if len(expressions) != 1 {
		t.Fatalf("expected 1 expression, got %+v", expressions)
	}
	if expressions[0].Field != SearchFieldEntryTitle || expressions[0].Pattern != "FPGA" {
		t.Fatalf("unexpected expression: %+v", expressions[0])
	}
}

func TestParseSearchQueryTagExpression(t *testing.T) {
	keyword, expressions, err := ParseSearchQuery("EntryTag=fpga")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(expressions) != 1 || expressions[0].Field != SearchFieldEntryTag || expressions[0].Pattern != "fpga" {
		t.Fatalf("unexpected result: keyword=%q exprs=%+v", keyword, expressions)
	}
}

func TestParseSearchQueryCombinedWithKeywords(t *testing.T) {
	tests := []struct {
		name         string
		query        string
		wantKeyword  string
		wantFields   []string
		wantPatterns []string
	}{
		{
			name:         "keyword before tag expression",
			query:        "FPGA EntryTag=hardware",
			wantKeyword:  "FPGA",
			wantFields:   []string{SearchFieldEntryTag},
			wantPatterns: []string{"hardware"},
		},
		{
			name:         "keyword after title expression",
			query:        "EntryTitle=FPGA board",
			wantKeyword:  "board",
			wantFields:   []string{SearchFieldEntryTitle},
			wantPatterns: []string{"FPGA"},
		},
		{
			name:         "two expressions and keyword",
			query:        `chip EntryTitle=^FPGA EntryTag=hardware`,
			wantKeyword:  "chip",
			wantFields:   []string{SearchFieldEntryTitle, SearchFieldEntryTag},
			wantPatterns: []string{"^FPGA", "hardware"},
		},
		{
			name:         "regex metacharacters preserved",
			query:        `EntryTag=[Ff][Pp][Gg][Aa]`,
			wantKeyword:  "",
			wantFields:   []string{SearchFieldEntryTag},
			wantPatterns: []string{`[Ff][Pp][Gg][Aa]`},
		},
		{
			name:         "quoted pattern with spaces",
			query:        `EntryTitle="FPGA design"`,
			wantKeyword:  "",
			wantFields:   []string{SearchFieldEntryTitle},
			wantPatterns: []string{"FPGA design"},
		},
		{
			name:         "single quoted pattern with spaces",
			query:        `EntryTitle='FPGA design'`,
			wantKeyword:  "",
			wantFields:   []string{SearchFieldEntryTitle},
			wantPatterns: []string{"FPGA design"},
		},
		{
			name:         "newline separated rules",
			query:        "EntryTitle=FPGA\nEntryTag=hardware",
			wantKeyword:  "",
			wantFields:   []string{SearchFieldEntryTitle, SearchFieldEntryTag},
			wantPatterns: []string{"FPGA", "hardware"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyword, expressions, err := ParseSearchQuery(tt.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if keyword != tt.wantKeyword {
				t.Fatalf("keyword = %q, want %q", keyword, tt.wantKeyword)
			}
			if len(expressions) != len(tt.wantFields) {
				t.Fatalf("got %d expressions %+v, want %d", len(expressions), expressions, len(tt.wantFields))
			}
			for i, wantField := range tt.wantFields {
				if expressions[i].Field != wantField {
					t.Errorf("expression[%d].Field = %q, want %q", i, expressions[i].Field, wantField)
				}
				if expressions[i].Pattern != tt.wantPatterns[i] {
					t.Errorf("expression[%d].Pattern = %q, want %q", i, expressions[i].Pattern, tt.wantPatterns[i])
				}
			}
		})
	}
}

func TestParseSearchQueryRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name  string
		query string
	}{
		{"unknown field", "Foo=bar"},
		{"bogus Entry field", "EntryPassword=secret"},
		{"existing but restricted field EntryContent", "EntryContent=FPGA"},
		{"existing but restricted field EntryURL", "EntryURL=https://example.org"},
		{"existing but restricted field EntryAuthor", "EntryAuthor=alice"},
		{"existing but restricted field EntryDate", "EntryDate=future"},
		{"lowercase field name", "entrytitle=FPGA"},
		{"empty pattern", "EntryTitle="},
		{"empty pattern with spaces", "EntryTag=   "},
		{"invalid regex syntax", "EntryTitle=["},
		{"unclosed group", "EntryTag=(FPGA"},
		{"catastrophic backtracking nested plus", "EntryTag=(a+)+$"},
		{"catastrophic backtracking nested star", "EntryTitle=(.*)*"},
		{"nested optional quantifiers", "EntryTag=(a?)*"},
		{"huge repetition bound", "EntryTitle=a{0,100000}"},
		{"pattern too long", "EntryTag=" + strings.Repeat("a", maxSearchRegexLength+1)},
		{"query too long", strings.Repeat("F", maxSearchQueryLength+1)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyword, expressions, err := ParseSearchQuery(tt.query)
			if err == nil {
				t.Fatalf("expected error for query %q, got keyword=%q expressions=%+v", tt.query, keyword, expressions)
			}
			if keyword != "" || expressions != nil {
				t.Fatalf("rejected query must not yield usable conditions, got keyword=%q expressions=%+v", keyword, expressions)
			}
		})
	}
}

func TestValidateSearchRegexAcceptsCommonPatterns(t *testing.T) {
	patterns := []string{
		"FPGA",
		"fpga",
		`[Ff][Pp][Gg][Aa]`,
		"^FPGA",
		"FPGA$",
		"FPGA|ASIC",
		"FPGA-?\\d+",
		"(FPGA|ASIC) board",
		"a{2,4}",
		"\\bFPGA\\b",
		"(?i)fpga",
		"hardware.*design",
	}
	for _, pattern := range patterns {
		if err := ValidateSearchRegex(pattern); err != nil {
			t.Errorf("expected pattern %q to be accepted, got %v", pattern, err)
		}
	}
}

func TestIsAllowedSearchField(t *testing.T) {
	if !IsAllowedSearchField(SearchFieldEntryTitle) || !IsAllowedSearchField(SearchFieldEntryTag) {
		t.Error("EntryTitle and EntryTag must be allowed")
	}
	for _, field := range []string{"", "EntryContent", "EntryURL", "EntryAuthor", "EntryDate", "EntryCommentsURL", "entrytag", "Tag", "EntryTag "} {
		if IsAllowedSearchField(field) {
			t.Errorf("field %q must not be allowed", field)
		}
	}
}
