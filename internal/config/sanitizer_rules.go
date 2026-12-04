// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config // import "miniflux.app/v2/internal/config

import (
	"fmt"
	"strings"
)

// sanitizerBlockedTags can never be enabled through the
// SANITIZER_ALLOW_RULES configuration option. This mirrors the blocked-tag
// list of the sanitizer package; the two are kept separate on purpose to
// avoid an import cycle (the sanitizer already imports the config package).
//
// Keep this list, validateSanitizerAttribute and the corresponding
// blockedCustomTags/validateCustomAttribute checks in
// internal/reader/sanitizer/custom_rules.go in sync: any rule rejected here
// must also be rejected when a per-subscription override is saved.
var sanitizerBlockedTags = map[string]struct{}{
	"script":   {},
	"style":    {},
	"noscript": {},
	"iframe":   {},
	"object":   {},
	"embed":    {},
	"link":     {},
	"meta":     {},
	"base":     {},
	"form":     {},
	"input":    {},
	"button":   {},
	"select":   {},
	"textarea": {},
	"template": {},
	"slot":     {},
}

// sanitizerResourceAttributes lists URL-bearing attributes for which the
// sanitizer pipeline already enforces scheme and blocked-resource checks.
var sanitizerResourceAttributes = map[string]struct{}{
	"src":    {},
	"href":   {},
	"poster": {},
	"cite":   {},
}

// validateSanitizerAllowRules validates the textual representation of the
// SANITIZER_ALLOW_RULES option. The syntax is one rule per line:
//
//	tag[.attr1,attr2,...]
//
// The actual parsing into runtime rule structures happens in the sanitizer
// package via sanitizer.ParseCustomHTMLRules at fetch time.
func validateSanitizerAllowRules(rawValue string) error {
	if strings.TrimSpace(rawValue) == "" {
		return nil
	}

	for lineNumber, rawLine := range strings.Split(rawValue, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		tag, attributes, found := strings.Cut(line, ".")
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag == "" {
			return fmt.Errorf("line %d: missing tag name", lineNumber+1)
		}
		if strings.ContainsAny(tag, " \t<>\"'/=") {
			return fmt.Errorf("line %d: invalid tag name %q", lineNumber+1, tag)
		}
		if _, blocked := sanitizerBlockedTags[tag]; blocked {
			return fmt.Errorf("line %d: tag %q cannot be enabled", lineNumber+1, tag)
		}

		if !found {
			continue
		}

		for _, rawAttr := range strings.Split(attributes, ",") {
			attr := strings.ToLower(strings.TrimSpace(rawAttr))
			if attr == "" {
				continue
			}
			if err := validateSanitizerAttribute(attr); err != nil {
				return fmt.Errorf("line %d: %w", lineNumber+1, err)
			}
		}
	}

	return nil
}

func validateSanitizerAttribute(attribute string) error {
	if strings.ContainsAny(attribute, " \t<>\"'/=.") {
		return fmt.Errorf("invalid attribute name %q", attribute)
	}

	if strings.HasPrefix(attribute, "on") {
		return fmt.Errorf("event handler attribute %q is not allowed", attribute)
	}

	switch attribute {
	case "srcdoc", "formaction", "xlink:href":
		return fmt.Errorf("attribute %q is not allowed", attribute)
	}

	// Plain attributes (class, id, title, data-*, ...) are accepted as long
	// as they are not event handlers. Resource attributes go through the
	// sanitizer's URL validation, and style values are validated against a
	// property allow list at sanitization time.
	return nil
}
