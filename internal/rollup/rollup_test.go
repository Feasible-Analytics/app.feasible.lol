//
// rollup_test.go
// Proving that a number read from a summary is the number the raw rows hold.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

// The tests live in an external package because the biggest of them builds its
// fixture with the seed generator, and the seed generator rebuilds roll-ups —
// so an internal test would be an import cycle.
package rollup_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/accounts"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/config"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/dataio"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/ingest"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/intern"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/migrate"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/query"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/rollup"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/seed"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/store"
)

// losAngeles is the timezone every test here uses, and it is not UTC on
// purpose. A visitor id is derived from a salt that rotates at UTC midnight, so
// on a site whose day starts anywhere else one visitor can be present in two
// local days — which is the whole reason the carry-over columns exist. A test
// suite written entirely in UTC would pass without them.
var losAngeles = mustLoad("America/Los_Angeles")

// mustLoad resolves a timezone or dies, because a build with no timezone
// database cannot test day boundaries at all.
func mustLoad(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}

	return location
}

// fixtureNow is the instant the hand-built fixture is read at: early afternoon
// in Los Angeles, so that today is genuinely half finished.
var fixtureNow = time.Date(2026, 8, 30, 20, 0, 0, 0, time.UTC)

// testSite is the site every hand-built fixture writes to.
var testSite = rollup.Site{ID: 1, Domain: "example.test", Timezone: "America/Los_Angeles"}

// eventRow is one row of the events table, written directly. Writing it
// directly is deliberate: these tests are about what the builder aggregates,
// and a fixture that went through the ingest pipeline would fail for two
// different reasons at once.
type eventRow struct {
	session int64
	user    int64
	at      time.Time
	name    string
	page    string
	source  string
	country string
}

// sessionRow is one row of the sessions table.
type sessionRow struct {
	id        int64
	user      int64
	startedAt time.Time
	lastSeen  time.Time
	duration  int
	bounce    int
	pageviews int
	entryPage string
	exitPage  string
	source    string
	country   string
}

// local builds an instant from a wall-clock reading in Los Angeles.
func local(day, hour int) time.Time {
	return time.Date(2026, 8, day, hour, 0, 0, 0, losAngeles)
}

// openAccount creates an empty account database in a temporary directory.
func openAccount(t *testing.T) *accounts.Account {
	t.Helper()

	manager := accounts.NewManager(t.TempDir())
	t.Cleanup(func() { _ = manager.CloseAll() })

	account, err := manager.Open(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}

	return account
}

// writeFixture puts the rows into an account database, interning every
// dimension string exactly as the ingest path would.
func writeFixture(t *testing.T, account *accounts.Account, sessions []sessionRow, events []eventRow) {
	t.Helper()

	ctx := context.Background()

	id := func(dimension intern.Dimension, value string) int64 {
		got, err := account.Intern.ID(ctx, dimension, value)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	for _, session := range sessions {
		if _, err := account.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, site_id, user_id, started_at, last_seen_at, duration, is_bounce,
				pageviews, events, entry_page_id, exit_page_id, source_id, country_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			session.id, testSite.ID, session.user, session.startedAt.Unix(), session.lastSeen.Unix(),
			session.duration, session.bounce, session.pageviews, session.pageviews,
			id(intern.Pathname, session.entryPage), id(intern.Pathname, session.exitPage),
			id(intern.Source, session.source), id(intern.Country, session.country),
		); err != nil {
			t.Fatal(err)
		}
	}

	for i, event := range events {
		if _, err := account.Writer().ExecContext(ctx, `
			INSERT INTO events (id, site_id, timestamp, name_id, user_id, session_id,
				pathname_id, source_id, country_id, scroll_depth)
			VALUES (?,?,?,?,?,?,?,?,?,255)`,
			i+1, testSite.ID, event.at.Unix(), id(intern.EventName, event.name), event.user, event.session,
			id(intern.Pathname, event.page), id(intern.Source, event.source), id(intern.Country, event.country),
		); err != nil {
			t.Fatal(err)
		}
	}
}

// buildAll rebuilds both grains over the whole fixture, covering everything up
// to the start of today — which is exactly what the worker does.
func buildAll(t *testing.T, account *accounts.Account, now time.Time) {
	t.Helper()

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	today := query.RollupBucketStart(now.In(losAngeles), query.GrainDay, losAngeles)
	from := today.AddDate(0, 0, -30)

	for _, grain := range query.RollupGrains() {
		to := today
		if grain == query.GrainDay {
			to = today.AddDate(0, 0, 1)
		}

		// A derived bucket is whole only once every day under it is written, so
		// the one today falls in is left for a later pass.
		if grain.Derived() {
			to = query.RollupBucketStart(today, grain, losAngeles)
		}

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: testSite, Grain: grain, From: from, To: to, CoverThrough: today,
			FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}
}

// buildWindow rebuilds one grain over an explicit window, so a test can cut a
// rebuild at a boundary of its own choosing — which is what an interruption is.
func buildWindow(t *testing.T, account *accounts.Account, now, from, to time.Time, grain query.Grain, fromBeginning bool) *rollup.Builder {
	t.Helper()

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	today := query.RollupBucketStart(now.In(losAngeles), query.GrainDay, losAngeles)

	if err := builder.Rebuild(context.Background(), rollup.Request{
		Site: testSite, Grain: grain, From: from, To: to, CoverThrough: today,
		FromBeginning: fromBeginning,
	}); err != nil {
		t.Fatalf("rebuild %s: %v", grain, err)
	}

	return builder
}

// engines builds two engines over the same database: one that must read raw
// rows and one that is allowed to use the summary. Every assertion in this file
// is the two of them answering the same question.
func engines(account *accounts.Account, now time.Time) (*query.Engine, *query.Engine) {
	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	return raw, rolled
}

// TestABuildLeavesTheWriterFreeWhileItAggregates is the property ingestion
// depends on. The account has one write connection, and a build that
// aggregated on it would hold every event for that account until it finished.
func TestABuildLeavesTheWriterFreeWhileItAggregates(t *testing.T) {
	account := openAccount(t)
	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }
	builder.Sleep = rollup.NoRest

	probes := 0
	builder.Staged = func() {
		probes++

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		// The writer begins IMMEDIATE, so this takes the write lock as well as
		// the connection.
		tx, err := account.Writer().BeginTx(ctx, nil)
		if err != nil {
			t.Errorf("the writer was not free while the build aggregated: %v", err)
			return
		}

		if err := tx.Rollback(); err != nil {
			t.Error(err)
		}
	}

	today := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles)
	if err := builder.Rebuild(context.Background(), rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today.AddDate(0, 0, -7), To: today.AddDate(0, 0, 1),
		CoverThrough: today, FromBeginning: true,
	}); err != nil {
		t.Fatal(err)
	}

	if probes == 0 {
		t.Fatal("the build never reached its publish step")
	}

	var rows int
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM rollup_visitors WHERE site_id = ?", testSite.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows == 0 {
		t.Fatal("the build published no rows")
	}
}

// TestAnEraseDuringABuildPublishesNothing covers a reset that lands after a
// build took its snapshot. Publishing that snapshot would put the erased
// traffic back on the dashboard, and nothing would ever take it off again.
func TestAnEraseDuringABuildPublishesNothing(t *testing.T) {
	ctx := context.Background()
	account := openAccount(t)
	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }
	builder.Sleep = rollup.NoRest

	builder.Staged = func() {
		tx, err := account.Writer().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

		for _, table := range []string{"events", "sessions"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE site_id = ?", testSite.ID); err != nil {
				t.Fatal(err)
			}
		}

		if err := rollup.Invalidate(ctx, tx); err != nil {
			t.Fatal(err)
		}

		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	today := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles)
	err := builder.Rebuild(ctx, rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today.AddDate(0, 0, -7), To: today.AddDate(0, 0, 1),
		CoverThrough: today, FromBeginning: true,
	})
	if !errors.Is(err, rollup.ErrDataChanged) {
		t.Fatalf("rebuild across an erase returned %v, want ErrDataChanged", err)
	}

	var rows int
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM rollup_visitors WHERE site_id = ?", testSite.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("the build published %d rows of erased traffic", rows)
	}

	if _, found, err := builder.Coverage(ctx, testSite.ID, query.GrainDay); err != nil {
		t.Fatal(err)
	} else if found {
		t.Fatal("the build recorded coverage for data that was erased")
	}
}

// carryFixture is a visitor who comes back later the same UTC day but on the
// next local day, and another who does the same across the boundary between the
// summary and today.
//
// U1 visits at 20:00 on the 28th and 10:00 on the 29th. Both are inside the UTC
// day of the 29th, so both carry the same visitor id, and a summary that simply
// added its two daily rows would report two visitors where there is one.
//
// U2 does the same across the 29th and the 30th, which is the boundary between
// the last summarised day and today.
func carryFixture() ([]sessionRow, []eventRow) {
	sessions := []sessionRow{
		{id: 1, user: 1001, startedAt: local(28, 20), lastSeen: local(28, 20), duration: 0, bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 2, user: 1001, startedAt: local(29, 10), lastSeen: local(29, 10), duration: 0, bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 3, user: 1002, startedAt: local(29, 20), lastSeen: local(29, 20), duration: 0, bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 4, user: 1002, startedAt: local(30, 9), lastSeen: local(30, 9), duration: 0, bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 5, user: 1003, startedAt: local(29, 11), lastSeen: local(29, 11), duration: 30, bounce: 0, pageviews: 2,
			entryPage: "/home", exitPage: "/pricing", source: "Twitter", country: "CA"},
	}

	events := []eventRow{
		{session: 1, user: 1001, at: local(28, 20), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 2, user: 1001, at: local(29, 10), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 3, user: 1002, at: local(29, 20), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 4, user: 1002, at: local(30, 9), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 5, user: 1003, at: local(29, 11), name: ingest.EventPageview, page: "/home", source: "Twitter", country: "CA"},
		{session: 5, user: 1003, at: local(29, 11).Add(time.Minute), name: ingest.EventPageview, page: "/pricing", source: "Twitter", country: "CA"},
	}

	return sessions, events
}

// TestCarryOverMakesVisitorCountsReAggregate is the test the whole design turns
// on. Without the carry-over columns the summary reports four visitors where
// there are three, and the error grows with how loyal the audience is.
func TestCarryOverMakesVisitorCountsReAggregate(t *testing.T) {
	account := openAccount(t)

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)
	buildAll(t, account, fixtureNow)

	raw, rolled := engines(account, fixtureNow)

	q := query.Query{
		SiteIDs:   []int64{testSite.ID},
		Metrics:   []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration"},
		DateRange: query.DateRange{Preset: query.RangeLast7Days},
		Timezone:  testSite.Timezone,
	}

	fromRaw := answer(t, raw, q)
	fromRollup := answer(t, rolled, q)

	if len(fromRollup.Meta.Sources) != 2 {
		t.Fatalf("meta.sources = %v — the query should have read both a summary and today's raw rows", fromRollup.Meta.Sources)
	}

	// Three people: 1001 across the 28th and 29th, 1002 across the 29th and
	// today, and 1003 on the 29th.
	if got := fromRaw.Results[0].Metrics[0]; got != 3 {
		t.Fatalf("raw visitors = %v, want 3 — the fixture is not what the test thinks it is", got)
	}

	compare(t, "carry-over fixture", q.Metrics, fromRaw, fromRollup)
}

// TestDailyVisitorsAreNotTheSumOfHourlyVisitors pins the rule that the hourly
// buckets exist to be drawn and for nothing else.
//
// Within a day the salt does not rotate, so a visitor at 09:00 and again at
// 14:00 is the same id in two hourly buckets. Adding those buckets counts them
// twice. The test asserts both halves of that: the hourly rows really do
// double-count when summed, and the daily figure the engine returns does not.
// TestAPingAloneDoesNotPutAnyoneOnAPageInTheSummary is the rollup half of the
// rule the raw engine keeps: an engagement ping reports on a page, it does not
// arrive at one.
//
// The summary counts its visitors once, when the day is banked, and answers
// every later question from that number. If it counted a lone ping there and
// the raw path did not, a page would change its visitor count the moment the
// day rolled over, which is the kind of drift nobody can unpick afterwards.
func TestAPingAloneDoesNotPutAnyoneOnAPageInTheSummary(t *testing.T) {
	account := openAccount(t)

	// Two people read /home on the 29th. A third sent only a ping: their
	// pageview never arrived.
	sessions := []sessionRow{
		{id: 1, user: 3001, startedAt: local(29, 9), lastSeen: local(29, 9), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 2, user: 3002, startedAt: local(29, 10), lastSeen: local(29, 10), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 3, user: 3003, startedAt: local(29, 11), lastSeen: local(29, 11), bounce: 1, pageviews: 0,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
	}

	events := []eventRow{
		{session: 1, user: 3001, at: local(29, 9), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 2, user: 3002, at: local(29, 10), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 3, user: 3003, at: local(29, 11), name: ingest.EventEngagement, page: "/home", source: "Google", country: "US"},
	}

	writeFixture(t, account, sessions, events)
	buildAll(t, account, fixtureNow)

	raw, rolled := engines(account, fixtureNow)

	q := query.Query{
		SiteIDs:    []int64{testSite.ID},
		Metrics:    []string{"visitors", "visits", "pageviews"},
		Dimensions: []string{"event:page"},
		DateRange:  query.DateRange{Preset: query.RangeLast7Days},
		Timezone:   testSite.Timezone,
	}

	fromRaw := answer(t, raw, q)
	fromRollup := answer(t, rolled, q)

	// Two readers, two visits, two pageviews. The ping changes none of them.
	if got := fromRaw.Results[0].Metrics; got[0] != 2 || got[1] != 2 || got[2] != 2 {
		t.Errorf("raw /home = visitors %v, visits %v, pageviews %v — want 2, 2, 2", got[0], got[1], got[2])
	}

	compare(t, "ping-only visitor", q.Metrics, fromRaw, fromRollup)
}

func TestDailyVisitorsAreNotTheSumOfHourlyVisitors(t *testing.T) {
	account := openAccount(t)

	// One person, twice on the 29th, five hours apart.
	sessions := []sessionRow{
		{id: 1, user: 2001, startedAt: local(29, 9), lastSeen: local(29, 9), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 2, user: 2001, startedAt: local(29, 14), lastSeen: local(29, 14), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
	}

	events := []eventRow{
		{session: 1, user: 2001, at: local(29, 9), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 2, user: 2001, at: local(29, 14), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
	}

	writeFixture(t, account, sessions, events)
	buildAll(t, account, fixtureNow)

	hourly := sumHourlyVisitors(t, account, local(29, 0), local(30, 0))
	if hourly != 2 {
		t.Fatalf("the two hourly buckets hold %d visitors between them, want 2 — the fixture is wrong", hourly)
	}

	daily := dailyVisitors(t, account, local(29, 0))
	if daily != 1 {
		t.Errorf("the daily bucket holds %d visitors, want 1 — a daily row must be counted from raw, never summed from hours", daily)
	}

	raw, rolled := engines(account, fixtureNow)

	q := query.Query{
		SiteIDs:   []int64{testSite.ID},
		Metrics:   []string{"visitors"},
		DateRange: query.DateRange{Preset: query.RangeLast7Days},
		Timezone:  testSite.Timezone,
	}

	fromRollup := answer(t, rolled, q)

	if got := fromRollup.Results[0].Metrics[0]; got != 1 {
		t.Errorf("visitors over the range = %v, want 1 — the hourly buckets must not have been summed", got)
	}

	compare(t, "one visitor twice in a day", q.Metrics, answer(t, raw, q), fromRollup)
}

// sumHourlyVisitors adds up the hourly buckets, which is exactly the thing no
// report is allowed to do. The test does it to prove the trap is real.
func sumHourlyVisitors(t *testing.T, account *accounts.Account, from, to time.Time) int64 {
	t.Helper()

	var total sql.NullInt64

	err := account.Reader().QueryRow(`
		SELECT SUM(event_visitors) FROM rollup_visitors
		WHERE site_id = ? AND grain = ? AND bucket >= ? AND bucket < ?`,
		testSite.ID, int64(query.GrainHour),
		query.RollupLocalUnix(from, losAngeles), query.RollupLocalUnix(to, losAngeles)).Scan(&total)
	if err != nil {
		t.Fatal(err)
	}

	return total.Int64
}

// dailyVisitors reads one day's stored visitor count.
func dailyVisitors(t *testing.T, account *accounts.Account, day time.Time) int64 {
	t.Helper()

	var total sql.NullInt64

	err := account.Reader().QueryRow(`
		SELECT event_visitors FROM rollup_visitors
		WHERE site_id = ? AND grain = ? AND bucket = ?`,
		testSite.ID, int64(query.GrainDay), query.RollupLocalUnix(day, losAngeles)).Scan(&total)
	if err != nil {
		t.Fatal(err)
	}

	return total.Int64
}

// TestRebuildingABucketTwiceChangesNothing is the "a roll-up is a cache" rule
// as a test. A build that was not idempotent would double every number the
// second time the worker touched a day it had already sealed.
func TestRebuildingABucketTwiceChangesNothing(t *testing.T) {
	account := openAccount(t)

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	buildAll(t, account, fixtureNow)
	first := snapshot(t, account)

	buildAll(t, account, fixtureNow)
	second := snapshot(t, account)

	if first != second {
		t.Errorf("rebuilding changed the totals:\n first  %s\n second %s", first, second)
	}
}

// snapshot renders every stored number as one string, so a difference anywhere
// fails the test with both values side by side.
func snapshot(t *testing.T, account *accounts.Account) string {
	t.Helper()

	var out string

	for _, table := range query.RollupTables() {
		var (
			rows      sql.NullInt64
			pageviews sql.NullInt64
			visitors  sql.NullInt64
			carried   sql.NullInt64
			visits    sql.NullInt64
		)

		err := account.Reader().QueryRow(
			"SELECT COUNT(*), SUM(pageviews), SUM(event_visitors), SUM(event_visitors_carried), SUM(visits) FROM "+table).
			Scan(&rows, &pageviews, &visitors, &carried, &visits)
		if err != nil {
			t.Fatal(err)
		}

		out += fmt.Sprintf("%s:%d/%d/%d/%d/%d ", table, rows.Int64, pageviews.Int64, visitors.Int64, carried.Int64, visits.Int64)
	}

	return out
}

// TestPruneDropsAgedHourlyBucketsAndNarrowsTheWindow checks the retention rule.
// Deleting the rows without moving the covered window would leave a reader
// trusting buckets that are gone and drawing a fortnight-old morning as an hour
// with no traffic.
func TestPruneDropsAgedHourlyBucketsAndNarrowsTheWindow(t *testing.T) {
	account := openAccount(t)

	writeFixture(t, account,
		[]sessionRow{{id: 1, user: 3001, startedAt: local(1, 9), lastSeen: local(1, 9), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"}},
		[]eventRow{{session: 1, user: 3001, at: local(1, 9), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"}})

	buildAll(t, account, fixtureNow)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }

	if err := builder.Prune(context.Background(), testSite); err != nil {
		t.Fatal(err)
	}

	var hourly int
	if err := account.Reader().QueryRow(
		"SELECT COUNT(*) FROM rollup_visitors WHERE site_id = ? AND grain = ?",
		testSite.ID, int64(query.GrainHour)).Scan(&hourly); err != nil {
		t.Fatal(err)
	}

	if hourly != 0 {
		t.Errorf("%d hourly buckets survived a prune of everything older than a fortnight, want 0", hourly)
	}

	coverage, found, err := builder.Coverage(context.Background(), testSite.ID, query.GrainHour)
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("the hourly coverage row disappeared with the buckets")
	}

	cutoff := query.RollupLocalUnix(
		query.RollupBucketStart(fixtureNow.Add(-rollup.HourlyRetention).In(losAngeles), query.GrainHour, losAngeles), losAngeles)

	if coverage.From < cutoff {
		t.Errorf("hourly coverage still claims %d, which is before the retention cutoff %d", coverage.From, cutoff)
	}

	// Daily buckets are kept forever, so the same prune must not have touched
	// them.
	var daily int
	if err := account.Reader().QueryRow(
		"SELECT COUNT(*) FROM rollup_visitors WHERE site_id = ? AND grain = ?",
		testSite.ID, int64(query.GrainDay)).Scan(&daily); err != nil {
		t.Fatal(err)
	}

	if daily == 0 {
		t.Error("the prune removed the daily buckets, which are kept forever")
	}
}

// TestSeededDatabaseAnswersIdenticallyFromEitherSource is the correctness bar
// the whole milestone is measured against: on a database of realistic shape,
// every metric, every breakdown and every range has to give the same number
// whether it came out of the summary or off the raw rows.
//
// It is table-driven across the reports a dashboard actually fires, because a
// summary that is right for the headline numbers and wrong for one breakdown is
// a summary nobody can trust.
func TestSeededDatabaseAnswersIdenticallyFromEitherSource(t *testing.T) {
	if testing.Short() {
		t.Skip("generating a realistic dataset takes a few seconds")
	}

	account, site, now := seedDatabase(t)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	location := site.Location()
	today := query.RollupBucketStart(now.In(location), query.GrainDay, location)

	for _, grain := range query.RollupGrains() {
		to := today
		if grain == query.GrainDay {
			to = today.AddDate(0, 0, 1)
		}

		if grain.Derived() {
			to = query.RollupBucketStart(today, grain, location)
		}

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: site, Grain: grain, From: today.AddDate(0, 0, -60), To: to, CoverThrough: today,
			FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}

	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	headline := []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration", "views_per_visit"}
	breakdown := []string{"visitors", "visits", "pageviews", "bounce_rate"}

	ranges := []query.DateRange{
		{Preset: query.RangeLast7Days},
		{Preset: query.RangeLast28Days},
		{Preset: query.RangeMonth},
		{Preset: query.RangeLast12Months},
		{Preset: query.RangeAll},

		// Wide enough to be drawn in weeks and starting on a Thursday, which is
		// how twelve months look for most of the year: a total over it is read
		// from whole days rather than refused for not starting on a Monday.
		{Preset: query.RangeCustom, DateOnly: true, Start: raggedStart(today), End: today},

		// A window entirely in the past is the one case the summary answers on
		// its own, with no raw segment beside it — which is also the only case
		// where the database orders and pages the summary rows itself.
		{
			Preset: query.RangeCustom, DateOnly: true,
			Start: today.AddDate(0, 0, -8),
			End:   today.AddDate(0, 0, -3),
		},
	}

	dimensions := [][]string{
		nil,
		{"time"},
		{"time:day"},
		{"time:month"},
		{"event:page"},
		{"event:hostname"},
		{"event:name"},
		{"visit:entry_page"},
		{"visit:exit_page"},
		{"visit:source"},
		{"visit:channel"},
		{"visit:utm_campaign"},
		{"visit:country"},
		{"visit:region"},
		{"visit:city"},
		{"visit:device"},
		{"visit:browser"},
		{"visit:os"},
		{"visit:language"},
		{"visit:source", "time:day"},
	}

	summaryUsed := 0

	for _, dateRange := range ranges {
		for _, dimension := range dimensions {
			metrics := headline
			if len(dimension) > 0 {
				metrics = breakdown
			}

			q := query.Query{
				SiteIDs:    []int64{site.ID},
				Metrics:    metrics,
				Dimensions: dimension,
				DateRange:  dateRange,
				Timezone:   site.Timezone,

				// Everything, so that a tie at a page boundary cannot make the
				// two paths return different rows for reasons that have nothing
				// to do with whether the numbers agree.
				Pagination: query.Pagination{Limit: query.MaxLimit},

				// total_rows is answered by a statement of its own on the
				// push-down path, so it is its own chance to disagree.
				Include: query.Include{TotalRows: true},
			}

			fromRaw, rawErr := raw.Run(context.Background(), q)
			fromRollup, rollupErr := rolled.Run(context.Background(), q)

			// A combination the planner refuses has to be refused identically
			// by both, or the summary has quietly widened what is answerable.
			if (rawErr == nil) != (rollupErr == nil) {
				t.Errorf("%v %v: raw error %v, roll-up error %v", dateRange.Preset, dimension, rawErr, rollupErr)
				continue
			}

			if rawErr != nil {
				continue
			}

			name := fmt.Sprintf("%s %v", dateRange.Preset, dimension)

			served := false
			for _, source := range fromRollup.Meta.Sources {
				if source == "rollup" {
					served = true
				}
			}

			if served {
				summaryUsed++
			} else {
				// Logged rather than asserted: a report the summary cannot
				// answer is meant to be slow, not wrong, and knowing which ones
				// they are is the whole reason to look at this test's output.
				t.Logf("%s was answered from raw", name)
			}

			compare(t, name, metrics, fromRaw, fromRollup)
		}
	}

	if summaryUsed == 0 {
		t.Fatal("no query in the table was answered from a summary — the test proved nothing")
	}

	t.Logf("%d of %d reports were answered from the summary tables", summaryUsed, len(ranges)*len(dimensions))
}

// TestImportedHistoryAgreesFromEitherSource is the same equivalence check with
// migrated history in the account.
//
// The summary tables hold native, non-bot rows only — the builder writes
// `is_imported = 0` into both fact selects — and imported history is added by a
// separate pass over its own table. So the summary is a valid substitute for
// the native half whether or not imports were asked for, and this proves it
// across every range and breakdown rather than by reading the builder.
//
// It exists because the router used to refuse the summary outright whenever
// imports were included. Since the dashboard asks for imports on every report,
// that refusal put every dashboard query in the product on a raw scan.
func TestImportedHistoryAgreesFromEitherSource(t *testing.T) {
	if testing.Short() {
		t.Skip("generating a realistic dataset takes a few seconds")
	}

	account, site, now := seedDatabase(t)

	location := site.Location()
	today := query.RollupBucketStart(now.In(location), query.GrainDay, location)

	// History that predates the seeded traffic, which is the shape a migration
	// actually has: the old product covers the months before our tracker was
	// installed. A totals sheet and a sources sheet describing the same days,
	// so the "one shape per import" arithmetic is exercised too.
	seedImportedHistory(t, account, site, today)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	for _, grain := range []query.Grain{query.GrainDay, query.GrainHour} {
		to := today
		if grain == query.GrainDay {
			to = today.AddDate(0, 0, 1)
		}

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: site, Grain: grain, From: today.AddDate(0, 0, -60), To: to, CoverThrough: today,
			FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}

	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	metrics := []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration"}

	ranges := []query.DateRange{
		{Preset: query.RangeLast7Days},
		{Preset: query.RangeLast28Days},
		{Preset: query.RangeLast12Months},
		{Preset: query.RangeAll},
	}

	dimensions := [][]string{nil, {"time"}, {"time:day"}, {"time:month"}, {"visit:source"}, {"event:page"}}

	summaryUsed := 0

	for _, dateRange := range ranges {
		for _, dimension := range dimensions {
			q := query.Query{
				SiteIDs:    []int64{site.ID},
				Metrics:    metrics,
				Dimensions: dimension,
				DateRange:  dateRange,
				Timezone:   site.Timezone,
				Pagination: query.Pagination{Limit: query.MaxLimit},

				// The flag the dashboard sets on every report it makes.
				Include: query.Include{},
			}

			fromRaw, rawErr := raw.Run(context.Background(), q)
			fromRollup, rollupErr := rolled.Run(context.Background(), q)

			if (rawErr == nil) != (rollupErr == nil) {
				t.Errorf("%v %v: raw error %v, roll-up error %v", dateRange.Preset, dimension, rawErr, rollupErr)
				continue
			}

			if rawErr != nil {
				continue
			}

			name := fmt.Sprintf("%s %v with imports", dateRange.Preset, dimension)

			for _, source := range fromRollup.Meta.Sources {
				if source == "rollup" {
					summaryUsed++
				}
			}

			// The gaps have to match too. A report where the summary quietly
			// dropped an import would otherwise pass on the numbers it did
			// return.
			if len(fromRaw.Meta.ImportGaps) != len(fromRollup.Meta.ImportGaps) {
				t.Errorf("%s: raw reported %d import gaps, roll-up reported %d",
					name, len(fromRaw.Meta.ImportGaps), len(fromRollup.Meta.ImportGaps))
			}

			compare(t, name, metrics, fromRaw, fromRollup)
		}
	}

	if summaryUsed == 0 {
		t.Fatal("no report with imports was answered from a summary — the test proved nothing")
	}

	t.Logf("%d reports with imported history were answered from the summary tables", summaryUsed)
}

// seedImportedHistory writes a completed import covering the days before the
// seeded traffic starts, in the two sheet shapes a real export produces.
func seedImportedHistory(t *testing.T, account *accounts.Account, site rollup.Site, today time.Time) {
	t.Helper()

	ctx := context.Background()

	if _, err := account.Writer().ExecContext(ctx,
		"INSERT INTO imports (id, site_id, source, label, status, dimensions, created_at) "+
			"VALUES (1, ?, 'csv', 'fixture', 'completed', ?, 0)",
		site.ID, `["visit:source"]`); err != nil {
		t.Fatal(err)
	}

	totals, err := query.ImportedCoverage(nil)
	if err != nil {
		t.Fatal(err)
	}

	sources, err := query.ImportedCoverage([]string{"visit:source"})
	if err != nil {
		t.Fatal(err)
	}

	sourceID, err := account.Intern.ID(ctx, intern.Source, "Google")
	if err != nil {
		t.Fatal(err)
	}

	// Thirty days ending a fortnight before the seeded traffic, so the imported
	// and native windows do not overlap. An overlap is a real situation, but it
	// is a question about de-duplication rather than about which table answered.
	for day := 45; day > 15; day-- {
		at := today.AddDate(0, 0, -day).Unix()

		if _, err := account.Writer().ExecContext(ctx,
			"INSERT INTO imported_rollups (import_id, site_id, timestamp, covered, visitors, visits, pageviews, events, bounces, duration_total) "+
				"VALUES (1, ?, ?, ?, 40, 50, 120, 120, 20, 3000)",
			site.ID, at, int64(totals)); err != nil {
			t.Fatal(err)
		}

		if _, err := account.Writer().ExecContext(ctx,
			"INSERT INTO imported_rollups (import_id, site_id, timestamp, covered, source_id, visitors, visits, pageviews, events, bounces, duration_total) "+
				"VALUES (1, ?, ?, ?, ?, 40, 50, 120, 120, 20, 3000)",
			site.ID, at, int64(sources), sourceID); err != nil {
			t.Fatal(err)
		}
	}
}

// seedDatabase generates a realistic dataset and hands back the site it belongs
// to. The generator runs the real derive pipeline, so the visitor ids are
// hashed with a salt that really does rotate at UTC midnight — which is what
// makes this a test of the carry-over arithmetic rather than of tidy data.
func seedDatabase(t *testing.T) (*accounts.Account, rollup.Site, time.Time) {
	t.Helper()

	return seedDatabaseOver(t, 9, 8_000)
}

// seedDatabaseOver is seedDatabase with the history it covers spelled out. A
// comparison over a wide range needs events spread across that range: against
// nine days of data every bucket beyond the ninth is empty on both sides, and
// two empty buckets agree no matter what the reader did to get them.
func seedDatabaseOver(t *testing.T, days int, pageviews int64) (*accounts.Account, rollup.Site, time.Time) {
	t.Helper()

	dir := t.TempDir()
	now := time.Date(2026, 8, 30, 19, 30, 0, 0, time.UTC)

	if _, err := seed.Run(context.Background(), seed.Options{
		DataDir:          dir,
		Pageviews:        pageviews,
		Days:             days,
		Sites:            1,
		Seed:             414243,
		Now:              func() time.Time { return now },
		Out:              io.Discard,
		SystemMigrations: migrate.System(),
	}); err != nil {
		t.Fatal(err)
	}

	control, err := store.Open(filepath.Join(dir, config.SystemDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()

	var (
		site      rollup.Site
		accountID int64
	)

	if err := control.QueryRow(
		"SELECT id, account_id, domain, timezone FROM sites WHERE domain = ?", seed.PrimaryDomain()).
		Scan(&site.ID, &accountID, &site.Domain, &site.Timezone); err != nil {
		t.Fatal(err)
	}

	manager := accounts.NewManager(dir)
	t.Cleanup(func() { _ = manager.CloseAll() })

	account, err := manager.Open(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}

	return account, site, now
}

// answer runs a query or fails the test.
func answer(t *testing.T, engine *query.Engine, q query.Query) *query.Result {
	t.Helper()

	result, err := engine.Run(context.Background(), q)
	if err != nil {
		t.Fatalf("query failed: %v", err)
	}

	return result
}

// compare asserts that two answers to the same question hold the same groups
// with the same numbers.
//
// The rows are matched by their labels rather than by position. Two groups with
// identical numbers are tied, and the database breaks a tie by the interned id
// while the in-memory path breaks it by the label — an ordering difference that
// says nothing about whether the numbers are right, which is what this is
// checking.
func compare(t *testing.T, name string, metrics []string, want, got *query.Result) {
	t.Helper()

	byKey := func(result *query.Result) map[string][]float64 {
		rows := map[string][]float64{}
		for _, row := range result.Results {
			rows[fmt.Sprint(row.Dimensions)] = row.Metrics
		}

		return rows
	}

	left, right := byKey(want), byKey(got)

	if len(left) != len(right) {
		t.Errorf("%s: raw returned %d groups, the summary returned %d", name, len(left), len(right))
	}

	if want.Meta.TotalRows != nil && got.Meta.TotalRows != nil && *want.Meta.TotalRows != *got.Meta.TotalRows {
		t.Errorf("%s: total_rows is %d from raw and %d from the summary",
			name, *want.Meta.TotalRows, *got.Meta.TotalRows)
	}

	for key, wantMetrics := range left {
		gotMetrics, ok := right[key]
		if !ok {
			t.Errorf("%s: the summary is missing the group %s", name, key)
			continue
		}

		for j := range metrics {
			if j >= len(wantMetrics) || j >= len(gotMetrics) {
				t.Errorf("%s: group %s has %d metrics from raw and %d from the summary",
					name, key, len(wantMetrics), len(gotMetrics))
				break
			}

			// A hair of tolerance, because two ratios of the same sums round at
			// the last decimal place in different orders.
			if math.Abs(wantMetrics[j]-gotMetrics[j]) > 0.011 {
				t.Errorf("%s: group %s %s = %v from raw, %v from the summary",
					name, key, metrics[j], wantMetrics[j], gotMetrics[j])
			}
		}
	}

	for key := range right {
		if _, ok := left[key]; !ok {
			t.Errorf("%s: the summary invented the group %s", name, key)
		}
	}
}

// benchDirEnv points the benchmark at a data directory that already holds a
// seeded database. It is an environment variable rather than a flag because the
// benchmark is a measurement rather than a check: the dataset takes minutes to
// generate, so it is generated once and pointed at many times.
const benchDirEnv = "FEASIBLE_ROLLUP_BENCH_DIR"

// TestReportTimings measures the reports a dashboard load fires, once against
// the raw tables and once against the summaries.
//
// It is the point of this milestone rather than a check on it, so it is skipped
// unless somebody asks for it:
//
//	feasible seed --data-dir /tmp/big --pageviews 1000000 --days 30 --sites 1 --fresh
//	FEASIBLE_ROLLUP_BENCH_DIR=/tmp/big go test ./internal/rollup -run TestReportTimings -v
func TestReportTimings(t *testing.T) {
	dir := os.Getenv(benchDirEnv)
	if dir == "" {
		t.Skipf("set %s to a seeded data directory to measure the reports", benchDirEnv)
	}

	control, err := store.Open(filepath.Join(dir, config.SystemDatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()

	var (
		site      rollup.Site
		accountID int64
	)

	if err := control.QueryRow(
		"SELECT id, account_id, domain, timezone FROM sites WHERE domain = ?", seed.PrimaryDomain()).
		Scan(&site.ID, &accountID, &site.Domain, &site.Timezone); err != nil {
		t.Fatal(err)
	}

	manager := accounts.NewManager(dir)
	t.Cleanup(func() { _ = manager.CloseAll() })

	account, err := manager.Open(context.Background(), accountID)
	if err != nil {
		t.Fatal(err)
	}

	var events, visits int64
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM events").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM sessions").Scan(&visits); err != nil {
		t.Fatal(err)
	}

	// The clock is the real one: the seeded history ends today, so measuring
	// against a pinned instant would measure a range with no traffic in it.
	now := time.Now().UTC()

	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	headline := []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration", "views_per_visit"}
	breakdown := []string{"visitors", "visits", "pageviews", "bounce_rate"}

	reports := []struct {
		name  string
		query query.Query
	}{
		{"Top stats, today", query.Query{Metrics: headline, DateRange: query.DateRange{Preset: query.RangeDay}}},
		{"Top stats, 7 days", query.Query{Metrics: headline, DateRange: query.DateRange{Preset: query.RangeLast7Days}}},
		{"Top stats, 28 days", query.Query{Metrics: headline, DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Top stats, all time", query.Query{Metrics: headline, DateRange: query.DateRange{Preset: query.RangeAll}}},
		{"Top pages, 28 days", query.Query{Metrics: breakdown, Dimensions: []string{"event:page"},
			DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Top pages, all time", query.Query{Metrics: breakdown, Dimensions: []string{"event:page"},
			DateRange: query.DateRange{Preset: query.RangeAll}}},
		{"Top sources, 28 days", query.Query{Metrics: breakdown, Dimensions: []string{"visit:source"},
			DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Top entry pages, 28 days", query.Query{Metrics: []string{"visitors", "visits", "bounce_rate", "visit_duration"},
			Dimensions: []string{"visit:entry_page"}, DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Countries, 28 days", query.Query{Metrics: breakdown, Dimensions: []string{"visit:country"},
			DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Browsers, 28 days", query.Query{Metrics: breakdown, Dimensions: []string{"visit:browser"},
			DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Main graph, 28 days by day", query.Query{Metrics: []string{"visitors", "pageviews"},
			Dimensions: []string{"time:day"}, DateRange: query.DateRange{Preset: query.RangeLast28Days}}},
		{"Main graph, 7 days by hour", query.Query{Metrics: []string{"visitors", "pageviews"},
			Dimensions: []string{"time:hour"}, DateRange: query.DateRange{Preset: query.RangeLast7Days}}},
		{"Realtime, 30 min", query.Query{Metrics: []string{"visitors"}, DateRange: query.DateRange{Preset: query.RangeRealtime}}},
		{"Filtered by country, 28 days", query.Query{Metrics: breakdown, Dimensions: []string{"event:page"},
			DateRange: query.DateRange{Preset: query.RangeLast28Days},
			Filters:   []query.Filter{{Operator: query.OpIs, Dimension: "visit:country", Values: []string{"US"}}}}},
		{"Filtered page contains /blog", query.Query{Metrics: breakdown,
			DateRange: query.DateRange{Preset: query.RangeLast28Days},
			Filters:   []query.Filter{{Operator: query.OpContains, Dimension: "event:page", Values: []string{"/blog"}}}}},
	}

	t.Logf("%d events / %d visits", events, visits)
	t.Logf("%-30s %12s %12s  %s", "Query", "raw", "roll-up", "read from")

	for _, report := range reports {
		q := report.query
		q.SiteIDs = []int64{site.ID}
		q.Timezone = site.Timezone
		q.Pagination = query.Pagination{Limit: 100}

		rawTime, _ := timeReport(t, raw, q)
		rolledTime, sources := timeReport(t, rolled, q)

		t.Logf("%-30s %10.1f ms %10.1f ms  %s", report.name,
			float64(rawTime.Microseconds())/1000, float64(rolledTime.Microseconds())/1000,
			strings.Join(sources, "+"))
	}
}

// timeReport runs a report three times and returns the middle time with where
// the numbers came from. Three runs because the first warms the page cache and
// the difference between the second and third is noise.
func timeReport(t *testing.T, engine *query.Engine, q query.Query) (time.Duration, []string) {
	t.Helper()

	var (
		runs    []time.Duration
		sources []string
	)

	for i := 0; i < 3; i++ {
		started := time.Now()

		result, err := engine.Run(context.Background(), q)
		if err != nil {
			t.Fatalf("query failed: %v", err)
		}

		runs = append(runs, time.Since(started))
		sources = result.Meta.Sources
	}

	sort.Slice(runs, func(i, j int) bool { return runs[i] < runs[j] })

	return runs[1], sources
}

// TestAnInterruptedRebuildBanksWhatItBuilt is the whole point of banking
// coverage per chunk: a site with years of history does not finish a rebuild
// between two restarts, so an interruption has to leave something behind or the
// next run has the same amount of work to do.
func TestAnInterruptedRebuildBanksWhatItBuilt(t *testing.T) {
	account := openAccount(t)
	ctx := context.Background()

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	today := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }

	// Stop the build the moment it rests, which is between one chunk and the
	// next — exactly where a restart or a deploy would land.
	chunks := 0
	stop, cancel := context.WithCancel(ctx)
	builder.Sleep = func(context.Context, time.Duration) error {
		chunks++
		cancel()

		return context.Canceled
	}

	err := builder.Rebuild(stop, rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today.AddDate(0, 0, -30), To: today.AddDate(0, 0, 1),
		CoverThrough: today, FromBeginning: true,
	})
	if err == nil {
		t.Fatal("the interrupted rebuild reported success")
	}

	if chunks != 1 {
		t.Fatalf("the build rested %d times, want to be stopped at the first", chunks)
	}

	coverage, found, err := builder.Coverage(ctx, testSite.ID, query.GrainDay)
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("an interrupted rebuild banked nothing — the next run starts from the first event again")
	}

	if coverage.From != 0 {
		t.Errorf("covered_from = %d, want 0 — the build reached the first event", coverage.From)
	}

	partial := coverage.Through

	if partial >= query.RollupLocalUnix(today, losAngeles) {
		t.Fatalf("covered_through = %d, want less than today — the fixture did not need more than one chunk", partial)
	}

	// Resume where it stopped, the way the worker's next pass does.
	buildWindow(t, account, fixtureNow, localFromRollup(partial), today.AddDate(0, 0, 1), query.GrainDay, false)

	resumed, _, err := builder.Coverage(ctx, testSite.ID, query.GrainDay)
	if err != nil {
		t.Fatal(err)
	}

	if resumed.Through <= partial {
		t.Errorf("covered_through = %d after resuming, want more than the banked %d", resumed.Through, partial)
	}

	if resumed.From != 0 {
		t.Errorf("covered_from = %d after resuming, want the banked 0 to survive the merge", resumed.From)
	}
}

// TestResumingARebuildKeepsEveryNumberRight is the other half: banking a
// partial range must not change an answer.
//
// The carried distinct counts are what let a visitor count re-aggregate across
// buckets, and they are the part most likely to go subtly wrong when a range
// grows a chunk at a time. The stop is placed on purpose between the 28th and
// the 29th, which is where the fixture's visitors span two days — a boundary
// somewhere harmless would prove nothing.
func TestResumingARebuildKeepsEveryNumberRight(t *testing.T) {
	account := openAccount(t)

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	today := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles)
	cut := local(29, 0)

	// Stop, then resume from exactly where the bank reached.
	buildWindow(t, account, fixtureNow, today.AddDate(0, 0, -30), cut, query.GrainDay, true)

	partial, found, err := rollup.New(account.Writer()).Coverage(context.Background(), testSite.ID, query.GrainDay)
	if err != nil || !found {
		t.Fatalf("the first half banked nothing: %v", err)
	}

	if partial.Through != query.RollupLocalUnix(cut, losAngeles) {
		t.Fatalf("banked through %d, want the cut at %d — the stop is not where the test thinks it is",
			partial.Through, query.RollupLocalUnix(cut, losAngeles))
	}

	buildWindow(t, account, fixtureNow, cut, today.AddDate(0, 0, 1), query.GrainDay, false)
	buildWindow(t, account, fixtureNow, today.AddDate(0, 0, -30), today, query.GrainHour, true)

	raw, rolled := engines(account, fixtureNow)

	q := query.Query{
		SiteIDs:   []int64{testSite.ID},
		Metrics:   []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration"},
		DateRange: query.DateRange{Preset: query.RangeLast7Days},
		Timezone:  testSite.Timezone,
	}

	fromRollup := answer(t, rolled, q)

	if len(fromRollup.Meta.Sources) != 2 {
		t.Fatalf("meta.sources = %v — the resumed summary was not read at all", fromRollup.Meta.Sources)
	}

	compare(t, "rebuilt in two halves across a carry boundary", q.Metrics, answer(t, raw, q), fromRollup)
}

// localFromRollup turns a stored local-seconds bucket back into the instant it
// began, which is what the worker does to resume where the last run stopped.
func localFromRollup(local int64) time.Time {
	wall := time.Unix(local, 0).UTC()

	return time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), 0, 0, 0, losAngeles)
}

// TestARebuildRestsAfterEveryChunk pins the priority order. A rebuild shares
// the machine with ingestion and the dashboards, and roll-up freshness is a
// cache, so the build hands the CPU back for about as long as each chunk took.
func TestARebuildRestsAfterEveryChunk(t *testing.T) {
	account := openAccount(t)

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	today := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles)

	var rests []time.Duration

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }
	builder.Sleep = func(_ context.Context, d time.Duration) error {
		rests = append(rests, d)

		return nil
	}

	if err := builder.Rebuild(context.Background(), rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today.AddDate(0, 0, -30), To: today.AddDate(0, 0, 1),
		CoverThrough: today, FromBeginning: true,
	}); err != nil {
		t.Fatal(err)
	}

	if len(rests) == 0 {
		t.Fatal("a thirty-day rebuild never rested")
	}

	for _, rest := range rests {
		if rest < rollup.MinYield {
			t.Errorf("a rest of %v gives a waiting writer nothing", rest)
		}

		if rest > rollup.MaxYield {
			t.Errorf("a rest of %v is longer than the %v cap", rest, rollup.MaxYield)
		}
	}

	// The last chunk rests too. The worker starts the next grain or the next
	// site straight after a build, and two chunks back to back are one long
	// burst.
	rests = nil

	if err := builder.Rebuild(context.Background(), rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today, To: today.AddDate(0, 0, 1),
		CoverThrough: today, FromBeginning: false,
	}); err != nil {
		t.Fatal(err)
	}

	if len(rests) != 1 {
		t.Errorf("a one-chunk rebuild rested %d times, want once after its chunk", len(rests))
	}

	// A rework of two days is built a day at a time, so a site whose days are
	// expensive never builds two of them in one go.
	rests = nil

	if err := builder.Rebuild(context.Background(), rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today.AddDate(0, 0, -2), To: today,
		CoverThrough: today, FromBeginning: false,
	}); err != nil {
		t.Fatal(err)
	}

	if len(rests) != 2 {
		t.Errorf("a two-day rebuild took %d chunks, want one per day", len(rests))
	}
}

// TestARebuildStopsWhenTheProcessDoes covers the real pause rather than an
// injected one. A rest that slept through a cancelled context would hold a
// shutdown open for as long as the last chunk took.
func TestARebuildStopsWhenTheProcessDoes(t *testing.T) {
	account := openAccount(t)

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)

	today := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles)

	// No Sleep injected: this is the timer the running server uses. The ratio
	// makes the first rest hit the MaxYield cap, and the deadline expires part
	// way into it — so a rest that ignored the context would take the full cap.
	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }
	builder.Yield = 100_000

	stop, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	began := time.Now()

	err := builder.Rebuild(stop, rollup.Request{
		Site: testSite, Grain: query.GrainDay, From: today.AddDate(0, 0, -30), To: today.AddDate(0, 0, 1),
		CoverThrough: today, FromBeginning: true,
	})

	if err == nil {
		t.Fatal("a cancelled rebuild reported success")
	}

	if took := time.Since(began); took >= rollup.MaxYield {
		t.Errorf("the rebuild took %v to notice the cancellation, which is the whole rest", took)
	}
}

// TestProgressReportsWhatIsLeftToBuild covers what the notice on the settings
// screen and the dashboard is drawn from.
func TestProgressReportsWhatIsLeftToBuild(t *testing.T) {
	account := openAccount(t)
	ctx := context.Background()

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }

	// A site with no events is not waiting on anything and must not be told it
	// is — otherwise every brand-new site opens on a progress bar.
	empty, err := builder.Progress(ctx, testSite)
	if err != nil {
		t.Fatal(err)
	}

	if empty.Building {
		t.Error("a site with no events reported a rebuild in progress")
	}

	sessions, events := carryFixture()

	// One visit three weeks back, so the site has enough history for progress
	// through it to mean something. A site with a day or two of history is
	// never worth a progress bar and is covered below.
	sessions = append(sessions, sessionRow{
		id: 900, user: 9001, startedAt: local(10, 9), lastSeen: local(10, 9), bounce: 1, pageviews: 1,
		entryPage: "/home", exitPage: "/home", source: "Google", country: "US",
	})
	events = append(events, eventRow{
		session: 900, user: 9001, at: local(10, 9), name: ingest.EventPageview,
		page: "/home", source: "Google", country: "US",
	})

	writeFixture(t, account, sessions, events)

	// Events but nothing built: everything is left to do.
	nothing, err := builder.Progress(ctx, testSite)
	if err != nil {
		t.Fatal(err)
	}

	if !nothing.Building || nothing.Percent != 0 {
		t.Errorf("progress with nothing built = %+v, want building at 0%%", nothing)
	}

	buildAll(t, account, fixtureNow)

	done, err := builder.Progress(ctx, testSite)
	if err != nil {
		t.Fatal(err)
	}

	if done.Building {
		t.Errorf("progress after a full build = %+v, want nothing in progress", done)
	}

	// A timezone the summary was not cut on is worth nothing: the next pass
	// throws every bucket away, so the reader is waiting on a full rebuild.
	moved := testSite
	moved.Timezone = "Europe/Berlin"

	changed, err := builder.Progress(ctx, moved)
	if err != nil {
		t.Fatal(err)
	}

	if !changed.Building || changed.Percent != 0 {
		t.Errorf("progress after a timezone change = %+v, want building at 0%%", changed)
	}
}

// TestProgressGivesTheWorkerADayOfGrace covers the state every healthy site is
// in for up to an hour every night.
//
// The worker seals through the start of today and runs hourly, so a minute
// after local midnight every summary is a day behind. Without the grace, every
// customer would open a dashboard to a progress bar every morning.
func TestProgressGivesTheWorkerADayOfGrace(t *testing.T) {
	account := openAccount(t)
	ctx := context.Background()

	sessions, events := carryFixture()
	writeFixture(t, account, sessions, events)
	buildAll(t, account, fixtureNow)

	// Half an hour into the next local day, before the worker's next pass.
	tomorrow := query.RollupBucketStart(fixtureNow.In(losAngeles), query.GrainDay, losAngeles).
		AddDate(0, 0, 1).Add(30 * time.Minute)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return tomorrow }

	progress, err := builder.Progress(ctx, testSite)
	if err != nil {
		t.Fatal(err)
	}

	if progress.Building {
		t.Errorf("progress just after midnight = %+v, want nothing in progress", progress)
	}

	// Two days behind is a real backlog and is reported.
	stale := tomorrow.AddDate(0, 0, 2)
	builder.Now = func() time.Time { return stale }

	behind, err := builder.Progress(ctx, testSite)
	if err != nil {
		t.Fatal(err)
	}

	if !behind.Building {
		t.Error("a summary three days behind reported nothing to build")
	}
}

// TestAWideRangeAgreesWithTheDaysUnderIt is the identity the derived grains
// rest on, and the reason they can be summed out of the daily rows at all.
//
// The fingerprint salt rotates on the UTC day while buckets are cut on the
// site's local day, so a visitor id can appear in at most two adjacent daily
// buckets and never three. That bounds inclusion-exclusion to its pairwise
// term, which is exactly what the carried column already records — so a week is
// the sum of its days minus the carry of every day but the first.
//
// If that is ever untrue, every wide range silently over- or under-counts its
// visitors with nothing to notice it. This is the test that notices.
func TestAWideRangeAgreesWithTheDaysUnderIt(t *testing.T) {
	if testing.Short() {
		t.Skip("generating a realistic dataset takes a few seconds")
	}

	// Events spread over the whole span, or the buckets being compared are
	// empty on both sides and agree for the wrong reason.
	account, site, now := seedDatabaseOver(t, 520, 12_000)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	location := site.Location()
	today := query.RollupBucketStart(now.In(location), query.GrainDay, location)

	for _, grain := range []query.Grain{query.GrainDay, query.GrainWeek, query.GrainMonth} {
		to := today.AddDate(0, 0, 1)
		if grain.Derived() {
			to = query.RollupBucketStart(today, grain, location)
		}

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: site, Grain: grain, From: today.AddDate(0, 0, -700), To: to, CoverThrough: today,
			FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}

	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	metrics := []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration"}

	// One range wide enough to be drawn in weeks and one wide enough for months,
	// both beginning on a bucket edge. The ragged case is its own test.
	for name, want := range map[string]struct {
		span  int
		grain query.Grain
	}{
		"a range drawn in weeks":  {120, query.GrainWeek},
		"a range drawn in months": {500, query.GrainMonth},
	} {
		t.Run(name, func(t *testing.T) {
			start := query.RollupBucketStart(today.AddDate(0, 0, -want.span), want.grain, location)

			q := query.Query{
				SiteIDs: []int64{site.ID},
				Metrics: metrics,
				DateRange: query.DateRange{
					Preset: query.RangeCustom, Start: start, End: today.AddDate(0, 0, -1), DateOnly: true,
				},
				Timezone: site.Timezone,
			}

			fromRollup := answer(t, rolled, q)

			// Without this the comparison is raw against raw, which agrees
			// perfectly and proves nothing about the derived rows.
			if !slices.Contains(fromRollup.Meta.Sources, "rollup") {
				t.Fatalf("the query read %v rather than the summary, so nothing under test ran",
					fromRollup.Meta.Sources)
			}

			compare(t, name, metrics, answer(t, raw, q), fromRollup)
		})
	}
}

// TestARaggedRangeAgreesWithTheDaysUnderIt is the same comparison over a range
// that does not begin on a bucket edge, which is nearly every range a person
// actually asks for.
//
// The days before the first whole bucket are read raw and the rest from the
// summary, so this is the test that would catch the join between them being
// counted twice or not at all.
func TestARaggedRangeAgreesWithTheDaysUnderIt(t *testing.T) {
	if testing.Short() {
		t.Skip("generating a realistic dataset takes a few seconds")
	}

	// Events spread over the whole span, or the buckets being compared are
	// empty on both sides and agree for the wrong reason.
	account, site, now := seedDatabaseOver(t, 520, 12_000)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	location := site.Location()
	today := query.RollupBucketStart(now.In(location), query.GrainDay, location)

	for _, grain := range []query.Grain{query.GrainDay, query.GrainWeek, query.GrainMonth} {
		to := today.AddDate(0, 0, 1)
		if grain.Derived() {
			to = query.RollupBucketStart(today, grain, location)
		}

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: site, Grain: grain, From: today.AddDate(0, 0, -700), To: to, CoverThrough: today,
			FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}

	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	metrics := []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration"}

	for name, want := range map[string]struct {
		span  int
		grain query.Grain
	}{
		"a range drawn in weeks":  {120, query.GrainWeek},
		"a range drawn in months": {500, query.GrainMonth},
	} {
		t.Run(name, func(t *testing.T) {
			// Three days past the bucket edge, so the range starts inside a
			// bucket the summary cannot answer for.
			start := query.RollupBucketStart(today.AddDate(0, 0, -want.span), want.grain, location).AddDate(0, 0, 3)

			q := query.Query{
				SiteIDs:    []int64{site.ID},
				Metrics:    metrics,
				Dimensions: []string{"time"},
				DateRange: query.DateRange{
					Preset: query.RangeCustom, Start: start, End: today.AddDate(0, 0, -1), DateOnly: true,
				},
				Timezone: site.Timezone,
			}

			fromRollup := answer(t, rolled, q)

			if !slices.Contains(fromRollup.Meta.Sources, "rollup") {
				t.Fatalf("the query read %v rather than the summary, so the ragged start is still falling back",
					fromRollup.Meta.Sources)
			}

			compare(t, name, metrics, answer(t, raw, q), fromRollup)
		})
	}
}

// TestADerivedBucketCarriesWhatItsFirstDayDid pins the second half of the
// identity, which no comparison of totals can see.
//
// A week's own carried count has to be the carry of its first day: it is what
// the week after it will subtract. Get it wrong and two weeks added together
// are wrong while each one alone looks right.
//
// The fixture puts one visitor on both sides of a Monday, which is the only
// shape that makes the answer anything other than zero.
func TestADerivedBucketCarriesWhatItsFirstDayDid(t *testing.T) {
	account := openAccount(t)

	// 23 August 2026 is a Sunday and the 24th the Monday after it, so visitor
	// 2101 spans the week boundary and the week starting on the 24th carries
	// exactly one.
	sessions := []sessionRow{
		{id: 1, user: 2101, startedAt: local(23, 20), lastSeen: local(23, 20), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 2, user: 2101, startedAt: local(24, 9), lastSeen: local(24, 9), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 3, user: 2102, startedAt: local(24, 10), lastSeen: local(24, 10), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},

		// And one across the turn of the month, so a month bucket has a carry of
		// its own rather than the zero every bucket would have anyway.
		{id: 4, user: 2103, startedAt: local(0, 20), lastSeen: local(0, 20), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
		{id: 5, user: 2103, startedAt: local(1, 9), lastSeen: local(1, 9), bounce: 1, pageviews: 1,
			entryPage: "/home", exitPage: "/home", source: "Google", country: "US"},
	}

	events := []eventRow{
		{session: 1, user: 2101, at: local(23, 20), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 2, user: 2101, at: local(24, 9), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 3, user: 2102, at: local(24, 10), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 4, user: 2103, at: local(0, 20), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
		{session: 5, user: 2103, at: local(1, 9), name: ingest.EventPageview, page: "/home", source: "Google", country: "US"},
	}

	writeFixture(t, account, sessions, events)
	buildAll(t, account, fixtureNow)

	location := losAngeles
	today := query.RollupBucketStart(fixtureNow.In(location), query.GrainDay, location)

	// The fixture's days are inside the current week and month, which a pass
	// deliberately leaves unbuilt. This test is about the arithmetic rather than
	// about when it runs, so it builds those buckets on purpose.
	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return fixtureNow }
	builder.Sleep = rollup.NoRest

	for _, grain := range []query.Grain{query.GrainWeek, query.GrainMonth} {
		to := query.RollupNextBucket(query.RollupBucketStart(today, grain, location), grain, location)

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: testSite, Grain: grain, From: today.AddDate(0, 0, -40), To: to,
			CoverThrough: today, FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}

	// The week beginning Monday the 24th, whose first day carries one visitor
	// from the Sunday before it.
	monday := query.RollupBucketStart(local(24, 0), query.GrainWeek, location)

	if got := firstDayCarry(t, account, query.RollupLocalUnix(monday, location)); got != 1 {
		t.Fatalf("the Monday carries %d, so the fixture is not what this test thinks it is", got)
	}

	for _, grain := range []query.Grain{query.GrainWeek, query.GrainMonth} {
		t.Run(grain.String(), func(t *testing.T) {
			rows, err := account.Reader().QueryContext(context.Background(), `
				SELECT bucket, visitors_carried
				FROM rollup_visitors
				WHERE site_id = ? AND grain = ? AND dimension = 0
				ORDER BY bucket`, testSite.ID, int64(grain))
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = rows.Close() }()

			checked, carrying := 0, 0

			for rows.Next() {
				var bucket, carried int64
				if err := rows.Scan(&bucket, &carried); err != nil {
					t.Fatal(err)
				}

				first := firstDayCarry(t, account, bucket)

				if carried != first {
					t.Errorf("the bucket at %d carries %d, want its first day's %d", bucket, carried, first)
				}

				if first > 0 {
					carrying++
				}

				checked++
			}

			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}

			if checked == 0 {
				t.Fatalf("no %s buckets were built, so this test proves nothing", grain)
			}

			// Without one, every bucket carries zero and the assertion above
			// holds however the carry is computed.
			if carrying == 0 {
				t.Errorf("no %s bucket begins on a day that carried anybody, so this proves nothing", grain)
			}
		})
	}
}

// firstDayCarry reads the carry of the daily bucket a wide one begins on.
func firstDayCarry(t *testing.T, account *accounts.Account, bucket int64) int64 {
	t.Helper()

	var carried int64

	err := account.Reader().QueryRowContext(context.Background(), `
		SELECT visitors_carried FROM rollup_visitors
		WHERE site_id = ? AND grain = ? AND bucket = ? AND dimension = 0`,
		testSite.ID, int64(query.GrainDay), bucket).Scan(&carried)

	if err == sql.ErrNoRows {
		return 0
	}

	if err != nil {
		t.Fatal(err)
	}

	return carried
}

// TestTheDerivationSumsEveryFactColumn is the guard against a summary table
// growing a column the wide grains never carry.
//
// Such a column reads as zero at week and month grain, on every report, with
// nothing anywhere to say why — and no comparison against the raw rows catches
// it unless that report happens to be in the list.
func TestTheDerivationSumsEveryFactColumn(t *testing.T) {
	account := openAccount(t)

	// The keying columns are what a bucket is identified by rather than facts
	// about it, so they are not summed.
	keys := map[string]bool{
		"site_id": true, "grain": true, "bucket": true, "dimension": true, "value_id": true,
	}

	derived := map[string]bool{}
	for _, column := range rollup.DeriveColumns() {
		derived[column] = true
	}

	for _, pair := range rollup.DerivePairs() {
		derived[pair[0]] = true
		derived[pair[1]] = true
	}

	for _, table := range query.RollupTables() {
		rows, err := account.Reader().QueryContext(context.Background(), "SELECT name FROM pragma_table_info(?)", table)
		if err != nil {
			t.Fatal(err)
		}

		for rows.Next() {
			var column string
			if err := rows.Scan(&column); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}

			if keys[column] || derived[column] {
				continue
			}

			t.Errorf("%s.%s is in the schema and in no derivation list, so it is zero at week and month grain",
				table, column)
		}

		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}

		_ = rows.Close()
	}

	// And nothing in the lists that the schema does not have, which would fail
	// at run time rather than here.
	for column := range derived {
		var count int
		if err := account.Reader().QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM pragma_table_info('rollup_visitors') WHERE name = ?", column).Scan(&count); err != nil {
			t.Fatal(err)
		}

		if count == 0 {
			t.Errorf("the derivation sums %q, which no summary table has", column)
		}
	}
}

// TestRevenueOverSummarisedDaysIsReadInFull checks that a long revenue report
// is never short of the days the summary holds. The summary tables carry no
// money, so a revenue query must read every day from the raw events, and its
// total must be the raw total whether or not the days have been summarised.
func TestRevenueOverSummarisedDaysIsReadInFull(t *testing.T) {
	if testing.Short() {
		t.Skip("generating a realistic dataset takes a few seconds")
	}

	// Sixty days, so a twelve-month report holds a month of purchases that a
	// twenty-eight-day one does not.
	account, site, now := seedDatabaseOver(t, 60, 20_000)

	builder := rollup.New(account.Writer())
	builder.Now = func() time.Time { return now }
	builder.Sleep = rollup.NoRest

	location := site.Location()
	today := query.RollupBucketStart(now.In(location), query.GrainDay, location)

	for _, grain := range []query.Grain{query.GrainDay, query.GrainWeek, query.GrainMonth} {
		to := today.AddDate(0, 0, 1)
		if grain.Derived() {
			to = query.RollupBucketStart(today, grain, location)
		}

		if err := builder.Rebuild(context.Background(), rollup.Request{
			Site: site, Grain: grain, From: today.AddDate(0, 0, -90), To: to, CoverThrough: today,
			FromBeginning: true,
		}); err != nil {
			t.Fatalf("rebuild %s: %v", grain, err)
		}
	}

	raw := query.New(account.Reader())
	raw.Router = query.RawRouter{}
	raw.Now = func() time.Time { return now }

	rolled := query.New(account.Reader())
	rolled.Now = func() time.Time { return now }

	// Without a summary to read, raw against raw agrees and proves nothing.
	headline := answer(t, rolled, query.Query{
		SiteIDs: []int64{site.ID}, Metrics: []string{"visitors"},
		DateRange: query.DateRange{Preset: query.RangeLast28Days}, Timezone: site.Timezone,
	})
	if !slices.Contains(headline.Meta.Sources, "rollup") {
		t.Fatalf("the headline read %v, so no day was summarised and nothing under test ran", headline.Meta.Sources)
	}

	metrics := []string{"events", "total_revenue"}
	totals := map[string]float64{}

	for _, preset := range []string{query.RangeLast28Days, query.RangeLast12Months, query.RangeAll} {
		for _, dimension := range [][]string{nil, {"time:month"}} {
			q := query.Query{
				SiteIDs:    []int64{site.ID},
				Metrics:    metrics,
				Dimensions: dimension,
				DateRange:  query.DateRange{Preset: preset},
				Timezone:   site.Timezone,
				Filters:    []query.Filter{{Operator: query.OpIs, Dimension: "event:name", Values: []string{"Purchase"}}},
				Currency:   "USD",
			}

			name := fmt.Sprintf("%s %v", preset, dimension)
			fromRollup := answer(t, rolled, q)

			if slices.Contains(fromRollup.Meta.Sources, "rollup") {
				t.Errorf("%s read the summary, which holds no revenue", name)
			}

			compare(t, name, metrics, answer(t, raw, q), fromRollup)

			if dimension == nil && len(fromRollup.Results) > 0 {
				totals[preset] = fromRollup.Results[0].Metrics[1]
			}
		}
	}

	if totals[query.RangeLast28Days] <= 0 {
		t.Fatal("the seed wrote no revenue in the last 28 days, so the comparison proved nothing")
	}

	if totals[query.RangeLast12Months] <= totals[query.RangeLast28Days] {
		t.Errorf("12-month revenue %v is not above 28-day revenue %v, so the older summarised days were left out",
			totals[query.RangeLast12Months], totals[query.RangeLast28Days])
	}
}

// TestSummarisingAnImportChangesNoAnswer is the whole claim of the imported
// summaries in one assertion.
//
// A week or a month of imported history is a plain sum of its days — the source
// gave us daily totals and nobody who appeared on two of them can be un-counted
// — so summarising changes only how many rows are read to reach a number, never
// the number. Every report is run before and after and the two are compared.
func TestSummarisingAnImportChangesNoAnswer(t *testing.T) {
	if testing.Short() {
		t.Skip("generating a realistic dataset takes a few seconds")
	}

	account, site, now := seedDatabase(t)

	location := site.Location()
	today := query.RollupBucketStart(now.In(location), query.GrainDay, location)

	seedImportedHistory(t, account, site, today)

	engine := query.New(account.Reader())
	engine.Now = func() time.Time { return now }

	metrics := []string{"visitors", "visits", "pageviews", "bounce_rate", "visit_duration"}

	reports := []query.Query{}

	for _, dateRange := range []query.DateRange{
		{Preset: query.RangeLast28Days},
		{Preset: query.RangeLast12Months},
		{Preset: query.RangeAll},
	} {
		for _, dimension := range [][]string{nil, {"time"}, {"time:month"}, {"visit:source"}} {
			reports = append(reports, query.Query{
				SiteIDs: []int64{site.ID}, Metrics: metrics, Dimensions: dimension,
				DateRange: dateRange, Timezone: site.Timezone,
				Pagination: query.Pagination{Limit: query.MaxLimit},
			})
		}
	}

	before := make([]*query.Result, len(reports))
	for i, q := range reports {
		before[i] = answer(t, engine, q)
	}

	if err := dataio.SummariseImport(context.Background(), account.Writer(), 1, site.ID, location); err != nil {
		t.Fatal(err)
	}

	// Without this the comparison is the daily table against itself.
	if rows := countWideRows(t, account); rows == 0 {
		t.Fatal("summarising wrote no wide rows, so nothing under test ran")
	}

	// And without this it is the daily table against itself for a different
	// reason: every range here is ragged, so a reader that refused to split one
	// would answer both halves of the comparison off the days and agree.
	resolved, err := (query.DateRange{Preset: query.RangeLast12Months}).Resolve(now, location, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if tables := query.ImportedSegmentTables(resolved); !slices.Contains(tables, query.ImportedWideTable) {
		t.Fatalf("a twelve-month range reads %v, so the summary is not in the comparison", tables)
	}

	for i, q := range reports {
		after := answer(t, engine, q)

		compare(t, fmt.Sprintf("%s %v", q.DateRange.Preset, q.Dimensions), metrics, before[i], after)
	}
}

// countWideRows says how many summary rows an import produced.
func countWideRows(t *testing.T, account *accounts.Account) int64 {
	t.Helper()

	var rows int64

	if err := account.Reader().QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM imported_wide").Scan(&rows); err != nil {
		t.Fatal(err)
	}

	return rows
}

// raggedStart is the Thursday about two hundred days before today. A range
// from it is wide enough to be drawn in weeks and does not begin on a Monday,
// which is the shape twelve months have for most of the year.
func raggedStart(today time.Time) time.Time {
	start := today.AddDate(0, 0, -200)
	for start.Weekday() != time.Thursday {
		start = start.AddDate(0, 0, 1)
	}

	return start
}
