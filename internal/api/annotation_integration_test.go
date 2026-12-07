// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/model"
)

// Fixed bodies for the HTTP-level annotation tests. They use the same two
// versions and repeated phrase as the anchor engine and storage tests.
const (
	apiAnnoBodyV1 = "" +
		"Alpha body token zzbodytoken7781 appears here.\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"风从窗缝里进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	apiAnnoBodyV2 = "" +
		"Alpha body token zzbodytoken7781 appears here.\n" +
		"【重新抓取的新版正文】开头新增了一段说明文字，记录这次修订。\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚银杏书签，叶脉依然清晰。\n" +
		"风从窗缝里吹进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	apiAnnoBodyV3 = "" +
		"Alpha body token zzbodytoken7781 appears here.\n" +
		"【重新抓取的新版正文】开头新增了一段说明文字，记录这次修订。\n" +
		"晨光落在书桌上，我翻开那本旧书。\n" +
		"书页间夹着一枚自制的枫叶书签，叶脉已经看不清了。\n" +
		"风从窗缝里吹进来，带着远处桂花的香气。\n" +
		"集市的旧书摊上也摆着一枚银杏书签，只是颜色更深。\n" +
		"傍晚时分，我把两行批注写在书页的空白处。"

	apiAnnoSentenceA = "书页间夹着一枚银杏书签，叶脉依然清晰。"
	apiAnnoSentenceB = "傍晚时分，我把两行批注写在书页的空白处。"

	// noteSecret is a unique marker that only ever exists inside a private note.
	apiAnnoNoteSecret = "zz-private-note-marker-9f3a2c7e"
)

type apiAnnotationEnv struct {
	t        *testing.T
	server   *servertest.Server
	baseURL  string
	username string
	password string
	userID   int64
	entryID  int64
}

func newAPIAnnotationEnv(t *testing.T) *apiAnnotationEnv {
	t.Helper()

	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip(skipIntegrationTestsMessage)
	}

	testServer, err := servertest.NewServer(databaseURL)
	if err != nil {
		t.Fatalf("start test server: %v", err)
	}
	t.Cleanup(testServer.Close)

	store := testServer.Store
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	username := "anno_api_" + suffix
	password := "anno-api-password"

	user, err := store.CreateUser(&model.UserCreationRequest{
		Username: username,
		Password: password,
		IsAdmin:  false,
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	t.Cleanup(func() { _ = store.RemoveUser(user.ID) })

	category, err := store.CreateCategory(user.ID, &model.CategoryCreationRequest{Title: "Annotation API Category"})
	if err != nil {
		t.Fatalf("create category: %v", err)
	}

	feed := &model.Feed{
		UserID:   user.ID,
		Category: category,
		Title:    "Annotation API Feed",
		FeedURL:  "https://example.org/anno-api-feed-" + suffix,
		SiteURL:  "https://example.org",
	}
	if err := store.CreateFeed(feed); err != nil {
		t.Fatalf("create feed: %v", err)
	}

	entry := &model.Entry{
		UserID:  user.ID,
		FeedID:  feed.ID,
		Hash:    "anno-api-entry-" + suffix,
		Title:   "Annotation API Entry",
		URL:     "https://example.org/anno-api-entry-" + suffix,
		Content: apiAnnoBodyV1,
		Date:    time.Now().UTC(),
		Status:  model.EntryStatusUnread,
	}
	if _, err := store.InsertEntryForFeed(user.ID, feed.ID, entry); err != nil {
		t.Fatalf("insert entry: %v", err)
	}

	return &apiAnnotationEnv{
		t:        t,
		server:   testServer,
		baseURL:  testServer.URL,
		username: username,
		password: password,
		userID:   user.ID,
		entryID:  entry.ID,
	}
}

// do performs an authenticated API request and returns status and body.
func (e *apiAnnotationEnv) do(method, path string, body any) (int, []byte) {
	e.t.Helper()

	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequest(method, e.baseURL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	request.SetBasicAuth(e.username, e.password)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		e.t.Fatalf("do request: %v", err)
	}
	defer response.Body.Close()

	data, err := io.ReadAll(response.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return response.StatusCode, data
}

func (e *apiAnnotationEnv) doAs(username, password, method, path string, body any) (int, []byte) {
	e.t.Helper()

	var reader io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, e.baseURL+path, reader)
	if err != nil {
		e.t.Fatal(err)
	}
	request.SetBasicAuth(username, password)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		e.t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, data
}

type apiAnnotation struct {
	ID             int64  `json:"id"`
	UserID         int64  `json:"user_id"`
	EntryID        int64  `json:"entry_id"`
	Quote          string `json:"quote"`
	Note           string `json:"note"`
	ContentVersion string `json:"content_version"`
	QuoteChecksum  string `json:"quote_checksum"`
	StartOffset    int64  `json:"start_offset"`
	EndOffset      int64  `json:"end_offset"`
	Status         string `json:"status"`
	Version        int64  `json:"version"`
}

func decodeAPIAnnotation(t *testing.T, data []byte) apiAnnotation {
	t.Helper()
	var annotation apiAnnotation
	if err := json.Unmarshal(data, &annotation); err != nil {
		t.Fatalf("decode annotation %q: %v", string(data), err)
	}
	return annotation
}

func TestAnnotationAPICRUDVersionConflictAndScoping(t *testing.T) {
	env := newAPIAnnotationEnv(t)

	// Create the first highlight with a private note.
	status, data := env.do(http.MethodPost, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), map[string]any{
		"quote": apiAnnoSentenceA,
		"note":  apiAnnoNoteSecret,
	})
	if status != http.StatusCreated {
		t.Fatalf("create annotation status = %d, body=%s", status, data)
	}
	first := decodeAPIAnnotation(t, data)
	if first.ID == 0 || first.Version != 1 || first.Status != "active" {
		t.Fatalf("unexpected created annotation: %+v", first)
	}
	if len(first.QuoteChecksum) != 64 || first.ContentVersion == "" {
		t.Fatalf("checksum/content version missing: %+v", first)
	}
	if first.Note != apiAnnoNoteSecret {
		t.Fatalf("note not returned: %q", first.Note)
	}

	// Create the second sentence highlight.
	status, data = env.do(http.MethodPost, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), map[string]any{
		"quote": apiAnnoSentenceB,
		"note":  "second sentence note",
	})
	if status != http.StatusCreated {
		t.Fatalf("create second annotation status = %d, body=%s", status, data)
	}
	second := decodeAPIAnnotation(t, data)

	// List returns both, reconciled and owner-visible.
	status, data = env.do(http.MethodGet, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), nil)
	if status != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", status, data)
	}
	var listResponse struct {
		Annotations []apiAnnotation `json:"annotations"`
	}
	if err := json.Unmarshal(data, &listResponse); err != nil {
		t.Fatal(err)
	}
	if len(listResponse.Annotations) != 2 {
		t.Fatalf("want 2 annotations, got %d: %s", len(listResponse.Annotations), data)
	}

	// Validation: empty quote and missing version.
	if status, data = env.do(http.MethodPost, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), map[string]any{
		"quote": "   ",
	}); status != http.StatusBadRequest {
		t.Fatalf("empty quote should be 400, got %d (%s)", status, data)
	}
	if status, data = env.do(http.MethodPut, fmt.Sprintf("/v1/annotations/%d", first.ID), map[string]any{
		"note": "no version",
	}); status != http.StatusBadRequest {
		t.Fatalf("missing version should be 400, got %d (%s)", status, data)
	}
	// Quote absent from the body is rejected.
	if status, data = env.do(http.MethodPost, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), map[string]any{
		"quote": "这句原话在正文里不存在。",
	}); status != http.StatusBadRequest {
		t.Fatalf("unfound quote should be 400, got %d (%s)", status, data)
	}

	// Concurrent edit with the current version succeeds and bumps.
	status, data = env.do(http.MethodPut, fmt.Sprintf("/v1/annotations/%d", first.ID), map[string]any{
		"note":    "edited on phone",
		"version": first.Version,
	})
	if status != http.StatusOK {
		t.Fatalf("versioned update status = %d, body=%s", status, data)
	}
	updated := decodeAPIAnnotation(t, data)
	if updated.Version != 2 || updated.Note != "edited on phone" {
		t.Fatalf("update not applied correctly: %+v", updated)
	}

	// A stale version must receive 409 Conflict and not overwrite.
	status, data = env.do(http.MethodPut, fmt.Sprintf("/v1/annotations/%d", first.ID), map[string]any{
		"note":    "stale overwrite",
		"version": first.Version,
	})
	if status != http.StatusConflict {
		t.Fatalf("stale version should be 409, got %d (%s)", status, data)
	}

	// The current version still wins on retry.
	status, data = env.do(http.MethodPut, fmt.Sprintf("/v1/annotations/%d", first.ID), map[string]any{
		"note":    "merged note",
		"version": updated.Version,
	})
	if status != http.StatusOK {
		t.Fatalf("retry update status = %d, body=%s", status, data)
	}
	final := decodeAPIAnnotation(t, data)
	if final.Version != 3 || final.Note != "merged note" {
		t.Fatalf("retry update wrong: %+v", final)
	}

	// Delete the second annotation.
	if status, _ := env.do(http.MethodDelete, fmt.Sprintf("/v1/annotations/%d", second.ID), nil); status != http.StatusNoContent {
		t.Fatalf("delete status = %d", status)
	}
	if status, data = env.do(http.MethodDelete, fmt.Sprintf("/v1/annotations/%d", second.ID), nil); status != http.StatusNotFound {
		t.Fatalf("second delete should be 404, got %d (%s)", status, data)
	}

	// Another user cannot see or touch the first user's entry annotations.
	otherSuffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	otherUser, err := env.server.Store.CreateUser(&model.UserCreationRequest{
		Username: "anno_api_other_" + otherSuffix,
		Password: "other-password",
		IsAdmin:  false,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.server.Store.RemoveUser(otherUser.ID) })

	if status, data := env.doAs("anno_api_other_"+otherSuffix, "other-password", http.MethodGet,
		fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), nil); status != http.StatusNotFound {
		t.Fatalf("other user listing annotations should be 404, got %d (%s)", status, data)
	}
	if status, data := env.doAs("anno_api_other_"+otherSuffix, "other-password", http.MethodPut,
		fmt.Sprintf("/v1/annotations/%d", first.ID), map[string]any{"note": "intrude", "version": 3}); status != http.StatusNotFound {
		t.Fatalf("other user updating annotation should be 404, got %d (%s)", status, data)
	}
	if status, _ := env.doAs("anno_api_other_"+otherSuffix, "other-password", http.MethodDelete,
		fmt.Sprintf("/v1/annotations/%d", first.ID), nil); status != http.StatusNotFound {
		t.Fatalf("other user deleting annotation should be 404, got %d", status)
	}

	// Unauthenticated requests are rejected.
	request, _ := http.NewRequest(http.MethodGet, env.baseURL+fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list should be 401, got %d", response.StatusCode)
	}
}

// TestAnnotationAPIReconcilesAcrossBodyVersions drives the HTTP list endpoint
// through V1 -> V2 -> V3 -> V2 and checks active/pending transitions.
func TestAnnotationAPIReconcilesAcrossBodyVersions(t *testing.T) {
	env := newAPIAnnotationEnv(t)

	status, data := env.do(http.MethodPost, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), map[string]any{
		"quote": apiAnnoSentenceA,
		"note":  "track me",
	})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, data)
	}
	created := decodeAPIAnnotation(t, data)

	replaceContent := func(content string) {
		t.Helper()
		entry := &model.Entry{ID: env.entryID, UserID: env.userID, Title: "Annotation API Entry", Content: content}
		if err := env.server.Store.UpdateEntryTitleAndContent(entry); err != nil {
			t.Fatalf("update content: %v", err)
		}
	}

	getStatus := func() string {
		t.Helper()
		status, data := env.do(http.MethodGet, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), nil)
		if status != http.StatusOK {
			t.Fatalf("list: %d %s", status, data)
		}
		var response struct {
			Annotations []apiAnnotation `json:"annotations"`
		}
		if err := json.Unmarshal(data, &response); err != nil {
			t.Fatal(err)
		}
		for _, a := range response.Annotations {
			if a.ID == created.ID {
				return a.Status
			}
		}
		t.Fatalf("annotation %d not in list", created.ID)
		return ""
	}

	// V1: active at creation.
	if got := getStatus(); got != "active" {
		t.Fatalf("V1 status = %q, want active", got)
	}

	// Re-fetch V2 with the sentence intact but shifted: still active.
	replaceContent(apiAnnoBodyV2)
	if got := getStatus(); got != "active" {
		t.Fatalf("V2 status = %q, want active", got)
	}

	// V3 rewrites the sentence: pending confirmation.
	replaceContent(apiAnnoBodyV3)
	if got := getStatus(); got != "pending" {
		t.Fatalf("V3 status = %q, want pending", got)
	}

	// Back to V2: accurate relocation restored.
	replaceContent(apiAnnoBodyV2)
	if got := getStatus(); got != "active" {
		t.Fatalf("back to V2 status = %q, want active", got)
	}
}

// TestAnnotationPrivateNoteAbsentFromSearchAndShare verifies the privacy
// boundary: the private note marker must never appear in entry search, entry
// detail or the public share page, while the owner's annotation API returns it.
func TestAnnotationPrivateNoteAbsentFromSearchAndShare(t *testing.T) {
	env := newAPIAnnotationEnv(t)

	status, data := env.do(http.MethodPost, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), map[string]any{
		"quote": apiAnnoSentenceA,
		"note":  apiAnnoNoteSecret + " 这是私人备注",
	})
	if status != http.StatusCreated {
		t.Fatalf("create annotation: %d %s", status, data)
	}

	// Owner can read the private note through the dedicated endpoint.
	status, data = env.do(http.MethodGet, fmt.Sprintf("/v1/entries/%d/annotations", env.entryID), nil)
	if status != http.StatusOK || !strings.Contains(string(data), apiAnnoNoteSecret) {
		t.Fatalf("owner annotation list should contain the private note: status=%d body=%s", status, data)
	}

	// Entry detail JSON must not carry annotations or the note.
	status, data = env.do(http.MethodGet, fmt.Sprintf("/v1/entries/%d", env.entryID), nil)
	if status != http.StatusOK {
		t.Fatalf("get entry: %d", status)
	}
	if strings.Contains(string(data), apiAnnoNoteSecret) {
		t.Fatalf("entry detail response leaks the private note: %s", data)
	}
	if strings.Contains(string(data), `"annotations"`) {
		t.Fatalf("entry detail must not embed annotations: %s", data)
	}

	// Search by the note marker: it must not match/index the note and the
	// response must never contain the marker.
	searchPath := "/v1/entries?search=" + url.QueryEscape(apiAnnoNoteSecret)
	status, data = env.do(http.MethodGet, searchPath, nil)
	if status != http.StatusOK {
		t.Fatalf("search status = %d body=%s", status, data)
	}
	if strings.Contains(string(data), apiAnnoNoteSecret) {
		t.Fatalf("search response leaks the private note: %s", data)
	}

	// Search by a body token still works (positive control for the search path).
	searchPath = "/v1/entries?search=" + url.QueryEscape("zzbodytoken7781")
	status, data = env.do(http.MethodGet, searchPath, nil)
	if status != http.StatusOK || !strings.Contains(string(data), `"total":1`) {
		t.Fatalf("body search should find the entry: status=%d body=%s", status, data)
	}
	if strings.Contains(string(data), apiAnnoNoteSecret) {
		t.Fatalf("body search response leaks the private note")
	}

	// Create a share code and fetch the public share page without credentials.
	shareCode, created, err := env.server.Store.EntryShareCode(env.userID, env.entryID)
	if err != nil {
		t.Fatalf("create share code: %v", err)
	}
	if !created || shareCode == "" {
		t.Fatalf("share code not created: %q created=%v", shareCode, created)
	}

	shareRequest, err := http.NewRequest(http.MethodGet, env.baseURL+"/share/"+shareCode, nil)
	if err != nil {
		t.Fatal(err)
	}
	shareResponse, err := http.DefaultClient.Do(shareRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer shareResponse.Body.Close()
	shareHTML, err := io.ReadAll(shareResponse.Body)
	if err != nil {
		t.Fatal(err)
	}
	if shareResponse.StatusCode != http.StatusOK {
		t.Fatalf("share page status = %d", shareResponse.StatusCode)
	}
	if strings.Contains(string(shareHTML), apiAnnoNoteSecret) {
		t.Fatalf("public share page leaks the private note: %s", shareHTML)
	}
	if strings.Contains(string(shareHTML), "entry-annotations") {
		t.Fatalf("public share page must not render the annotation section")
	}
	// The shared article body itself remains visible.
	if !strings.Contains(string(shareHTML), "zzbodytoken7781") || !strings.Contains(string(shareHTML), "银杏书签") {
		t.Fatalf("share page should render the article body, got %d bytes", len(shareHTML))
	}
}
