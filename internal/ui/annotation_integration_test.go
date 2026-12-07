// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/model"
)

const (
	uiAnnoBody = "" +
		"UI body token uibodytoken5519.\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	uiAnnoSentenceA = "书页间夹着一枚银杏书签，叶脉依然清晰。"
	uiAnnoSentenceB = "傍晚时分，我把两行批注写在书页的空白处。"
	uiNoteMarker    = "ui-private-note-marker-2e8b41"
)

var csrfTokenPattern = regexp.MustCompile(`data-csrf-token="([^"]+)"`)

// TestUIAnnotationRenderingAndPrivacy drives the real web UI through a login
// session: the owner entry page renders the private annotation (quote + note +
// status), the same data is available through the session JSON endpoints with
// CSRF and version conditions, and the public share page never contains the
// private note or the annotation section.
func TestUIAnnotationRenderingAndPrivacy(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("Set TEST_DATABASE_URL to a PostgreSQL database to run UI integration tests")
	}

	testServer, err := servertest.NewServer(databaseURL)
	if err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(testServer.Close)
	store := testServer.Store

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	username := "ui_anno_" + suffix
	password := "ui-anno-password"

	user, err := store.CreateUser(&model.UserCreationRequest{Username: username, Password: password, IsAdmin: false})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.RemoveUser(user.ID) })

	category, err := store.CreateCategory(user.ID, &model.CategoryCreationRequest{Title: "UI Annotation Category"})
	if err != nil {
		t.Fatal(err)
	}
	feed := &model.Feed{
		UserID: user.ID, Category: category, Title: "UI Annotation Feed",
		FeedURL: "https://example.org/ui-anno-feed-" + suffix, SiteURL: "https://example.org",
	}
	if err := store.CreateFeed(feed); err != nil {
		t.Fatal(err)
	}
	entry := &model.Entry{
		UserID: user.ID, FeedID: feed.ID, Hash: "ui-anno-entry-" + suffix,
		Title: "UI Annotation Entry", URL: "https://example.org/ui-anno-entry-" + suffix,
		Content: uiAnnoBody, Date: time.Now().UTC(), Status: model.EntryStatusUnread,
	}
	if _, err := store.InsertEntryForFeed(user.ID, feed.ID, entry); err != nil {
		t.Fatal(err)
	}

	// Seed one private annotation directly through the storage layer.
	seeded, err := store.CreateAnnotation(user.ID, entry.ID, &model.AnnotationCreationRequest{
		Quote: uiAnnoSentenceA,
		Note:  uiNoteMarker + " 手机上继续看",
	})
	if err != nil {
		t.Fatalf("seed annotation: %v", err)
	}

	// --- Login with a cookie jar and extract the CSRF token -----------------
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	loginPage := mustGet(t, client, testServer.URL+"/")
	csrfMatches := csrfTokenPattern.FindSubmatch(loginPage)
	if len(csrfMatches) != 2 {
		snippet := loginPage
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		t.Fatalf("login page should expose a CSRF token, body: %s", snippet)
	}
	csrfToken := string(csrfMatches[1])

	loginForm := url.Values{"csrf": {csrfToken}, "username": {username}, "password": {password}}
	loginResp, err := client.PostForm(testServer.URL+"/login", loginForm)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther && loginResp.StatusCode != http.StatusFound {
		t.Fatalf("login should redirect (302/303), got %d", loginResp.StatusCode)
	}

	// --- Owner entry page renders the private annotation -------------------
	entryPageURL := fmt.Sprintf("%s/feed/%d/entry/%d", testServer.URL, feed.ID, entry.ID)
	entryHTML := mustGet(t, client, entryPageURL)
	pageText := string(entryHTML)
	for _, want := range []string{
		"entry-annotations",
		"annotation-card",
		"annotation-status-active",
		uiAnnoSentenceA,
		uiNoteMarker,
		fmt.Sprintf(`data-annotation-id="%d"`, seeded.ID),
	} {
		if !strings.Contains(pageText, want) {
			t.Errorf("owner entry page missing %q", want)
		}
	}

	// --- Session JSON list endpoint ----------------------------------------
	listReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/entry/annotation/%d", testServer.URL, entry.ID), nil)
	listReq.Header.Set("X-Csrf-Token", csrfToken)
	listResp, err := client.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	listBody, _ := io.ReadAll(listResp.Body)
	listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("UI list status = %d body=%s", listResp.StatusCode, listBody)
	}
	var listPayload struct {
		Annotations []struct {
			ID      int64  `json:"id"`
			Note    string `json:"note"`
			Status  string `json:"status"`
			Version int64  `json:"version"`
		} `json:"annotations"`
	}
	if err := json.Unmarshal(listBody, &listPayload); err != nil {
		t.Fatal(err)
	}
	if len(listPayload.Annotations) != 1 || listPayload.Annotations[0].Note != uiNoteMarker+" 手机上继续看" {
		t.Fatalf("UI list payload unexpected: %s", listBody)
	}

	// --- Create through the UI JSON endpoint with CSRF ----------------------
	createBody := mustJSON(t, map[string]any{"quote": uiAnnoSentenceB, "note": "ui created note"})
	createReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/entry/annotation/%d", testServer.URL, entry.ID), bytes.NewReader(createBody))
	createReq.Header.Set("Content-Type", "application/json")
	createReq.Header.Set("X-Csrf-Token", csrfToken)
	createResp, err := client.Do(createReq)
	if err != nil {
		t.Fatal(err)
	}
	createData, _ := io.ReadAll(createResp.Body)
	createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("UI create status = %d body=%s", createResp.StatusCode, createData)
	}
	var createdUI struct {
		ID      int64  `json:"id"`
		Version int64  `json:"version"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(createData, &createdUI); err != nil {
		t.Fatal(err)
	}
	if createdUI.ID == 0 || createdUI.Version != 1 || createdUI.Status != "active" {
		t.Fatalf("unexpected UI-created annotation: %+v", createdUI)
	}

	// CSRF enforcement: a POST without the token is rejected.
	badReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/entry/annotation/%d", testServer.URL, entry.ID), bytes.NewReader(createBody))
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing CSRF token should be 400, got %d", badResp.StatusCode)
	}

	// --- Version-conditioned edit + conflict --------------------------------
	updateBody := mustJSON(t, map[string]any{"note": "ui edited note", "version": createdUI.Version})
	putReq, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("%s/annotation/%d", testServer.URL, createdUI.ID), bytes.NewReader(updateBody))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("X-Csrf-Token", csrfToken)
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putData, _ := io.ReadAll(putResp.Body)
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("UI update status = %d body=%s", putResp.StatusCode, putData)
	}
	var updatedUI struct {
		Version int64  `json:"version"`
		Note    string `json:"note"`
	}
	_ = json.Unmarshal(putData, &updatedUI)
	if updatedUI.Version != 2 || updatedUI.Note != "ui edited note" {
		t.Fatalf("UI update wrong: %+v", updatedUI)
	}

	staleBody := mustJSON(t, map[string]any{"note": "stale", "version": 1})
	staleReq, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("%s/annotation/%d", testServer.URL, createdUI.ID), bytes.NewReader(staleBody))
	staleReq.Header.Set("Content-Type", "application/json")
	staleReq.Header.Set("X-Csrf-Token", csrfToken)
	staleResp, err := client.Do(staleReq)
	if err != nil {
		t.Fatal(err)
	}
	staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusConflict {
		t.Fatalf("stale UI update should be 409, got %d", staleResp.StatusCode)
	}

	// --- Delete through the UI endpoint -------------------------------------
	deleteReq, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/annotation/%d", testServer.URL, createdUI.ID), nil)
	deleteReq.Header.Set("X-Csrf-Token", csrfToken)
	deleteResp, err := client.Do(deleteReq)
	if err != nil {
		t.Fatal(err)
	}
	deleteResp.Body.Close()
	if deleteResp.StatusCode != http.StatusNoContent {
		t.Fatalf("UI delete should be 204, got %d", deleteResp.StatusCode)
	}

	// --- Public share page must not leak the private note -------------------
	shareCode, _, err := store.EntryShareCode(user.ID, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	anonymous := &http.Client{}
	shareHTML := mustGet(t, anonymous, testServer.URL+"/share/"+shareCode)
	shareText := string(shareHTML)
	if strings.Contains(shareText, uiNoteMarker) {
		t.Fatal("public share page leaks the owner's private note marker")
	}
	if strings.Contains(shareText, "entry-annotations") {
		t.Fatal("public share page must not include the annotation section")
	}
	if !strings.Contains(shareText, "uibodytoken5519") || !strings.Contains(shareText, uiAnnoSentenceA) {
		t.Fatal("public share page should still render the article body")
	}
}

func mustGet(t *testing.T, client *http.Client, url string) []byte {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d body=%.300s", url, resp.StatusCode, body)
	}
	return body
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
