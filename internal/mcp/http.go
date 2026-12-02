//
// http.go
// Streamable HTTP at /mcp, for remote clients.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package mcp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/apikeys"
)

// Path is where the endpoint is mounted.
const Path = "/mcp"

// MaxBodyBytes bounds one request. A JSON-RPC call is a few hundred bytes;
// anything near this is either a mistake or an attempt to make the decoder the
// most expensive thing on the box.
const MaxBodyBytes = 1 << 20

// sessionHeader carries the session id a client is told to echo back. Sessions
// hold nothing here — every call is authenticated on its own and every tool is a
// function of its arguments — but the header is part of the transport, and a
// client that is not given one has no way to tell two servers apart behind a
// load balancer.
const sessionHeader = "Mcp-Session-Id"

// versionHeader is the protocol revision a client declares.
const versionHeader = "MCP-Protocol-Version"

// Handler serves the streamable HTTP transport.
type Handler struct {
	Server *Server

	// Authenticate turns a bearer token into a credential. It is a function
	// rather than a store because the same endpoint accepts two kinds of token
	// — an API key and an OAuth access token — and which one arrived is the
	// authenticator's problem, not this handler's.
	Authenticate func(ctx context.Context, token string) (*apikeys.Key, error)

	// ResourceMetadataURL is advertised in the challenge on a failed
	// authentication. It is what makes a client discover the authorisation
	// server on its own instead of the person having to paste a second URL.
	ResourceMetadataURL string

	// Address is the full public URL of this endpoint, shown to a person who
	// opens it in a browser. It comes from the install's own base URL, so a
	// self-hosted install shows its own address.
	Address string
}

// ServeHTTP answers one MCP request.
//
// POST carries a JSON-RPC message and gets a JSON response. GET is refused
// rather than upgraded to an event stream: this server never speaks first — it
// has no sampling requests, no progress notifications and no subscriptions — so
// holding a stream open would be a connection per client that carries nothing.
// The one GET that is answered is a browser's, which gets a page saying what
// the address is for.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		h.post(w, r)

	case http.MethodGet:
		if wantsPage(r) {
			h.page(w)
			return
		}

		// 405 with Allow is the specification's own answer for a server that
		// does not offer the server-to-client stream, and clients handle it.
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "this server does not open a server-to-client stream; POST your JSON-RPC messages instead")

	case http.MethodDelete:
		// There is no session state to discard, so ending one always succeeds.
		w.WriteHeader(http.StatusNoContent)

	case http.MethodOptions:
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		w.WriteHeader(http.StatusNoContent)

	default:
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		writeError(w, http.StatusMethodNotAllowed, "POST a JSON-RPC message to this endpoint")
	}
}

// wantsPage reports whether a GET came from a browser rather than an MCP client.
//
// The MCP specification requires a client that opens a stream with GET to list
// text/event-stream in Accept, and browsers list text/html by name. So the
// request must name text/html and must not name text/event-stream. Wildcards
// count for neither, because programs send */* by default.
func wantsPage(r *http.Request) bool {
	html := false

	for _, entry := range strings.Split(strings.Join(r.Header.Values("Accept"), ","), ",") {
		mediaType, parameters, _ := strings.Cut(entry, ";")

		switch strings.ToLower(strings.TrimSpace(mediaType)) {
		case "text/event-stream":
			return false
		case "text/html":
			if !refusedType(parameters) {
				html = true
			}
		}
	}

	return html
}

// refusedType reports whether an Accept entry's parameters carry a quality of
// zero, which is how a request says it will not take that type.
func refusedType(parameters string) bool {
	for _, parameter := range strings.Split(parameters, ";") {
		name, value, _ := strings.Cut(parameter, "=")
		if !strings.EqualFold(strings.TrimSpace(name), "q") {
			continue
		}

		quality, err := strconv.ParseFloat(strings.TrimSpace(value), 64)

		return err == nil && quality == 0
	}

	return false
}

// page tells a person in a browser what this address is for.
//
// The status is 200. The specification's 405 is the answer to a GET that asks
// for text/event-stream, and wantsPage has already ruled that out. A browser
// would draw the page under a 405 too, but link checkers and link previews
// read a 405 as a broken link.
func (h *Handler) page(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// The same URL answers programs with JSON, so no cache may hand this page
	// to one of them.
	w.Header().Set("Vary", "Accept")
	w.Header().Set("Cache-Control", "no-store")

	if err := addressPage.Execute(w, h.Address); err != nil && h.Server.Log != nil {
		h.Server.Log.Error("mcp page could not be written", "error", err)
	}
}

// addressPage is the page a person sees at the endpoint. It runs no scripts
// and loads nothing from another host. The font comes from this install.
var addressPage = template.Must(template.New("address").Parse(`<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>Feasible MCP server</title>
<style>
  :root { color-scheme: light dark; }
  @font-face { font-family:"Archivo"; font-style:normal; font-weight:100 900; font-display:swap;
               src:url("/app/assets/fonts/archivo-latin-wght-normal.woff2") format("woff2-variations"); }
  body { margin:0; min-height:100vh; display:grid; place-items:center; background:#eae9e9; color:#444141;
         font:15px/1.5 "Archivo",ui-sans-serif,system-ui,-apple-system,"Segoe UI",Helvetica,Arial,sans-serif; }
  .brand { font-size:18px; font-weight:800; letter-spacing:-.025em; color:#201e1d; margin:0 0 14px; }
  .brand b { color:#ec3013; }
  .card { background:#f3f2f2; border:2px solid #9f9d9d; padding:24px; box-sizing:border-box; width:min(520px,92vw); }
  h1 { font-size:20px; font-weight:800; letter-spacing:-.018em; margin:0 0 8px; color:#201e1d; }
  p { margin:0 0 12px; color:#605d5d; font-size:14px; }
  a { color:#ae1800; }
  code { display:block; margin:0 0 16px; background:#eae7e7; border:1px solid #d1d0d0; padding:8px 10px;
         font-size:13px; color:#201e1d; overflow-wrap:anywhere; user-select:all; }
  .links { margin:0; } .links a { margin-right:16px; }
  @media (prefers-color-scheme: dark) {
    body { background:#161514; color:#eae7e7; }
    .brand { color:#f3f2f2; } .brand b { color:#ff5a3c; }
    .card { background:#201e1d; border-color:#5a5654; }
    h1 { color:#f3f2f2; }
    p { color:#bab6b6; }
    a { color:#ff8f77; }
    code { background:#161514; border-color:#3a3735; color:#eae7e7; }
  }
</style>
</head><body>
<div>
<p class="brand">Feasible<b>.lol</b></p>
<div class="card">
  <h1>Feasible MCP server</h1>
  <p>This address connects an AI assistant to your web analytics, so you can ask it about your traffic.</p>
  <p>It isn't a page to read. Paste it into your assistant, then sign in and allow access.</p>
  {{with .}}<code>{{.}}</code>{{end}}
  <p class="links"><a href="https://feasible.lol/docs/mcp/">Set it up</a> <a href="https://feasible.lol/">About Feasible</a></p>
</div>
</div>
</body></html>`))

// post handles one JSON-RPC message.
func (h *Handler) post(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		// A body over the limit is refused as too large, not reported as bad
		// JSON: truncating it and then failing to parse the remainder would
		// name the wrong problem.
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "the request body is larger than "+strconv.Itoa(MaxBodyBytes)+" bytes")
			return
		}

		writeError(w, http.StatusBadRequest, "could not read the request body")
		return
	}

	// Every request needs a credential, the handshake included. Clients decide
	// whether a server needs sign-in from how it answers the first request, so
	// an anonymous initialize must get the challenge, not a welcome.
	key, authErr := h.credential(r)

	if authErr != nil {
		h.challenge(w, authErr)
		return
	}

	response := h.Server.Handle(r.Context(), key, body)

	// A notification gets no body. Answering one with an empty object is a
	// response the client cannot match to anything it sent.
	if response == nil {
		w.Header().Set(sessionHeader, sessionID(r))
		w.WriteHeader(http.StatusAccepted)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(sessionHeader, sessionID(r))
	w.Header().Set(versionHeader, ProtocolVersion)
	w.WriteHeader(http.StatusOK)

	if err := json.NewEncoder(w).Encode(response); err != nil && h.Server.Log != nil {
		h.Server.Log.Error("mcp response could not be written", "error", err)
	}
}

// credential authenticates the bearer token.
func (h *Handler) credential(r *http.Request) (*apikeys.Key, error) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if header == "" {
		return nil, errors.New("this endpoint needs a bearer token")
	}

	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return nil, errors.New("the Authorization header must be of the form: Bearer <token>")
	}

	if h.Authenticate == nil {
		return nil, errors.New("this server has no authenticator configured")
	}

	return h.Authenticate(r.Context(), strings.TrimSpace(token))
}

// challenge refuses an unauthenticated call and points at the metadata that
// says how to get a token.
//
// The resource-metadata parameter is what turns "unauthorised" into a working
// connection: a client that reads it discovers the authorisation server,
// registers itself and comes back with a token, with nobody pasting anything.
func (h *Handler) challenge(w http.ResponseWriter, err error) {
	value := `Bearer realm="feasible"`
	if h.ResourceMetadataURL != "" {
		value += `, resource_metadata="` + h.ResourceMetadataURL + `"`
	}

	w.Header().Set("WWW-Authenticate", value)
	writeError(w, http.StatusUnauthorized, err.Error())
}

// writeError answers a transport-level failure. It is a JSON body rather than
// plain text because a client that is expecting JSON everywhere else will
// happily report "unexpected token" instead of the actual reason.
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// sessionID echoes the client's session or mints one. It is minted rather than
// omitted so that a client which stores and replays it behaves consistently
// whether or not it sent one first.
func sessionID(r *http.Request) string {
	if existing := r.Header.Get(sessionHeader); existing != "" {
		return existing
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "feasible"
	}

	return base64.RawURLEncoding.EncodeToString(raw)
}
