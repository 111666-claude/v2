// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"miniflux.app/v2/internal/http/server/servertest"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/totp"
)

// These end-to-end tests boot the full Miniflux HTTP server backed by
// PostgreSQL and drive the real HTML/CSRF/cookie flow. They skip unless
// TEST_DATABASE_URL is set, like the other integration suites.
func totpTestDatabaseURL() string {
	return os.Getenv("TEST_DATABASE_URL")
}

func newTOTPTestServer(t *testing.T) *servertest.Server {
	t.Helper()
	if totpTestDatabaseURL() == "" {
		t.Skip("Set TEST_DATABASE_URL to a PostgreSQL database to run TOTP end-to-end tests")
	}
	srv, err := servertest.NewServer(totpTestDatabaseURL())
	if err != nil {
		t.Fatalf("Unable to start integration server: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

type totpBrowser struct {
	t      *testing.T
	base   string
	client *http.Client
}

func newTOTPBrowser(t *testing.T, base string) *totpBrowser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &totpBrowser{
		t:    t,
		base: base,
		// Never follow redirects automatically: the tests assert on the
		// exact 303/302 targets of the two-step flow.
		client: &http.Client{
			Jar: jar,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (b *totpBrowser) request(method, path string, form url.Values, headers map[string]string) *http.Response {
	b.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, b.base+path, body)
	if err != nil {
		b.t.Fatalf("Unable to build request %s %s: %v", method, path, err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := b.client.Do(req)
	if err != nil {
		b.t.Fatalf("Request %s %s failed: %v", method, path, err)
	}
	return resp
}

func (b *totpBrowser) get(path string) *http.Response {
	return b.request(http.MethodGet, path, nil, nil)
}

func (b *totpBrowser) post(path string, form url.Values) *http.Response {
	return b.request(http.MethodPost, path, form, nil)
}

func responseBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Unable to read response body: %v", err)
	}
	return string(data)
}

func (b *totpBrowser) csrfToken(path string) string {
	b.t.Helper()
	resp := b.get(path)
	body := responseBody(b.t, resp)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		b.t.Fatalf("Unable to parse HTML from %s: %v", path, err)
	}
	token, _ := doc.Find(`input[name="csrf"]`).Attr("value")
	if token == "" {
		token, _ = doc.Find("body").Attr("data-csrf-token")
	}
	if token == "" {
		b.t.Fatalf("No CSRF token found on %s (status %d)", path, resp.StatusCode)
	}
	return token
}

func randomTOTPUsername(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano()%1_000_000_000)
}

func createTOTPTestUser(t *testing.T, srv *servertest.Server, username, password string, admin bool) *model.User {
	t.Helper()
	user, err := srv.Store.CreateUser(&model.UserCreationRequest{
		Username: username,
		Password: password,
		IsAdmin:  admin,
	})
	if err != nil {
		t.Fatalf("Unable to create test user %q: %v", username, err)
	}
	t.Cleanup(func() {
		if err := srv.Store.RemoveUser(user.ID); err != nil {
			t.Errorf("Unable to remove test user %d: %v", user.ID, err)
		}
	})
	return user
}

// enrollTOTPThroughUI performs the voluntary enrollment flow with an already
// password-authenticated browser and returns the confirmed Base32 secret.
func enrollTOTPThroughUI(t *testing.T, b *totpBrowser, secretUser *model.User, password string) string {
	t.Helper()

	// Password login on a session without TOTP.
	csrf := b.csrfToken("/")
	loginResp := b.post("/login", url.Values{
		"csrf":     {csrf},
		"username": {secretUser.Username},
		"password": {password},
	})
	if loginResp.StatusCode != http.StatusFound {
		body := responseBody(t, loginResp)
		t.Fatalf("Password login before enrollment should redirect, got %d: %s", loginResp.StatusCode, body[:min(len(body), 500)])
	}
	responseBody(t, loginResp)

	// Open the enrollment page and read the generated secret.
	setupCSRF := b.csrfToken("/authentication/totp/setup")
	setupResp := b.get("/authentication/totp/setup")
	setupBody := responseBody(t, setupResp)
	if setupResp.StatusCode != http.StatusOK {
		t.Fatalf("TOTP setup page status = %d", setupResp.StatusCode)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(setupBody))
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimSpace(doc.Find("#totp-secret").Text())
	if secret == "" {
		t.Fatal("Setup page does not expose the Base32 secret in #totp-secret")
	}
	if _, err := totp.DecodeSecret(secret); err != nil {
		t.Fatalf("Setup secret %q is not valid Base32: %v", secret, err)
	}

	// The QR endpoint must serve a PNG for the pending secret.
	qrSrc, _ := doc.Find("img").Attr("src")
	if qrSrc == "" {
		t.Fatal("Setup page does not include a QR image")
	}
	qrResp := b.get(qrSrc)
	if qrResp.StatusCode != http.StatusOK || !strings.HasPrefix(qrResp.Header.Get("Content-Type"), "image/png") {
		t.Fatalf("QR endpoint status=%d content-type=%q", qrResp.StatusCode, qrResp.Header.Get("Content-Type"))
	}
	qrData, _ := io.ReadAll(qrResp.Body)
	qrResp.Body.Close()
	if len(qrData) < 100 {
		t.Fatalf("QR PNG is too small: %d bytes", len(qrData))
	}

	// Confirm with the current RFC 6238 code.
	code, err := totp.Generate(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	confirmResp := b.post("/authentication/totp/setup", url.Values{
		"csrf": {setupCSRF},
		"code": {code},
	})
	location := confirmResp.Header.Get("Location")
	responseBody(t, confirmResp)
	if confirmResp.StatusCode != http.StatusFound || location != "/authentication" {
		t.Fatalf("Enrollment confirmation should redirect to /authentication, got status=%d location=%q", confirmResp.StatusCode, location)
	}

	return secret
}

func totpCodeAt(secret string, when time.Time) string {
	code, err := totp.Generate(secret, when)
	if err != nil {
		panic(err)
	}
	return code
}

func wrongTOTPCode(secret string) string {
	real := totpCodeAt(secret, time.Now())
	value, _ := strconv.Atoi(real)
	return fmt.Sprintf("%06d", (value+1)%1_000_000)
}

// TestTOTPEnrollmentLoginReplayAndAPIRules exercises the full happy path,
// replay rejection and the API-key/Basic compatibility rules.
func TestTOTPEnrollmentLoginReplayAndAPIRules(t *testing.T) {
	srv := newTOTPTestServer(t)

	username := randomTOTPUsername("totp_e2e")
	password := "TotpTest-Password-2026"
	user := createTOTPTestUser(t, srv, username, password, false)

	// Enroll through the settings UI.
	enrollBrowser := newTOTPBrowser(t, srv.URL)
	secret := enrollTOTPThroughUI(t, enrollBrowser, user, password)

	stored, err := srv.Store.UserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.TOTPEnabled || stored.TOTPSecret != secret {
		t.Fatalf("TOTP not persisted correctly: enabled=%v secret-match=%v", stored.TOTPEnabled, stored.TOTPSecret == secret)
	}
	if stored.TOTPLastCounter != 0 {
		t.Fatalf("Enrollment must leave the login replay counter at 0, got %d", stored.TOTPLastCounter)
	}

	// Compatibility rule: the session that performed enrollment stays valid.
	authResp := enrollBrowser.get("/authentication")
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("Existing enrollment session should remain valid after enabling TOTP, got %d", authResp.StatusCode)
	}
	authBody := responseBody(t, authResp)
	if !strings.Contains(authBody, "TOTP is enabled") {
		t.Fatal("Authentication page should show TOTP enabled status")
	}

	// Create an API key directly in the store (the API itself rejects Basic
	// auth for TOTP users, so key provisioning is done out of band in tests).
	apiKey, err := srv.Store.CreateAPIKey(user.ID, "totp-e2e-key")
	if err != nil {
		t.Fatal(err)
	}

	// API key access keeps working and never exposes the seed.
	apiReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/me", nil)
	apiReq.Header.Set("X-Auth-Token", apiKey.Token)
	apiResp, err := http.DefaultClient.Do(apiReq)
	if err != nil {
		t.Fatal(err)
	}
	apiBody := responseBody(t, apiResp)
	if apiResp.StatusCode != http.StatusOK {
		t.Fatalf("API key request should succeed after TOTP enrollment, got %d: %s", apiResp.StatusCode, apiBody)
	}
	var me map[string]any
	if err := json.Unmarshal([]byte(apiBody), &me); err != nil {
		t.Fatalf("Invalid JSON from /v1/me: %v", err)
	}
	if enabled, _ := me["totp_enabled"].(bool); !enabled {
		t.Fatalf("API user payload should report totp_enabled=true, got %v", me["totp_enabled"])
	}
	if strings.Contains(apiBody, "totp_secret") || strings.Contains(apiBody, secret) {
		t.Fatalf("API response must not contain the TOTP seed or totp_secret field: %s", apiBody)
	}

	// Username/password Basic auth on the REST API is disabled for TOTP users.
	basicReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/me", nil)
	basicReq.SetBasicAuth(username, password)
	basicResp, err := http.DefaultClient.Do(basicReq)
	if err != nil {
		t.Fatal(err)
	}
	if basicResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("Basic auth with password should be rejected for TOTP users, got %d", basicResp.StatusCode)
	}
	responseBody(t, basicResp)

	// New web login: password step leads to the TOTP step.
	loginBrowser := newTOTPBrowser(t, srv.URL)
	csrf := loginBrowser.csrfToken("/")
	loginResp := loginBrowser.post("/login", url.Values{
		"csrf":     {csrf},
		"username": {username},
		"password": {password},
	})
	if loginResp.StatusCode != http.StatusFound || loginResp.Header.Get("Location") != "/two-factor" {
		body := responseBody(t, loginResp)
		t.Fatalf("Password step should redirect to /two-factor, got status=%d location=%q body=%s",
			loginResp.StatusCode, loginResp.Header.Get("Location"), body[:min(len(body), 400)])
	}
	responseBody(t, loginResp)

	twoFactorCSRF := loginBrowser.csrfToken("/two-factor")
	pageResp := loginBrowser.get("/two-factor")
	pageBody := responseBody(t, pageResp)
	if pageResp.StatusCode != http.StatusOK || !strings.Contains(pageBody, "Two-Factor Authentication") || !strings.Contains(pageBody, username) {
		t.Fatalf("Two-factor page not rendered correctly: status=%d", pageResp.StatusCode)
	}

	// Wrong code is rejected and the challenge stays on the code page.
	wrongResp := loginBrowser.post("/two-factor", url.Values{
		"csrf": {twoFactorCSRF},
		"code": {wrongTOTPCode(secret)},
	})
	wrongBody := responseBody(t, wrongResp)
	if wrongResp.StatusCode != http.StatusOK || !strings.Contains(wrongBody, "Invalid or expired verification code") {
		t.Fatalf("Wrong TOTP code should re-render the page with an error, got status=%d body=%s", wrongResp.StatusCode, wrongBody[:min(len(wrongBody), 400)])
	}

	// Valid code completes login and establishes an authenticated session.
	goodCode := totpCodeAt(secret, time.Now())
	okResp := loginBrowser.post("/two-factor", url.Values{
		"csrf": {twoFactorCSRF},
		"code": {goodCode},
	})
	if okResp.StatusCode != http.StatusFound {
		body := responseBody(t, okResp)
		t.Fatalf("Valid TOTP code should redirect after login, got %d: %s", okResp.StatusCode, body[:min(len(body), 400)])
	}
	okLocation := okResp.Header.Get("Location")
	responseBody(t, okResp)
	if okLocation == "/two-factor" {
		t.Fatalf("Valid TOTP code must not return to the two-factor page")
	}
	unreadResp := loginBrowser.get("/unread")
	if unreadResp.StatusCode != http.StatusOK {
		t.Fatalf("Session after TOTP login should access /unread, got %d -> %s", unreadResp.StatusCode, unreadResp.Header.Get("Location"))
	}
	responseBody(t, unreadResp)

	// Replay: the just-used code must not complete a second login ceremony.
	replayBrowser := newTOTPBrowser(t, srv.URL)
	replayCSRF := replayBrowser.csrfToken("/")
	replayLogin := replayBrowser.post("/login", url.Values{
		"csrf":     {replayCSRF},
		"username": {username},
		"password": {password},
	})
	if replayLogin.StatusCode != http.StatusFound || replayLogin.Header.Get("Location") != "/two-factor" {
		t.Fatalf("Second password step should still require TOTP, got %d %q", replayLogin.StatusCode, replayLogin.Header.Get("Location"))
	}
	responseBody(t, replayLogin)
	replayCodeCSRF := replayBrowser.csrfToken("/two-factor")
	replayResp := replayBrowser.post("/two-factor", url.Values{
		"csrf": {replayCodeCSRF},
		"code": {goodCode}, // the exact code already consumed above
	})
	replayBody := responseBody(t, replayResp)
	if replayResp.StatusCode == http.StatusFound {
		t.Fatalf("Replaying an accepted TOTP code must not log in, got redirect %q", replayResp.Header.Get("Location"))
	}
	if !strings.Contains(replayBody, "Invalid or expired verification code") {
		t.Fatalf("Replayed code should produce the invalid-code error, body=%s", replayBody[:min(len(replayBody), 400)])
	}

	// Administrator API reset recovers the account and revokes sessions,
	// without ever exposing the seed.
	admin := createTOTPTestUser(t, srv, randomTOTPUsername("totp_admin"), "Admin-Totp-Password-2026", true)
	adminKey, err := srv.Store.CreateAPIKey(admin.ID, "totp-admin-reset-key")
	if err != nil {
		t.Fatal(err)
	}
	resetReq, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/v1/users/%d/totp", srv.URL, user.ID), nil)
	resetReq.Header.Set("X-Auth-Token", adminKey.Token)
	resetResp, err := http.DefaultClient.Do(resetReq)
	if err != nil {
		t.Fatal(err)
	}
	if resetResp.StatusCode != http.StatusNoContent {
		body := responseBody(t, resetResp)
		t.Fatalf("Admin TOTP reset should return 204, got %d: %s", resetResp.StatusCode, body)
	}
	responseBody(t, resetResp)

	resetUser, err := srv.Store.UserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resetUser.TOTPEnabled || resetUser.TOTPSecret != "" {
		t.Fatal("Admin reset must clear the TOTP seed and flag")
	}

	// Sessions of the recovered user are revoked (both enrollment and login jars).
	for name, b := range map[string]*totpBrowser{"enroll": enrollBrowser, "login": loginBrowser, "replay": replayBrowser} {
		resp := b.get("/authentication")
		loc := resp.Header.Get("Location")
		responseBody(t, resp)
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/?redirect_url=") {
			t.Fatalf("Session %s should be revoked after admin reset, got status=%d location=%q", name, resp.StatusCode, loc)
		}
	}

	// After reset the account signs in with password only.
	postResetBrowser := newTOTPBrowser(t, srv.URL)
	postCSRF := postResetBrowser.csrfToken("/")
	postLogin := postResetBrowser.post("/login", url.Values{
		"csrf":     {postCSRF},
		"username": {username},
		"password": {password},
	})
	if postLogin.StatusCode != http.StatusFound || postLogin.Header.Get("Location") == "/two-factor" {
		t.Fatalf("After admin reset password login should bypass TOTP, got %d location=%q", postLogin.StatusCode, postLogin.Header.Get("Location"))
	}
	responseBody(t, postLogin)
}

// TestTOTPFailureLockoutAndAdminWebReset verifies the bounded attempt policy
// and the administrator web recovery path.
func TestTOTPFailureLockoutAndAdminWebReset(t *testing.T) {
	srv := newTOTPTestServer(t)

	username := randomTOTPUsername("totp_lock")
	password := "Lockout-Test-Password-2026"
	user := createTOTPTestUser(t, srv, username, password, false)

	enrollBrowser := newTOTPBrowser(t, srv.URL)
	secret := enrollTOTPThroughUI(t, enrollBrowser, user, password)

	b := newTOTPBrowser(t, srv.URL)
	csrf := b.csrfToken("/")
	loginResp := b.post("/login", url.Values{"csrf": {csrf}, "username": {username}, "password": {password}})
	if loginResp.StatusCode != http.StatusFound || loginResp.Header.Get("Location") != "/two-factor" {
		t.Fatalf("Expected TOTP step, got %d %q", loginResp.StatusCode, loginResp.Header.Get("Location"))
	}
	responseBody(t, loginResp)
	codeCSRF := b.csrfToken("/two-factor")

	wrong := wrongTOTPCode(secret)
	for attempt := 1; attempt <= totpMaxFailuresForTest; attempt++ {
		resp := b.post("/two-factor", url.Values{"csrf": {codeCSRF}, "code": {wrong}})
		body := responseBody(t, resp)
		if attempt < totpMaxFailuresForTest {
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Invalid or expired verification code") {
				t.Fatalf("Attempt %d: expected ordinary error page (200), got %d", attempt, resp.StatusCode)
			}
		} else {
			if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "temporarily locked") {
				t.Fatalf("Attempt %d: expected 429 lockout page, got %d body=%s", attempt, resp.StatusCode, body[:min(len(body), 400)])
			}
		}
	}

	// Even the correct code is rejected while the lockout is active.
	good := totpCodeAt(secret, time.Now())
	lockedResp := b.post("/two-factor", url.Values{"csrf": {codeCSRF}, "code": {good}})
	if lockedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("Correct code during lockout should be rejected with 429, got %d", lockedResp.StatusCode)
	}
	responseBody(t, lockedResp)

	// Administrator recovers the account from the web user edit page.
	admin := createTOTPTestUser(t, srv, randomTOTPUsername("totp_admin_web"), "Admin-Web-Password-2026", true)
	adminBrowser := newTOTPBrowser(t, srv.URL)
	adminCSRF := adminBrowser.csrfToken("/")
	adminLogin := adminBrowser.post("/login", url.Values{"csrf": {adminCSRF}, "username": {admin.Username}, "password": {"Admin-Web-Password-2026"}})
	if adminLogin.StatusCode != http.StatusFound {
		t.Fatalf("Admin login failed: %d", adminLogin.StatusCode)
	}
	responseBody(t, adminLogin)

	editCSRF := adminBrowser.csrfToken(fmt.Sprintf("/users/%d/edit", user.ID))
	editResp := adminBrowser.get(fmt.Sprintf("/users/%d/edit", user.ID))
	editBody := responseBody(t, editResp)
	if editResp.StatusCode != http.StatusOK || !strings.Contains(editBody, "Reset TOTP device") {
		t.Fatalf("Admin edit page should show the TOTP reset action, status=%d", editResp.StatusCode)
	}

	resetResp := adminBrowser.post(fmt.Sprintf("/users/%d/totp/reset", user.ID), url.Values{"csrf": {editCSRF}})
	if resetResp.StatusCode != http.StatusFound || resetResp.Header.Get("Location") != fmt.Sprintf("/users/%d/edit", user.ID) {
		body := responseBody(t, resetResp)
		t.Fatalf("Web TOTP reset should redirect to the edit page, got %d %q body=%s", resetResp.StatusCode, resetResp.Header.Get("Location"), body[:min(len(body), 300)])
	}
	responseBody(t, resetResp)

	resetUser, err := srv.Store.UserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resetUser.TOTPEnabled {
		t.Fatal("Web admin reset should disable TOTP")
	}

	// The locked-out browser still holds its anonymous challenge session,
	// but the reset cleared the user's TOTP: submitting the code step now
	// aborts the challenge and sends the user back to the password login.
	afterResetResp := b.post("/two-factor", url.Values{"csrf": {codeCSRF}, "code": {good}})
	if afterResetResp.StatusCode != http.StatusFound || afterResetResp.Header.Get("Location") != "/" {
		body := responseBody(t, afterResetResp)
		t.Fatalf("Expected the code step to redirect to / after reset, got %d %q body=%s",
			afterResetResp.StatusCode, afterResetResp.Header.Get("Location"), body[:min(len(body), 300)])
	}
	responseBody(t, afterResetResp)

	// The user can log in with the password alone again.
	recovered := newTOTPBrowser(t, srv.URL)
	recoveredCSRF := recovered.csrfToken("/")
	recoveredLogin := recovered.post("/login", url.Values{"csrf": {recoveredCSRF}, "username": {username}, "password": {password}})
	if recoveredLogin.StatusCode != http.StatusFound || recoveredLogin.Header.Get("Location") == "/two-factor" {
		t.Fatalf("Recovered user should log in with password only, got %d %q", recoveredLogin.StatusCode, recoveredLogin.Header.Get("Location"))
	}
	responseBody(t, recoveredLogin)
}

const totpMaxFailuresForTest = 5
