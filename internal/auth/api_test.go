//
// api_test.go
// The app token, the gates and the JSON envelope, driven through the route
// table with real HTTP requests.
//
// Created: 2026-12-29
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/teams"
)

// appUserAgent is how the tests name themselves, which is how the iPhone app
// does.
const appUserAgent = "Feasible/1.0 (iPhone; iOS 27.2)"

// apiClient is the native app as far as the server can tell: no cookie jar, a
// JSON body, and a token in the Authorization header once it has one.
type apiClient struct {
	t      *testing.T
	app    *testApp
	server *httptest.Server
	token  string
}

// newAPIClient starts a test server for the application.
func newAPIClient(t *testing.T, app *testApp) *apiClient {
	t.Helper()

	server := httptest.NewServer(app)
	t.Cleanup(server.Close)

	return &apiClient{t: t, app: app, server: server}
}

// call sends one request and returns the status with the decoded JSON body. A
// body of nil sends none; an empty answer decodes to an empty map.
func (c *apiClient) call(method, path string, body any) (int, map[string]any) {
	c.t.Helper()

	var reader io.Reader

	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("encode the request body: %v", err)
		}

		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequest(method, c.server.URL+path, reader)
	if err != nil {
		c.t.Fatalf("build %s %s: %v", method, path, err)
	}

	request.Header.Set("User-Agent", appUserAgent)

	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}

	return c.send(request)
}

// send performs a prepared request without following redirects, so a test can
// see where a browser route tried to send the caller.
func (c *apiClient) send(request *http.Request) (int, map[string]any) {
	c.t.Helper()

	transport := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	response, err := transport.Do(request)
	if err != nil {
		c.t.Fatalf("%s %s: %v", request.Method, request.URL.Path, err)
	}
	defer closeResponseBody(c.t, response)

	raw, err := io.ReadAll(response.Body)
	if err != nil {
		c.t.Fatalf("read the %s %s answer: %v", request.Method, request.URL.Path, err)
	}

	decoded := map[string]any{}

	if strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			c.t.Fatalf("%s %s answered JSON that does not parse: %v\n%s", request.Method, request.URL.Path, err, raw)
		}
	}

	return response.StatusCode, decoded
}

// registerAPI signs a new account up through the app and proves its address
// with the emailed code. It returns the client, signed in and verified.
func registerAPI(t *testing.T, app *testApp, email string) *apiClient {
	t.Helper()

	c := newAPIClient(t, app)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email":    email,
		"name":     "Person",
		"password": "a long enough password",
	})
	if status != http.StatusCreated {
		t.Fatalf("registration answered %d: %v", status, body)
	}

	c.token, _ = body["token"].(string)

	code := extractCode(t, app.sent.last(t).Text)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"verify-email", map[string]string{"code": code})
	if status != http.StatusOK {
		t.Fatalf("verification answered %d: %v", status, body)
	}

	return c
}

// wantCode fails the test unless an answer is the expected refusal.
func wantCode(t *testing.T, status int, body map[string]any, wantStatus int, wantCode string) {
	t.Helper()

	if status != wantStatus || body["code"] != wantCode {
		t.Fatalf("got %d %v, want %d with code %q", status, body, wantStatus, wantCode)
	}

	if message, _ := body["error"].(string); message == "" {
		t.Fatalf("a refusal must carry a sentence for the person, got %v", body)
	}
}

// TestAppTokenIsReadOnlyWithItsPrefix checks which Authorization headers count
// as an app's. Anything else has to be left alone, because a proxy in front of
// a self-hosted install may put a bearer token of its own on every request.
func TestAppTokenIsReadOnlyWithItsPrefix(t *testing.T) {
	cases := []struct {
		header string
		token  string
		ok     bool
	}{
		{"Bearer fapp_abc", "abc", true},
		{"bearer fapp_abc", "abc", true},
		{"Bearer  fapp_abc ", "abc", true},
		{"", "", false},
		{"Bearer fapp_", "", false},
		{"Bearer eyJhbGciOiJSUzI1NiJ9.payload.signature", "", false},
		{"Bearer feas_abc", "", false},
		{"Basic fapp_abc", "", false},
		{"fapp_abc", "", false},
	}

	for _, tc := range cases {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.header != "" {
			request.Header.Set("Authorization", tc.header)
		}

		token, ok := appToken(request)
		if token != tc.token || ok != tc.ok {
			t.Errorf("appToken(%q) = %q, %v; want %q, %v", tc.header, token, ok, tc.token, tc.ok)
		}
	}
}

// TestAppTokenOpensTheSignedInRoutes checks that the token is a session and not
// a second kind of credential: the routes the browser reaches with its cookie
// answer the app the same way.
func TestAppTokenOpensTheSignedInRoutes(t *testing.T) {
	app := newTestApp(t)
	c := registerAPI(t, app, "person@example.com")

	status, _ := c.call(http.MethodGet, "/sites", nil)
	if status != http.StatusOK {
		t.Fatalf("the sites list should open for an app token, got %d", status)
	}

	c.token = ""

	status, _ = c.call(http.MethodGet, "/sites", nil)
	if status != http.StatusFound {
		t.Fatalf("the sites list should send a caller with no token to sign-in, got %d", status)
	}
}

// TestAppTokenNeedsNoFormToken checks that a write from the app is not held to
// the browser's form token, which it has no page to read from.
func TestAppTokenNeedsNoFormToken(t *testing.T) {
	app := newTestApp(t)
	c := registerAPI(t, app, "person@example.com")

	request, err := http.NewRequest(http.MethodPost, c.server.URL+"/folders",
		strings.NewReader(url.Values{"name": {"Clients"}}.Encode()))
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}

	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Authorization", "Bearer "+c.token)

	status, _ := c.send(request)
	if status == http.StatusForbidden {
		t.Fatal("a write carrying an app token was refused for want of a form token")
	}

	var folders int
	if err := app.store.DB().QueryRow("SELECT COUNT(*) FROM site_folders WHERE name = 'Clients'").Scan(&folders); err != nil {
		t.Fatalf("count folders: %v", err)
	}
	if folders != 1 {
		t.Fatalf("the folder should have been created, found %d", folders)
	}
}

// TestCookieSessionStillNeedsItsFormToken checks that the exemption is the app
// token's alone. A bearer token that is not ours changes nothing: the cookie
// still signs the browser in, and its writes still need the form token.
func TestCookieSessionStillNeedsItsFormToken(t *testing.T) {
	app := newTestApp(t)
	browser := registerAndVerify(t, app)

	send := func(method, path string, form url.Values) int {
		t.Helper()

		request, err := http.NewRequest(method, browser.server.URL+path, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatalf("build the request: %v", err)
		}

		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.payload.signature")

		response, err := browser.http.Do(request)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		closeResponseBody(t, response)

		return response.StatusCode
	}

	if status := send(http.MethodGet, "/sites", url.Values{}); status != http.StatusOK {
		t.Fatalf("a foreign bearer token must not sign the browser out, got %d", status)
	}

	if status := send(http.MethodPost, "/folders", url.Values{"name": {"Clients"}}); status != http.StatusForbidden {
		t.Fatalf("a cookie write with no form token must be refused, got %d", status)
	}
}

// TestAppTokenIsJudgedWithoutTheCookie checks that a request presenting an app
// token is never rescued by a cookie. Otherwise a page could pair a signed-in
// browser's cookie with any header and skip the form token.
func TestAppTokenIsJudgedWithoutTheCookie(t *testing.T) {
	app := newTestApp(t)
	browser := registerAndVerify(t, app)

	request, err := http.NewRequest(http.MethodGet, browser.server.URL+"/sites", nil)
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}

	request.Header.Set("Authorization", "Bearer "+AppTokenPrefix+"not-a-session")

	response, err := browser.http.Do(request)
	if err != nil {
		t.Fatalf("GET /sites: %v", err)
	}
	closeResponseBody(t, response)

	if response.StatusCode != http.StatusFound {
		t.Fatalf("a dead app token beside a live cookie should be signed out, got %d", response.StatusCode)
	}
}

// TestAPIRefusesACookieSession checks that the app's endpoints take the token
// and nothing else. They ask for no form token, so a cookie accepted here would
// be a credential any page in the browser could spend.
func TestAPIRefusesACookieSession(t *testing.T) {
	app := newTestApp(t)
	browser := registerAndVerify(t, app)

	response := browser.get(AppAPIPrefix + "me")
	defer closeResponseBody(t, response)

	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a cookie session should not open the app API, got %d", response.StatusCode)
	}
}

// TestAPISessionRefusesADeadToken checks the answer an app gets when its token
// has been revoked, which is what tells it to show the sign-in screen.
func TestAPISessionRefusesADeadToken(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	status, body := c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeUnauthenticated)

	c.token = AppTokenPrefix + "not-a-session"

	status, body = c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeUnauthenticated)
}

// TestAPIConfigDescribesTheInstall checks what the app learns before sign-in,
// on an open install and on one that has closed sign-up and runs the human
// check.
func TestAPIConfigDescribesTheInstall(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	status, body := c.call(http.MethodGet, AppAPIPrefix+"config", nil)
	if status != http.StatusOK {
		t.Fatalf("config answered %d: %v", status, body)
	}

	if body["registration_open"] != true || body["human_check_site_key"] != "" || body["commerce"] != true {
		t.Errorf("an open install with no human check described itself as %v", body)
	}
	if body["password_min_length"] != float64(MinPasswordLength) ||
		body["verification_code_digits"] != float64(VerificationCodeDigits) {
		t.Errorf("config should carry the form rules, got %v", body)
	}

	app.DisableRegistration = true
	app.DisableCommerce = true
	app.Turnstile = NewTurnstile("site-key", "secret-key")

	_, body = c.call(http.MethodGet, AppAPIPrefix+"config", nil)

	if body["registration_open"] != false || body["human_check_site_key"] != "site-key" || body["commerce"] != false {
		t.Errorf("a closed install with the human check described itself as %v", body)
	}
}

// TestAPIMeListsTheTeams checks that the app is told every team the person is
// in, their own first, and whether a two-factor policy is standing in the way.
func TestAPIMeListsTheTeams(t *testing.T) {
	app := newTestApp(t)
	c := registerAPI(t, app, "person@example.com")
	ctx := context.Background()

	user, err := app.store.UserByEmail(ctx, "person@example.com")
	if err != nil {
		t.Fatalf("read user: %v", err)
	}

	// A second team, owned by somebody else, that this person has joined.
	_, other, err := app.store.CreateUser(ctx, "boss@example.com", "Boss", "", "")
	if err != nil {
		t.Fatalf("create the second team: %v", err)
	}
	if _, err := app.store.DB().ExecContext(ctx, `
		INSERT INTO team_memberships (team_id, user_id, role, created_at) VALUES (?, ?, ?, ?)
	`, other.ID, user.ID, string(teams.RoleViewer), app.store.Now().Unix()); err != nil {
		t.Fatalf("join the second team: %v", err)
	}

	status, body := c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	if status != http.StatusOK {
		t.Fatalf("me answered %d: %v", status, body)
	}

	person, _ := body["user"].(map[string]any)
	if person["email"] != "person@example.com" || person["email_verified"] != true ||
		person["has_password"] != true || person["display_name"] != "Person" {
		t.Errorf("me described the person as %v", person)
	}

	for _, private := range []string{"password_hash", "PasswordHash", "totp_secret", "TOTPSecret"} {
		if _, leaked := person[private]; leaked {
			t.Errorf("me must not publish %s", private)
		}
	}

	list, _ := body["teams"].([]any)
	if len(list) != 2 {
		t.Fatalf("me should list both teams, got %v", body["teams"])
	}

	first, _ := list[0].(map[string]any)
	second, _ := list[1].(map[string]any)

	if first["role"] != string(teams.RoleOwner) || second["role"] != string(teams.RoleViewer) {
		t.Errorf("the person's own team should come first, got %v then %v", first, second)
	}
	if body["two_factor_setup_required"] != false {
		t.Errorf("no team demands two-factor yet, got %v", body["two_factor_setup_required"])
	}

	if err := app.store.SetRequire2FA(ctx, other.ID, true); err != nil {
		t.Fatalf("turn the policy on: %v", err)
	}

	_, body = c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	if body["two_factor_setup_required"] != true {
		t.Errorf("a team that demands two-factor should be reported, got %v", body)
	}
}

// TestAPIAnswersAnUnknownEndpointInJSON checks that a wrong path under the
// prefix is still something an app can decode.
func TestAPIAnswersAnUnknownEndpointInJSON(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	status, body := c.call(http.MethodGet, AppAPIPrefix+"no-such-thing", nil)
	wantCode(t, status, body, http.StatusNotFound, "not_found")
}

// TestAPIReadsOnlyOneLabelledJSONValue checks the body rules. The content type
// in particular is load-bearing: it is what a form on another site cannot
// send.
func TestAPIReadsOnlyOneLabelledJSONValue(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	cases := []struct {
		name        string
		contentType string
		body        string
		want        int
	}{
		{"a form", "application/x-www-form-urlencoded", "email=a@example.com&password=x", http.StatusUnsupportedMediaType},
		{"text that parses as JSON", "text/plain", `{"email":"a@example.com","password":"x"}`, http.StatusUnsupportedMediaType},
		{"no content type", "", `{"email":"a@example.com","password":"x"}`, http.StatusUnsupportedMediaType},
		{"not JSON", "application/json", `email=a`, http.StatusBadRequest},
		{"an unknown field", "application/json", `{"email":"a@example.com","password":"x","admin":true}`, http.StatusBadRequest},
		{"two values", "application/json", `{"email":"a@example.com","password":"x"}{}`, http.StatusBadRequest},
		{"too large", "application/json", `{"email":"` + strings.Repeat("a", apiBodyLimit) + `"}`, http.StatusRequestEntityTooLarge},
		{"with a charset", "application/json; charset=utf-8", `{"email":"a@example.com","password":"x"}`, http.StatusUnauthorized},
	}

	for _, tc := range cases {
		request, err := http.NewRequest(http.MethodPost, c.server.URL+AppAPIPrefix+"login", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("%s: build the request: %v", tc.name, err)
		}

		if tc.contentType != "" {
			request.Header.Set("Content-Type", tc.contentType)
		}

		status, body := c.send(request)
		if status != tc.want {
			t.Errorf("%s: got %d %v, want %d", tc.name, status, body, tc.want)
		}
	}
}
