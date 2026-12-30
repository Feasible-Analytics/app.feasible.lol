//
// api_auth_test.go
// Sign-up, sign-in and email verification as the native apps perform them.
//
// Created: 2026-12-29
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package auth

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestAPIRegisterSignsInBeforeTheAddressIsProven walks the whole sign-up: the
// account, the token, the emailed code, and the session that is then verified.
func TestAPIRegisterSignsInBeforeTheAddressIsProven(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email":    "  Person@Example.com ",
		"name":     "Person",
		"password": "a long enough password",
	})
	if status != http.StatusCreated {
		t.Fatalf("registration answered %d: %v", status, body)
	}

	token, _ := body["token"].(string)
	if !strings.HasPrefix(token, AppTokenPrefix) {
		t.Fatalf("the token should carry the app prefix, got %q", token)
	}

	person, _ := body["user"].(map[string]any)
	if person["email"] != "person@example.com" || person["email_verified"] != false {
		t.Fatalf("a new account should be normalised and unverified, got %v", person)
	}

	// The database must not hold the token itself.
	var stored string
	if err := app.store.DB().QueryRow("SELECT token_hash FROM user_sessions").Scan(&stored); err != nil {
		t.Fatalf("read the session row: %v", err)
	}
	if strings.Contains(token, stored) || stored != HashToken(strings.TrimPrefix(token, AppTokenPrefix)) {
		t.Fatal("the session row should hold the hash of the token and nothing else")
	}

	c.token = token

	// An unverified session can ask who it is, which is how the app notices a
	// verification that happened through the emailed link.
	status, body = c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	if status != http.StatusOK {
		t.Fatalf("me should answer an unverified session, got %d: %v", status, body)
	}

	status, body = c.call(http.MethodPost, AppAPIPrefix+"verify-email", map[string]string{"code": "00000000"})
	wantCode(t, status, body, http.StatusBadRequest, apiCodeVerificationWrong)

	code := extractCode(t, app.sent.last(t).Text)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"verify-email", map[string]string{"code": code})
	if status != http.StatusOK {
		t.Fatalf("verification answered %d: %v", status, body)
	}

	person, _ = body["user"].(map[string]any)
	if person["email_verified"] != true {
		t.Fatalf("the address should now be proven, got %v", person)
	}

	// Verifying twice is a success: the link in the email may have got there
	// first.
	status, _ = c.call(http.MethodPost, AppAPIPrefix+"verify-email", map[string]string{"code": code})
	if status != http.StatusOK {
		t.Fatalf("verifying a proven address should succeed, got %d", status)
	}
}

// TestAPIRegisterRefusesWhatTheFormRefuses checks each reason a sign-up is
// turned away, and that none of them leaves an account behind.
func TestAPIRegisterRefusesWhatTheFormRefuses(t *testing.T) {
	app := newTestApp(t)
	registerAPI(t, app, "taken@example.com")

	c := newAPIClient(t, app)

	cases := []struct {
		name     string
		email    string
		password string
		status   int
		code     string
	}{
		{"not an address", "nobody", "a long enough password", http.StatusBadRequest, apiCodeEmailInvalid},
		{"a short password", "new@example.com", "abc", http.StatusBadRequest, apiCodePasswordInvalid},
		{"an address in use", "taken@example.com", "a long enough password", http.StatusConflict, apiCodeEmailTaken},
	}

	for _, tc := range cases {
		status, body := c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
			"email": tc.email, "password": tc.password,
		})

		if status != tc.status || body["code"] != tc.code {
			t.Errorf("%s: got %d %v, want %d %q", tc.name, status, body, tc.status, tc.code)
		}
		if _, issued := body["token"]; issued {
			t.Errorf("%s: a refused sign-up must not issue a token", tc.name)
		}
	}

	var users int
	if err := app.store.DB().QueryRow("SELECT COUNT(*) FROM users").Scan(&users); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if users != 1 {
		t.Fatalf("the refused sign-ups should have created nobody, found %d users", users)
	}
}

// TestAPIRegisterIsClosedWhereTheFormIs checks the self-hosted switch that
// turns public sign-up off.
func TestAPIRegisterIsClosedWhereTheFormIs(t *testing.T) {
	app := newTestApp(t)
	app.DisableRegistration = true

	c := newAPIClient(t, app)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email": "new@example.com", "password": "a long enough password",
	})
	wantCode(t, status, body, http.StatusForbidden, apiCodeRegistrationClosed)
}

// TestAPIRegisterStandsBehindTheHumanCheck checks that the app's door is not a
// way around the check on the form: no token and a refused token both fail,
// and the token that passes is the one the app sent.
func TestAPIRegisterStandsBehindTheHumanCheck(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	app.Turnstile = answering(t, http.StatusOK, `{"success":false,"error-codes":["invalid-input-response"]}`, nil)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email": "new@example.com", "password": "a long enough password",
	})
	wantCode(t, status, body, http.StatusBadRequest, apiCodeHumanCheckFailed)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email": "new@example.com", "password": "a long enough password", "human_token": "forged",
	})
	wantCode(t, status, body, http.StatusBadRequest, apiCodeHumanCheckFailed)

	if _, err := app.store.UserByEmail(context.Background(), "new@example.com"); err == nil {
		t.Fatal("a sign-up that failed the human check must not create the account")
	}

	var seen url.Values

	app.Turnstile = answering(t, http.StatusOK, `{"success":true}`, &seen)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email": "new@example.com", "password": "a long enough password", "human_token": "from-the-widget",
	})
	if status != http.StatusCreated {
		t.Fatalf("a sign-up that passed the human check answered %d: %v", status, body)
	}
	if seen.Get("response") != "from-the-widget" {
		t.Fatalf("the check should have been asked about the app's token, was asked about %q", seen.Get("response"))
	}
}

// TestAPILoginIssuesASession checks an ordinary sign-in, and that the session
// it opens is listed as the app rather than as an unknown browser.
func TestAPILoginIssuesASession(t *testing.T) {
	app := newTestApp(t)
	registerAPI(t, app, "person@example.com")

	c := newAPIClient(t, app)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "PERSON@example.com", "password": "a long enough password",
	})
	if status != http.StatusOK {
		t.Fatalf("sign-in answered %d: %v", status, body)
	}

	c.token, _ = body["token"].(string)

	if expires, _ := body["expires_at"].(float64); int64(expires) <= app.store.Now().Unix() {
		t.Errorf("the session should expire in the future, got %v", body["expires_at"])
	}

	status, _ = c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	if status != http.StatusOK {
		t.Fatalf("the issued token should open the API, got %d", status)
	}

	user, err := app.store.UserByEmail(context.Background(), "person@example.com")
	if err != nil {
		t.Fatalf("read user: %v", err)
	}

	sessions, err := app.store.ListSessions(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}

	for _, session := range sessions {
		if session.DeviceLabel != "Feasible app on iPhone" {
			t.Errorf("an app session should be labelled as the app, got %q", session.DeviceLabel)
		}
	}
}

// TestAPILoginDoesNotSayWhichHalfWasWrong checks that an unknown address and a
// wrong password get the same answer, and that an account with no password is
// told how to get one.
func TestAPILoginDoesNotSayWhichHalfWasWrong(t *testing.T) {
	app := newTestApp(t)
	registerAPI(t, app, "person@example.com")

	if _, _, err := app.store.CreateUser(context.Background(), "google@example.com", "G", "", "google-subject"); err != nil {
		t.Fatalf("create the Google account: %v", err)
	}

	c := newAPIClient(t, app)

	_, unknown := c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "nobody@example.com", "password": "a long enough password",
	})
	status, wrong := c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "person@example.com", "password": "not the password",
	})

	wantCode(t, status, wrong, http.StatusUnauthorized, apiCodeBadCredentials)

	if unknown["code"] != wrong["code"] || unknown["error"] != wrong["error"] {
		t.Fatalf("an unknown address and a wrong password must read the same, got %v and %v", unknown, wrong)
	}

	status, body := c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "google@example.com", "password": "anything at all",
	})
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeGoogleAccount)
}

// TestAPILoginSharesTheFormsAttemptBudget checks that guesses through the app
// and guesses through the form are counted together. Two budgets would double
// what a guesser gets.
func TestAPILoginSharesTheFormsAttemptBudget(t *testing.T) {
	app := newTestApp(t)
	registerAPI(t, app, "person@example.com")

	browser := newClient(t, app)

	for range LoginAttempts {
		closeResponseBody(t, browser.post("/login", url.Values{
			"email": {"person@example.com"}, "password": {"not the password"},
		}))
	}

	c := newAPIClient(t, app)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "person@example.com", "password": "a long enough password",
	})
	wantCode(t, status, body, http.StatusTooManyRequests, apiCodeRateLimited)
}

// TestAPILoginStopsForTheSecondFactor checks the two-step sign-in: a correct
// password earns a challenge and no token, and the challenge is worth a
// session only with a code.
func TestAPILoginStopsForTheSecondFactor(t *testing.T) {
	app := newTestApp(t)
	registerAPI(t, app, "person@example.com")
	ctx := context.Background()

	user, err := app.store.UserByEmail(ctx, "person@example.com")
	if err != nil {
		t.Fatalf("read user: %v", err)
	}

	key, err := app.store.BeginTOTP(ctx, app.Sealer, user)
	if err != nil {
		t.Fatalf("begin enrolment: %v", err)
	}

	recovery, err := app.store.EnableTOTP(ctx, user.ID)
	if err != nil {
		t.Fatalf("finish enrolment: %v", err)
	}

	c := newAPIClient(t, app)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "person@example.com", "password": "a long enough password",
	})
	if status != http.StatusOK || body["two_factor_required"] != true {
		t.Fatalf("a two-factor account should be challenged, got %d %v", status, body)
	}
	if _, issued := body["token"]; issued {
		t.Fatal("a password alone must not issue a token on a two-factor account")
	}

	challenge, _ := body["challenge"].(string)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"login/two-factor", map[string]string{
		"challenge": challenge, "code": "000000",
	})
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeTwoFactorCode)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"login/two-factor", map[string]string{
		"challenge": challenge + "x", "code": currentCode(t, key.Secret(), app.store),
	})
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeChallengeExpired)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"login/two-factor", map[string]string{
		"challenge": challenge, "code": currentCode(t, key.Secret(), app.store),
	})
	if status != http.StatusOK {
		t.Fatalf("the right code should finish the sign-in, got %d %v", status, body)
	}

	c.token, _ = body["token"].(string)

	if status, _ := c.call(http.MethodGet, AppAPIPrefix+"me", nil); status != http.StatusOK {
		t.Fatalf("the two-factor session should open the API, got %d", status)
	}

	// A recovery code goes in the same field.
	_, body = c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "person@example.com", "password": "a long enough password",
	})

	challenge, _ = body["challenge"].(string)

	status, body = c.call(http.MethodPost, AppAPIPrefix+"login/two-factor", map[string]string{
		"challenge": challenge, "code": recovery[0],
	})
	if status != http.StatusOK {
		t.Fatalf("a recovery code should finish the sign-in, got %d %v", status, body)
	}

	// A challenge left too long is dead.
	_, body = c.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "person@example.com", "password": "a long enough password",
	})

	challenge, _ = body["challenge"].(string)
	issuedAt := app.store.Now()

	app.store.SetClock(func() time.Time { return issuedAt.Add(TwoFactorPendingWindow + time.Second) })

	status, body = c.call(http.MethodPost, AppAPIPrefix+"login/two-factor", map[string]string{
		"challenge": challenge, "code": currentCode(t, key.Secret(), app.store),
	})
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeChallengeExpired)
}

// TestAPILogoutEndsOnlyThatSession checks that signing the phone out leaves
// the browser signed in.
func TestAPILogoutEndsOnlyThatSession(t *testing.T) {
	app := newTestApp(t)
	c := registerAPI(t, app, "person@example.com")

	other := newAPIClient(t, app)

	_, body := other.call(http.MethodPost, AppAPIPrefix+"login", map[string]string{
		"email": "person@example.com", "password": "a long enough password",
	})
	other.token, _ = body["token"].(string)

	if status, _ := c.call(http.MethodPost, AppAPIPrefix+"logout", nil); status != http.StatusNoContent {
		t.Fatalf("sign-out answered %d", status)
	}

	status, body := c.call(http.MethodGet, AppAPIPrefix+"me", nil)
	wantCode(t, status, body, http.StatusUnauthorized, apiCodeUnauthenticated)

	if status, _ := other.call(http.MethodGet, AppAPIPrefix+"me", nil); status != http.StatusOK {
		t.Fatalf("the other session should be untouched, got %d", status)
	}
}

// TestAPIResendVerificationSendsAFreshCode checks the resend, its limit, and
// that it sends nothing once the address is proven.
func TestAPIResendVerificationSendsAFreshCode(t *testing.T) {
	app := newTestApp(t)
	c := newAPIClient(t, app)

	_, body := c.call(http.MethodPost, AppAPIPrefix+"register", map[string]string{
		"email": "person@example.com", "password": "a long enough password",
	})
	c.token, _ = body["token"].(string)

	first := extractCode(t, app.sent.last(t).Text)

	if status, _ := c.call(http.MethodPost, AppAPIPrefix+"verify-email/resend", nil); status != http.StatusNoContent {
		t.Fatalf("resend answered %d", status)
	}

	fresh := extractCode(t, app.sent.last(t).Text)
	if fresh == first {
		t.Fatal("a resend should issue a new code")
	}

	for range ResetAttempts - 1 {
		c.call(http.MethodPost, AppAPIPrefix+"verify-email/resend", nil)
	}

	status, body := c.call(http.MethodPost, AppAPIPrefix+"verify-email/resend", nil)
	wantCode(t, status, body, http.StatusTooManyRequests, apiCodeRateLimited)

	code := extractCode(t, app.sent.last(t).Text)
	if status, body := c.call(http.MethodPost, AppAPIPrefix+"verify-email", map[string]string{"code": code}); status != http.StatusOK {
		t.Fatalf("verification answered %d: %v", status, body)
	}

	sent := len(app.sent.messages)

	app.Limiter = NewLimiter()

	if status, _ := c.call(http.MethodPost, AppAPIPrefix+"verify-email/resend", nil); status != http.StatusNoContent {
		t.Fatalf("a resend for a proven address should succeed quietly, got %d", status)
	}
	if len(app.sent.messages) != sent {
		t.Fatal("a proven address must not be sent another code")
	}
}

// TestAPIForgotPasswordAnswersTheSameEitherWay checks that the answer does not
// say whether the address has an account, and that the link it mails is the
// browser's reset form.
func TestAPIForgotPasswordAnswersTheSameEitherWay(t *testing.T) {
	app := newTestApp(t)
	registerAPI(t, app, "person@example.com")

	c := newAPIClient(t, app)
	sent := len(app.sent.messages)

	status, body := c.call(http.MethodPost, AppAPIPrefix+"forgot-password", map[string]string{"email": "nobody@example.com"})
	if status != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("an unknown address answered %d %v", status, body)
	}
	if len(app.sent.messages) != sent {
		t.Fatal("an unknown address must not be mailed")
	}

	status, body = c.call(http.MethodPost, AppAPIPrefix+"forgot-password", map[string]string{"email": "person@example.com"})
	if status != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("a known address answered %d %v", status, body)
	}

	if text := app.sent.last(t).Text; !strings.Contains(text, app.BaseURL+"/reset-password?token=") {
		t.Fatalf("the email should link to the reset form:\n%s", text)
	}

	// A limited request reads the same as an accepted one.
	for range ResetAttempts {
		c.call(http.MethodPost, AppAPIPrefix+"forgot-password", map[string]string{"email": "person@example.com"})
	}

	status, body = c.call(http.MethodPost, AppAPIPrefix+"forgot-password", map[string]string{"email": "person@example.com"})
	if status != http.StatusNoContent || len(body) != 0 {
		t.Fatalf("a limited request answered %d %v", status, body)
	}
}
