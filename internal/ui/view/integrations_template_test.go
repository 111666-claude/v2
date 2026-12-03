// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package view

import (
	"strings"
	"testing"

	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/template"
	"miniflux.app/v2/internal/ui/form"
)

// TestRenderIntegrationsNtfySummaryFields verifies the user-level Ntfy summary
// controls are rendered from the integration form and reflect the saved values.
func TestRenderIntegrationsNtfySummaryFields(t *testing.T) {
	configureTestOptions(t)

	engine := template.NewEngine("")
	engine.ParseTemplates()
	httpRequest, _ := webSessionRequest("/integrations")

	view := New(engine, httpRequest)
	view.Set("menu", "settings")
	view.Set("user", &model.User{ID: 1, Username: "tester"})
	view.Set("countUnread", 0)
	view.Set("countErrorFeeds", 0)
	view.Set("form", &form.IntegrationForm{
		NtfyEnabled:              true,
		NtfySummaryEnabled:       true,
		NtfySummaryWindowMinutes: 20,
	})

	html := string(view.Render("integrations"))

	for _, wanted := range []string{
		`name="ntfy_summary_enabled"`,
		`name="ntfy_summary_window_minutes"`,
		`id="form-ntfy-summary-window"`,
		`value="20"`,
	} {
		if !strings.Contains(html, wanted) {
			t.Errorf("rendered integrations page missing %q", wanted)
		}
	}

	// The summary checkbox must be checked when the form enables it.
	idx := strings.Index(html, `name="ntfy_summary_enabled"`)
	if idx < 0 {
		t.Fatal("summary checkbox not rendered")
	}
	checkboxSnippet := html[idx : idx+160]
	if !strings.Contains(checkboxSnippet, "checked") {
		t.Errorf("summary checkbox should be checked for an enabled form, snippet: %s", checkboxSnippet)
	}

	// With no configured window the number input falls back to the 15-minute
	// default offered by the template.
	view2 := New(engine, httpRequest)
	view2.Set("menu", "settings")
	view2.Set("user", &model.User{ID: 1, Username: "tester"})
	view2.Set("countUnread", 0)
	view2.Set("countErrorFeeds", 0)
	view2.Set("form", &form.IntegrationForm{NtfyEnabled: true})

	html2 := string(view2.Render("integrations"))
	idx = strings.Index(html2, `id="form-ntfy-summary-window"`)
	if idx < 0 {
		t.Fatal("summary window input not rendered for default form")
	}
	inputSnippet := html2[idx : idx+220]
	if !strings.Contains(inputSnippet, `value="15"`) {
		t.Errorf("default summary window input should offer 15 minutes, snippet: %s", inputSnippet)
	}
	checkboxIdx := strings.Index(html2, `name="ntfy_summary_enabled"`)
	if strings.Contains(html2[checkboxIdx:checkboxIdx+160], "checked") {
		t.Error("summary checkbox should not be checked when disabled")
	}
}
