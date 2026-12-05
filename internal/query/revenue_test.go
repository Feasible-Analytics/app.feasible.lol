//
// revenue_test.go
// Money across two currencies, asserted to the minor unit.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package query

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/accounts"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/intern"
)

// purchaseFilter selects the two purchases written below.
var purchaseFilter = Filter{Operator: OpIs, Dimension: "event:name", Values: []string{"Purchase"}}

// TestRevenueIsSummedInTheReportingCurrency is the arithmetic, by hand: fifty
// dollars and twenty euros at 1.10, so seventy-two dollars, held as 7200
// minor units and never as a float.
func TestRevenueIsSummedInTheReportingCurrency(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writeRate(t, account, "EUR", "USD", 1.10)

	q := baseQuery("total_revenue", "average_revenue", "revenue_per_visitor")
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	row := run(t, engine, q).Results[0]

	closeTo(t, "total_revenue", row.Metrics[0], 7200)

	// Two purchases, so the average is half the total.
	closeTo(t, "average_revenue", row.Metrics[1], 3600)

	// Three visitors could have paid, whether or not they did, so the money is
	// spread across all three.
	closeTo(t, "revenue_per_visitor", row.Metrics[2], 2400)
}

// TestRevenueBreaksDownBySource is the attribution test.
//
// The euro purchase happened in a visit that arrived from Twitter and the
// dollar one in a visit with no source, and each visit's money follows the
// source the visit started with. That is why a payment provider never appears
// here: a visitor coming back through one is still inside the visit that
// started at Twitter, and the source of a visit is fixed at its first event.
func TestRevenueBreaksDownBySource(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writeRate(t, account, "EUR", "USD", 1.10)

	q := baseQuery("total_revenue")
	q.Dimensions = []string{"visit:source"}
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	got := map[string]float64{}
	for _, row := range run(t, engine, q).Results {
		got[row.Dimensions[0]] = row.Metrics[0]
	}

	closeTo(t, "direct revenue", got[""], 5000)
	closeTo(t, "Twitter revenue", got["Twitter"], 2200)
}

// TestRevenueInAnUnknownCurrencyIsReportedRatherThanDropped checks the promise
// that nothing goes missing quietly. Asked for a currency nothing converts
// into, the total is zero and the warning names how many events were left out
// and in which currencies.
func TestRevenueInAnUnknownCurrencyIsReportedRatherThanDropped(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)

	q := baseQuery("total_revenue")
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "GBP"

	result := run(t, engine, q)

	closeTo(t, "total_revenue", result.Results[0].Metrics[0], 0)

	warning, ok := result.Meta.MetricWarnings["total_revenue"]
	if !ok || warning.Code != WarnMissingRate {
		t.Fatalf("revenue with no usable rate must warn, got %+v", warning)
	}

	for _, want := range []string{"2 events", "20.00 EUR", "50.00 USD", "into GBP"} {
		if !strings.Contains(warning.Warning, want) {
			t.Errorf("the warning must say how much was left out (%s), got %q", want, warning.Warning)
		}
	}

	// The amounts are in the response as well as in the sentence, each in its
	// own currency, so a client can show them without parsing English.
	want := []UnconvertedRevenue{
		{Currency: "EUR", Events: 1, Revenue: 2000},
		{Currency: "USD", Events: 1, Revenue: 5000},
	}
	if !reflect.DeepEqual(result.Meta.UnconvertedRevenue, want) {
		t.Errorf("unconverted revenue = %+v, want %+v", result.Meta.UnconvertedRevenue, want)
	}
}

// TestUnconvertedRevenueIsCountedOverTheWholeQuery checks a breakdown. The
// rows each total what they can, and what no rate covered is listed once for
// the query rather than once per row.
func TestUnconvertedRevenueIsCountedOverTheWholeQuery(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)

	q := baseQuery("total_revenue")
	q.Dimensions = []string{"visit:source"}
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	result := run(t, engine, q)

	want := []UnconvertedRevenue{{Currency: "EUR", Events: 1, Revenue: 2000}}
	if !reflect.DeepEqual(result.Meta.UnconvertedRevenue, want) {
		t.Errorf("unconverted revenue = %+v, want %+v", result.Meta.UnconvertedRevenue, want)
	}

	if warning := result.Meta.MetricWarnings["total_revenue"]; warning.Code != WarnMissingRate {
		t.Errorf("the breakdown must carry the missing-rate warning, got %+v", warning)
	}
}

// TestConvertedRevenueListsNothingLeftOut checks the common cases stay quiet:
// one currency, or two with a stored rate, carry no warning and no list.
func TestConvertedRevenueListsNothingLeftOut(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writeRate(t, account, "EUR", "USD", 1.10)

	q := baseQuery("total_revenue")
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	result := run(t, engine, q)

	if result.Meta.UnconvertedRevenue != nil {
		t.Errorf("everything converted, but %+v is listed as left out", result.Meta.UnconvertedRevenue)
	}

	if warning, ok := result.Meta.MetricWarnings["total_revenue"]; ok {
		t.Errorf("everything converted, but the total warns %+v", warning)
	}

	if result.Meta.ImportedWithoutRevenue != 0 {
		t.Errorf("nothing was imported, but %d imported events are listed as left out", result.Meta.ImportedWithoutRevenue)
	}
}

// seedImportedPurchases imports five purchases and nine signups on the day
// before the fixture's own traffic. Imported history is daily counts, so the
// purchases arrive with no amounts.
func seedImportedPurchases(t *testing.T, account *accounts.Account) {
	t.Helper()

	seedImport(t, account, 1, []string{"event:name"}, []importedRow{
		{timestamp: importedDay.Unix(), dimensions: map[string]string{"event:name": "Purchase"}, visitors: 4, visits: 4, events: 5},
		{timestamp: importedDay.Unix(), dimensions: map[string]string{"event:name": "Signup"}, visitors: 9, visits: 9, events: 9},
	})
}

// TestRevenueSaysWhichImportedConversionsItLeavesOut is the demo's twelve
// months: conversions that include imported history beside revenue that
// cannot, because an import carries counts and no amounts. The total stays
// what the native events hold, and the answer says how many imported events
// it does not cover rather than letting the two columns disagree in silence.
func TestRevenueSaysWhichImportedConversionsItLeavesOut(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writeRate(t, account, "EUR", "USD", 1.10)
	seedImportedPurchases(t, account)

	q := baseQuery("events", "total_revenue", "average_revenue")
	q.DateRange = importedRange()
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	result := run(t, engine, q)
	row := result.Results[0]

	// Two native purchases and five imported ones are seven conversions, but
	// only the native two carry money: fifty dollars and twenty-two of euros.
	closeTo(t, "events", row.Metrics[0], 7)
	closeTo(t, "total_revenue", row.Metrics[1], 7200)
	closeTo(t, "average_revenue", row.Metrics[2], 3600)

	if result.Meta.ImportedWithoutRevenue != 5 {
		t.Errorf("imported without revenue = %d, want the 5 imported purchases", result.Meta.ImportedWithoutRevenue)
	}

	for _, name := range []string{"total_revenue", "average_revenue"} {
		warning, ok := result.Meta.MetricWarnings[name]
		if !ok || warning.Code != WarnImportedRevenue {
			t.Fatalf("%s must warn that imports carry no revenue, got %+v", name, warning)
		}

		if !strings.Contains(warning.Warning, "5 imported events") {
			t.Errorf("%s warning must give the count left out, got %q", name, warning.Warning)
		}
	}

	// The count of conversions is complete, so it carries no caveat.
	if warning, ok := result.Meta.MetricWarnings["events"]; ok {
		t.Errorf("events includes the imported purchases, but warns %+v", warning)
	}
}

// TestRevenueAloneStillSaysWhatImportsLeftOut covers a query for money and
// nothing else. No imported column is read for it, but the total is just as
// short of the imported purchases in its range.
func TestRevenueAloneStillSaysWhatImportsLeftOut(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writeRate(t, account, "EUR", "USD", 1.10)
	seedImportedPurchases(t, account)

	q := baseQuery("total_revenue")
	q.DateRange = importedRange()
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	result := run(t, engine, q)

	closeTo(t, "total_revenue", result.Results[0].Metrics[0], 7200)

	if result.Meta.ImportedWithoutRevenue != 5 {
		t.Errorf("imported without revenue = %d, want 5", result.Meta.ImportedWithoutRevenue)
	}

	if warning := result.Meta.MetricWarnings["total_revenue"]; warning.Code != WarnImportedRevenue {
		t.Errorf("total_revenue warning = %+v, want %s", warning, WarnImportedRevenue)
	}
}

// TestRevenueWithoutImportsInRangeStaysQuiet checks that the warning follows
// the imported rows the query actually read: a range with no imported days, or
// a query that leaves imports out, has nothing to declare.
func TestRevenueWithoutImportsInRangeStaysQuiet(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writeRate(t, account, "EUR", "USD", 1.10)
	seedImportedPurchases(t, account)

	// The fixture's last day only, after the imported one.
	q := baseQuery("events", "total_revenue")
	q.DateRange = DateRange{Preset: RangeDay}
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	today := run(t, engine, q)

	closeTo(t, "total_revenue", today.Results[0].Metrics[1], 7200)

	if today.Meta.ImportedWithoutRevenue != 0 || today.Meta.MetricWarnings["total_revenue"].Code != "" {
		t.Errorf("a day with no imports reported imported revenue: %d, %+v",
			today.Meta.ImportedWithoutRevenue, today.Meta.MetricWarnings)
	}

	// The whole range, with imports left out of it.
	q.DateRange = importedRange()
	q.Include.ExcludeImports = true

	native := run(t, engine, q)

	closeTo(t, "events", native.Results[0].Metrics[0], 2)

	if native.Meta.ImportedWithoutRevenue != 0 || native.Meta.MetricWarnings["total_revenue"].Code != "" {
		t.Errorf("a native-only query reported imported revenue: %d, %+v",
			native.Meta.ImportedWithoutRevenue, native.Meta.MetricWarnings)
	}

	// A breakdown of the imported signups alone reads no purchase, so it
	// takes in nine imported events and says so.
	q.Include.ExcludeImports = false
	q.Filters = []Filter{{Operator: OpIs, Dimension: "event:name", Values: []string{"Signup"}}}

	signups := run(t, engine, q)

	if signups.Meta.ImportedWithoutRevenue != 9 {
		t.Errorf("imported signups without revenue = %d, want 9", signups.Meta.ImportedWithoutRevenue)
	}
}

// TestASingleCurrencyNeedsNoConfiguration checks the case that has to work out
// of the box: one currency in the data and no currency in the request.
func TestASingleCurrencyNeedsNoConfiguration(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)

	q := baseQuery("total_revenue")
	q.Filters = []Filter{
		purchaseFilter,
		{Operator: OpIs, Dimension: "visit:source", Values: []string{""}},
	}

	row := run(t, engine, q).Results[0]

	closeTo(t, "total_revenue", row.Metrics[0], 5000)
}

// TestMixedCurrenciesWithoutAChoiceAreRefused checks the refusal. Picking one
// silently would either drop money or add two currencies together, and both of
// those end up in a board deck.
func TestMixedCurrenciesWithoutAChoiceAreRefused(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)

	q := baseQuery("total_revenue")
	q.Filters = []Filter{purchaseFilter}

	_, err := engine.Run(context.Background(), q)
	if err == nil {
		t.Fatal("a report over two currencies with no reporting currency must be refused")
	}

	if !strings.Contains(err.Error(), "EUR") || !strings.Contains(err.Error(), "USD") {
		t.Errorf("the refusal must name the currencies it found, got %q", err)
	}

	// The Stats API and the MCP tools both take the field as "currency", and a
	// caller can only follow the advice if the refusal spells out what to send.
	if !strings.Contains(err.Error(), `"currency": "EUR"`) {
		t.Errorf("the refusal must show the field to set and a code that would work, got %q", err)
	}
}

// TestAComparisonIsTotalledInTheCurrentPeriodsCurrency covers two weeks that
// each took one currency, but not the same one. Each week alone needs no
// choice, and left to resolve separately they would set fifty dollars against
// twenty euros and report the difference as a change in revenue.
func TestAComparisonIsTotalledInTheCurrentPeriodsCurrency(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchase(t, account, 20, 3, visitorA, at(30, 9, 3), 5000, "USD")
	writePurchase(t, account, 30, 9, visitorA, at(20, 9, 0), 2000, "EUR")
	writeRate(t, account, "EUR", "USD", 1.10)

	q := baseQuery("total_revenue")
	q.Filters = []Filter{purchaseFilter}
	q.Include.Comparisons = &Comparison{Mode: ComparePreviousPeriod}

	result := run(t, engine, q)
	row := result.Results[0]

	closeTo(t, "total_revenue now", row.Metrics[0], 5000)

	if row.Comparison == nil {
		t.Fatal("no comparison came back")
	}

	// Twenty euros at 1.10, in the dollars the current week was totalled in.
	closeTo(t, "total_revenue before", row.Comparison.Metrics[0], 2200)

	if result.Query.Currency != "USD" {
		t.Errorf("the answer is totalled in %q, want USD echoed back", result.Query.Currency)
	}
}

// TestMoneyMetricsNameTheirUnit checks that an answer with money in it says
// the amounts are hundredths of the reporting currency, and that one without
// money carries no units at all.
func TestMoneyMetricsNameTheirUnit(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)

	q := baseQuery("visitors", "total_revenue", "average_revenue")
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "EUR"

	units := run(t, engine, q).Meta.MetricUnits

	for _, name := range []string{"total_revenue", "average_revenue"} {
		if !strings.Contains(units[name], "hundredths of EUR") {
			t.Errorf("%s unit = %q, want hundredths of EUR", name, units[name])
		}
	}

	if _, ok := units["visitors"]; ok {
		t.Errorf("visitors is a count and must carry no unit, got %q", units["visitors"])
	}

	if plain := run(t, engine, baseQuery("visitors")).Meta.MetricUnits; plain != nil {
		t.Errorf("an answer with no money in it carries units %v", plain)
	}
}

// TestACurrencyThatIsNotACodeIsRefused checks the validation. A typo would
// match no stored rate and report every revenue figure as zero.
func TestACurrencyThatIsNotACodeIsRefused(t *testing.T) {
	engine := newEngine(t)

	q := baseQuery("total_revenue")
	q.Currency = "dollars"

	if _, err := engine.Run(context.Background(), q); err == nil {
		t.Fatal("a currency that is not a three-letter code must be refused")
	}
}

// TestRefundsAreNotClampedAway checks that money is allowed to be negative. A
// month with more refunds than sales is a real month, and reporting it as zero
// would hide the one number somebody needed to see.
func TestRefundsAreNotClampedAway(t *testing.T) {
	engine, account := newEngineWithAccount(t)

	writePurchases(t, account)
	writePurchase(t, account, 22, 3, visitorA, at(30, 9, 5), -9000, "USD")
	writeRate(t, account, "EUR", "USD", 1.10)

	q := baseQuery("total_revenue")
	q.Filters = []Filter{purchaseFilter}
	q.Currency = "USD"

	// Fifty dollars, twenty-two dollars of euros, and a ninety dollar refund.
	closeTo(t, "total_revenue", run(t, engine, q).Results[0].Metrics[0], -1800)
}

// writePurchases adds the two purchases every test above counts: fifty dollars
// in a visit with no source, and twenty euros in one from Twitter.
func writePurchases(t *testing.T, account *accounts.Account) {
	t.Helper()

	writePurchase(t, account, 20, 3, visitorA, at(30, 9, 3), 5000, "USD")
	writePurchase(t, account, 21, 4, visitorC, at(30, 10, 1), 2000, "EUR")
}

// writePurchase writes one revenue event, hot row and cold row together.
func writePurchase(t *testing.T, account *accounts.Account, id, session, user, timestamp, amount int64, currency string) {
	t.Helper()

	ctx := context.Background()

	name, err := account.Intern.ID(ctx, intern.EventName, "Purchase")
	if err != nil {
		t.Fatal(err)
	}

	// The source is denormalised onto the event exactly as the ingest writer
	// does it, because that copy is what makes revenue attribution follow the
	// visit's first touch without a join.
	source := int64(0)
	if session == 4 {
		if source, err = account.Intern.ID(ctx, intern.Source, "Twitter"); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := account.Writer().ExecContext(ctx, `
		INSERT INTO events (id, site_id, timestamp, name_id, user_id, session_id, source_id, scroll_depth, has_details)
		VALUES (?, 1, ?, ?, ?, ?, ?, 255, 1)`,
		id, timestamp, name, user, session, source); err != nil {
		t.Fatal(err)
	}

	if _, err := account.Writer().ExecContext(ctx,
		"INSERT INTO event_details (event_id, revenue_amount, revenue_currency) VALUES (?, ?, ?)",
		id, amount, currency); err != nil {
		t.Fatal(err)
	}
}

// writeRate stores one exchange rate. The goals package owns the refresh
// policy; the compiler only ever reads the row.
func writeRate(t *testing.T, account *accounts.Account, base, quote string, rate float64) {
	t.Helper()

	if _, err := account.Writer().ExecContext(context.Background(),
		"INSERT INTO currency_rates (base, quote, rate, fetched_at) VALUES (?,?,?,0)",
		base, quote, rate); err != nil {
		t.Fatal(err)
	}
}
