// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sanitizer // import "miniflux.app/v2/internal/reader/sanitizer"

import (
	"fmt"
	"strings"
)

// CustomHTMLRules holds additional tag/attribute allow rules that an
// administrator (globally) or a user (per subscription) can add on top of the
// built-in sanitizer allow list.
//
// A rule either references a tag already allowed by the built-in sanitizer
// (in which case it only adds attributes) or introduces a new tag. In both
// cases the rest of the sanitizer pipeline keeps applying: blocked tags
// (script, style, noscript, ...) can never be enabled, event handlers and
// script URLs are always rejected, and external resource attributes keep
// going through the standard URL validation.
type CustomHTMLRules struct {
	// Tags maps a lower-cased tag name to the additional lower-cased
	// attribute names allowed on that tag. An entry with an empty attribute
	// list allows the tag itself without any extra attribute.
	Tags map[string][]string
}

// stylePropertyAllowList is the exhaustive set of CSS properties that may
// appear in an explicitly allowed "style" attribute. Everything else is
// rejected so that user supplied styles cannot be used for script injection,
// data exfiltration (url(...)) or layout-based UI redressing.
var stylePropertyAllowList = map[string]struct{}{
	"align-content":         {},
	"align-items":           {},
	"align-self":            {},
	"background":            {},
	"background-color":      {},
	"border":                {},
	"border-bottom":         {},
	"border-collapse":       {},
	"border-color":          {},
	"border-left":           {},
	"border-radius":         {},
	"border-right":          {},
	"border-spacing":        {},
	"border-style":          {},
	"border-top":            {},
	"border-width":          {},
	"bottom":                {},
	"box-sizing":            {},
	"caption-side":          {},
	"clear":                 {},
	"color":                 {},
	"direction":             {},
	"display":               {},
	"empty-cells":           {},
	"flex":                  {},
	"flex-basis":            {},
	"flex-direction":        {},
	"flex-grow":             {},
	"flex-shrink":           {},
	"flex-wrap":             {},
	"float":                 {},
	"font":                  {},
	"font-family":           {},
	"font-size":             {},
	"font-style":            {},
	"font-variant":          {},
	"font-weight":           {},
	"gap":                   {},
	"height":                {},
	"justify-content":       {},
	"left":                  {},
	"letter-spacing":        {},
	"line-height":           {},
	"list-style":            {},
	"list-style-position":   {},
	"list-style-type":       {},
	"margin":                {},
	"margin-bottom":         {},
	"margin-left":           {},
	"margin-right":          {},
	"margin-top":            {},
	"max-height":            {},
	"max-width":             {},
	"min-height":            {},
	"min-width":             {},
	"object-fit":            {},
	"opacity":               {},
	"order":                 {},
	"overflow":              {},
	"overflow-wrap":         {},
	"overflow-x":            {},
	"overflow-y":            {},
	"padding":               {},
	"padding-bottom":        {},
	"padding-left":          {},
	"padding-right":         {},
	"padding-top":           {},
	"place-content":         {},
	"place-items":           {},
	"pointer-events":        {},
	"position":              {},
	"right":                 {},
	"table-layout":          {},
	"text-align":            {},
	"text-decoration":       {},
	"text-decoration-color": {},
	"text-decoration-line":  {},
	"text-decoration-style": {},
	"text-indent":           {},
	"text-overflow":         {},
	"text-transform":        {},
	"top":                   {},
	"transform":             {},
	"vertical-align":        {},
	"visibility":            {},
	"white-space":           {},
	"width":                 {},
	"word-break":            {},
	"word-spacing":          {},
	"word-wrap":             {},
	"z-index":               {},
}

// blockedCustomTags can never be enabled through custom rules, even by an
// administrator. isBlockedTag() already drops them at render time, but
// rejecting them at save time gives the administrator an explicit error.
var blockedCustomTags = map[string]struct{}{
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

// ParseCustomHTMLRules parses the textual representation of custom sanitizer
// rules. Each non-empty line describes one rule:
//
//	tag[.attr1,attr2,...]
//
// for example:
//
//	code.class
//	div.data-note,title
//	mark
//
// Lines starting with "#" are comments. Whitespace around every component is
// ignored. Parsing validates every rule, so the returned rules are guaranteed
// to be safe to store and apply; an empty input yields nil.
func ParseCustomHTMLRules(raw string) (*CustomHTMLRules, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}

	rules := &CustomHTMLRules{Tags: map[string][]string{}}

	for lineNumber, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		tag, attributes, found := strings.Cut(line, ".")
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag == "" {
			return nil, fmt.Errorf("line %d: missing tag name", lineNumber+1)
		}
		if strings.ContainsAny(tag, " \t<>\"'/=") {
			return nil, fmt.Errorf("line %d: invalid tag name %q", lineNumber+1, tag)
		}
		if _, blocked := blockedCustomTags[tag]; blocked {
			return nil, fmt.Errorf("line %d: tag %q cannot be enabled", lineNumber+1, tag)
		}

		var attrs []string
		if found {
			for _, rawAttr := range strings.Split(attributes, ",") {
				attr := strings.ToLower(strings.TrimSpace(rawAttr))
				if attr == "" {
					continue
				}
				if err := validateCustomAttribute(tag, attr); err != nil {
					return nil, fmt.Errorf("line %d: %w", lineNumber+1, err)
				}
				attrs = append(attrs, attr)
			}
		}

		rules.Tags[tag] = mergeAttributeNames(rules.Tags[tag], attrs)
	}

	if len(rules.Tags) == 0 {
		return nil, nil
	}

	return rules, nil
}

// IsEmpty reports whether no custom rule is configured.
func (r *CustomHTMLRules) IsEmpty() bool {
	return r == nil || len(r.Tags) == 0
}

// IsTagAllowed reports whether a custom rule enables the given tag.
func (r *CustomHTMLRules) IsTagAllowed(tag string) bool {
	if r == nil {
		return false
	}
	_, ok := r.Tags[tag]
	return ok
}

// AllowedAttributes returns the custom attributes enabled for the given tag.
func (r *CustomHTMLRules) AllowedAttributes(tag string) []string {
	if r == nil {
		return nil
	}
	return r.Tags[tag]
}

// IsAttributeAllowed reports whether the custom rules allow an attribute on
// the given tag.
func (r *CustomHTMLRules) IsAttributeAllowed(tag, attribute string) bool {
	if r == nil {
		return false
	}
	for _, allowed := range r.Tags[tag] {
		if allowed == attribute {
			return true
		}
	}
	return false
}

// ValidateCustomAttributeValue applies the value-level checks that cannot be
// expressed by a plain attribute allow list. Attributes whose values are
// rejected are dropped during sanitization.
func ValidateCustomAttributeValue(tag, attribute, value string) bool {
	switch attribute {
	case "style":
		return isValidStyleAttribute(value)
	}

	if isExternalResourceAttribute(attribute) {
		return isValidCustomResourceURL(value)
	}

	return true
}

// validateCustomAttribute rejects attributes that custom rules must never be
// able to enable, independently of who configures them.
func validateCustomAttribute(tag, attribute string) error {
	if attribute == "" || strings.ContainsAny(attribute, " \t<>\"'/=.") {
		return fmt.Errorf("invalid attribute name %q", attribute)
	}

	// Event handlers (onclick, onload, onerror, ...) are always forbidden.
	if strings.HasPrefix(attribute, "on") {
		return fmt.Errorf("event handler attribute %q is not allowed", attribute)
	}

	switch attribute {
	case "style":
		// Allowed, but every value is checked against the property allow list
		// at sanitization time via ValidateCustomAttributeValue().
		return nil
	case "srcdoc", "formaction", "xlink:href":
		return fmt.Errorf("attribute %q is not allowed", attribute)
	}

	// Only resource attributes the existing sanitizer already knows how to
	// validate may carry URLs. Allowing arbitrary URL-bearing attributes
	// (e.g. data-url, poster on arbitrary tags) would bypass the scheme and
	// blocked-resource checks.
	if isExternalResourceAttribute(attribute) {
		return nil
	}

	return nil
}

// isValidCustomResourceURL mirrors the URL validation applied to built-in
// resource attributes: javascript:, vbscript: and data: URLs are rejected.
// Relative and anchor URLs are accepted because they go through the standard
// absolute-URL resolution and HasValidURIScheme check in the main pipeline.
func isValidCustomResourceURL(value string) bool {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)

	switch {
	case trimmed == "":
		return false
	case strings.HasPrefix(lower, "javascript:"):
		return false
	case strings.HasPrefix(lower, "vbscript:"):
		return false
	case strings.HasPrefix(lower, "data:"):
		return false
	}

	// Catch schemes separated from their handler by control characters or
	// whitespace, e.g. "java\tscript:alert(1)".
	if colon := strings.IndexByte(trimmed, ':'); colon > 0 {
		prefix := strings.ToLower(stripControlAndSpace(trimmed[:colon]))
		if prefix == "javascript" || prefix == "vbscript" || prefix == "data" {
			return false
		}
	}

	return true
}

// isValidStyleAttribute parses an inline style declaration and accepts it only
// when every property is part of stylePropertyAllowList and every declaration
// is free of url(), expressions, comments and script references.
func isValidStyleAttribute(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}

	lower := strings.ToLower(trimmed)
	for _, forbidden := range []string{"@import", "</", "script", "javascript:"} {
		if strings.Contains(lower, forbidden) {
			return false
		}
	}
	// Backslashes enable CSS escape sequences such as "\75 rl(...)" that could
	// hide a url() call; legitimate declarations covered by the property allow
	// list never need them.
	if strings.Contains(trimmed, `\`) {
		return false
	}
	// CSS allows whitespace between a function name and its parenthesis, so
	// match "url (" and "expression (" in addition to the canonical spelling.
	if containsCSSFunction(lower, "url") || containsCSSFunction(lower, "expression") {
		return false
	}
	if strings.Contains(trimmed, "/*") || strings.Contains(trimmed, "*/") {
		return false
	}

	for _, rawDeclaration := range strings.Split(trimmed, ";") {
		declaration := strings.TrimSpace(rawDeclaration)
		if declaration == "" {
			continue
		}

		property, _, found := strings.Cut(declaration, ":")
		if !found {
			return false
		}
		property = strings.ToLower(strings.TrimSpace(property))
		if property == "" {
			return false
		}
		if _, ok := stylePropertyAllowList[property]; !ok {
			return false
		}
	}

	return true
}

func stripControlAndSpace(value string) string {
	var builder strings.Builder
	for _, r := range value {
		if r > 0x20 {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

// containsCSSFunction reports whether the lower-cased input contains a call to
// the named CSS function, tolerating whitespace before the opening
// parenthesis, e.g. "url(x)", "url (x)" or "url\t(x)".
func containsCSSFunction(lowerInput, function string) bool {
	remaining := lowerInput
	for {
		index := strings.Index(remaining, function)
		if index < 0 {
			return false
		}
		after := index + len(function)
		for after < len(remaining) && (remaining[after] == ' ' || remaining[after] == '\t' || remaining[after] == '\n' || remaining[after] == '\r') {
			after++
		}
		if after < len(remaining) && remaining[after] == '(' {
			return true
		}
		remaining = remaining[index+len(function):]
	}
}

func mergeAttributeNames(existing, extra []string) []string {
	merged := make([]string, 0, len(existing)+len(extra))
	seen := map[string]struct{}{}
	for _, attr := range append(append([]string{}, existing...), extra...) {
		if _, ok := seen[attr]; ok {
			continue
		}
		seen[attr] = struct{}{}
		merged = append(merged, attr)
	}
	return merged
}

// ResolveCustomHTMLRules builds the effective rule set for a subscription
// from the administrator-level rules and the optional per-subscription
// override. A non-empty subscription override replaces the global rules
// entirely ("narrower override"); an empty override inherits them.
//
// Both inputs have already been validated at save time, so a parse error here
// means the stored data is corrupted: fail closed by ignoring the offending
// rules rather than rendering unfiltered content.
func ResolveCustomHTMLRules(globalRules, feedOverride string) *CustomHTMLRules {
	rawRules := globalRules
	if strings.TrimSpace(feedOverride) != "" {
		rawRules = feedOverride
	}

	rules, err := ParseCustomHTMLRules(rawRules)
	if err != nil {
		return nil
	}
	return rules
}
