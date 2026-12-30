//
// api_auth.go
// Sign-up, sign-in and email verification for the native apps.
//
// Created: 2026-12-29
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/clientip"
)

// These handlers are the browser forms' twins. They share the store calls, the
// rate-limit keys and the messages with handlers_auth.go, so an attempt counts
// against one budget whichever door it came through, and a rule tightened on
// one side cannot be walked around on the other.

// apiRegisterRequest is the sign-up form.
type apiRegisterRequest struct {
	Email    string `json:"email"`
	Name     string `json:"name"`
	Password string `json:"password"`

	// HumanToken is what the human check widget produced. It is read only on
	// an install that runs the check.
	HumanToken string `json:"human_token"`
}

// apiLoginRequest is the sign-in form.
type apiLoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// apiTwoFactorRequest finishes a sign-in that stopped for a code.
type apiTwoFactorRequest struct {
	Challenge string `json:"challenge"`
	Code      string `json:"code"`
}

// apiTwoFactorBody is what a correct password answers with when the account
// has two-factor on. There is no token in it: the challenge proves only that
// the password was right, and is worth nothing without the code.
type apiTwoFactorBody struct {
	TwoFactorRequired bool   `json:"two_factor_required"`
	Challenge         string `json:"challenge"`
	ExpiresIn         int    `json:"expires_in"`
}

// apiCodeRequest carries a typed email verification code.
type apiCodeRequest struct {
	Code string `json:"code"`
}

// apiEmailRequest names an address.
type apiEmailRequest struct {
	Email string `json:"email"`
}

// apiUserBody answers with the person alone.
type apiUserBody struct {
	User apiUser `json:"user"`
}

// apiRegister creates an account, sends the verification email and signs the
// app in.
//
// The session is issued before the address is proven, as it is in the browser:
// all an unverified session can reach is the verification endpoints, and a
// sign-up that ends at "check your email" loses the people who put the phone
// down.
func (h *Handler) apiRegister(w http.ResponseWriter, r *http.Request) {
	if h.DisableRegistration {
		h.apiFail(w, http.StatusForbidden, apiCodeRegistrationClosed, tr(r, "auth.api.registration_closed"))
		return
	}

	var request apiRegisterRequest
	if !h.readJSON(w, r, &request) {
		return
	}

	email := NormaliseEmail(request.Email)
	name := strings.TrimSpace(request.Name)

	if !LooksLikeEmail(email) {
		h.apiFail(w, http.StatusBadRequest, apiCodeEmailInvalid, tr(r, "auth.error.email_invalid"))
		return
	}

	if err := ValidatePassword(request.Password); err != nil {
		h.apiFail(w, http.StatusBadRequest, apiCodePasswordInvalid,
			strings.ToUpper(err.Error()[:1])+err.Error()[1:]+".")

		return
	}

	if !h.Limiter.Allow(ClientKey(r, h.Trusted, "register"), RegisterAttempts, RegisterWindow) {
		h.apiFail(w, http.StatusTooManyRequests, apiCodeRateLimited, tr(r, "auth.error.too_many_registrations"))
		return
	}

	source := clientip.ResolveClientIP(r, h.Trusted).String()

	// The human check stands in front of this door exactly as it stands in
	// front of the form. An endpoint that skipped it would be the one every
	// script used.
	if err := h.Turnstile.Verify(r.Context(), request.HumanToken, source); err != nil {
		if !errors.Is(err, ErrTurnstileRejected) {
			h.Log.Error("the human check could not be reached", "ip", source, "error", err)
		} else {
			h.Log.Warn("registration refused by the human check", "ip", source, "email", email)
		}

		h.apiFail(w, http.StatusBadRequest, apiCodeHumanCheckFailed, tr(r, "auth.api.human_check_failed"))

		return
	}

	if !h.Limiter.Allow(GlobalKey("signup-email"), SignupEmails, SignupEmailWindow) {
		h.Log.Warn("the installation-wide sign-up email ceiling was reached",
			"ip", source, "email", email, "ceiling", SignupEmails, "window", SignupEmailWindow)
		h.apiFail(w, http.StatusTooManyRequests, apiCodeRateLimited, tr(r, "auth.error.too_many_registrations"))

		return
	}

	hash, err := HashPassword(request.Password)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	user, team, err := h.Store.CreateUser(r.Context(), email, name, hash, "")
	if errors.Is(err, ErrEmailTaken) {
		h.apiFail(w, http.StatusConflict, apiCodeEmailTaken, tr(r, "auth.error.email_taken"))
		return
	}
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	h.Log.Info("account created", "user", user.ID, "team", team.ID, "method", SignupMethodApp)

	// An app sign-up has no landing page behind it, so there is no referral to
	// store; the notices still say which door the account came through.
	h.announceSignup(user, team.ID, SignupMethodApp, Referral{})
	h.recordSignup(r, SignupMethodApp, Referral{})

	h.sendVerification(r, user, "")

	token, session, err := h.openSession(r, user)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusCreated, newAPISession(token, session, user))
}

// apiLogin checks a password and answers with a session, or with a challenge
// when the account wants a second factor.
//
// The refusal is the same whether the address is unknown or the password is
// wrong, for the reason the form's is: telling them apart turns sign-in into a
// way to find out who has an account here.
func (h *Handler) apiLogin(w http.ResponseWriter, r *http.Request) {
	var request apiLoginRequest
	if !h.readJSON(w, r, &request) {
		return
	}

	email := NormaliseEmail(request.Email)

	sourceOK := h.Limiter.Allow(ClientKey(r, h.Trusted, "login"), LoginAttempts, LoginWindow)
	subjectOK := h.Limiter.Allow(SubjectKey(email, "login"), LoginAttempts, LoginWindow)

	if !sourceOK || !subjectOK {
		h.Log.Warn("login rate limit reached", "email_hash", HashToken(email)[:12])
		h.apiFail(w, http.StatusTooManyRequests, apiCodeRateLimited, tr(r, "auth.error.too_many_logins"))

		return
	}

	user, err := h.Store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, ErrNotFound) {
		h.apiInternal(w, r, err)
		return
	}

	// The password is checked against a dummy hash when there is no user, so
	// the response takes as long either way.
	if user == nil {
		CheckPassword("", request.Password)
		h.apiFail(w, http.StatusUnauthorized, apiCodeBadCredentials, tr(r, "auth.error.bad_credentials"))

		return
	}

	if !CheckPassword(user.PasswordHash, request.Password) {
		if user.PasswordHash == "" {
			h.apiFail(w, http.StatusUnauthorized, apiCodeGoogleAccount, tr(r, "auth.api.google_account"))
			return
		}

		h.apiFail(w, http.StatusUnauthorized, apiCodeBadCredentials, tr(r, "auth.error.bad_credentials"))

		return
	}

	h.Limiter.Reset(ClientKey(r, h.Trusted, "login"))
	h.Limiter.Reset(SubjectKey(email, "login"))

	if user.TwoFactorEnabled() {
		writeJSON(w, http.StatusOK, apiTwoFactorBody{
			TwoFactorRequired: true,
			Challenge:         h.pendingTwoFactorValue(user.ID, ""),
			ExpiresIn:         int(TwoFactorPendingWindow.Seconds()),
		})

		return
	}

	token, session, err := h.openSession(r, user)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, newAPISession(token, session, user))
}

// apiLoginTwoFactor finishes a sign-in with an authenticator code or a
// recovery code. One field takes both, as the form's one box does.
func (h *Handler) apiLoginTwoFactor(w http.ResponseWriter, r *http.Request) {
	var request apiTwoFactorRequest
	if !h.readJSON(w, r, &request) {
		return
	}

	userID, _, ok := h.parsePendingTwoFactor(request.Challenge)
	if !ok {
		h.apiFail(w, http.StatusUnauthorized, apiCodeChallengeExpired, tr(r, "auth.api.challenge_expired"))
		return
	}

	if !h.Limiter.Allow(SubjectKey(fmt.Sprint(userID), "2fa"), TwoFactorAttempts, TwoFactorWindow) {
		h.Log.Warn("two-factor rate limit reached", "user", userID)
		h.apiFail(w, http.StatusTooManyRequests, apiCodeRateLimited, tr(r, "auth.error.too_many_attempts"))

		return
	}

	user, err := h.Store.UserByID(r.Context(), userID)
	if err != nil {
		h.apiFail(w, http.StatusUnauthorized, apiCodeChallengeExpired, tr(r, "auth.api.challenge_expired"))
		return
	}

	code := strings.TrimSpace(request.Code)

	valid, err := h.Store.VerifyTOTP(r.Context(), h.Sealer, user, code)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	if !valid {
		used, err := h.Store.ConsumeRecoveryCode(r.Context(), user, code)
		if err != nil {
			h.apiInternal(w, r, err)
			return
		}

		if !used {
			h.apiFail(w, http.StatusUnauthorized, apiCodeTwoFactorCode, tr(r, "auth.error.two_factor_code"))
			return
		}

		h.Log.Warn("recovery code used", "user", user.ID, "remaining", RecoveryCodesLeft(user)-1)
	}

	h.Limiter.Reset(SubjectKey(fmt.Sprint(userID), "2fa"))

	token, session, err := h.openSession(r, user)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, newAPISession(token, session, user))
}

// apiLogout ends the session the request was made with.
func (h *Handler) apiLogout(w http.ResponseWriter, r *http.Request) {
	session := sessionFrom(r)

	if err := h.Store.RevokeSession(r.Context(), session.UserID, session.ID); err != nil {
		h.apiInternal(w, r, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// apiVerifyEmail consumes a typed code. An address that is already proven is a
// success, because the person may have tapped the emailed link first and the
// app cannot have known.
func (h *Handler) apiVerifyEmail(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)

	var request apiCodeRequest
	if !h.readJSON(w, r, &request) {
		return
	}

	if user.Verified() {
		writeJSON(w, http.StatusOK, apiUserBody{User: newAPIUser(user)})
		return
	}

	// The attempt limit is what makes a code short enough to type sufficient.
	if !h.Limiter.Allow(SubjectKey(fmt.Sprint(user.ID), "verify"), TwoFactorAttempts, TwoFactorWindow) {
		h.apiFail(w, http.StatusTooManyRequests, apiCodeRateLimited, tr(r, "auth.error.too_many_attempts"))
		return
	}

	err := h.Store.ConsumeVerification(r.Context(), user.ID, strings.TrimSpace(request.Code), "")

	switch {
	case err == nil:
	case errors.Is(err, ErrTokenExpired):
		h.apiFail(w, http.StatusBadRequest, apiCodeVerificationExpired, tr(r, "auth.error.code_expired"))
		return
	case errors.Is(err, ErrRateLimited):
		h.apiFail(w, http.StatusBadRequest, apiCodeVerificationSpent, tr(r, "auth.error.code_cancelled"))
		return
	case errors.Is(err, ErrNotFound):
		h.apiFail(w, http.StatusBadRequest, apiCodeVerificationMissing, tr(r, "auth.error.no_code"))
		return
	case errors.Is(err, ErrBadCredentials):
		h.apiFail(w, http.StatusBadRequest, apiCodeVerificationWrong, tr(r, "auth.error.code_wrong"))
		return
	default:
		h.apiInternal(w, r, err)
		return
	}

	h.Log.Info("email verified", "user", user.ID)

	verified, err := h.Store.UserByID(r.Context(), user.ID)
	if err != nil {
		h.apiInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, apiUserBody{User: newAPIUser(verified)})
}

// apiResendVerification issues a fresh code. It is limited per account, because
// an unlimited resend is a way to send somebody's mailbox one email per tap.
func (h *Handler) apiResendVerification(w http.ResponseWriter, r *http.Request) {
	user := userFrom(r)

	if user.Verified() {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if !h.Limiter.Allow(SubjectKey(fmt.Sprint(user.ID), "verify-resend"), ResetAttempts, ResetWindowLimit) {
		h.apiFail(w, http.StatusTooManyRequests, apiCodeRateLimited, tr(r, "auth.error.too_many_attempts"))
		return
	}

	h.sendVerification(r, user, "")

	w.WriteHeader(http.StatusNoContent)
}

// apiForgotPassword emails a reset link, which opens the browser's reset form.
//
// The answer is the same whether or not the address has an account and whether
// or not the request was rate limited. Either difference would tell the sender
// that the address exists.
func (h *Handler) apiForgotPassword(w http.ResponseWriter, r *http.Request) {
	var request apiEmailRequest
	if !h.readJSON(w, r, &request) {
		return
	}

	email := NormaliseEmail(request.Email)

	sourceOK := h.Limiter.Allow(ClientKey(r, h.Trusted, "reset"), ResetAttempts, ResetWindowLimit)
	subjectOK := h.Limiter.Allow(SubjectKey(email, "reset"), ResetAttempts, ResetWindowLimit)

	if !sourceOK || !subjectOK {
		h.Log.Warn("password reset rate limit reached", "email_hash", HashToken(email)[:12])
		w.WriteHeader(http.StatusNoContent)

		return
	}

	user, err := h.Store.UserByEmail(r.Context(), email)
	if err != nil && !errors.Is(err, ErrNotFound) {
		h.apiInternal(w, r, err)
		return
	}

	if user != nil {
		token, err := h.Store.CreateReset(r.Context(), user.ID)
		if err != nil {
			h.apiInternal(w, r, err)
			return
		}

		link := h.BaseURL + "/reset-password?token=" + url.QueryEscape(token)

		if err := h.Mailer.SendPasswordReset(r.Context(), user.Email, link); err != nil {
			h.Log.Error("could not send the password reset email", "user", user.ID, "error", err)
		}
	}

	w.WriteHeader(http.StatusNoContent)
}
