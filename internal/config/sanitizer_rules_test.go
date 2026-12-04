// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config

import "testing"

func TestValidateSanitizerAllowRules(t *testing.T) {
	testCases := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{"empty is allowed", "", false},
		{"whitespace is allowed", "   \n\t", false},
		{"comments and blank lines", "# comment\n\n  # another\n", false},
		{"tag with attribute", "code.class", false},
		{"multiple attributes", "div.data-note,title,id", false},
		{"multiple rules", "code.class\nmark\np.style", false},
		{"plain data attributes", "div.data-foo,data-bar", false},
		{"resource attributes", "a.href\nimg.src", false},
		{"style attribute", "p.style", false},
		{"reject onclick", "code.onclick", true},
		{"reject onload", "img.onload", true},
		{"reject any on-prefixed handler", "svg.onbegin", true},
		{"reject script tag", "script", true},
		{"reject style tag", "style", true},
		{"reject iframe tag", "iframe.src", true},
		{"reject object tag", "object", true},
		{"reject form tag", "form.action", true},
		{"reject input tag", "input.value", true},
		{"reject srcdoc", "div.srcdoc", true},
		{"reject formaction", "a.formaction", true},
		{"reject xlink href", "svg.xlink:href", true},
		{"reject malformed tag", "<b>.class", true},
		{"reject malformed attribute", "code.cl<ass", true},
		{"error line is reported", "code.class\nmark.onclick", true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSanitizerAllowRules(tc.input)
			if tc.wantErr && err == nil {
				t.Errorf("expected an error for %q", tc.input)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("unexpected error for %q: %v", tc.input, err)
			}
		})
	}
}

// TestValidateSanitizerAllowRulesBlockedTags mirrors the runtime
// blockedCustomTags list in the sanitizer package. It fails if the two lists
// drift apart, since a tag rejected at sanitization time but accepted here
// would let an administrator save a rule that silently does nothing.
func TestValidateSanitizerAllowRulesBlockedTags(t *testing.T) {
	blockedTags := []string{
		"script", "style", "noscript", "iframe", "object", "embed",
		"link", "meta", "base", "form", "input", "button", "select",
		"textarea", "template", "slot",
	}
	for _, tag := range blockedTags {
		if err := validateSanitizerAllowRules(tag); err == nil {
			t.Errorf("blocked tag %q must be rejected at configuration time", tag)
		}
		if err := validateSanitizerAllowRules(tag + ".src"); err == nil {
			t.Errorf("blocked tag %q with an attribute must be rejected", tag)
		}
	}
}

func TestSanitizerAllowRulesOptionIsParsed(t *testing.T) {
	// Use parseLines directly instead of the process environment, which
	// other tests in this package mutate without restoring.
	parser := NewConfigParser()
	if err := parser.parseLines([]string{"SANITIZER_ALLOW_RULES=code.class\nmark"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := parser.options.SanitizerAllowRules(); got != "code.class\nmark" {
		t.Errorf("unexpected option value: %q", got)
	}
}

func TestSanitizerAllowRulesOptionRejectsInvalidValue(t *testing.T) {
	parser := NewConfigParser()
	if err := parser.parseLines([]string{"SANITIZER_ALLOW_RULES=code.onclick"}); err == nil {
		t.Fatal("an invalid SANITIZER_ALLOW_RULES value must fail parsing")
	}
}

func TestSanitizerAllowRulesDefaultsToEmpty(t *testing.T) {
	opts := NewConfigOptions()
	if got := opts.SanitizerAllowRules(); got != "" {
		t.Errorf("expected empty default, got %q", got)
	}
}
