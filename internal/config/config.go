//
// config.go
// Typed configuration, read from Docker secrets first, then the environment.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

// Package config turns the process environment into typed structs the rest of
// the binary can rely on. Every value is read in one place so that a variable
// cannot be introduced without also being documented in .env.sample, which
// `make check-env` enforces.
package config

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Defaults are the values used when a variable is absent. They are deliberately
// the safe, single-machine, self-hoster values: someone who runs the binary with
// no configuration at all gets a working process bound to loopback.
const (
	DefaultEnv        = "development"
	DefaultAppListen  = "127.0.0.1:19301"
	DefaultAppDataDir = "./data"

	// DefaultMaxOpenAccounts bounds the account databases one process holds
	// open. Each is about a third of a megabyte and up to fifteen file
	// descriptors, and a normal one re-opens in about two milliseconds, so a
	// miss is survivable and the cap can be this tight.
	DefaultMaxOpenAccounts = 500

	// DefaultWriteConcurrency is ingest.DefaultConcurrency, repeated here so the
	// configuration layer does not depend on the ingest package.
	DefaultWriteConcurrency = 4
	DefaultAppBaseURL       = "http://localhost:19300"
	DefaultAppTransport     = TransportDirect
	DefaultAppMailTransport = MailTransportLog

	// DefaultAppMailFrom is the hosted service's own sender. A self-hosted
	// install never falls back to it: mail From a domain the operator does not
	// own fails their SPF and DKIM checks and lands in spam or bounces.
	DefaultAppMailFrom = "feasible.lol <hello@feasible.lol>"

	// SelfHostedMailFromName is the display name a self-hosted install puts in
	// front of the address it sends from when FEASIBLE_APP_MAIL_FROM is unset.
	SelfHostedMailFromName = "Feasible"

	// SelfHostedMailFromUser is the mailbox on the base URL's host that a
	// self-hosted install sends from when it has no address of its own.
	SelfHostedMailFromUser = "feasible"

	DefaultAppSalesEmail = "sales@feasible.lol"
	DefaultSMTPPort      = 587

	// DefaultSESRegion is where feasible.lol's own sending domain is verified.
	// A region has no safe empty value — it becomes part of the endpoint host —
	// so the default is the one the hosted service actually uses rather than a
	// blank that would fail at the moment a password reset is due.
	DefaultSESRegion = "us-east-1"

	DefaultIngestListen     = "127.0.0.1:19302"
	DefaultIngestShards     = `["http://127.0.0.1:19301"]`
	DefaultIngestBufferPath = "./data/ingest/buffer.db"
	DefaultIngestSalt       = "dev-only-shared-salt-change-me"
	DefaultAppShardID       = 1

	// MinInternalKeyLength is the shortest HMAC key production accepts. 32
	// characters is the SHA-256 block the key is hashed into; anything shorter
	// is guessable in a way the signature scheme cannot compensate for.
	MinInternalKeyLength = 32

	// MinIngestSaltLength is the shortest fingerprint salt production accepts.
	// A short salt is enumerable, and anyone holding the fact rows could then
	// recover the address behind every visitor hash — which is the one thing
	// the salt exists to prevent. Rejecting only the shipped default leaves a
	// one-character salt looking like a configured one.
	MinIngestSaltLength = 32

	// DefaultAPIRateLimit is how many public-API requests one key may make an
	// hour. It is configurable at all because the incumbent's equivalent is
	// hard-coded at 600 even in the build people run on their own hardware, and
	// the workaround people actually use is editing their database by hand.
	DefaultAPIRateLimit = 10000

	// DefaultWebhookTimeout bounds one delivery attempt, in seconds.
	DefaultWebhookTimeout = 10

	// DefaultWebhookPoll is how long the delivery worker waits when the queue is
	// empty, in seconds. It loops without pausing while there is work.
	DefaultWebhookPoll = 5

	// DefaultQuerySampleThreshold leaves the sampling ceiling to the query
	// engine, which is the one place the number is written down. Zero is the
	// sentinel for that rather than a copy of the figure: two constants that
	// have to agree are two constants that eventually do not.
	DefaultQuerySampleThreshold = 0

	// DefaultPostHogHost is PostHog's US Cloud ingestion origin. An EU
	// project sets FEASIBLE_POSTHOG_HOST to https://eu.i.posthog.com.
	DefaultPostHogHost = "https://us.i.posthog.com"
)

// Layout of the data directory. These are constants because both the migrate
// and backup commands have to agree on where a database lives, and a mismatch
// would silently skip every account.
const (
	SystemDatabaseName = "system.db"
	AccountDatabaseDir = "accounts"

	// LegacyDatabaseName is the filename used before the system database was
	// named for what it contains. Maintenance commands use it only to perform a
	// one-time, explicit layout upgrade; serving processes never open it.
	LegacyDatabaseName = "control.db"
)

// Transport names which public process owns the event endpoint. Direct mounts
// it in the app process; http leaves it to a separate store-and-forward ingest
// process that delivers durable batches to the owning app shard.
const (
	TransportDirect = "direct"
	TransportHTTP   = "http"
)

// Mail transports. The log transport keeps local development free of an SMTP
// service by printing the message and writing the rendered body to disk. The
// ses transport is what the hosted service sends through; a self-hoster who
// already has a relay wants smtp instead.
const (
	MailTransportLog  = "log"
	MailTransportSMTP = "smtp"
	MailTransportSES  = "ses"
)

// Environments. Production is singled out because it changes logging defaults
// and disables the .env file.
const (
	EnvProduction  = "production"
	EnvDevelopment = "development"
)

// Shared holds the values both processes read. Their values must match on every
// machine in a deployment, which is why they live in their own section of
// .env.sample rather than being duplicated per app.
type Shared struct {
	Env         string
	LogLevel    string
	LogFormat   string
	InternalKey string
	TraceEvents bool

	// TraceIdentity turns on the visitor-fingerprint trace, which writes raw IP
	// addresses to the log. It is off unless someone sets it for a specific
	// investigation, and it is the only setting in the system that puts an
	// address on disk.
	TraceIdentity bool

	// IngestSalt is shared by every ingest process. Each process combines it
	// with the UTC day locally, so daily visitor identifiers agree without an
	// app-side salt authority or network request.
	IngestSalt string

	// PostHog is the project that receives our product events and a copy of
	// every log line. An empty token sends nothing.
	PostHog PostHog
}

// PostHog is one PostHog project. Its project token is write-only, so it
// carries both the product events and the log stream.
type PostHog struct {
	// Token is the project token, the one that begins phc_.
	Token string

	// Host is the ingestion origin for the project's region.
	Host string
}

// App holds the values only the `serve` process reads.
type App struct {
	Listen        string
	DataDir       string
	BaseURL       string
	Transport     string
	MailTransport string
	Hosted        bool
	// ShardID is this app's one-based stable position in every ingester's
	// ordered FEASIBLE_INGEST_SHARDS list.
	ShardID int

	// MaxOpenAccounts bounds the account databases one process holds open. See
	// accounts.DefaultMaxOpen for what one costs.
	MaxOpenAccounts int

	// WriteConcurrency bounds how many accounts in one batch are written at
	// once. What it overlaps is a disk sync rather than work, so the useful
	// number is not the core count, and the shipped default has not been
	// measured — see internal/bench.
	WriteConcurrency int

	// MailFrom is the envelope sender on every message the product sends. A
	// relay rejects a From it does not own, and that rejection is the most
	// common reason a self-hoster's mail stops arriving with nothing in our
	// logs to explain it.
	MailFrom string

	// MailFromWarning is set when a self-hosted install has neither
	// FEASIBLE_APP_MAIL_FROM nor FEASIBLE_OPERATOR_EMAIL, so MailFrom is a guess
	// built from the base URL. serve logs it once at startup.
	MailFromWarning string

	// SalesEmail is where the volume ladder points a growing customer. It is
	// configurable because a self-hoster's "talk to us" address is not ours.
	SalesEmail string

	// ScriptBaseURL is the public origin snippets load the tracker script from,
	// when it is not this application's own. A visitor's browser has never
	// spoken to us before, so three round trips of connection setup happen
	// before the script arrives, and anybody who leaves inside that window is
	// never counted. Pointing this at a cache close to the visitor turns those
	// round trips from a continent into a city.
	//
	// It covers the script alone. Events keep going to BaseURL, so the cache
	// never sees a visitor's address, and the script that travels through it is
	// public and identical for every visitor to a site.
	//
	// Empty — the normal state for a self-hosted install — serves the script
	// from this application, and the script reports to the origin it was loaded
	// from.
	ScriptBaseURL string

	// SlackWebhookURL receives our own commercial notices — a signup, a
	// subscription starting or ending, an account closing. It is ours rather
	// than a customer's, so it is not the customer webhook system; empty, the
	// normal state everywhere but our own deployment, sends nothing.
	SlackWebhookURL string

	// SignupEventDomain is the site, tracked by this installation, that
	// receives a Signup event each time an account is created. Empty records
	// nothing.
	SignupEventDomain string

	// OperatorEmail is who a self-hosted deployment's people write to for
	// support. We can see neither their data nor their machine.
	OperatorEmail string

	// SecretKey encrypts the two-factor secrets and signs the short-lived
	// cookies, as 32 hex-encoded bytes. Empty means one is generated under the
	// data directory on first run, so encryption at rest is true by default
	// rather than only when somebody remembered to set a variable.
	SecretKey string

	// Worker decides whether this process drains the background queue. It is a
	// switch rather than always-on because a deployment with several app
	// replicas wants the scheduled reports and alerts running somewhere
	// specific, and because a developer poking at the dashboard should not have
	// a customer's report email going out from their laptop.
	Worker bool

	// Gravatar decides whether an account with no Google picture has its
	// address looked up at Gravatar. Nothing about a viewer leaves this
	// process either way — the request is ours, made once, and the image is
	// stored and served from our own origin — but it is still an outbound
	// request carrying the hash of a customer's address to a third party, so a
	// self-hoster gets it off by default and hosted gets it on.
	Gravatar bool

	// SourceIcons decides whether the dashboard's source rows get real icons,
	// fetched by this server from a public icon service. Off, every source is a
	// letter tile and the process never contacts that service. It defaults to
	// on, hosted and self-hosted alike.
	SourceIcons bool

	SMTP   SMTP
	AWS    AWS
	Google GoogleOAuth

	// Turnstile is the human check in front of public account creation.
	Turnstile Turnstile
	Stripe    Stripe
}

// AWS is one account's credentials plus a region per service.
//
// The region is per service rather than global because AWS services are not
// deployed together: SES lives wherever the sending domain was verified, and
// object storage or anything else added later will sit somewhere chosen for
// latency or price. One shared region variable would force every future service
// into whichever region email happened to pick.
type AWS struct {
	AccessKeyID     string
	SecretAccessKey string

	// SESRegion is where the sending identity is verified. An identity verified
	// in one region does not exist in another, so pointing this at the wrong
	// one produces a rejection that names neither the region nor the identity.
	SESRegion string

	// SESConfigurationSet publishes bounce, complaint and delivery events.
	// Empty means send without one, which is what an installation that has not
	// set up event publishing wants.
	SESConfigurationSet string
}

// SMTP is the relay the smtp mail transport uses. It is a nested struct so that
// "which of these belongs to mail" is answered by the type rather than by a
// naming convention, and none of it is read unless MailTransport is "smtp".
type SMTP struct {
	Host string

	// Port decides the encryption as well as the destination: 465 is TLS from
	// the first byte and everything else negotiates it after EHLO. It is a
	// number rather than a string so that decision can be made by comparison
	// rather than by parsing it again at the point of use.
	Port int

	Username string
	Password string
	StartTLS bool
}

// Turnstile is the Cloudflare credential pair that puts a human check in front
// of the sign-up form.
//
// Both values being empty is a supported state: a self-hosted install has no
// Cloudflare account, and the form falls back to the rate limit alone rather
// than refusing to serve.
type Turnstile struct {
	SiteKey   string
	SecretKey string
}

// Configured reports whether the check can run. The site key draws the widget
// and the secret key verifies what it produced, so one without the other is a
// form that collects a token nobody checks.
func (t Turnstile) Configured() bool {
	return t.SiteKey != "" && t.SecretKey != ""
}

// GoogleOAuth is the one OAuth application every Google feature shares: signing
// in with Google, importing history from Analytics, and reading Search Console
// are three scopes on one client, not three clients.
//
// Both values being empty is a supported state, not an error: the credentials
// are issued out of band, and a binary that refused to boot without them would
// make the whole product wait on a Google console form.
type GoogleOAuth struct {
	ClientID     string
	ClientSecret string
}

// Configured reports whether the Google features can be offered. A half-filled
// client is unusable rather than partly usable — Google rejects a request
// missing either value — so the features hide themselves instead.
func (g GoogleOAuth) Configured() bool {
	return g.ClientID != "" && g.ClientSecret != ""
}

// Stripe is the payment provider's configuration. Every field is empty on a
// self-hosted install, which is a supported state rather than a broken one:
// billing degrades to "not available here" instead of failing to boot.
//
// The secret key on its own is enough for the delete-account flow to remove a
// customer record; taking money needs the complete catalogue and a verified
// webhook path, which is what Enabled reports.
type Stripe struct {
	SecretKey      string
	PublishableKey string
	Product        string
	PriceMonthly   string
	PriceYearly    string

	// WebhookSecret verifies every delivery. Empty makes the endpoint refuse
	// everything, which is correct: an unverified webhook endpoint is a public
	// URL that changes billing state.
	WebhookSecret string
}

// Enabled reports whether this install can safely take money. Checkout is not
// offered unless its signed fulfillment path and complete catalogue are ready;
// charging while webhooks are rejected would strand a paying account.
func (s Stripe) Enabled() bool {
	return s.SecretKey != "" && s.Product != "" && s.PriceMonthly != "" &&
		s.PriceYearly != "" && s.WebhookSecret != ""
}

// Ingest holds the values only the `ingest` process reads.
type Ingest struct {
	Listen string

	Shards     []string
	BufferPath string

	// TrustedProxies may supply client-address headers. Empty means all
	// forwarded headers are ignored so a direct client cannot forge its
	// fingerprint, geolocation or shield address.
	TrustedProxies []string

	// TrustSenderAddress makes the event endpoint believe the visitor address
	// a sender states, when a trusted proxy has copied the sender's
	// X-Forwarded-For into X-Feasible-Sender-Forwarded-For. It lets a
	// customer's own proxy or server relay a visitor through a shared edge.
	// Logins and the API never read that header.
	TrustSenderAddress bool

	// PlaintextShards names destinations that may be addressed over http even
	// in hosted production, as network prefixes in CIDR form or as hostname
	// suffixes. It is additive: loopback and Tailscale are accepted without it.
	//
	// This exists because we cannot enumerate the operator's network. Headscale,
	// ZeroTier, Nebula and a plain WireGuard mesh are all as private as the two
	// built-ins, and a rule that names one vendor makes every other one a fork.
	// The operator is the only party who knows their topology, so the operator
	// is who vouches for it.
	PlaintextShards []string
}

// API holds the values the public API, the MCP server and the webhook worker
// read. They are their own section rather than part of App because the ingest
// tier never reads any of them, and a section is how this file says which
// process a variable belongs to.
type API struct {
	// RateLimit is requests per hour per key, for keys that carry no limit of
	// their own.
	RateLimit int

	// WebhookTimeout bounds one delivery attempt. It is the only place in this
	// system where we wait on somebody else's server, which is why it is short
	// and why deliveries never happen on a request path.
	WebhookTimeout time.Duration

	// WebhookPoll is the idle interval of the delivery worker.
	WebhookPoll time.Duration

	// MCPKey is the API key `feasible mcp` runs its stdio session as. It is an
	// environment variable rather than a flag because a desktop assistant
	// launches the binary itself and can set one, where a secret passed on the
	// command line is visible in the process list to every user on the machine.
	MCPKey string

	// QuerySampleThreshold is the repeated event and session fact-row estimate
	// above which a report is answered from deterministic fact-row buckets and
	// labelled as sampled. Zero takes the query engine's own default and a
	// negative value turns automatic sampling off, for an operator who would
	// rather wait than estimate.
	//
	// It applies to the dashboard and the public API alike, because two
	// thresholds would mean two answers to one question.
	QuerySampleThreshold int64
}

// Config is the whole configuration for the binary. Both sections are always
// loaded, even in single-process mode, because `serve` with the direct
// transport runs the ingest path in-process.
type Config struct {
	Shared Shared
	App    App
	API    API
	Ingest Ingest
}

// IsProduction reports whether this process is running in production, which is
// the one environment where we refuse to read a .env file and default to
// machine-readable logs.
func (c *Config) IsProduction() bool {
	return c.Shared.Env == EnvProduction
}

// Loader resolves one variable name through the three places a value can come
// from. It exists as a type rather than a package-level function so tests can
// point it at a temporary directory instead of the real process environment.
type Loader struct {
	// configDir is the Docker/systemd secrets directory. A file named after the
	// variable wins over the environment, which is the whole of our secrets
	// support: an orchestrator mounts a file, nothing else changes.
	configDir string

	// dotenv holds values parsed from a .env file. It is the lowest priority
	// layer so that an explicit export in the shell always overrides the file.
	dotenv map[string]string
}

// NewLoader builds a loader for the given secrets directory and .env file. The
// .env file is optional and a missing one is not an error, because production
// deploys have no such file and must not fail because of it.
func NewLoader(configDir, dotenvPath string) (*Loader, error) {
	l := &Loader{configDir: configDir, dotenv: map[string]string{}}

	if dotenvPath == "" {
		return l, nil
	}

	raw, err := os.ReadFile(dotenvPath)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dotenvPath, err)
	}

	values, err := ParseDotenv(string(raw))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", dotenvPath, err)
	}
	l.dotenv = values

	return l, nil
}

// ParseDotenv turns the contents of a .env file into a map. We parse it
// ourselves rather than taking a dependency, because the format we need is
// small and a project whose pitch is "one binary" should not grow a module for
// forty lines of string handling.
func ParseDotenv(body string) (map[string]string, error) {
	out := map[string]string{}

	for i, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// "export FOO=bar" is common in hand-written files, and rejecting it
		// would be a pointless papercut.
		line = strings.TrimPrefix(line, "export ")

		name, value, found := strings.Cut(line, "=")
		if !found {
			return nil, fmt.Errorf("line %d: expected NAME=value", i+1)
		}

		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("line %d: empty variable name", i+1)
		}

		out[name] = unquote(strings.TrimSpace(value))
	}

	return out, nil
}

// unquote strips one layer of matching quotes from a .env value. Values such as
// the internal key JSON contain characters people instinctively quote, and
// keeping the quotes would silently produce an unparseable value.
func unquote(value string) string {
	if len(value) < 2 {
		return value
	}

	first, last := value[0], value[len(value)-1]
	if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
		return value[1 : len(value)-1]
	}

	return value
}

// lookup resolves a variable, preferring a file in the secrets directory over
// the environment over the .env file. Reading the file first is what lets a
// container mount a secret at /run/secrets/NAME without the app knowing the
// difference.
func (l *Loader) lookup(name string) (string, bool) {
	if l.configDir != "" {
		raw, err := os.ReadFile(filepath.Join(l.configDir, name))
		if err == nil {
			// Trailing newlines are near-universal in mounted secret files and
			// would otherwise end up inside HMAC keys and URLs.
			return strings.TrimSpace(string(raw)), true
		}
	}

	if value, ok := os.LookupEnv(name); ok {
		return value, true
	}

	if value, ok := l.dotenv[name]; ok {
		return value, true
	}

	return "", false
}

// String returns the value of a variable or the supplied fallback. An empty
// value counts as absent so that blanking a variable in a deploy template gives
// the default rather than an empty listen address.
func (l *Loader) String(name, fallback string) string {
	if value, ok := l.lookup(name); ok && value != "" {
		return value
	}

	return fallback
}

// Bool reads a boolean variable using Go's truthiness rules. A malformed value
// fails startup: silently turning a mistyped hosted or TLS flag into its
// fallback changes security and legal behavior while the process looks healthy.
func (l *Loader) Bool(name string, fallback bool) (bool, error) {
	value, ok := l.lookup(name)
	if !ok || value == "" {
		return fallback, nil
	}

	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s: %q is not a boolean", name, value)
	}

	return parsed, nil
}

// Int reads a positive whole-number variable. Every number read through this
// is a limit, an interval, a port or a shard position, and none of them has a
// meaningful zero or negative value. A malformed one fails startup, like Bool:
// a shard id of "abc" quietly becoming shard 1 would have two app processes
// claim the same position in a multi-shard deployment, which is exactly the
// kind of silent failure this project refuses to ship.
func (l *Loader) Int(name string, fallback int) (int, error) {
	parsed, err := l.SignedInt(name, fallback)
	if err != nil {
		return 0, err
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s: %d is not a positive whole number", name, parsed)
	}

	return parsed, nil
}

// SignedInt reads a whole-number variable whose sign carries meaning, such as
// a threshold where zero means "use the default" and a negative value means
// "off". Only an unparseable value is an error.
func (l *Loader) SignedInt(name string, fallback int) (int, error) {
	value, ok := l.lookup(name)
	if !ok || value == "" {
		return fallback, nil
	}

	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a whole number", name, value)
	}

	return parsed, nil
}

// Load reads the whole configuration. The .env file is only consulted outside
// production: a stray .env on a production box silently overriding the real
// deployment configuration is a failure mode worth designing out.
func Load() (*Config, error) {
	configDir := os.Getenv("CONFIG_DIR")

	// The environment has to be resolved before we know whether to read .env,
	// so this first loader deliberately has no dotenv layer.
	bootstrap, err := NewLoader(configDir, "")
	if err != nil {
		return nil, err
	}

	env := bootstrap.String("FEASIBLE_ENV", DefaultEnv)
	if env != EnvDevelopment && env != EnvProduction {
		return nil, fmt.Errorf("FEASIBLE_ENV: %q is not development or production", env)
	}

	dotenvPath := ".env"
	if env == EnvProduction {
		dotenvPath = ""
	}

	loader, err := NewLoader(configDir, dotenvPath)
	if err != nil {
		return nil, err
	}

	return LoadFrom(loader)
}

// LoadFrom builds the config from an already-constructed loader. Splitting it
// out keeps Load free of test hooks while letting tests drive the same parsing
// and validation code with a temporary secrets directory.
func LoadFrom(l *Loader) (*Config, error) {
	env := l.String("FEASIBLE_ENV", DefaultEnv)
	traceEvents, err := l.Bool("FEASIBLE_TRACE_EVENTS", false)
	if err != nil {
		return nil, err
	}
	traceIdentity, err := l.Bool("FEASIBLE_TRACE_IDENTITY", false)
	if err != nil {
		return nil, err
	}
	hosted, err := l.Bool("FEASIBLE_APP_HOSTED", true)
	if err != nil {
		return nil, err
	}
	worker, err := l.Bool("FEASIBLE_APP_WORKER", true)
	if err != nil {
		return nil, err
	}
	gravatar, err := l.Bool("FEASIBLE_APP_GRAVATAR", hosted)
	if err != nil {
		return nil, err
	}
	sourceIcons, err := l.Bool("FEASIBLE_APP_SOURCE_ICONS", true)
	if err != nil {
		return nil, err
	}
	trustSender, err := l.Bool("FEASIBLE_INGEST_TRUST_SENDER_ADDRESS", false)
	if err != nil {
		return nil, err
	}
	startTLS, err := l.Bool("FEASIBLE_SMTP_STARTTLS", true)
	if err != nil {
		return nil, err
	}

	shardID, err := l.Int("FEASIBLE_APP_SHARD_ID", DefaultAppShardID)
	if err != nil {
		return nil, err
	}

	maxOpenAccounts, err := l.Int("FEASIBLE_APP_MAX_OPEN_ACCOUNTS", DefaultMaxOpenAccounts)
	if err != nil {
		return nil, err
	}

	writeConcurrency, err := l.Int("FEASIBLE_APP_WRITE_CONCURRENCY", DefaultWriteConcurrency)
	if err != nil {
		return nil, err
	}

	if maxOpenAccounts < 1 {
		return nil, fmt.Errorf("FEASIBLE_APP_MAX_OPEN_ACCOUNTS must be at least 1, not %d", maxOpenAccounts)
	}
	smtpPort, err := l.Int("FEASIBLE_SMTP_PORT", DefaultSMTPPort)
	if err != nil {
		return nil, err
	}
	rateLimit, err := l.Int("FEASIBLE_API_RATE_LIMIT", DefaultAPIRateLimit)
	if err != nil {
		return nil, err
	}
	webhookTimeout, err := l.Int("FEASIBLE_WEBHOOK_TIMEOUT_SECONDS", DefaultWebhookTimeout)
	if err != nil {
		return nil, err
	}
	webhookPoll, err := l.Int("FEASIBLE_WEBHOOK_POLL_SECONDS", DefaultWebhookPoll)
	if err != nil {
		return nil, err
	}
	sampleThreshold, err := l.SignedInt("FEASIBLE_QUERY_SAMPLE_THRESHOLD", DefaultQuerySampleThreshold)
	if err != nil {
		return nil, err
	}

	// Production wants machine-readable logs at info; a laptop wants readable
	// logs at debug. Deriving both from the environment means a developer never
	// has to set them, and a production box never accidentally ships text logs.
	defaultLevel, defaultFormat := "debug", "text"
	if env == EnvProduction {
		defaultLevel, defaultFormat = "info", "json"
	}

	cfg := &Config{
		Shared: Shared{
			Env:           env,
			LogLevel:      strings.ToLower(l.String("FEASIBLE_LOG_LEVEL", defaultLevel)),
			LogFormat:     strings.ToLower(l.String("FEASIBLE_LOG_FORMAT", defaultFormat)),
			TraceEvents:   traceEvents,
			TraceIdentity: traceIdentity,
			InternalKey:   strings.TrimSpace(l.String("FEASIBLE_INTERNAL_KEY", "")),
			IngestSalt:    l.String("FEASIBLE_INGEST_SALT", DefaultIngestSalt),
			PostHog: PostHog{
				Token: strings.TrimSpace(l.String("FEASIBLE_POSTHOG_TOKEN", "")),
				Host:  strings.TrimRight(strings.TrimSpace(l.String("FEASIBLE_POSTHOG_HOST", DefaultPostHogHost)), "/"),
			},
		},
		App: App{
			Listen:            l.String("FEASIBLE_APP_LISTEN", DefaultAppListen),
			DataDir:           l.String("FEASIBLE_APP_DATA_DIR", DefaultAppDataDir),
			MaxOpenAccounts:   maxOpenAccounts,
			WriteConcurrency:  writeConcurrency,
			BaseURL:           strings.TrimRight(l.String("FEASIBLE_APP_BASE_URL", DefaultAppBaseURL), "/"),
			Transport:         strings.ToLower(l.String("FEASIBLE_APP_TRANSPORT", DefaultAppTransport)),
			MailTransport:     strings.ToLower(l.String("FEASIBLE_APP_MAIL_TRANSPORT", DefaultAppMailTransport)),
			Hosted:            hosted,
			ShardID:           shardID,
			SalesEmail:        l.String("FEASIBLE_APP_SALES_EMAIL", DefaultAppSalesEmail),
			ScriptBaseURL:     strings.TrimRight(strings.TrimSpace(l.String("FEASIBLE_APP_SCRIPT_BASE_URL", "")), "/"),
			SlackWebhookURL:   strings.TrimSpace(l.String("FEASIBLE_SLACK_WEBHOOK_URL", "")),
			SignupEventDomain: strings.ToLower(strings.TrimSpace(l.String("FEASIBLE_APP_SIGNUP_EVENT_DOMAIN", ""))),
			OperatorEmail:     strings.TrimSpace(l.String("FEASIBLE_OPERATOR_EMAIL", "")),
			SecretKey:         strings.TrimSpace(l.String("FEASIBLE_APP_SECRET_KEY", "")),
			Worker:            worker,
			Gravatar:          gravatar,
			SourceIcons:       sourceIcons,
			SMTP: SMTP{
				Host:     strings.TrimSpace(l.String("FEASIBLE_SMTP_HOST", "")),
				Port:     smtpPort,
				Username: l.String("FEASIBLE_SMTP_USERNAME", ""),
				Password: l.String("FEASIBLE_SMTP_PASSWORD", ""),
				StartTLS: startTLS,
			},
			AWS: AWS{
				AccessKeyID:         strings.TrimSpace(l.String("FEASIBLE_AWS_ACCESS_KEY_ID", "")),
				SecretAccessKey:     strings.TrimSpace(l.String("FEASIBLE_AWS_SECRET_ACCESS_KEY", "")),
				SESRegion:           strings.ToLower(strings.TrimSpace(l.String("FEASIBLE_AWS_SES_REGION", DefaultSESRegion))),
				SESConfigurationSet: strings.TrimSpace(l.String("FEASIBLE_AWS_SES_CONFIGURATION_SET", "")),
			},
			Google: GoogleOAuth{
				ClientID:     strings.TrimSpace(l.String("FEASIBLE_GOOGLE_CLIENT_ID", "")),
				ClientSecret: strings.TrimSpace(l.String("FEASIBLE_GOOGLE_CLIENT_SECRET", "")),
			},
			Turnstile: Turnstile{
				SiteKey:   strings.TrimSpace(l.String("FEASIBLE_TURNSTILE_SITE_KEY", "")),
				SecretKey: strings.TrimSpace(l.String("FEASIBLE_TURNSTILE_SECRET_KEY", "")),
			},
			Stripe: Stripe{
				SecretKey:      strings.TrimSpace(l.String("FEASIBLE_STRIPE_SECRET_KEY", "")),
				PublishableKey: strings.TrimSpace(l.String("FEASIBLE_STRIPE_PUBLISHABLE_KEY", "")),
				Product:        strings.TrimSpace(l.String("FEASIBLE_STRIPE_PRODUCT", "")),
				PriceMonthly:   strings.TrimSpace(l.String("FEASIBLE_STRIPE_PRICE_MONTHLY", "")),
				PriceYearly:    strings.TrimSpace(l.String("FEASIBLE_STRIPE_PRICE_YEARLY", "")),
				WebhookSecret:  strings.TrimSpace(l.String("FEASIBLE_STRIPE_WEBHOOK_SECRET", "")),
			},
		},
		API: API{
			RateLimit:      rateLimit,
			WebhookTimeout: time.Duration(webhookTimeout) * time.Second,
			WebhookPoll:    time.Duration(webhookPoll) * time.Second,
			MCPKey:         strings.TrimSpace(l.String("FEASIBLE_MCP_API_KEY", "")),

			QuerySampleThreshold: int64(sampleThreshold),
		},
		Ingest: Ingest{
			Listen:          l.String("FEASIBLE_INGEST_LISTEN", DefaultIngestListen),
			BufferPath:      l.String("FEASIBLE_INGEST_BUFFER_PATH", DefaultIngestBufferPath),
			TrustedProxies:  parseList(l.String("FEASIBLE_INGEST_TRUSTED_PROXIES", "")),
			PlaintextShards: parseList(l.String("FEASIBLE_INGEST_PLAINTEXT_SHARDS", "")),

			TrustSenderAddress: trustSender,
		},
	}

	shards, err := parseShards(l.String("FEASIBLE_INGEST_SHARDS", DefaultIngestShards))
	if err != nil {
		return nil, err
	}
	cfg.Ingest.Shards = shards

	// This reads the operator address before the development fallback below
	// lends it the sales address, which is ours and must never become a
	// self-hoster's From.
	cfg.App.MailFrom, cfg.App.MailFromWarning = resolveMailFrom(
		cfg.App.Hosted,
		strings.TrimSpace(l.String("FEASIBLE_APP_MAIL_FROM", "")),
		cfg.App.OperatorEmail,
		cfg.App.BaseURL,
	)

	if !cfg.App.Hosted && cfg.Shared.Env == EnvDevelopment && cfg.App.OperatorEmail == "" {
		cfg.App.OperatorEmail = cfg.App.SalesEmail
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// resolveMailFrom picks the From address on every message the product sends,
// and returns a warning for the log when that address is only a guess.
//
// An explicit FEASIBLE_APP_MAIL_FROM always wins. Without one, the hosted
// service sends as itself, and a self-hosted install sends as its operator,
// because the operator's own domain is the one their mail server can vouch
// for. With no operator address either, it sends from a mailbox on the base
// URL's host, the one domain the install is known to answer on, and says which
// variable to set.
func resolveMailFrom(hosted bool, explicit, operator, baseURL string) (string, string) {
	if explicit != "" {
		return explicit, ""
	}

	if hosted {
		return DefaultAppMailFrom, ""
	}

	// An operator address that already carries a display name is used as it
	// is. A bare one gets the product's name so the inbox shows who wrote.
	if operator != "" {
		if strings.ContainsAny(operator, "<>") {
			return operator, ""
		}

		return SelfHostedMailFromName + " <" + operator + ">", ""
	}

	host := "localhost"
	if parsed, err := url.Parse(baseURL); err == nil && parsed.Hostname() != "" {
		host = parsed.Hostname()
	}
	from := SelfHostedMailFromName + " <" + SelfHostedMailFromUser + "@" + host + ">"

	return from, fmt.Sprintf(
		"mail is sent from %s because FEASIBLE_APP_MAIL_FROM and FEASIBLE_OPERATOR_EMAIL are both unset; "+
			"set FEASIBLE_APP_MAIL_FROM to an address your mail server is allowed to send as", from)
}

// parseShards validates the complete, ordered JSON array of app-shard URLs.
// Completeness is what lets an ingester distinguish an unknown domain from a
// domain hidden behind an unavailable shard, while explicit JSON preserves the
// order that defines each shard's stable identity.
func parseShards(raw string) ([]string, error) {
	var entries []string
	if strings.TrimSpace(raw) == "" || !strings.HasPrefix(strings.TrimSpace(raw), "[") {
		return nil, fmt.Errorf("FEASIBLE_INGEST_SHARDS: expected a JSON array of absolute URLs")
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("FEASIBLE_INGEST_SHARDS: expected a JSON array of absolute URLs: %w", err)
	}

	out := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, part := range entries {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("FEASIBLE_INGEST_SHARDS: entries cannot be empty")
		}

		parsed, err := url.Parse(part)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return nil, fmt.Errorf("FEASIBLE_INGEST_SHARDS: %q is not an absolute URL", part)
		}

		part = strings.TrimRight(part, "/")
		if _, exists := seen[part]; exists {
			return nil, fmt.Errorf("FEASIBLE_INGEST_SHARDS: duplicate shard URL %q", part)
		}
		seen[part] = struct{}{}
		out = append(out, part)
	}

	return out, nil
}

// parseList splits a comma-separated variable into its entries, dropping the
// blanks. It exists because an operator writing a list by hand leaves trailing
// commas and spaces, and a stray empty entry in the trusted-proxy list would be
// an allow-list entry that matches nothing and looks like it matches something.
func parseList(raw string) []string {
	var out []string

	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}

	return out
}

// Validate rejects values that would otherwise fail much later and much less
// clearly — a misspelled transport that silently drops every event, or a base
// URL without a scheme that produces links nobody can click.
func (c *Config) Validate() error {
	switch c.Shared.Env {
	case EnvDevelopment, EnvProduction:
	default:
		return fmt.Errorf("FEASIBLE_ENV: %q is not development or production", c.Shared.Env)
	}

	switch c.Shared.LogFormat {
	case "text", "json":
	default:
		return fmt.Errorf("FEASIBLE_LOG_FORMAT: %q is not text or json", c.Shared.LogFormat)
	}

	switch c.Shared.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("FEASIBLE_LOG_LEVEL: %q is not debug, info, warn or error", c.Shared.LogLevel)
	}

	switch c.App.Transport {
	case TransportDirect, TransportHTTP:
	default:
		return fmt.Errorf("FEASIBLE_APP_TRANSPORT: %q is not direct or http", c.App.Transport)
	}
	if c.App.Transport == TransportHTTP {
		if c.Shared.InternalKey == "" {
			return fmt.Errorf("FEASIBLE_INTERNAL_KEY: http transport requires a signing key")
		}
	}

	// The internal key is the only thing that authenticates an ingester to an
	// app shard, and the ingest salt is what keeps a visitor's daily hash from
	// being brute-forced by anyone holding the fact rows. Development ships
	// throwaway values for both so a laptop works with no configuration; a
	// production box that still has them is a misconfiguration, not a choice.
	if c.IsProduction() {
		if c.Shared.IngestSalt == DefaultIngestSalt {
			return fmt.Errorf("FEASIBLE_INGEST_SALT: production cannot run with the development default")
		}
		if len(c.Shared.IngestSalt) < MinIngestSaltLength {
			return fmt.Errorf("FEASIBLE_INGEST_SALT: production requires at least %d characters, got %d", MinIngestSaltLength, len(c.Shared.IngestSalt))
		}
		if c.Shared.InternalKey != "" && len(c.Shared.InternalKey) < MinInternalKeyLength {
			return fmt.Errorf("FEASIBLE_INTERNAL_KEY: production requires at least %d characters, got %d", MinInternalKeyLength, len(c.Shared.InternalKey))
		}
	}

	switch c.App.MailTransport {
	case MailTransportLog, MailTransportSMTP, MailTransportSES:
	default:
		return fmt.Errorf("FEASIBLE_APP_MAIL_TRANSPORT: %q is not log, smtp or ses", c.App.MailTransport)
	}

	// A relay with no host cannot send anything, and finding that out at the
	// moment a deletion warning is due is far too late.
	if c.App.MailTransport == MailTransportSMTP && c.App.SMTP.Host == "" {
		return fmt.Errorf("FEASIBLE_APP_MAIL_TRANSPORT is smtp but FEASIBLE_SMTP_HOST is empty")
	}

	// The same rule for SES. Unlike a relay these are refused as a set: a key
	// with no secret authenticates nothing, and the failure arrives as a
	// signature mismatch that names neither variable.
	if c.App.MailTransport == MailTransportSES {
		var missing []string
		if c.App.AWS.AccessKeyID == "" {
			missing = append(missing, "FEASIBLE_AWS_ACCESS_KEY_ID")
		}
		if c.App.AWS.SecretAccessKey == "" {
			missing = append(missing, "FEASIBLE_AWS_SECRET_ACCESS_KEY")
		}
		if c.App.AWS.SESRegion == "" {
			missing = append(missing, "FEASIBLE_AWS_SES_REGION")
		}
		if len(missing) > 0 {
			return fmt.Errorf("FEASIBLE_APP_MAIL_TRANSPORT is ses but %s is empty", strings.Join(missing, ", "))
		}
	}

	if c.App.Hosted {
		// Any billing value opts a hosted deployment into Stripe, and hosted
		// billing is usable only as one complete unit. Self-hosted deployments
		// ignore these variables because billing is disabled in that mode.
		stripeValues := []string{
			c.App.Stripe.SecretKey,
			c.App.Stripe.Product,
			c.App.Stripe.PriceMonthly,
			c.App.Stripe.PriceYearly,
			c.App.Stripe.WebhookSecret,
		}
		stripeConfigured := false
		stripeComplete := true
		for _, value := range stripeValues {
			stripeConfigured = stripeConfigured || value != ""
			stripeComplete = stripeComplete && value != ""
		}
		if stripeConfigured && !stripeComplete {
			return fmt.Errorf("Stripe billing requires FEASIBLE_STRIPE_SECRET_KEY, FEASIBLE_STRIPE_PRODUCT, FEASIBLE_STRIPE_PRICE_MONTHLY, FEASIBLE_STRIPE_PRICE_YEARLY and FEASIBLE_STRIPE_WEBHOOK_SECRET together")
		}
	}

	if c.IsProduction() && !c.App.Hosted {
		if strings.TrimSpace(c.App.OperatorEmail) == "" {
			return fmt.Errorf("a self-hosted production build needs a support address; set FEASIBLE_OPERATOR_EMAIL")
		}
	}
	if c.App.SecretKey != "" && len(c.App.SecretKey) != 64 {
		return fmt.Errorf("FEASIBLE_APP_SECRET_KEY: expected 64 hex characters, got %d", len(c.App.SecretKey))
	}

	// A half-configured OAuth client produces a button that starts a flow it
	// cannot finish, which is worse than no button at all.
	if (c.App.Google.ClientID == "") != (c.App.Google.ClientSecret == "") {
		return fmt.Errorf("FEASIBLE_GOOGLE_CLIENT_ID and FEASIBLE_GOOGLE_CLIENT_SECRET must be set together or not at all")
	}

	// A site key with no secret key draws a widget whose answer is never
	// checked, which reads as protection and is none.
	if (c.App.Turnstile.SiteKey == "") != (c.App.Turnstile.SecretKey == "") {
		return fmt.Errorf("FEASIBLE_TURNSTILE_SITE_KEY and FEASIBLE_TURNSTILE_SECRET_KEY must be set together or not at all")
	}

	if c.Shared.PostHog.Token != "" {
		host, err := url.Parse(c.Shared.PostHog.Host)
		if err != nil || host.Scheme == "" || host.Host == "" {
			return fmt.Errorf("FEASIBLE_POSTHOG_HOST: %q is not an absolute URL", c.Shared.PostHog.Host)
		}
	}

	base, err := url.Parse(c.App.BaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return fmt.Errorf("FEASIBLE_APP_BASE_URL: %q is not an absolute URL", c.App.BaseURL)
	}

	// A relative or mistyped value here would be pasted into every customer's
	// snippet, and the failure it produces is a script tag that loads nothing on
	// somebody else's site.
	if c.App.ScriptBaseURL != "" {
		script, err := url.Parse(c.App.ScriptBaseURL)
		if err != nil || script.Scheme == "" || script.Host == "" {
			return fmt.Errorf("FEASIBLE_APP_SCRIPT_BASE_URL: %q is not an absolute URL", c.App.ScriptBaseURL)
		}
	}
	// A malformed entry here is rejected rather than skipped. Silently ignoring
	// one produces a deployment that reads as configured and still refuses every
	// shard it was meant to allow, which is the hardest kind of thing to see.
	for _, entry := range c.Ingest.PlaintextShards {
		if _, _, err := parsePlaintextEntry(entry); err != nil {
			return fmt.Errorf("FEASIBLE_INGEST_PLAINTEXT_SHARDS: %w", err)
		}
	}

	if c.IsProduction() && c.App.Hosted && c.App.Transport == TransportHTTP {
		for _, endpoint := range c.Ingest.Shards {
			if endpoint == "" {
				continue
			}
			parsed, _ := url.Parse(endpoint)
			if parsed.Scheme != "https" && !plaintextShardAllowed(parsed, c.Ingest.PlaintextShards) {
				return fmt.Errorf(
					"private app-shard URL %q must use https in hosted production, "+
						"or address a loopback or Tailscale destination", endpoint)
			}
		}
	}

	return nil
}

// tailscaleV4 and tailscaleV6 are the ranges Tailscale assigns to nodes: the
// carrier-grade NAT block for IPv4, and its own slice of the unique-local space
// for IPv6.
var (
	tailscaleV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// plaintextShardAllowed reports whether an app-shard URL may skip TLS.
//
// Internal requests carry an HMAC over the method, path, timestamp and body no
// matter which scheme delivered them, so TLS on this hop is confidentiality and
// never authentication. Two destinations already supply that confidentiality:
// loopback puts no packet on a wire at all, and Tailscale carries every packet
// inside WireGuard.
//
// Everything else still has to present a certificate, an ordinary private LAN
// included. RFC 1918 is private by addressing rather than by encryption, and
// derived events crossing a shared network in the clear is precisely what this
// check exists to prevent.
//
// Requiring https of a loopback destination is not a neutral default: the app
// port serves plain HTTP, so the only way to satisfy the rule is to route the
// internal call back out through the public edge, which is both slower and the
// one path deliberately configured to refuse it.
func plaintextShardAllowed(parsed *url.URL, operatorEntries []string) bool {
	if parsed == nil {
		return false
	}

	// Hostname strips the port and the brackets around a literal IPv6 host.
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return false
	}

	addr, addrErr := netip.ParseAddr(host)
	if addrErr == nil {
		addr = addr.Unmap()
	}

	if hostMatches(host, ".localhost") || hostMatches(host, ".ts.net") {
		return true
	}

	if addrErr == nil &&
		(addr.IsLoopback() || tailscaleV4.Contains(addr) || tailscaleV6.Contains(addr)) {
		return true
	}

	for _, entry := range operatorEntries {
		prefix, suffix, err := parsePlaintextEntry(entry)
		if err != nil {
			continue
		}
		if suffix != "" && hostMatches(host, suffix) {
			return true
		}
		if prefix.IsValid() && addrErr == nil && prefix.Contains(addr) {
			return true
		}
	}

	return false
}

// hostMatches compares a host against a dotted suffix, anchored on a label
// boundary so that `ts.net.example.com` does not pass as a Tailscale name. The
// bare suffix without its leading dot matches too, because `ts.net` is itself a
// legitimate host and an operator who writes `.internal` means that zone's apex
// as much as anything under it.
func hostMatches(host, suffix string) bool {
	return host == strings.TrimPrefix(suffix, ".") || strings.HasSuffix(host, suffix)
}

// parsePlaintextEntry classifies one operator entry as a network prefix or a
// hostname suffix.
//
// Anything carrying a scheme, a path or a port is rejected rather than
// interpreted, because those are the shapes somebody writes when they have
// mistaken this for a URL list — and an entry that is silently ignored is an
// entry that reads as configured while allowing nothing.
func parsePlaintextEntry(entry string) (netip.Prefix, string, error) {
	entry = strings.ToLower(strings.TrimSpace(entry))
	if entry == "" {
		return netip.Prefix{}, "", fmt.Errorf("entry is empty")
	}

	if strings.ContainsAny(entry, "/:") {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return netip.Prefix{}, "", fmt.Errorf("%q is not a CIDR prefix or a hostname suffix", entry)
		}

		return prefix, "", nil
	}

	if strings.ContainsAny(entry, " \\?#@") {
		return netip.Prefix{}, "", fmt.Errorf("%q is not a CIDR prefix or a hostname suffix", entry)
	}

	// A suffix is stored with its leading dot so the match stays anchored on a
	// label boundary; `hostMatches` handles the apex separately.
	if !strings.HasPrefix(entry, ".") {
		entry = "." + entry
	}

	return netip.Prefix{}, entry, nil
}
