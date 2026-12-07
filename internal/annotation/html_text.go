// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package annotation // import "miniflux.app/v2/internal/annotation"

import (
	"strings"

	"golang.org/x/net/html"
)

// blockElements are HTML elements whose boundaries act as text separators.
// Emitting whitespace around them keeps sentences from different paragraphs
// from being concatenated when the plain-text canonical form is built.
var blockElements = map[string]bool{
	"address": true, "article": true, "aside": true, "blockquote": true,
	"br": true, "dd": true, "div": true, "dl": true, "dt": true,
	"fieldset": true, "figcaption": true, "figure": true, "footer": true,
	"form": true, "h1": true, "h2": true, "h3": true, "h4": true,
	"h5": true, "h6": true, "header": true, "hr": true, "li": true,
	"main": true, "nav": true, "ol": true, "p": true, "pre": true,
	"section": true, "table": true, "tbody": true, "td": true,
	"tfoot": true, "th": true, "thead": true, "tr": true, "ul": true,
}

// discardedElements are ignored entirely when extracting article text.
var discardedElements = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true,
}

// PlainTextFromHTML converts sanitized article HTML into the canonical plain
// text used for anchor coordinates. Block boundaries become whitespace and the
// result is normalized by Normalize, so the returned string is already in the
// coordinate space of the anchor engine.
func PlainTextFromHTML(htmlContent string) string {
	if strings.TrimSpace(htmlContent) == "" {
		return ""
	}

	doc, err := html.Parse(strings.NewReader(htmlContent))
	if err != nil {
		// html.Parse rarely returns an error; fall back to a tag-stripped
		// view so anchoring still works on malformed input.
		return Normalize(stripTags(htmlContent))
	}

	var builder strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		switch node.Type {
		case html.TextNode:
			builder.WriteString(node.Data)
			return
		case html.ElementNode:
			if discardedElements[node.Data] {
				return
			}
			if blockElements[node.Data] {
				builder.WriteByte(' ')
			}
		}

		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}

		if node.Type == html.ElementNode && blockElements[node.Data] {
			builder.WriteByte(' ')
		}
	}

	walk(doc)
	return Normalize(builder.String())
}

// stripTags is a defensive fallback for unparseable HTML. It removes tags and
// decodes the most common entities; the anchor normalization handles the rest.
func stripTags(content string) string {
	var builder strings.Builder
	inTag := false
	for _, r := range content {
		switch r {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				builder.WriteRune(r)
			}
		}
	}
	return html.UnescapeString(builder.String())
}
