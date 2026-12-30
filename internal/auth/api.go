//
// api.go
// The JSON surface the native apps sign in through: the token, the gates and
// the envelope.
//
// Created: 2026-12-29
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/i18n"
)

// AppAPIPrefix is where the native apps' endpoints live. It carries a version
// because an installed app cannot be updated the moment a response changes
// shape, the way a page served by this process can.
const AppAPIPrefix = "/api/app/v1/"

// AppTokenPrefix marks a session token presented in an Authorization header.
//
// The prefix is what tells an app's token from anything else that arrives in
// that header. A self-hoster's proxy may add a bearer token of its own to every
// request, and treating that as ours would sign every browser behind it out.
const AppTokenPrefix = "fapp_"

// AppUserAgentPrefix is how the native apps name themselves. The sessions
// screen reads it so that a phone is listed as the app and not as an unknown
// browser.
const AppUserAgentPrefix = "Feasible/"

// apiBodyLimit bounds a request body. Every body here is a handful of short
// fields, so anything larger is not one of ours.
const apiBodyLimit = 16 << 10

// The codes an app branches on. The sentence beside each one is for the person
// and is translated; the code is for the program and never changes.
const (
	apiCodeBadRequest          = "bad_request"
	apiCodeUnauthenticated     = "unauthenticated"
	apiCodeRateLimited         = "rate_limited"
	apiCodeInternal            = "internal"
	apiCodeRegistrationClosed  = "registration_closed"
	apiCodeEmailInvalid        = "email_invalid"
	apiCodePasswordInvalid     = "password_invalid"
	apiCodeHumanCheckFailed    = "human_check_failed"
	apiCodeEmailTaken          = "email_taken"
	apiCodeBadCredentials      = "bad_credentials"
	apiCodeGoogleAccount       = "google_account"
	apiCodeChallengeExpired    = "challenge_expired"
	apiCodeTwoFactorCode       = "two_factor_code"
	apiCodeVerificationExpired = "code_expired"
	apiCodeVerificationSpent   = "code_cancelled"
	apiCodeVerificationMissing = "no_code"
	apiCodeVerificationWrong   = "code_wrong"
)

// apiErrorBody is every failure this surface answers with.
type apiErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// apiUser is a person as the app sees them. It is a separate type from User so
// that a column added there — a hash, a sealed secret — is not published by
// being added.
type apiUser struct {
	ID               int64  `json:"id"`
	Email            string `json:"email"`
	Name             string `json:"name"`
	DisplayName      string `json:"display_name"`
	EmailVerified    bool   `json:"email_verified"`
	TwoFactorEnabled bool   `json:"two_factor_enabled"`
	HasPassword      bool   `json:"has_password"`
	Theme            string `json:"theme"`
	TimeFormat       string `json:"time_format"`
	CreatedAt        int64  `json:"created_at"`
}

// apiTeam is one account the person belongs to, with what they may do in it.
type apiTeam struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Role             string `json:"role"`
	RequireTwoFactor bool   `json:"require_two_factor"`
	TrialEndsAt      int64  `json:"trial_ends_at"`
}

// apiSessionBody is what a completed sign-in answers with. The token appears
// here once and nowhere else; the database keeps only its hash.
type apiSessionBody struct {
	Token     string  `json:"token"`
	ExpiresAt int64   `json:"expires_at"`
	User      apiUser `json:"user"`
}

// apiConfigBody is what the app has to know before anybody has signed in.
type apiConfigBody struct {
	RegistrationOpen bool `json:"registration_open"`

	// HumanCheckSiteKey is empty when sign-up needs no human check.
	HumanCheckSiteKey      string `json:"human_check_site_key"`
	Commerce               bool   `json:"commerce"`
	PasswordMinLength      int    `json:"password_min_length"`
	PasswordMaxLength      int    `json:"password_max_length"`
	VerificationCodeDigits int    `json:"verification_code_digits"`
}

// apiMeBody is the signed-in person and where they stand.
type apiMeBody struct {
	User  apiUser   `json:"user"`
	Teams []apiTeam `json:"teams"`

	// TwoFactorSetupRequired is true when one of the person's teams demands
	// two-factor and they have not enrolled, which closes everything else.
	TwoFactorSetupRequired bool `json:"two_factor_setup_required"`
}

// appRoutes mounts the native apps' endpoints.
func (h *Handler) appRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+AppAPIPrefix+"config", h.apiConfig)
	mux.HandleFunc("POST "+AppAPIPrefix+"register", h.apiRegister)
	mux.HandleFunc("POST "+AppAPIPrefix+"login", h.apiLogin)
	mux.HandleFunc("POST "+AppAPIPrefix+"login/two-factor", h.apiLoginTwoFactor)
	mux.HandleFunc("POST "+AppAPIPrefix+"forgot-password", h.apiForgotPassword)

	mux.HandleFunc("POST "+AppAPIPrefix+"logout", h.apiSession(h.apiLogout))
	mux.HandleFunc("GET "+AppAPIPrefix+"me", h.apiSession(h.apiMe))
	mux.HandleFunc("POST "+AppAPIPrefix+"verify-email", h.apiSession(h.apiVerifyEmail))
	mux.HandleFunc("POST "+AppAPIPrefix+"verify-email/resend", h.apiSession(h.apiResendVerification))

	// A path under the prefix that is not an endpoint answers in JSON. Without
	// this it would fall through to the HTML not-found page, which an app can
	// only report as a response it could not read.
	mux.HandleFunc(AppAPIPrefix, func(w http.ResponseWriter, r *http.Request) {
		h.apiFail(w, http.StatusNotFound, "not_found", "there is no such endpoint")
	})
}

// appToken reads an app's session token out of the Authorization header.
func appToken(r *http.Request) (string, bool) {
	scheme, credential, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}

	token, ok := strings.CutPrefix(strings.TrimSpace(credential), AppTokenPrefix)
	if !ok || token == "" {
		return "", false
	}

	return token, true
}

// apiSession admits a request that carries a live app token, verified address
// or not. The verification endpoints stand behind it, because the person they
// are for is by definition not verified yet.
//
// The cookie is not accepted here. These endpoints take no form token, and a
// cookie without one is a credential any page in the browser can spend.
func (h *Handler) apiSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, app := appToken(r); !app {
			h.apiFail(w, http.StatusUnauthorized, apiCodeUnauthenticated, tr(r, "auth.api.unauthenticated"))
			return
		}

		user, session, ok := h.currentUser(r)
		if !ok {
			h.apiFail(w, http.StatusUnauthorized, apiCodeUnauthenticated, tr(r, "auth.api.unauthenticated"))
			return
		}

		ctx := context.WithValue(r.Context(), contextUser, user)
		ctx = context.WithValue(ctx, contextSession, session)

		next(w, r.WithContext(ctx))
	}
}

// apiConfig tells the app which sign-up fields to draw before it draws them.
func (h *Handler) apiConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, apiConfigBody{
		RegistrationOpen:       !h.DisableRegistration,
		HumanCheckSiteKey:      h.turnstileSiteKey(),
		Commerce:               !h.DisableCommerce,
		PasswordMinLength:      MinPasswordLength,
		PasswordMaxLength:      MaxPasswordLength,
		VerificationCodeDigits: VerificationCodeDigits,
	})
}

// apiMe answers who is signed in. It is open to an unverified session so the
// app can ask again after the person taps the link in the email, which
// verifies the address in a browser the app never sees.
func (h *Handler) apiMe(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)

	memberships, err := h.Store.MembershipsForUser(r.Context(), user.ID)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	me := apiMeBody{User: newAPIUser(user), Teams: make([]apiTeam, 0, len(memberships))}

	for _, membership := range memberships {
		me.Teams = append(me.Teams, apiTeam{
			ID:               membership.Team.ID,
			Name:             membership.Team.Name,
			Role:             membership.Role,
			RequireTwoFactor: membership.Team.Require2FA,
			TrialEndsAt:      membership.Team.TrialEndsAt,
		})

		if membership.Team.Require2FA && !user.TwoFactorEnabled() {
			me.TwoFactorSetupRequired = true
		}
	}

	writeJSON(w, http.StatusOK, me)
}

// newAPIUser builds the published view of a person.
func newAPIUser(user *User) apiUser {
	return apiUser{
		ID:               user.ID,
		Email:            user.Email,
		Name:             user.Name,
		DisplayName:      user.DisplayName(),
		EmailVerified:    user.Verified(),
		TwoFactorEnabled: user.TwoFactorEnabled(),
		HasPassword:      user.PasswordHash != "",
		Theme:            user.Theme,
		TimeFormat:       user.TimeFormat,
		CreatedAt:        user.CreatedAt,
	}
}

// newAPISession builds a sign-in's answer, putting the prefix on the token the
// app will send back.
func newAPISession(token string, session *Session, user *User) apiSessionBody {
	return apiSessionBody{
		Token:     AppTokenPrefix + token,
		ExpiresAt: session.ExpiresAt,
		User:      newAPIUser(user),
	}
}

// readJSON decodes a request body into a value, and answers the request itself
// when it cannot.
//
// The content type is required. A form on another site can post text that
// happens to parse as JSON, but it cannot label it application/json without the
// browser asking this server first, so the label is what keeps these endpoints
// out of reach of somebody else's page.
func (h *Handler) readJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		h.apiFail(w, http.StatusUnsupportedMediaType, apiCodeBadRequest, "the request body must be application/json")
		return false
	}

	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, apiBodyLimit))
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(into); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			h.apiFail(w, http.StatusRequestEntityTooLarge, apiCodeBadRequest, "the request body is too large")
			return false
		}

		h.apiFail(w, http.StatusBadRequest, apiCodeBadRequest, "the request body is not the JSON this endpoint reads: "+err.Error())

		return false
	}

	// One value and nothing after it. A second object is a client bug that
	// would otherwise be half-obeyed.
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		h.apiFail(w, http.StatusBadRequest, apiCodeBadRequest, "the request body holds more than one JSON value")
		return false
	}

	return true
}

// writeJSON writes a JSON response. An encoding failure has nowhere to go once
// the status line is sent, and every value passed here is a plain struct.
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)

	_ = json.NewEncoder(w).Encode(value)
}

// apiFail writes a refusal the app can both show and branch on.
func (h *Handler) apiFail(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, apiErrorBody{Error: message, Code: code})
}

// apiInternal logs what happened and tells the app only that something did. A
// database error in a response body is a description of our schema handed to
// whoever triggered it.
func (h *Handler) apiInternal(w http.ResponseWriter, r *http.Request, err error) {
	h.Log.Error("request failed", "path", requestLogPath(r), "error", err)
	h.apiFail(w, http.StatusInternalServerError, apiCodeInternal, i18n.T(i18n.Negotiate(r), "auth.error.internal"))
}
