//
// serve.go
// The `serve` subcommand: the whole product in one process.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/access"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/accounts"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/auth"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/avatar"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/billingui"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/clientip"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/config"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/dashboard"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/dataio"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/destructive"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/goals"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/google"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/health"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/httpserver"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/ingest"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/jobs"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/mail"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/onboarding"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/outbound"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/pathclean"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/reports"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/rollup"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/settings"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/sharing"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/shields"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/sites"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/statsapi"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/teams"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/tracker"
)

const serveHelp = `feasible serve — run the whole product in one process.

This is the default mode and the only thing a self-hoster ever runs: the
dashboard, the API, the tracker and — with the direct transport — ingestion too.

Flags:
`

// runServe wires up and starts the app process. With the direct transport it
// also runs the ingest path in-process, which is the self-hoster's entire
// deployment: one binary, one data directory, no queue and no second service.
func runServe(e *env, args []string) int {
	fs := newFlagSet("serve", e, serveHelp)
	listen := fs.String("listen", e.cfg.App.Listen, "listen address (host:port)")
	dataDir := fs.String("data-dir", e.cfg.App.DataDir, "directory holding system.db and the account databases")
	check := fs.Bool("check", false, "resolve and print the configuration, then exit without listening")

	if code, ok := parseFlags(fs, args); !ok {
		return code
	}

	e.cfg.App.Listen = *listen
	e.cfg.App.DataDir = *dataDir

	// The configuration is reported before anything is opened, so that
	// `serve -check` answers "did I configure this right" on a box whose
	// databases are not there yet — which is exactly when the question is asked.
	e.log.Info("serve configuration",
		"listen", e.cfg.App.Listen,
		"base_url", e.cfg.App.BaseURL,
		"data_dir", e.cfg.App.DataDir,
		"transport", e.cfg.App.Transport,
		"shard_id", e.cfg.App.ShardID,
		"mail_transport", e.cfg.App.MailTransport,
		"env", e.cfg.Shared.Env,
		"trace_events", e.cfg.Shared.TraceEvents,
	)

	if *check {
		return ExitOK
	}

	service, control, manager, err := buildIngest(context.Background(), e, e.cfg.App.DataDir)
	if err != nil {
		fmt.Fprintf(e.stderr, "%v\n", err)
		return ExitError
	}

	// The secret that per-site script paths derive from. It is read here rather
	// than lazily on the first request so that an unreadable data directory is
	// a start-up failure with a path in the message, not a 404 on a customer's
	// snippet an hour later.
	secret, err := tracker.LoadSecret(e.cfg.App.DataDir)
	if err != nil {
		fmt.Fprintf(e.stderr, "%v\n", err)
		return ExitError
	}

	// One mailer for the whole process. Every message the product sends — the
	// verification code, the password reset and the ten lifecycle notices —
	// leaves through the same transport, so the From address and the SMTP relay
	// can only be wrong in one place, and a misconfigured transport is a
	// start-up failure rather than a deletion warning nobody receives.
	mailer, err := buildMailer(e)
	if err != nil {
		fmt.Fprintf(e.stderr, "%v\n", err)
		return ExitError
	}

	// A self-hosted install with no address of its own sends from a guess, and
	// a relay that rejects the guess does so with nothing in our log to explain
	// it. One line at startup names the variable that fixes it.
	if warning := e.cfg.App.MailFromWarning; warning != "" {
		e.log.Warn(warning)
	}

	// The commercial half: taking money, counting billable volume, and the clock
	// that eventually deletes an account that stops paying. It is built before
	// the two front ends because both of them ask its access gate whether an
	// account may still read its own data, and none of it fails when no payment
	// provider is configured.
	com := buildCommerce(e, control, manager, service.Sites, mailer)

	// The site-scoped rules the two hot paths consult. Both snapshots are built
	// before the listener opens, because a process that started serving with an
	// empty rule set would let through exactly the traffic a customer asked us
	// to block, silently, for one refresh interval.
	site, err := buildSiteRules(context.Background(), e, service, manager)
	if err != nil {
		fmt.Fprintf(e.stderr, "%v\n", err)
		return ExitError
	}

	// The signed-in application. It is built before the listener binds so that a
	// broken template or an unreadable key is a start-up failure with a message,
	// rather than a 500 on somebody's sign-in page.
	// One unsubscriber for both ends: the report job mints the link and this
	// handler reads it, so they have to hold the same key.
	unsubscribe, err := buildUnsubscriber(e, control)
	if err != nil {
		fmt.Fprintf(e.stderr, "%v\n", err)
		return ExitError
	}

	// The onboarding emails carry a stop link sealed with the same key and
	// redeemed on the same page, so the page is handed both.
	tips := &onboarding.Stopper{
		Store:   com.Onboarding.Store,
		Sealer:  unsubscribe.Sealer,
		BaseURL: e.cfg.App.BaseURL,
		Log:     e.log,
	}
	com.Onboarding.Stop = tips

	app, err := buildApp(e, control, manager, service, site, secret, mailer, com.Gate, com.Purger,
		unsubscribers{tips: tips, reports: unsubscribe})
	if err != nil {
		fmt.Fprintf(e.stderr, "%v\n", err)
		return ExitError
	}

	// Google credentials are not available yet, and the product has to work
	// without them. One line at start-up says which variable is missing, so
	// "where is the Google button" is answered by the log rather than by a
	// support ticket. The same client covers the Analytics import and Search
	// Console, so this one line covers all three features.
	if reason := app.Google.DisabledReason(); reason != "" {
		e.log.Info(reason)
	}

	// Public sign-up with no human check is how our sending domain gets used to
	// mailbomb strangers, so an installation that takes registrations without
	// one is warned rather than merely told.
	if reason := app.Turnstile.DisabledReason(); reason != "" {
		if e.cfg.App.Hosted {
			e.log.Warn(reason)
		} else {
			e.log.Info(reason)
		}
	}

	// The public API, the MCP server and the webhook worker are built here and
	// in every build. There is no plan check and no build tag in front of any
	// of them, which is the difference between this and the product it competes
	// with: their self-hosted build inherited a subscription check and showed
	// people a paywall on their own instance.
	public := buildPublic(e, control, service.Sites, manager, com.Gate, app)

	// The worker's lifetime is tied to the process rather than to a request, so
	// it gets a context of its own that shutdown cancels.
	workerCtx, stopWorker := context.WithCancel(context.Background())
	public.startWorker(workerCtx, e)

	// The roll-up worker keeps the pre-aggregated report tables current. It runs
	// beside the ingest service's own loops rather than on the job queue,
	// because it holds no state a restart could lose, and it is stopped by the
	// same context they are.
	worker := &rollup.Worker{
		Accounts: manager,
		Sites:    rollup.SystemLister(control),
		Log:      e.log,
	}

	// The shard counts billable events after each commit. This is assigned
	// before anything is listening, so nothing reads it concurrently with the
	// write.
	service.Writer.Usage = com.IngestRecorder()

	e.log.Info("billing configuration",
		"payments", com.Billing.Enabled(),
		"webhooks", com.Billing.Enabled(),
		"mail_from", e.cfg.App.MailFrom,
		"sales_email", e.cfg.App.SalesEmail,
	)

	// Teams, sharing, scheduled reports, annotations and the ingestion health
	// panel. They are assembled in one place so that the shared-link handler and
	// the authenticated dashboard render the same shell rather than two copies
	// of it that drift.
	extra := buildServices(e, control, manager, service, site.shields, mailer)
	extra.Notifier.Unsubscribe = unsubscribe

	checks := &health.Set{}
	ingestHealth(checks, control, service, e.cfg.App.DataDir, manager)
	if e.cfg.App.Worker {
		// A worker process is not ready when its durable scheduler has never run,
		// has failed several passes in a row, or has silently stopped ticking. A
		// single failed pass is deliberately tolerated: serving a dashboard does
		// not depend on this minute's background work, and pulling the process
		// out of the proxy pool over one lost pass is an outage in exchange for
		// nothing.
		checks.Require("recurring_scheduler", func(context.Context) error {
			return extra.Cron.Health(time.Now().UTC())
		})
	}

	// The routing map is checked for having been built, not for holding
	// anything. An install with no sites yet is a fresh install, and a process
	// that refused traffic until somebody added a site would refuse them the
	// page they add it on.
	checks.Require("routing_map", health.Condition(
		func() bool { return !service.Sites.BuiltAt().IsZero() },
		"the routing map has not been built yet"))

	// Importing and exporting a site's history: the screens that start the work
	// and the runner that does it. Both halves are built here so an import can
	// only ever be started by a process that is also willing to run it.
	//
	// The runner is the one that drains everything, the notifier's hourly ticks
	// included. Two runners would be two answers to "is anything stuck", and the
	// readiness probe can only report on one.
	data := buildData(e, control, manager, service, site)
	extra.Register(data.runner)

	// The search jobs are attached here rather than inside buildData because
	// the recurring tick belongs to the cron the services half owns, and a
	// worker registered without its tick is a backfill that runs once and then
	// never tops itself up.
	(&google.Workers{
		Accounts: manager, Sites: service.Sites, App: data.settings.Google, Log: e.log,
	}).Register(data.runner, extra.Cron)

	privateShard := &ingest.InternalShard{
		ID: e.cfg.App.ShardID, Sites: service.Sites, Shields: site.shields,
		Writer: service.Writer, Observer: service.Observer(),
	}
	privateRoutes := ingest.VerifyInternal(e.cfg.Shared.InternalKey, privateShard.Handler())
	server := httpserver.New("app", e.cfg.App.Listen, processRoutes(
		serveRoutes(e, service, manager, secret, e.cfg.App.DataDir, app, public, com, data.settings, extra),
		privateRoutes,
	))
	server.Health = checks

	pruneCtx, stopPrune := context.WithCancel(context.Background())
	go app.RunPrune(pruneCtx)

	return serveUntilSignalWith(e, server, service, worker,
		backgroundLoops(com.Start, site.background(e), data.background(), extra.background(e),
			idleHandles(e, manager)),
		func() error { stopPrune(); stopWorker(); return nil }, manager.CloseAll, control.Close)
}

// backgroundLoops folds several independent sets of background work into the
// one hook shutdown waits on.
//
// They are combined rather than started as bare goroutines because every loop
// here holds state somebody can see — a billing sweep, a rule snapshot, a
// half-finished import — and a process that exited without waiting would lose
// it on every deploy.
func backgroundLoops(loops ...func(context.Context, func(func()))) func(context.Context, func(func())) {
	return func(ctx context.Context, run func(func())) {
		for _, loop := range loops {
			if loop != nil {
				loop(ctx, run)
			}
		}
	}
}

// dataStack is the import and export surface: the screens that start a job and
// the runner that executes it.
type dataStack struct {
	settings *settings.Handler
	runner   *jobs.Runner
}

// buildData assembles the import and export half of the app process.
//
// The runner is given only the workers this process is willing to execute.
// Registration is by kind, so a job this build does not know about is discarded
// with that reason on the row rather than retried forever by a process that can
// never run it.
func buildData(e *env, control *sql.DB, manager *accounts.Manager, service *ingest.Service, site *siteRules) *dataStack {
	queue := jobs.NewClient(control)
	runner := jobs.NewRunner(queue)
	runner.OnError = func(err error) { e.log.Error("job runner", "error", err) }

	workers := &dataio.Workers{Accounts: manager, Sites: service.Sites, DataDir: e.cfg.App.DataDir, Control: control}
	workers.Register(runner)

	handler := &settings.Handler{
		Sites:    service.Sites,
		Accounts: manager,
		Jobs:     queue,
		Log:      e.log,
		DataDir:  e.cfg.App.DataDir,
		Trusted:  site.trusted,
		Shields:  site.shields,
		Paths:    site.paths,
		Commerce: e.cfg.App.Hosted,
	}

	// A nil application is what hides every Google feature. A button that sends
	// somebody to Google and brings them back to invalid_client is worse than
	// no button at all.
	if oauth, ok := google.NewApp(e.cfg.App.Google.ClientID, e.cfg.App.Google.ClientSecret, e.cfg.App.BaseURL); ok {
		handler.Google = oauth
	}

	return &dataStack{settings: handler, runner: runner}
}

// background runs the job queue for the life of the process.
func (d *dataStack) background() func(context.Context, func(func())) {
	return func(ctx context.Context, run func(func())) {
		run(func() { d.runner.Run(ctx) })
	}
}

// buildUnsubscriber builds the one thing that mints and reads unsubscribe
// links. It needs the application key, so a self-hosted install with an
// unreadable one fails at start-up rather than sending links nothing can read.
func buildUnsubscriber(e *env, control *sql.DB) (*reports.Unsubscriber, error) {
	key, err := auth.LoadKey(e.cfg.App.DataDir, e.cfg.App.SecretKey)
	if err != nil {
		return nil, err
	}

	sealer, err := auth.NewSealer(key)
	if err != nil {
		return nil, err
	}

	return &reports.Unsubscriber{
		Store:   reports.NewStore(control),
		Sealer:  sealer,
		BaseURL: e.cfg.App.BaseURL,
		Log:     e.log,
	}, nil
}

// unsubscribers answers the one unsubscribe page for both kinds of link: the
// onboarding stop link, and a report or alert recipient's.
type unsubscribers struct {
	tips    *onboarding.Stopper
	reports *reports.Unsubscriber
}

// Describe says what a token would stop, asking whichever side minted it.
func (u unsubscribers) Describe(ctx context.Context, token string) (site, list string, ok bool) {
	if u.tips.Owns(token) {
		return u.tips.Describe(ctx, token)
	}

	return u.reports.Describe(ctx, token)
}

// Remove redeems a token with whichever side minted it.
func (u unsubscribers) Remove(ctx context.Context, token string) error {
	if u.tips.Owns(token) {
		return u.tips.Remove(ctx, token)
	}

	return u.reports.Remove(ctx, token)
}

// buildApp assembles the server-rendered application.
//
// Every dependency is resolved here rather than inside the package, so that a
// missing key or an unparseable template stops the process with a message that
// names the file — and so a test can build the same handler over a temporary
// database.
func buildApp(e *env, control *sql.DB, manager *accounts.Manager, service *ingest.Service, site *siteRules, secret []byte, mailer *mail.Mailer, gate *access.Gate, purger auth.PermanentAccountDeleter, unsubscribe auth.Unsubscriber) (*auth.Handler, error) {
	if err := provisionExistingSites(context.Background(), control, manager, time.Now().UTC()); err != nil {
		return nil, err
	}
	key, err := auth.LoadKey(e.cfg.App.DataDir, e.cfg.App.SecretKey)
	if err != nil {
		return nil, err
	}

	sealer, err := auth.NewSealer(key)
	if err != nil {
		return nil, err
	}

	store := auth.NewStore(control)
	return auth.NewHandler(auth.Options{
		Store:       store,
		Teams:       teams.NewStore(control),
		Traffic:     auth.NewTraffic(manager),
		Mailer:      mailer,
		Sealer:      sealer,
		Google:      auth.NewGoogle(e.cfg.App.Google.ClientID, e.cfg.App.Google.ClientSecret, e.cfg.App.BaseURL),
		Turnstile:   auth.NewTurnstile(e.cfg.App.Turnstile.SiteKey, e.cfg.App.Turnstile.SecretKey),
		Deleter:     auth.NewDeleter(purger, e.log),
		Destructive: &destructive.Service{DB: control, Accounts: manager},
		Keyer:       tracker.NewKeyer(secret, service.Sites),
		Trusted:     site.trusted,
		Unsubscribe: unsubscribe,
		SiteCache:   service.Sites,
		ProvisionSite: func(ctx context.Context, accountID, siteID int64, now time.Time) error {
			lease, err := manager.Acquire(ctx, accountID)
			if err != nil {
				return err
			}
			defer lease.Release() //nolint:errcheck // the provisioning error is more actionable than an unlock error
			_, err = goals.EnsureAutomatic(ctx, lease.Account.Writer(), siteID, now)
			return err
		},
		Access:              gate.Blocked,
		DisableRegistration: !e.cfg.App.Hosted,
		DisableCommerce:     !e.cfg.App.Hosted,
		BaseURL:             e.cfg.App.BaseURL,
		ScriptBaseURL:       e.cfg.App.ScriptBaseURL,
		Log:                 e.log,
		Slack:               e.slack,
		PostHog:             e.posthog,
		SignupEvent:         newSignupReporter(e, service).Hook(),
		OutboundPolicy:      outbound.PolicyFor(e.cfg),
		Avatars:             newAvatarRefresher(e, control),
		HelpURL:             billingui.HelpURL,
		SupportURL:          "mailto:" + supportAddress(e),
	})
}

// supportAddress is who a customer writes to.
//
// Hosted customers write to the help address, which is where support works.
// A self-hosted deployment answers its own operator, because pointing that
// customer at us is pointing them at somebody who can see neither their data
// nor their machine. A self-hosted install with no operator address falls back
// to the sales address, which has a default, so the link is never empty.
func supportAddress(e *env) string {
	if e.cfg.App.Hosted {
		return mail.HelpAddress
	}

	if e.cfg.App.OperatorEmail != "" {
		return e.cfg.App.OperatorEmail
	}

	return e.cfg.App.SalesEmail
}

// newFavicons builds the icon proxy. It is a variable so a test can hand the
// assembled routes a proxy that answers without a network.
var newFavicons = dashboard.NewFavicons

// How many icons may be fetched from upstream in one minute, by one address and
// by everybody together. A first look at a long list of sources is about a
// hundred icons; nothing a person does comes near the total.
const (
	faviconFetchesPerAddress = 120
	faviconFetchesInTotal    = 600
)

// faviconAccess rewrites an icon request so the stats authorizer can read it.
// An <img> cannot send the capability headers a stats call carries, so a public
// or shared dashboard names its capability in the query string instead.
func faviconAccess(r *http.Request) *http.Request {
	query := r.URL.Query()
	clone := r.Clone(r.Context())

	clone.Header.Del(sharing.HeaderPublic)
	clone.Header.Del(sharing.HeaderShare)

	if public := query.Get("public"); public != "" {
		clone.Header.Set(sharing.HeaderPublic, public)
	}

	if share := query.Get("share"); share != "" {
		clone.Header.Set(sharing.HeaderShare, share)
	}

	return clone
}

// newAvatarRefresher builds the account-picture fetcher.
//
// It dials through the same outbound policy every other request made on
// somebody else's say-so uses. Google's picture URL arrives in a response we
// did not write, and Gravatar is a hostname in our source rather than a
// customer's, but neither is a reason to open a second, unguarded way out of
// this process.
func newAvatarRefresher(e *env, control *sql.DB) *avatar.Refresher {
	return &avatar.Refresher{
		Store:    avatar.NewStore(control, func() int64 { return time.Now().UTC().Unix() }),
		Client:   outbound.PolicyFor(e.cfg).NewClient(avatar.FetchTimeout),
		Gravatar: e.cfg.App.Gravatar,
		Log:      e.log,
	}
}

// siteRules is the pair of snapshots the ingest and write paths consult, plus
// the proxy allow-list the settings page has to resolve an address through.
type siteRules struct {
	shields *shields.Cache
	paths   *pathclean.Cache
	trusted *clientip.TrustedProxies
}

// buildSiteRules loads the shield and path cleaning rules and attaches them to
// the running pipeline.
//
// The two halves land in different stages on purpose. An IP rule runs while the
// raw address still exists. Country, page, and hostname rules run in the writer
// against the live account rule snapshot.
func buildSiteRules(ctx context.Context, e *env, service *ingest.Service, manager *accounts.Manager) (*siteRules, error) {
	trusted, err := clientip.ParseTrustedProxies(e.cfg.Ingest.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("trusted proxies: %w", err)
	}

	shieldCache := shields.New(service.Sites, manager)
	shieldCache.Rejections = shields.NewRejections(manager)
	if err := shieldCache.Refresh(ctx); err != nil {
		return nil, err
	}

	pathCache := pathclean.New(service.Sites, manager)
	if err := pathCache.Refresh(ctx); err != nil {
		return nil, err
	}

	service.Pipeline.Shield = shieldCache
	service.Pipeline.Hostnames = shieldCache
	service.Writer.Shield = shieldCache
	service.Writer.Counters = service.Counters
	service.Writer.Paths = pathCache

	return &siteRules{shields: shieldCache, paths: pathCache, trusted: trusted}, nil
}

// idleHandles gives file descriptors back on a box that has gone quiet.
//
// It is a loop rather than something the open path does, because a process with
// no traffic has no open path left to do it on — and a shard holding every
// account it has ever served is how memory grows until the OOM killer arrives.
func idleHandles(e *env, manager *accounts.Manager) func(context.Context, func(func())) {
	return func(ctx context.Context, run func(func())) {
		run(func() {
			manager.CloseIdleUntil(ctx, func(closed int) {
				e.log.Info("closed idle account handles", "closed", closed,
					"open", manager.OpenCount())
			})
		})
	}
}

// background refreshes both rule snapshots for the life of the process.
//
// They go through the shared hook rather than bare goroutines so that shutdown
// waits for a refresh to finish rather than cancelling one half-read.
func (s *siteRules) background(e *env) func(context.Context, func(func())) {
	return func(ctx context.Context, run func(func())) {
		run(func() {
			s.shields.Run(ctx, func(err error) { e.log.Error("shield refresh failed", "error", err) })
		})

		run(func() {
			s.paths.Run(ctx, func(err error) { e.log.Error("path cleaning refresh failed", "error", err) })
		})
	}
}

// rebuildNotice reports whether the site being looked at is having its reports
// rebuilt, so the dashboard can say why it is slow.
//
// Nothing here fails the page. A dashboard that will not render is a far worse
// outcome than one with no notice on it, so an account that cannot be opened,
// a domain that is not in the path, or a read that errors all return nothing.
func rebuildNotice(ctx context.Context, domain string, cache *sites.Cache, manager *accounts.Manager) *dashboard.Rebuild {
	// The domain is the one the shell resolved, not the raw path: signing in
	// lands on a bare /dashboard/ and the front end fills the first site in
	// without asking the server again, so reading the path would leave the
	// landing page — where most people meet the slowness — with no notice.
	domain, _, _ = strings.Cut(domain, "/")
	if domain == "" || cache == nil || manager == nil {
		return nil
	}

	site, ok := cache.Lookup(domain)
	if !ok {
		return nil
	}

	// The account, not the acting team: a transferred site's history stays in
	// the database it was written to.
	lease, err := manager.Acquire(ctx, site.AccountID)
	if err != nil {
		return nil
	}
	defer lease.Release() //nolint:errcheck // the page is more useful than an unlock error

	progress, err := rollup.New(lease.Account.Reader()).Progress(ctx,
		rollup.Site{ID: site.ID, Domain: site.Domain, Timezone: site.Timezone})
	if err != nil || !progress.Building {
		return nil
	}

	return &dashboard.Rebuild{Percent: progress.Percent}
}

// waitingNotice reports a site that has never recorded a visit and holds no
// imported history, which is every site in the minutes after it is added. A
// dashboard of zeros that says "try a wider date range" reads as broken to
// somebody who has not installed the snippet yet, so the shell shows them how
// to install it instead. A site with any session or any import, even one that
// failed, keeps the ordinary dashboard. A read that fails also keeps it: a
// wrong "no visits yet" over real data is worse than a page of zeros.
func waitingNotice(ctx context.Context, domain string, cache *sites.Cache, manager *accounts.Manager) *dashboard.Waiting {
	domain, _, _ = strings.Cut(domain, "/")
	if domain == "" || cache == nil || manager == nil {
		return nil
	}

	site, ok := cache.Lookup(domain)
	if !ok {
		return nil
	}

	// The account, not the acting team: a transferred site's history stays in
	// the database it was written to.
	lease, err := manager.Acquire(ctx, site.AccountID)
	if err != nil {
		return nil
	}
	defer lease.Release() //nolint:errcheck // the page is more useful than an unlock error

	var seen bool
	err = lease.Account.Reader().QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM sessions WHERE site_id = ?)
		    OR EXISTS (SELECT 1 FROM imports WHERE site_id = ?)`, site.ID, site.ID).Scan(&seen)
	if err != nil || seen {
		return nil
	}

	return &dashboard.Waiting{Domain: site.Domain}
}

// serveRoutes is the app process's public surface: the tracker script, the
// stats API the dashboard runs on, the server-rendered application, the pages
// that sell it, the settings screens, and — with the direct transport — the
// ingest endpoint, which this process serves rather than a separate tier.
func serveRoutes(e *env, service *ingest.Service, manager *accounts.Manager, secret []byte, dataDir string,
	app *auth.Handler, public *publicStack, com *commerce, site *settings.Handler, extra *services) http.Handler {
	mux := http.NewServeMux()

	// Legacy per-site settings pages share the signed-in application's CSRF
	// cookie and verifier even though their handlers live in another package.
	site.CSRF = app.FormToken
	site.CheckCSRF = app.CheckFormToken
	site.Header = app.HeaderFor
	site.Role = func(r *http.Request, current sites.Site) teams.Role {
		return app.RoleForSite(r, current.ID)
	}

	// The signed-in application is mounted at the root, so it owns every path
	// the more specific patterns below do not claim. Go's mux picks the most
	// specific pattern, so /api/event and /js/ still reach their own handlers.
	mux.Handle("/", app)

	// The settings surface: shields, path cleaning, import and export on one
	// handler; the team screen, sharing, scheduled reports and the ingestion
	// health panel on the other. They are server-rendered rather than part of
	// the React bundle, because a form that posts and redirects needs no API
	// endpoint per field.
	//
	// The two gates are different because the two questions are. Configuring a
	// site is "does this person own this site". Publishing one, mailing reports
	// about it or administering the team is "what may this person do in this
	// team", which is the signed-in application's full check plus the team's
	// own permission table.
	//
	// Registration goes through settings.Mount rather than a loop here, so
	// every route on the segment comes from the one table a test can walk. A
	// pattern registered beside that table rather than in it is a pattern
	// nothing checks for shadowing.
	settings.Mount(mux,
		app.GuardSite(settings.DomainOf, site),
		app.Protect(extra.screens(e, app)))

	// Every report in the product is this one endpoint with different metrics
	// and dimensions. It reads the same in-memory site snapshot the ingest path
	// does, so a dashboard query never touches system.db.
	//
	// The access gate wraps it as well as the dashboard, and that is the point:
	// the numbers come from here, so a lock that only covered the HTML would be
	// no lock at all.
	stats := statsapi.New(service.Sites, manager, e.log)
	capabilities := sharing.StatsAuthorizer{Secret: sharing.DeriveSecret(secret)}
	if extra != nil {
		capabilities.Store = extra.Sharing
	}

	stats.Authorize = func(r *http.Request, site sites.Site) (statsapi.Authorization, error) {
		if capabilities.Store != nil {
			capability, presented, err := capabilities.Authorize(r, site.Domain)
			if presented {
				switch {
				case err == nil:
					return statsapi.Authorization{PinnedFilters: capability.Filters, CacheKey: capability.CacheKey}, nil
				case errors.Is(err, sharing.ErrPasswordRequired):
					return statsapi.Authorization{}, statsapi.Refuse(http.StatusUnauthorized, "the shared link password has not been verified")
				case errors.Is(err, sharing.ErrNotFound):
					return statsapi.Authorization{}, statsapi.Refuse(http.StatusNotFound, "the sharing capability is no longer valid")
				default:
					return statsapi.Authorization{}, err
				}
			}
		}

		if _, err := app.AuthoriseSiteRequest(r, site.ID, teams.PermViewDashboard); err != nil {
			if errors.Is(err, auth.ErrUnauthenticated) {
				return statsapi.Authorization{}, statsapi.Refuse(http.StatusUnauthorized, "an authenticated session or validated sharing capability is required")
			}

			return statsapi.Authorization{}, statsapi.Refuse(http.StatusNotFound, "no such site")
		}

		return statsapi.Authorization{CacheKey: "session"}, nil
	}
	stats.SampleThreshold = e.cfg.API.QuerySampleThreshold

	mux.Handle(statsapi.Pattern, com.Gate.Protect(stats))

	// Goal definitions need their own report wrapper, but every count inside it
	// still runs through the same query engine and authorization choices as the
	// rest of the dashboard. Converting the stats authorization result here keeps
	// session, public, shared-link, and pinned-segment access in lockstep.
	goalReport := goals.NewHandler(service.Sites, manager, e.log)
	goalReport.Authorize = func(r *http.Request, site sites.Site) (goals.Authorization, error) {
		authorized, err := stats.Authorize(r, site)
		if err != nil {
			var refusal *statsapi.AuthorizationError
			if errors.As(err, &refusal) {
				return goals.Authorization{}, goals.Refuse(refusal.Status, refusal.Message)
			}

			return goals.Authorization{}, err
		}

		return goals.Authorization{PinnedFilters: authorized.PinnedFilters}, nil
	}
	mux.Handle(goals.ReportPattern, com.Gate.Protect(goalReport))
	mux.Handle(goals.GoalsPattern, com.Gate.Protect(goalReport))
	mux.Handle(goals.PropertiesPattern, com.Gate.Protect(goalReport))
	mux.Handle(goals.PropertyReportPattern, com.Gate.Protect(goalReport))
	mux.Handle(goals.FunnelsPattern, com.Gate.Protect(goalReport))
	mux.Handle(goals.FunnelReportPattern, com.Gate.Protect(goalReport))
	mux.Handle(goals.JourneyPattern, com.Gate.Protect(goalReport))

	// Search performance answers to a session and nothing else. A shared link
	// can be pinned to a segment, and the stored search rows carry none of the
	// dimensions a segment filters on — so a share scoped to one slice of a
	// site would otherwise hand over the site's whole keyword list.
	searchReport := &google.Handler{
		Sites: service.Sites, Accounts: manager, Log: e.log, Available: site.Google != nil,
		Authorize: func(r *http.Request, current sites.Site) error {
			_, err := app.AuthoriseSiteRequest(r, current.ID, teams.PermViewDashboard)

			return err
		},
	}
	mux.Handle(google.ReportPattern, com.Gate.Protect(searchReport))

	// The compiled React dashboard, served out of the binary. It reads the site
	// snapshot only to render the site picker; every number on it comes from
	// the stats endpoint above.
	shell := dashboard.New(service.Sites)
	shell.Resolve = func(w http.ResponseWriter, r *http.Request) dashboard.Bootstrap {
		domains, err := app.AccessibleDomains(r)
		if err != nil {
			e.log.Warn("could not list dashboard sites", "error", err)
			return dashboard.Bootstrap{}
		}

		navRequest := r
		if strings.TrimPrefix(r.URL.Path, dashboard.PathPrefix) == "" && len(domains) > 0 {
			copy := r.Clone(r.Context())
			copy.URL.Path = dashboard.PathPrefix + domains[0]
			navRequest = copy
		}
		nav := app.NavigationForDashboard(w, navRequest)
		looking := strings.TrimPrefix(navRequest.URL.Path, dashboard.PathPrefix)
		boot := dashboard.Bootstrap{
			Sites: domains,

			// The signed-in reader's own stored preference wins here. Left
			// blank it would fall through to the browser cookie in WriteShell,
			// which is right for a shared link but would quietly ignore a
			// choice this person made on their profile screen.
			HourCycle: app.HourCycleFor(r),
			Navigation: &dashboard.Navigation{
				Name: nav.Name, Email: nav.Email, SitesURL: nav.SitesURL,
				SiteSettingsURL: nav.SiteSettingsURL, ConversionsURL: nav.ConversionsURL,
				ImportsURL: nav.ImportsURL,
				AccountURL: nav.AccountURL,
				BillingURL: nav.BillingURL, ExportURL: nav.ExportURL,
				LogoutURL: nav.LogoutURL, AvatarURL: nav.AvatarURL,
				CSRF: nav.CSRF, TeamID: nav.TeamID,
			},
		}
		if refusal, locked := com.Gate.Check(nav.TeamID); locked {
			boot.Lock = &dashboard.Lock{Reason: string(refusal.Reason), Error: refusal.Error}
		}

		boot.Rebuild = rebuildNotice(r.Context(), looking, service.Sites, manager)
		boot.Waiting = waitingNotice(r.Context(), looking, service.Sites, manager)
		if boot.Waiting != nil {
			boot.Waiting.InstallURL, boot.Waiting.Snippet = app.DashboardInstall(r, boot.Waiting.Domain)
		}

		return boot
	}
	// The compiled bundle is mounted before the guard and outside it, because a
	// public dashboard and a shared link render this same shell while logged
	// out. Behind the guard the browser asks for app.js and is handed a redirect
	// to /login, so the page stays blank with nothing an ordinary visitor could
	// diagnose — the script simply never runs.
	//
	// Serving it anonymously gives nothing away. Both files are compiled from
	// this repository, embedded in the binary, and byte-identical for every
	// viewer; every number they render still goes through the stats endpoint's
	// own authorization. The longer pattern wins in the mux, so this takes the
	// asset paths and the guard keeps everything else under /dashboard/.
	mux.Handle(dashboard.AssetPrefix, shell)
	mux.Handle(dashboard.PathPrefix, app.GuardDashboard(shell))

	// The public dashboard, the shared links, the annotations endpoint and the
	// health panel's API. The shared-link handler is handed the same shell the
	// authenticated dashboard uses, so a public dashboard and a signed-in one
	// can never render two different builds of the front end.
	if extra != nil {
		extra.mount(mux, e, app, shell, secret)
	}

	// The upgrade and billing screens stay reachable outside the payment gate —
	// a locked account has to be able to pay — while commerce applies the
	// current account and CSRF guards.
	com.Routes(mux, app)

	// The source icons the report rows are drawn with. Fetching them here
	// rather than from the reader's browser is what keeps a dashboard from
	// telling every site that ever linked to yours that somebody is looking at
	// their referral traffic.
	favicons := newFavicons(filepath.Join(dataDir, "favicons"), e.log)
	favicons.Disabled = !e.cfg.App.SourceIcons
	favicons.Scope = func(r *http.Request) (string, bool) {
		return stats.Scope(faviconAccess(r), r.URL.Query().Get("site"))
	}

	fetches := auth.NewLimiter()
	favicons.Limit = func(r *http.Request) bool {
		return fetches.Allow("address:"+clientip.Key(r, app.Trusted), faviconFetchesPerAddress, time.Minute) &&
			fetches.Allow("everyone", faviconFetchesInTotal, time.Minute)
	}

	stats.Sources = favicons.Allow

	mux.Handle(dashboard.FaviconPattern, favicons)

	mux.Handle(avatar.Pattern, app.AvatarHandler())

	// Where a bare hostname goes. Somebody signed out on the hosted service
	// almost always meant the marketing site; everyone else wants the dashboard,
	// and a self-hosted install has no marketing site to send anybody to.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if e.cfg.App.Hosted && !app.SignedIn(r) {
			http.Redirect(w, r, billingui.SiteURL, http.StatusFound)
			return
		}

		http.Redirect(w, r, dashboard.PathPrefix, http.StatusFound)
	})
	// /api/v1/*, /api/v2/*, /mcp and the OAuth endpoints. They are mounted on
	// their own prefixes rather than at the root because /api/event and the
	// tracker script must not sit behind a bearer-token check.
	public.mount(mux)
	// The script is served by the app rather than the ingest tier because it is
	// a cacheable static asset with a database lookup behind it, and putting
	// that on the front door would make the busiest process in the system do
	// the one thing it is built to avoid.
	mux.Handle(tracker.PathPrefix, tracker.New(secret, service.Sites))

	// With the http transport a separate ingest tier owns /api/event, and
	// answering it here too would mean two processes deriving the same event
	// with two different site caches.
	if e.cfg.App.Transport == config.TransportDirect {
		mux.Handle("/api/event", service.Handler)
		mux.Handle(tracker.PixelPath, &tracker.Pixel{Events: service.Handler})
	}

	// Every route above gets the safe headers unless it takes them back
	// itself, which only the embeddable share page does. HSTS follows the base
	// URL's scheme for the same reason the share redirect does: an http
	// install that sent it would lock browsers out of itself.
	return httpserver.SecurityHeaders(sharing.NewSecurity(e.cfg.App.BaseURL).RequireHTTPS, mux)
}
