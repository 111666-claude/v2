// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sanitizer

import (
	"strings"
	"testing"

	"miniflux.app/v2/internal/config"
)

func TestParseCustomHTMLRules(t *testing.T) {
	testCases := []struct {
		name        string
		input       string
		wantErr     bool
		wantTag     string
		wantAttrs   []string
		wantIsEmpty bool
	}{
		{
			name:        "empty input yields no rules",
			input:       "",
			wantIsEmpty: true,
		},
		{
			name:        "whitespace and comments only",
			input:       "  \n# a comment\n\n",
			wantIsEmpty: true,
		},
		{
			name:      "tag with single attribute",
			input:     "code.class",
			wantTag:   "code",
			wantAttrs: []string{"class"},
		},
		{
			name:      "tag with several attributes and whitespace",
			input:     "div.data-note, title , id",
			wantTag:   "div",
			wantAttrs: []string{"data-note", "title", "id"},
		},
		{
			name:    "tag without attributes",
			input:   "mark",
			wantTag: "mark",
		},
		{
			name:      "multiple rules and comments",
			input:     "# keep code highlighting\ncode.class,id\n\n# custom mark\nmark",
			wantTag:   "code",
			wantAttrs: []string{"class", "id"},
		},
		{
			name:      "attributes are lower-cased",
			input:     "CODE.Class",
			wantTag:   "code",
			wantAttrs: []string{"class"},
		},
		{
			name:      "duplicate attributes are de-duplicated",
			input:     "code.class,class",
			wantTag:   "code",
			wantAttrs: []string{"class"},
		},
		{
			name:      "style attribute is parseable",
			input:     "p.style",
			wantTag:   "p",
			wantAttrs: []string{"style"},
		},
		{
			name:      "resource attributes are parseable",
			input:     "a.href\nimg.src",
			wantTag:   "a",
			wantAttrs: []string{"href"},
		},
		{
			name:    "reject event handler onclick",
			input:   "code.onclick",
			wantErr: true,
		},
		{
			name:    "reject any on-prefixed attribute",
			input:   "div.onmouseover",
			wantErr: true,
		},
		{
			name:    "reject script tag",
			input:   "script.src",
			wantErr: true,
		},
		{
			name:    "reject style tag",
			input:   "style",
			wantErr: true,
		},
		{
			name:    "reject iframe tag",
			input:   "iframe.src",
			wantErr: true,
		},
		{
			name:    "reject object/embed/form/input tags",
			input:   "object.data\nembed.src\nform.action\ninput.value",
			wantErr: true,
		},
		{
			name:    "reject srcdoc",
			input:   "iframe.srcdoc",
			wantErr: true,
		},
		{
			name:    "reject formaction",
			input:   "button.formaction",
			wantErr: true,
		},
		{
			name:    "reject malformed tag",
			input:   "<b>.class",
			wantErr: true,
		},
		{
			name:    "reject malformed attribute name",
			input:   "code.cl<ass",
			wantErr: true,
		},
		{
			name:    "reject dotted attribute",
			input:   "code.data.foo",
			wantErr: true,
		},
		{
			name:    "reject xlink href",
			input:   "svg.xlink:href",
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rules, err := ParseCustomHTMLRules(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error for %q, got rules: %+v", tc.input, rules)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantIsEmpty {
				if !rules.IsEmpty() {
					t.Fatalf("expected empty rules, got %+v", rules)
				}
				return
			}
			if !rules.IsTagAllowed(tc.wantTag) {
				t.Fatalf("expected tag %q to be allowed in %+v", tc.wantTag, rules.Tags)
			}
			for _, attr := range tc.wantAttrs {
				if !rules.IsAttributeAllowed(tc.wantTag, attr) {
					t.Errorf("expected attribute %q on %q to be allowed in %v", attr, tc.wantTag, rules.Tags[tc.wantTag])
				}
			}
		})
	}
}

func TestResolveCustomHTMLRules(t *testing.T) {
	t.Run("empty inputs produce no rules", func(t *testing.T) {
		if rules := ResolveCustomHTMLRules("", ""); !rules.IsEmpty() {
			t.Fatalf("expected no rules, got %+v", rules)
		}
	})

	t.Run("feed override replaces the global rules", func(t *testing.T) {
		rules := ResolveCustomHTMLRules("code.class", "mark.id")
		if !rules.IsTagAllowed("mark") {
			t.Errorf("expected feed-level mark rule to apply")
		}
		if rules.IsTagAllowed("code") {
			t.Errorf("expected global code rule to be replaced, not merged")
		}
	})

	t.Run("empty override inherits global rules", func(t *testing.T) {
		rules := ResolveCustomHTMLRules("code.class", "  \n ")
		if !rules.IsTagAllowed("code") || !rules.IsAttributeAllowed("code", "class") {
			t.Errorf("expected global rules to be inherited, got %+v", rules)
		}
	})

	t.Run("corrupt stored data fails closed", func(t *testing.T) {
		if rules := ResolveCustomHTMLRules("code.onclick", ""); rules != nil {
			t.Errorf("expected nil rules on parse error, got %+v", rules)
		}
	})
}

func sanitizeWithCustomRules(baseURL, rawHTML, rawRules string) string {
	rules, err := ParseCustomHTMLRules(rawRules)
	if err != nil {
		panic(err)
	}
	return SanitizeHTML(baseURL, rawHTML, &SanitizerOptions{CustomRules: rules})
}

func TestSanitizeWithCustomClassRule(t *testing.T) {
	input := `<pre><code class="language-go">fmt.Println("hello")</code></pre>`
	output := sanitizeWithCustomRules("https://example.org/", input, "code.class")

	if !strings.Contains(output, `class="language-go"`) {
		t.Errorf("expected language-go class to be preserved, got: %s", output)
	}
	if !strings.Contains(output, "<code") || !strings.Contains(output, "fmt.Println") {
		t.Errorf("expected code element and content to be preserved, got: %s", output)
	}
}

func TestSanitizeWithoutCustomRulesDropsClass(t *testing.T) {
	input := `<pre><code class="language-go">fmt.Println("hello")</code></pre>`
	output := SanitizeHTML("https://example.org/", input, &SanitizerOptions{})

	if strings.Contains(output, "language-go") {
		t.Errorf("class must be stripped when no custom rule is configured (legacy behavior), got: %s", output)
	}
}

func TestSanitizeCustomRuleRejectsEventHandlers(t *testing.T) {
	// Even with a broad-looking rule, event handler attributes can never pass.
	input := `<code class="language-go" onclick="alert(1)" onload="steal()">x</code>`
	output := sanitizeWithCustomRules("https://example.org/", input, "code.class")

	if strings.Contains(strings.ToLower(output), "onclick") ||
		strings.Contains(strings.ToLower(output), "onload") {
		t.Errorf("event handler must be stripped, got: %s", output)
	}
	if !strings.Contains(output, `class="language-go"`) {
		t.Errorf("safe class should still be preserved, got: %s", output)
	}
}

func TestSanitizeCustomRuleRejectsEventHandlerOnlyRuleAtSave(t *testing.T) {
	if _, err := ParseCustomHTMLRules("code.onclick"); err == nil {
		t.Fatal("onclick rule must be rejected at validation time")
	}
}

func TestSanitizeCustomRuleRejectsJavaScriptLinks(t *testing.T) {
	input := `<a href="javascript:alert(1)" title="x">click</a><a href=" javascript:alert(1)">spaced</a><a href="java&#x09;script:alert(1)">tab</a>`
	output := sanitizeWithCustomRules("https://example.org/", input, "a.href,title")

	if strings.Contains(strings.ToLower(output), "javascript:") {
		t.Errorf("javascript: URLs must never survive, got: %s", output)
	}
	// The safe anchor (title only, no href) keeps its content.
	if !strings.Contains(output, "click") {
		t.Errorf("anchor text should be rendered, got: %s", output)
	}
}

func TestSanitizeCustomRuleRejectsDataAndVBScriptURLs(t *testing.T) {
	input := `<a href="data:text/html,<script>alert(1)</script>">data</a><a href="vbscript:msgbox(1)">vbs</a>`
	output := sanitizeWithCustomRules("https://example.org/", input, "a.href")

	if strings.Contains(strings.ToLower(output), "data:") ||
		strings.Contains(strings.ToLower(output), "vbscript:") {
		t.Errorf("data:/vbscript: URLs must be rejected, got: %s", output)
	}
}

func TestSanitizeCustomRuleRejectsObfuscatedScriptURLs(t *testing.T) {
	// Whitespace, control characters and casing must not smuggle a handler URL.
	testCases := []string{
		`JaVaScRiPt:alert(1)`,
		"java\tscript:alert(1)",
		"java\nscript:alert(1)",
		" javascript:alert(1)",
		"VBScript:msgbox(1)",
	}
	for _, href := range testCases {
		input := `<a href="` + href + `">x</a>`
		output := sanitizeWithCustomRules("https://example.org/", input, "a.href")
		if strings.Contains(strings.ToLower(output), "script:") ||
			strings.Contains(strings.ToLower(output), "vbscript") {
			t.Errorf("obfuscated script URL %q must be rejected, got: %s", href, output)
		}
	}
}

func TestSanitizeCustomRuleKeepsSafeLinks(t *testing.T) {
	input := `<a href="/path?x=1" title="safe">link</a>`
	output := sanitizeWithCustomRules("https://example.org/", input, "a.href,title")

	if !strings.Contains(output, `href="https://example.org/path?x=1"`) {
		t.Errorf("safe relative link should be resolved and preserved, got: %s", output)
	}
	if !strings.Contains(output, `title="safe"`) {
		t.Errorf("custom title attribute should be preserved, got: %s", output)
	}
}

func TestSanitizeCustomTagIsAllowed(t *testing.T) {
	input := `<mark>highlighted</mark>`
	output := sanitizeWithCustomRules("https://example.org/", input, "mark")

	if !strings.Contains(output, "<mark>highlighted</mark>") {
		t.Errorf("custom tag should be rendered with its content, got: %s", output)
	}
}

func TestSanitizeCustomTagUnsafeAttributesDropped(t *testing.T) {
	input := `<mark onclick="alert(1)" class="hl">x</mark>`
	output := sanitizeWithCustomRules("https://example.org/", input, "mark.class")

	if strings.Contains(strings.ToLower(output), "onclick") {
		t.Errorf("event handler on custom tag must be stripped, got: %s", output)
	}
	if !strings.Contains(output, `class="hl"`) {
		t.Errorf("allowed class on custom tag should be preserved, got: %s", output)
	}
}

func TestSanitizeStyleAttributeValidation(t *testing.T) {
	testCases := []struct {
		name      string
		style     string
		preserved bool
	}{
		{"safe color and margin", "color: red; margin: 10px", true},
		{"unknown property", "behavior: url(xss.htc)", false},
		{"url in value", "background: url(https://evil.example/tracker.png)", false},
		{"url with whitespace before parenthesis", "background: url (https://evil.example/t.png)", false},
		{"url with tab before parenthesis", "background: url\t(x)", false},
		{"css expression", "width: expression(alert(1))", false},
		{"css expression with whitespace", "width: expression (alert(1))", false},
		{"escaped url via backslash", `background: \75 rl(x)`, false},
		{"import", "@import 'https://evil.example/x.css'", false},
		{"comment", "color: /* comment */ red", false},
		{"javascript reference", "color: javascript:alert(1)", false},
		{"empty value", "", false},
		{"declaration without colon", "color red", false},
		{"position property allowed", "position: relative; top: 2px", true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			input := `<p style="` + tc.style + `">text</p>`
			output := sanitizeWithCustomRules("https://example.org/", input, "p.style")
			hasStyle := strings.Contains(output, "style=")
			if tc.preserved && !hasStyle {
				t.Errorf("expected style to be preserved for %q, got: %s", tc.style, output)
			}
			if !tc.preserved && hasStyle {
				t.Errorf("expected style to be rejected for %q, got: %s", tc.style, output)
			}
		})
	}
}

func TestSanitizeBlockedTagsCanNeverBeEnabled(t *testing.T) {
	for _, rawRules := range []string{"script", "style", "noscript", "object"} {
		if _, err := ParseCustomHTMLRules(rawRules); err == nil {
			t.Errorf("rule %q must be rejected at validation time", rawRules)
		}
	}

	// Defense in depth: even if a blocked tag reached the renderer, the
	// built-in tag blocking still applies.
	input := `<script>alert(1)</script><p>safe</p>`
	output := SanitizeHTML("https://example.org/", input, &SanitizerOptions{})
	if strings.Contains(output, "<script") {
		t.Errorf("script tag must never render, got: %s", output)
	}
}

func TestSanitizeCustomRulesDoNotWeakenBuiltInProtections(t *testing.T) {
	// iframe domain checks rely on the global config, mirroring the other
	// iframe-related tests in this package.
	config.Opts = config.NewConfigOptions()

	// iframe is on the blocked custom-tag list, so an attempt to widen its
	// attributes fails at validation time.
	if _, err := ParseCustomHTMLRules("iframe.src"); err == nil {
		t.Fatal("iframe rules must be rejected at validation time")
	}

	// And at render time untrusted iframes remain blocked by the built-in
	// domain allow list regardless of any custom rules.
	input := `<iframe src="https://evil.example/frame"></iframe><img src="https://example.org/a.png" width="10">`
	output := sanitizeWithCustomRules("https://example.org/", input, "img.src,width")

	if strings.Contains(output, "evil.example") {
		t.Errorf("untrusted iframe must remain blocked, got: %s", output)
	}
	if !strings.Contains(output, "example.org/a.png") {
		t.Errorf("allowed image should be unaffected, got: %s", output)
	}
}

func TestSanitizePerFeedNarrowerOverride(t *testing.T) {
	html := `<code class="language-go" data-lang="go">x</code>`

	global := SanitizeHTML("https://example.org/", html, &SanitizerOptions{
		CustomRules: ResolveCustomHTMLRules("code.class,data-lang", ""),
	})
	if !strings.Contains(global, `class="language-go"`) || !strings.Contains(global, `data-lang="go"`) {
		t.Fatalf("global rules should allow both attributes, got: %s", global)
	}

	// The narrower feed override only allows class, so data-lang must go.
	overridden := SanitizeHTML("https://example.org/", html, &SanitizerOptions{
		CustomRules: ResolveCustomHTMLRules("code.class,data-lang", "code.class"),
	})
	if !strings.Contains(overridden, `class="language-go"`) {
		t.Errorf("feed override should keep class, got: %s", overridden)
	}
	if strings.Contains(overridden, "data-lang") {
		t.Errorf("feed override must narrow the global rules, got: %s", overridden)
	}
}
