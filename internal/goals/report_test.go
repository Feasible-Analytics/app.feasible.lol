//
// report_test.go
// Every conversion number on the goals report, against hand-computed values.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package goals

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
	"time"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/query"
)

// report runs the goals report over the fixture's window, or fails the test.
func report(t *testing.T, db *sql.DB, engine *query.Engine, req ReportRequest) *ReportResult {
	t.Helper()

	req.SiteID = siteID
	req.DateRange = fixtureRange()
	req.Timezone = "UTC"

	result, err := Report(context.Background(), db, engine, req)
	if err != nil {
		t.Fatalf("goals report failed: %v", err)
	}

	return result
}

// rowFor finds one goal's line by its label.
func rowFor(t *testing.T, result *ReportResult, label string) ReportRow {
	t.Helper()

	for _, row := range result.Rows {
		if row.Goal.Label() == label {
			return row
		}
	}

	t.Fatalf("no row for %q in %d rows", label, len(result.Rows))

	return ReportRow{}
}

// TestUniqueAndTotalConversionsDifferForARepeatedGoal is the support-ticket
// test. Visit 1 signs up twice: that is one unique conversion and two total
// ones, and showing only one of the two numbers is why everybody who tests a
// goal by clicking it repeatedly concludes it is broken.
func TestUniqueAndTotalConversionsDifferForARepeatedGoal(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindEvent, EventName: "Signup", DisplayName: "Signed up"})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Signed up")

	if row.UniqueConversions != 1 {
		t.Errorf("unique conversions = %d, want 1 — a goal converts at most once per visit", row.UniqueConversions)
	}

	if row.TotalConversions != 2 {
		t.Errorf("total conversions = %d, want 2 — both signups in the visit count", row.TotalConversions)
	}

	if row.ConvertedVisitors != 1 {
		t.Errorf("converted visitors = %d, want 1", row.ConvertedVisitors)
	}
}

// TestConversionRateDividesByEveryVisitorInThePeriod pins the divisor. One of
// the fixture's four visitors signed up, so the rate is 25% — and it is 25%
// whichever goal is being measured, which is what makes two goals comparable.
func TestConversionRateDividesByEveryVisitorInThePeriod(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindEvent, EventName: "Signup", DisplayName: "Signed up"})
	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindPage, PagePattern: "/order/complete", DisplayName: "Ordered"})

	result := report(t, db, engine, ReportRequest{})

	if result.Visitors != 4 {
		t.Fatalf("the period has %d visitors, want 4", result.Visitors)
	}

	signup := rowFor(t, result, "Signed up")
	if signup.ConversionRate != 25 {
		t.Errorf("signup conversion rate = %v, want 25 (1 of 4 visitors)", signup.ConversionRate)
	}

	// Three visits reached the confirmation page, made by three different
	// visitors, so the rate is three quarters.
	ordered := rowFor(t, result, "Ordered")

	if ordered.UniqueConversions != 3 {
		t.Errorf("order unique conversions = %d, want 3", ordered.UniqueConversions)
	}

	if ordered.ConvertedVisitors != 3 {
		t.Errorf("order converted visitors = %d, want 3", ordered.ConvertedVisitors)
	}

	if ordered.ConversionRate != 75 {
		t.Errorf("order conversion rate = %v, want 75", ordered.ConversionRate)
	}
}

// TestAGoalWithNoConversionsIsStillARow checks the empty state. A goal
// somebody created deliberately has to be visible at zero, or the only way to
// find out it never fires is to notice it is missing.
func TestAGoalWithNoConversionsIsStillARow(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindEvent, EventName: "Refund Requested", DisplayName: "Refunds"})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Refunds")

	if row.UniqueConversions != 0 || row.TotalConversions != 0 || row.ConversionRate != 0 {
		t.Errorf("a goal nothing matched reported %+v, want zeroes", row)
	}
}

// TestAnImportedEventBackdatesWithoutReplacingItsGoal proves migration can
// expose historical conversions without erasing a customer's existing name or
// automatic-goal identity when the same event definition is already present.
func TestAnImportedEventBackdatesWithoutReplacingItsGoal(t *testing.T) {
	db, _ := newFixture(t)
	ctx := context.Background()

	existing, err := Create(ctx, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Signup",
		DisplayName: "Signups", IsAutomatic: true,
	}, fixtureNow)
	if err != nil {
		t.Fatal(err)
	}

	first := fixtureNow.AddDate(-2, 0, 0)
	imported, err := EnsureImportedEvent(ctx, db, siteID, "Signup", first)
	if err != nil {
		t.Fatal(err)
	}

	if imported.ID != existing.ID || imported.DisplayName != "Signups" || !imported.IsAutomatic {
		t.Fatalf("import changed existing goal identity: before=%+v after=%+v", existing, imported)
	}
	if imported.CreatedAt != first.Unix() {
		t.Fatalf("imported goal starts at %d, want %d", imported.CreatedAt, first.Unix())
	}
}

// TestGoalsDoNotBackfill is the second support-ticket behaviour. Conversions
// count from the goal's creation forward, so a goal created after the traffic
// counts none of it — and the row says which instant it started from rather
// than leaving somebody to guess why the number is zero.
func TestGoalsDoNotBackfill(t *testing.T) {
	db, engine := newFixture(t)

	ctx := context.Background()

	// Created after both signups, which happened on the 29th.
	late := time.Date(2026, 8, 30, 0, 0, 0, 0, time.UTC)

	if _, err := Create(ctx, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Signup", DisplayName: "Signed up",
	}, late); err != nil {
		t.Fatal(err)
	}

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Signed up")

	if row.TotalConversions != 0 {
		t.Errorf("a goal created after the traffic counted %d conversions, want 0", row.TotalConversions)
	}

	if !row.Partial {
		t.Error("a goal created inside the report range must be marked partial")
	}

	if !row.From.Equal(late) {
		t.Errorf("row starts at %v, want %v", row.From, late)
	}
}

// TestAWildcardGoalMatchesWhereItShould checks the two wildcards against real
// rows rather than against the matcher alone: /checkout/** is the pages under
// checkout and /checkout* is the checkout page itself.
func TestAWildcardGoalMatchesWhereItShould(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindPage, PagePattern: "/checkout/**", DisplayName: "Deep"})
	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindPage, PagePattern: "/checkout*", DisplayName: "Shallow"})

	result := report(t, db, engine, ReportRequest{})

	// /checkout/payment was viewed in visits 3 and 6.
	deep := rowFor(t, result, "Deep")
	if deep.UniqueConversions != 2 || deep.TotalConversions != 2 {
		t.Errorf("/checkout/** = %d unique, %d total, want 2 and 2", deep.UniqueConversions, deep.TotalConversions)
	}

	// /checkout itself was viewed in visits 3, 4 and 6.
	shallow := rowFor(t, result, "Shallow")
	if shallow.UniqueConversions != 3 || shallow.TotalConversions != 3 {
		t.Errorf("/checkout* = %d unique, %d total, want 3 and 3", shallow.UniqueConversions, shallow.TotalConversions)
	}
}

// TestAPropertyConstraintNarrowsAGoal checks the join into the cold table.
// Visit 1 signed up twice on two different plans, so the constrained goal
// counts one of them and the unconstrained one counts both.
func TestAPropertyConstraintNarrowsAGoal(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindEvent, EventName: "Signup", DisplayName: "Any plan"})
	mustCreate(t, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Signup", DisplayName: "Growth only",
		Properties: []PropertyConstraint{{Name: "plan", Value: "growth"}},
	})

	result := report(t, db, engine, ReportRequest{})

	if got := rowFor(t, result, "Any plan").TotalConversions; got != 2 {
		t.Errorf("unconstrained signups = %d, want 2", got)
	}

	if got := rowFor(t, result, "Growth only").TotalConversions; got != 1 {
		t.Errorf("growth signups = %d, want 1", got)
	}
}

// TestTheAutomaticGoalHidesUntilItHasSomethingToShow is what makes creating
// four goals on every new site free. The fixture serves exactly one 404, so
// that goal appears and the other three do not.
func TestTheAutomaticGoalHidesUntilItHasSomethingToShow(t *testing.T) {
	db, engine := newFixture(t)

	if _, err := EnsureAutomatic(context.Background(), db, siteID, fixtureNow.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}

	result := report(t, db, engine, ReportRequest{})

	if len(result.Rows) != 1 {
		t.Fatalf("report has %d rows, want only the 404 goal", len(result.Rows))
	}

	row := result.Rows[0]

	if row.Goal.EventName != EventNotFound {
		t.Fatalf("the visible automatic goal is %q, want %q", row.Goal.EventName, EventNotFound)
	}

	if row.TotalConversions != 1 || row.ConvertedVisitors != 1 {
		t.Errorf("404 goal = %d conversions by %d visitors, want 1 and 1",
			row.TotalConversions, row.ConvertedVisitors)
	}

	// The settings screen has to see all four, which is the one place somebody
	// wants the empty ones.
	all := report(t, db, engine, ReportRequest{IncludeEmptyAutomatic: true})
	if len(all.Rows) != 4 {
		t.Errorf("settings view has %d rows, want all 4 automatic goals", len(all.Rows))
	}
}

// TestRevenueOnAGoalIsCountedInMinorUnits checks the money on the one purchase
// in the fixture: fifty dollars, stored as five thousand cents, never as a
// float.
func TestRevenueOnAGoalIsCountedInMinorUnits(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Purchase", DisplayName: "Purchases",
		IsRevenue: true, Currency: "USD",
	})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Purchases")

	if row.Revenue != 5000 {
		t.Errorf("revenue = %d, want 5000 minor units", row.Revenue)
	}

	if row.AverageRevenue != 5000 {
		t.Errorf("average revenue = %d, want 5000 — one purchase", row.AverageRevenue)
	}

	// Four visitors in the period, fifty dollars taken, so twelve fifty each.
	if row.RevenuePerVisit != 1250 {
		t.Errorf("revenue per visitor = %d, want 1250", row.RevenuePerVisit)
	}

	if row.Currency != "USD" {
		t.Errorf("currency = %q, want USD", row.Currency)
	}

	// One currency, all of it converted, so nothing is listed as left out and
	// the field stays out of the response.
	if row.UnconvertedRevenue != nil {
		t.Errorf("a single-currency goal listed unconverted revenue %+v", row.UnconvertedRevenue)
	}

	if row.ImportedWithoutRevenue != 0 {
		t.Errorf("nothing was imported, but %d imported conversions are listed", row.ImportedWithoutRevenue)
	}
}

// importPurchases writes an import holding count purchases on the fixture's
// first day. Imported history is daily counts, so the purchases have no
// amounts, which is what every import source gives us.
func importPurchases(t *testing.T, db *sql.DB, count int64) {
	t.Helper()

	ctx := context.Background()

	if _, err := db.ExecContext(ctx,
		"INSERT INTO imports (id, site_id, source, label, status, created_at) VALUES (1, ?, 'csv', 'fixture', 'completed', 0)",
		siteID); err != nil {
		t.Fatal(err)
	}

	covered, err := query.ImportedCoverage([]string{"event:name"})
	if err != nil {
		t.Fatal(err)
	}

	column, _ := query.ImportedColumn("event:name")
	names, _ := query.ImportedInterned("event:name")

	// The fixture's own purchase has already interned the name.
	if _, err := db.ExecContext(ctx,
		"INSERT INTO imported_rollups (import_id, site_id, timestamp, covered, visitors, visits, pageviews, events, "+column+
			") VALUES (1, ?, ?, ?, ?, ?, 0, ?, (SELECT id FROM "+names.Table()+" WHERE value = 'Purchase'))",
		siteID, time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC).Unix(), int64(covered), count, count, count); err != nil {
		t.Fatal(err)
	}
}

// TestImportedPurchasesAreNamedBesideTheRevenue is the demo's year of history.
// Imported purchases are conversions like any other, but they carry no money,
// so the row's revenue covers the native purchase alone and the row says how
// many imported ones that leaves out.
func TestImportedPurchasesAreNamedBesideTheRevenue(t *testing.T) {
	db, engine := newFixture(t)
	importPurchases(t, db, 3)

	mustCreate(t, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Purchase", DisplayName: "Purchases",
		IsRevenue: true, Currency: "USD",
	})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Purchases")

	if row.TotalConversions != 4 {
		t.Errorf("total conversions = %d, want 4 — one native purchase and three imported", row.TotalConversions)
	}

	if row.Revenue != 5000 {
		t.Errorf("revenue = %d, want 5000 — the imported purchases carry no amounts", row.Revenue)
	}

	if row.ImportedWithoutRevenue != 3 {
		t.Errorf("imported without revenue = %d, want 3", row.ImportedWithoutRevenue)
	}
}

// withEuroPurchases adds two purchases in euros to visit 6, twenty and thirty
// euros, for the tests below that need money in a second currency. The
// fixture is restored when the test ends.
func withEuroPurchases(t *testing.T) {
	t.Helper()

	saved := fixtureEvents
	fixtureEvents = append(append([]eventRow(nil), saved...),
		eventRow{id: 101, session: 6, user: visitorB, timestamp: at(30, 12, 4), name: "Purchase", page: "/order/complete", revenue: 2000, currency: "EUR"},
		eventRow{id: 102, session: 6, user: visitorB, timestamp: at(30, 12, 5), name: "Purchase", page: "/order/complete", revenue: 3000, currency: "EUR"},
	)
	t.Cleanup(func() { fixtureEvents = saved })
}

// TestRevenueInACurrencyWithNoRateIsListedRatherThanDropped is the case a
// reviewer reported: a goal in dollars, purchases in dollars and euros, and no
// exchange rate stored. The euros cannot be added to the dollars, so they are
// left out of the total and listed beside it in their own currency, rather
// than counted as conversions while their money vanished.
func TestRevenueInACurrencyWithNoRateIsListedRatherThanDropped(t *testing.T) {
	withEuroPurchases(t)
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Purchase", DisplayName: "Purchases",
		IsRevenue: true, Currency: "USD",
	})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Purchases")

	if row.TotalConversions != 3 {
		t.Errorf("total conversions = %d, want 3 — every purchase converts whatever its currency", row.TotalConversions)
	}

	if row.Revenue != 5000 || row.Currency != "USD" {
		t.Errorf("revenue = %d %s, want 5000 USD — only the dollars can be totalled", row.Revenue, row.Currency)
	}

	want := []query.UnconvertedRevenue{{Currency: "EUR", Events: 2, Revenue: 5000}}
	if !reflect.DeepEqual(row.UnconvertedRevenue, want) {
		t.Errorf("unconverted revenue = %+v, want %+v", row.UnconvertedRevenue, want)
	}
}

// TestRevenueWithAStoredRateIsConvertedAndNothingIsListed checks the other side:
// once a rate exists the euros join the total and nothing is left out.
func TestRevenueWithAStoredRateIsConvertedAndNothingIsListed(t *testing.T) {
	withEuroPurchases(t)
	db, engine := newFixture(t)

	if err := StoreRates(context.Background(), db, "USD", map[string]float64{"EUR": 1.10}, fixtureNow); err != nil {
		t.Fatal(err)
	}

	mustCreate(t, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Purchase", DisplayName: "Purchases",
		IsRevenue: true, Currency: "USD",
	})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Purchases")

	// Fifty dollars, and fifty euros at 1.10.
	if row.Revenue != 10500 {
		t.Errorf("revenue = %d, want 10500 minor units", row.Revenue)
	}

	if row.UnconvertedRevenue != nil {
		t.Errorf("everything converted, but %+v is listed as left out", row.UnconvertedRevenue)
	}
}

// TestTheNoBackfillNoticeIsAskedForByID checks that the requirement to warn
// about backfilling lives beside the behaviour that makes it necessary. The
// words live in the catalogue so they can be translated; what has to stay here
// is that the screen asks for them at all.
func TestTheNoBackfillNoticeIsAskedForByID(t *testing.T) {
	if NoBackfillNoticeID == "" {
		t.Error("the creation form has no sentence to show about backfilling")
	}
}

// TestABusySiteStillGetsItsGoals is the busy-site case. Once a period holds
// more raw rows than the sampling budget, the engine would sample it, and a
// sample cannot count unique visitors, so it refuses. The report must answer
// with exactly the numbers a quiet site gets instead of showing that refusal.
// A one-row budget makes the fixture behave like the busiest site there is,
// and the goals cover every path: an event goal read from the breakdown by
// name, a plain page goal, a wildcard page goal and a revenue goal.
func TestABusySiteStillGetsItsGoals(t *testing.T) {
	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindEvent, EventName: "Signup", DisplayName: "Signed up"})
	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindPage, PagePattern: "/order/complete", DisplayName: "Ordered"})
	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindPage, PagePattern: "/checkout/**", DisplayName: "Checkout"})
	mustCreate(t, db, Goal{
		SiteID: siteID, Kind: KindEvent, EventName: "Purchase", DisplayName: "Purchases",
		IsRevenue: true, Currency: "USD",
	})

	quiet := report(t, db, engine, ReportRequest{})

	engine.SampleThreshold = 1

	busy := report(t, db, engine, ReportRequest{})

	if !reflect.DeepEqual(busy, quiet) {
		t.Errorf("over the sampling budget the report changed:\nbusy  %+v\nquiet %+v", busy, quiet)
	}

	if rowFor(t, busy, "Signed up").UniqueConversions != 1 || rowFor(t, busy, "Ordered").UniqueConversions != 3 {
		t.Errorf("the busy report lost conversions: %+v", busy.Rows)
	}

	// The dashboard's filters keep every goal off the breakdown, so this is
	// each goal's own query retried exactly.
	filtered := ReportRequest{Filters: []query.Filter{{Operator: query.OpIs, Dimension: "visit:source", Values: []string{"Google"}}}}

	engine.SampleThreshold = 0
	quietFiltered := report(t, db, engine, filtered)

	engine.SampleThreshold = 1
	busyFiltered := report(t, db, engine, filtered)

	if !reflect.DeepEqual(busyFiltered, quietFiltered) {
		t.Errorf("a filtered report over the sampling budget changed:\nbusy  %+v\nquiet %+v", busyFiltered, quietFiltered)
	}
}

// TestAGoalWithTwoNamesCountsAVisitorOnce covers the one event goal that
// matches two names: form submissions, under the current name and the legacy
// one. A visitor who fired both is one unique conversion, which adding the
// two lines of the breakdown by name would make two, so that goal is counted
// by its own query whenever both names fired.
func TestAGoalWithTwoNamesCountsAVisitorOnce(t *testing.T) {
	saved := fixtureEvents
	fixtureEvents = append(append([]eventRow(nil), saved...),
		eventRow{id: 111, session: 6, user: visitorB, timestamp: at(30, 12, 6), name: EventFormSubmission, page: "/checkout"},
		eventRow{id: 112, session: 6, user: visitorB, timestamp: at(30, 12, 7), name: EventFormSubmitLegacy, page: "/checkout"},
	)
	t.Cleanup(func() { fixtureEvents = saved })

	db, engine := newFixture(t)

	mustCreate(t, db, Goal{SiteID: siteID, Kind: KindEvent, EventName: EventFormSubmission, DisplayName: "Forms"})

	row := rowFor(t, report(t, db, engine, ReportRequest{}), "Forms")

	if row.UniqueConversions != 1 {
		t.Errorf("unique conversions = %d, want 1 — one visitor sent the form under both names", row.UniqueConversions)
	}

	if row.TotalConversions != 2 {
		t.Errorf("total conversions = %d, want 2 — both submissions count", row.TotalConversions)
	}
}

// TestAGoalCreatedBeforeTheDaysFirstVisitCountsFromMidnight checks the window
// a goal is counted over. Nothing happens on the 30th before nine, so a goal
// created at six holds exactly the rows of one created at midnight, and its
// window starts at midnight, where the daily summaries can answer it. The row
// still says it counted from six, and its numbers are the 30th's: visitors C,
// A and B reached the confirmation page, out of the four on the site that day.
func TestAGoalCreatedBeforeTheDaysFirstVisitCountsFromMidnight(t *testing.T) {
	db, engine := newFixture(t)

	ctx := context.Background()
	loc := time.UTC
	full := Window{Start: at(29, 0, 0), End: at(31, 0, 0)}

	early := Window{Start: at(30, 6, 0), End: full.End}

	window, err := countingWindow(ctx, engine, ReportRequest{SiteID: siteID, Timezone: "UTC"}, early, full, loc, map[Window]bool{})
	if err != nil {
		t.Fatal(err)
	}

	if window.Start != at(30, 0, 0) || window.End != full.End {
		t.Errorf("a goal created before the day's first visit is counted over %+v, want from midnight on the 30th", window)
	}

	if _, err := Create(ctx, db, Goal{SiteID: siteID, Kind: KindPage, PagePattern: "/order/complete", DisplayName: "At six"}, time.Unix(at(30, 6, 0), 0)); err != nil {
		t.Fatal(err)
	}

	six := rowFor(t, report(t, db, engine, ReportRequest{}), "At six")

	if six.UniqueConversions != 3 || six.TotalConversions != 3 {
		t.Errorf("conversions = %d unique, %d total, want 3 and 3", six.UniqueConversions, six.TotalConversions)
	}

	if six.ConversionRate != 75 {
		t.Errorf("conversion rate = %v, want 75 (3 of the 30th's 4 visitors)", six.ConversionRate)
	}

	if !six.From.Equal(time.Unix(at(30, 6, 0), 0).UTC()) || !six.Partial {
		t.Errorf("the row starts at %v partial=%v, want six o'clock and partial", six.From, six.Partial)
	}
}

// TestAGoalCreatedAfterTheDaysFirstVisitKeepsItsWindow is the other side.
// Visitor C was on the site at nine, so a goal created at half past ten must
// not reach back over that visit, and its window starts at its creation.
func TestAGoalCreatedAfterTheDaysFirstVisitKeepsItsWindow(t *testing.T) {
	_, engine := newFixture(t)

	full := Window{Start: at(29, 0, 0), End: at(31, 0, 0)}
	late := Window{Start: at(30, 10, 30), End: full.End}

	window, err := countingWindow(context.Background(), engine, ReportRequest{SiteID: siteID, Timezone: "UTC"}, late, full, time.UTC, map[Window]bool{})
	if err != nil {
		t.Fatal(err)
	}

	if window != late {
		t.Errorf("a goal created after the day's first visit is counted over %+v, want %+v", window, late)
	}
}
