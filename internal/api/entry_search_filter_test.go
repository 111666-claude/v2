// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http/httptest"
	"net/url"
	"testing"

	"miniflux.app/v2/internal/validator"
)

func TestParseEntryFiltersSearchExpressions(t *testing.T) {
	tests := []struct {
		name            string
		search          string
		wantKeyword     string
		wantExpressions []validator.SearchExpression
	}{
		{
			name:        "legacy plain keyword",
			search:      "FPGA",
			wantKeyword: "FPGA",
		},
		{
			name:        "title expression only",
			search:      "EntryTitle=FPGA",
			wantKeyword: "",
			wantExpressions: []validator.SearchExpression{
				{Field: validator.SearchFieldEntryTitle, Pattern: "FPGA"},
			},
		},
		{
			name:        "tag expression combined with keyword",
			search:      "FPGA EntryTag=hardware",
			wantKeyword: "FPGA",
			wantExpressions: []validator.SearchExpression{
				{Field: validator.SearchFieldEntryTag, Pattern: "hardware"},
			},
		},
		{
			name:        "two expressions",
			search:      "EntryTitle=^FPGA EntryTag=chip",
			wantKeyword: "",
			wantExpressions: []validator.SearchExpression{
				{Field: validator.SearchFieldEntryTitle, Pattern: "^FPGA"},
				{Field: validator.SearchFieldEntryTag, Pattern: "chip"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/entries?search="+url.QueryEscape(tt.search), nil)
			filters, err := parseEntryFilters(r, 0, 0)
			if err != nil {
				t.Fatalf("parseEntryFilters returned unexpected error: %v", err)
			}
			if filters.searchKeyword != tt.wantKeyword {
				t.Errorf("searchKeyword = %q, want %q", filters.searchKeyword, tt.wantKeyword)
			}
			if len(filters.searchExpressions) != len(tt.wantExpressions) {
				t.Fatalf("expressions = %+v, want %+v", filters.searchExpressions, tt.wantExpressions)
			}
			for i, want := range tt.wantExpressions {
				if filters.searchExpressions[i] != want {
					t.Errorf("expression[%d] = %+v, want %+v", i, filters.searchExpressions[i], want)
				}
			}
			// The raw search value is retained for links and compatibility.
			if filters.search != tt.search {
				t.Errorf("raw search = %q, want %q", filters.search, tt.search)
			}
		})
	}
}

func TestParseEntryFiltersRejectsInvalidSearchExpressions(t *testing.T) {
	for _, search := range []string{
		"UnknownField=FPGA",
		"EntryContent=FPGA",
		"EntryTitle=[",
		"EntryTag=(a+)+$",
		"EntryTitle=",
	} {
		t.Run(search, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/v1/entries?search="+url.QueryEscape(search), nil)
			filters, err := parseEntryFilters(r, 0, 0)
			if err == nil {
				t.Fatalf("expected rejection for search=%q, got filters=%+v", search, filters)
			}
		})
	}
}
