//
// dataio_test.go
// The round trip: export a site, import the archive, get the same numbers back.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package dataio

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/csv"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/accounts"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/goals"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/intern"
	"github.com/Feasible-Analytics/app.feasible.lol/internal/query"
)

// fixtureNow is the instant the round trip resolves its date range against.
var fixtureNow = time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)

// plausibleFixture is a minimal, complete native Plausible export. Its headers
// mirror the real Optimus Cafe archive, including every provider-specific
// column that a generic CSV importer would otherwise reject or misinterpret.
var plausibleFixture = map[string]string{
	"imported_browsers_20260828_20260828.csv":          "date,browser,browser_version,visitors,visits,visit_duration,bounces,pageviews\n2026-08-28,Chrome,140,2,2,90,1,5\n",
	"imported_custom_events_20260828_20260828.csv":     "date,name,link_url,path,visitors,events\n2026-08-28,Outbound Link: Click,https://example.org,/pricing,2,3\n",
	"imported_custom_props_20260828_20260828.csv":      "date,property,value,visitors,events\n2026-08-28,position,hero,2,4\n",
	"imported_devices_20260828_20260828.csv":           "date,device,visitors,visits,visit_duration,bounces,pageviews\n2026-08-28,Desktop,2,2,90,1,5\n",
	"imported_entry_pages_20260828_20260828.csv":       "date,entry_page,visitors,entrances,visit_duration,bounces,pageviews\n2026-08-28,/,2,2,90,1,5\n",
	"imported_exit_pages_20260828_20260828.csv":        "date,exit_page,visitors,visit_duration,exits,bounces,pageviews\n2026-08-28,/pricing,2,90,2,1,5\n",
	"imported_locations_20260828_20260828.csv":         "date,country,region,city,visitors,visits,visit_duration,bounces,pageviews\n2026-08-28,US,US-OR,5739936,2,2,90,1,5\n",
	"imported_operating_systems_20260828_20260828.csv": "date,operating_system,operating_system_version,visitors,visits,visit_duration,bounces,pageviews\n2026-08-28,Mac,15,2,2,90,1,5\n",
	"imported_pages_20260828_20260828.csv":             "date,hostname,page,visits,visitors,pageviews,total_scroll_depth,total_scroll_depth_visits,total_time_on_page,total_time_on_page_visits\n2026-08-28,example.com,/pricing,2,2,5,120,2,60,2\n",
	"imported_sources_20260828_20260828.csv":           "date,source,referrer,utm_source,utm_medium,utm_campaign,utm_content,utm_term,pageviews,visitors,visits,visit_duration,bounces\n2026-08-28,Google,google.com,newsletter,email,launch,hero,analytics,5,2,2,90,1\n",
	"imported_visitors_20260828_20260828.csv":          "date,visitors,pageviews,bounces,visits,visit_duration\n2026-08-28,2,5,1,2,90\n",
}

// at builds a timestamp inside the fixture's window.
func at(day, hour int) int64 {
	return time.Date(2026, 8, day, hour, 0, 0, 0, time.UTC).Unix()
}

// visit is one whole session and its pageviews, written the way the ingest path
// would write them. Sessions never cross midnight in this fixture, because a
// visit that spans two local days is a real edge case with its own tests and
// would fail this one for a reason that is not about the round trip.
type visit struct {
	id        int64
	user      int64
	startedAt int64
	duration  int
	bounce    int
	pages     []string
	source    string
	country   string
	browser   string
	device    string
}

// fixtureVisits is the site the round trip exports and re-imports.
var fixtureVisits = []visit{
	{id: 1, user: 101, startedAt: at(28, 10), duration: 120, bounce: 0,
		pages: []string{"/home", "/pricing", "/pricing"}, source: "Google", country: "US", browser: "Chrome", device: "Desktop"},
	{id: 2, user: 102, startedAt: at(28, 11), duration: 0, bounce: 1,
		pages: []string{"/pricing"}, source: "Google", country: "GB", browser: "Firefox", device: "Mobile"},
	{id: 3, user: 101, startedAt: at(29, 9), duration: 60, bounce: 0,
		pages: []string{"/home", "/about"}, source: "X", country: "US", browser: "Chrome", device: "Desktop"},
	{id: 4, user: 103, startedAt: at(29, 10), duration: 0, bounce: 1,
		pages: []string{"/home"}, source: "", country: "CA", browser: "Safari", device: "Mobile"},
	{id: 5, user: 104, startedAt: at(29, 14), duration: 300, bounce: 0,
		pages: []string{"/blog", "/blog/one", "/home"}, source: "Google", country: "US", browser: "Chrome", device: "Tablet"},
}

// TestCSVRoundTrip is the acceptance test for both halves of the feature: an
// export has to carry enough to reconstruct the numbers, and an import has to
// put them back where a report can find them.
//
// The reconstructed site is a different site id in the same account, so the two
// are read by the same engine and the comparison cannot be fooled by a shared
// row somewhere.
func TestCSVRoundTrip(t *testing.T) {
	ctx := context.Background()

	manager := accounts.NewManager(t.TempDir())
	defer func() {
		if err := manager.CloseAll(); err != nil {
			t.Errorf("close account manager: %v", err)
		}
	}()

	account, err := manager.Open(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	seedSite(t, account, 1)

	archivePath := filepath.Join(t.TempDir(), "export.zip")

	if _, err := BuildExport(ctx, account.Reader(), 1, time.UTC, archivePath); err != nil {
		t.Fatal(err)
	}

	assertArchiveShape(t, archivePath)

	// Site 2 has no traffic of its own, so every number it reports comes from
	// the import.
	record, err := CreateImport(ctx, account.Writer(), 2, SourceCSV, "export.zip", fixtureNow)
	if err != nil {
		t.Fatal(err)
	}

	sources, closeArchive, err := SourcesFromUpload(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeArchive(); err != nil {
			t.Errorf("close uploaded archive: %v", err)
		}
	}()

	err = ImportCSV(ctx, account.Writer(), account.Intern, record, sources, time.UTC,
		func() time.Time { return fixtureNow })
	if err != nil {
		t.Fatal(err)
	}

	reloaded, err := GetImport(ctx, account.Reader(), 2, record.ID)
	if err != nil {
		t.Fatal(err)
	}

	if reloaded.Status != StatusCompleted {
		t.Fatalf("import status = %q (%s), want completed", reloaded.Status, reloaded.Failure)
	}

	if reloaded.RowsWritten == 0 {
		t.Fatal("the import wrote no rows")
	}

	engine := query.New(account.Reader())
	engine.Now = func() time.Time { return fixtureNow }

	// The totals, day by day, and then the same numbers broken down by every
	// dimension the export carries.
	compare(t, engine, "daily totals", nil, nil)
	compare(t, engine, "by source", []string{"visit:source"}, nil)
	compare(t, engine, "by country", []string{"visit:country"}, nil)
	compare(t, engine, "by browser", []string{"visit:browser"}, nil)
	compare(t, engine, "by page", []string{"event:page"}, nil)
	compare(t, engine, "by entry page", []string{"visit:entry_page"}, nil)

	// And a filtered read, which is the case the incumbent's import cannot
	// answer at all.
	compare(t, engine, "filtered by source", nil,
		[]query.Filter{{Operator: query.OpIs, Dimension: "visit:source", Values: []string{"Google"}}})
}

// TestPlausibleArchiveMigration proves the native eleven-file archive is
// detected and imported without editing, while preserving Plausible-only
// custom properties, outbound URLs, engagement denominators and scroll depth.
func TestPlausibleArchiveMigration(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "plausible-export.zip")
	writeArchive(t, archivePath, plausibleFixture)

	source, err := ClassifyUpload(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if source != SourcePlausible {
		t.Fatalf("source = %q, want %q", source, SourcePlausible)
	}

	record, account := importPlausibleArchive(t, archivePath)
	if record.ProgressDone != len(plausibleFixture) || record.ProgressTotal != len(plausibleFixture) {
		t.Fatalf("progress = %d/%d, want %d/%d", record.ProgressDone, record.ProgressTotal,
			len(plausibleFixture), len(plausibleFixture))
	}

	var propertyKey, propertyValue string
	var engagement, engagementVisits, scrollTotal, scrollVisits int64
	if err := account.Reader().QueryRow(`
		SELECT property_key, property_value, engagement_total, engagement_visits,
		       scroll_depth_total, scroll_depth_visits
		FROM imported_rollups
		WHERE import_id = ? AND property_key = 'position'`, record.ID).Scan(
		&propertyKey, &propertyValue, &engagement, &engagementVisits, &scrollTotal, &scrollVisits); err != nil {
		t.Fatal(err)
	}
	if propertyKey != "position" || propertyValue != "hero" {
		t.Fatalf("property = %q:%q, want position:hero", propertyKey, propertyValue)
	}

	if err := account.Reader().QueryRow(`
		SELECT engagement_total, engagement_visits, scroll_depth_total, scroll_depth_visits
		FROM imported_rollups
		WHERE import_id = ? AND engagement_visits > 0`, record.ID).Scan(
		&engagement, &engagementVisits, &scrollTotal, &scrollVisits); err != nil {
		t.Fatal(err)
	}
	if engagement != 60_000 || engagementVisits != 2 || scrollTotal != 120 || scrollVisits != 2 {
		t.Fatalf("Plausible metrics = engagement %d/%d scroll %d/%d, want 60000/2 and 120/2",
			engagement, engagementVisits, scrollTotal, scrollVisits)
	}

	engine := query.New(account.Reader())
	worker := Workers{Now: func() time.Time { return fixtureNow }}
	if err := worker.registerImportedProperties(context.Background(), account.Writer(), record); err != nil {
		t.Fatal(err)
	}
	if err := worker.registerImportedGoals(context.Background(), account.Writer(), record); err != nil {
		t.Fatal(err)
	}

	allowed, err := goals.Allowed(context.Background(), account.Reader(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(allowed) != 1 || allowed[0].Name != "position" || allowed[0].Scope != goals.ScopeEvent {
		t.Fatalf("registered Plausible properties = %+v, want event-scoped position", allowed)
	}

	goalList, err := goals.List(context.Background(), account.Reader(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(goalList) != 1 || goalList[0].EventName != "Outbound Link: Click" || goalList[0].CreatedAt != record.RangeStart {
		t.Fatalf("registered Plausible goals = %+v, want imported outbound-link goal", goalList)
	}

	goalResult, err := goals.Report(context.Background(), account.Reader(), engine, goals.ReportRequest{
		SiteID: 1,
		DateRange: query.DateRange{Preset: query.RangeCustom,
			Start: time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC)},
		Timezone: "UTC",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(goalResult.Rows) != 1 || goalResult.Rows[0].TotalConversions != 3 {
		t.Fatalf("imported Plausible goal report = %+v, want three conversions", goalResult.Rows)
	}

	base := query.Query{
		SiteIDs: []int64{1},
		DateRange: query.DateRange{Preset: query.RangeCustom,
			Start: time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC)},
		Pagination: query.Pagination{Limit: 100},
	}

	pageQuery := base
	pageQuery.Metrics = []string{"time_on_page", "scroll_depth"}
	pageQuery.Dimensions = []string{"event:page"}
	pageResult, err := engine.Run(context.Background(), pageQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(pageResult.Results) != 1 || pageResult.Results[0].Metrics[0] != 30 || pageResult.Results[0].Metrics[1] != 60 {
		t.Fatalf("page engagement result = %+v, want 30 seconds and 60%% scroll depth", pageResult.Results)
	}

	channelQuery := base
	channelQuery.Metrics = []string{"visitors"}
	channelQuery.Dimensions = []string{"visit:channel"}
	channelResult, err := engine.Run(context.Background(), channelQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(channelResult.Results) != 1 || channelResult.Results[0].Dimensions[0] != "Email" || channelResult.Results[0].Metrics[0] != 2 {
		t.Fatalf("derived Plausible channel result = %+v, want Email with two visitors", channelResult.Results)
	}

	propertyQuery := base
	propertyQuery.Metrics = []string{"events"}
	propertyQuery.Dimensions = []string{"event:props:position"}
	propertyResult, err := engine.Run(context.Background(), propertyQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(propertyResult.Results) != 1 || propertyResult.Results[0].Dimensions[0] != "hero" || propertyResult.Results[0].Metrics[0] != 4 {
		t.Fatalf("property result = %+v, want hero with 4 events", propertyResult.Results)
	}

	urlQuery := base
	urlQuery.Metrics = []string{"events"}
	urlQuery.Dimensions = []string{"event:props:url"}
	urlResult, err := engine.Run(context.Background(), urlQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(urlResult.Results) != 1 || urlResult.Results[0].Dimensions[0] != "https://example.org" || urlResult.Results[0].Metrics[0] != 3 {
		t.Fatalf("outbound URL result = %+v, want https://example.org with 3 events", urlResult.Results)
	}

	var before int
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM imported_rollups WHERE import_id = ?", record.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	retrySources, closeRetry, err := SourcesFromUpload(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := ImportCSV(context.Background(), account.Writer(), account.Intern, record, retrySources,
		time.UTC, func() time.Time { return fixtureNow }); err != nil {
		t.Fatal(err)
	}
	if err := closeRetry(); err != nil {
		t.Fatal(err)
	}
	var after int
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM imported_rollups WHERE import_id = ?", record.ID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("retry left %d roll-ups, want the original %d", after, before)
	}
}

// TestUnsafeZIPArchivesAreRejected covers two archive-level attacks before a
// worker reads a CSV: duplicate case-folded names that would double-count one
// table, and extreme expansion that turns a tiny upload into excessive work.
func TestUnsafeZIPArchivesAreRejected(t *testing.T) {
	t.Run("duplicate names", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "duplicates.zip")
		writeArchive(t, path, map[string]string{
			"imported_visitors_20260828_20260828.csv": "date,visitors\n2026-08-28,1\n",
			"IMPORTED_VISITORS_20260828_20260828.CSV": "date,visitors\n2026-08-28,1\n",
		})

		if _, err := ClassifyUpload(path); err == nil || !strings.Contains(err.Error(), "more than one CSV") {
			t.Fatalf("duplicate archive error = %v", err)
		}
	})

	t.Run("extreme expansion", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "expansion.zip")
		writeExpandingArchive(t, path, "imported_visitors_20260828_20260828.csv")

		if _, err := ClassifyUpload(path); err == nil || !strings.Contains(err.Error(), "unsafe archive") {
			t.Fatalf("expanding archive error = %v", err)
		}
	})
}

// writeExpandingArchive writes a ZIP whose one entry declares an expansion just
// past the limit. The sizes are declared rather than produced by compressing
// real data, because the ratio a compressor reaches depends on the Go version.
func writeExpandingArchive(t *testing.T, path, name string) {
	t.Helper()

	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	const compressed = 1024

	archive := zip.NewWriter(file)
	entry, err := archive.CreateRaw(&zip.FileHeader{
		Name:               name,
		Method:             zip.Deflate,
		CompressedSize64:   compressed,
		UncompressedSize64: compressed * (MaxArchiveCompressionRatio + 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(make([]byte, compressed)); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestFailedImportRemovesPartialRows ensures a bad later CSV cannot leave the
// successfully committed prefix of an archive visible in customer reports.
func TestFailedImportRemovesPartialRows(t *testing.T) {
	manager := accounts.NewManager(t.TempDir())
	t.Cleanup(func() { _ = manager.CloseAll() })
	account, err := manager.Open(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}

	record, err := CreateImport(context.Background(), account.Writer(), 1, SourcePlausible, "broken.zip", fixtureNow)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := NewWriter(account.Writer(), account.Intern, record, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Add(context.Background(), Row{
		Timestamp:  time.Date(2026, 8, 28, 0, 0, 0, 0, time.UTC).Unix(),
		Dimensions: map[string]string{}, Metrics: map[string]int64{FieldPageviews: 5},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := FailImport(context.Background(), account.Writer(), record.ID, "later.csv: invalid", fixtureNow); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := account.Reader().QueryRow("SELECT COUNT(*) FROM imported_rollups WHERE import_id = ?", record.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("failed import retained %d partial rows", rows)
	}
}

// TestOptimusCafePlausibleArchive exercises the importer against the supplied
// production-shaped export when its path is provided by the developer. It is
// optional in CI so the customer's analytics archive is never copied into the
// repository or made a build dependency.
func TestOptimusCafePlausibleArchive(t *testing.T) {
	path := os.Getenv("FEASIBLE_PLAUSIBLE_ARCHIVE")
	if path == "" {
		t.Skip("FEASIBLE_PLAUSIBLE_ARCHIVE is not set")
	}

	source, err := ClassifyUpload(path)
	if err != nil {
		t.Fatal(err)
	}
	if source != SourcePlausible {
		t.Fatalf("source = %q, want %q", source, SourcePlausible)
	}

	record, _ := importPlausibleArchive(t, path)
	if record.Status != StatusCompleted || record.ProgressDone != 11 || record.RowsWritten == 0 {
		t.Fatalf("real archive result = status %q, progress %d, rows %d",
			record.Status, record.ProgressDone, record.RowsWritten)
	}
}

// importPlausibleArchive opens an isolated account database and runs one
// Plausible ZIP through the same parser and roll-up writer as the background
// job, returning the completed record for focused assertions.
func importPlausibleArchive(t *testing.T, archivePath string) (*Import, *accounts.Account) {
	t.Helper()

	manager := accounts.NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := manager.CloseAll(); err != nil {
			t.Errorf("close account manager: %v", err)
		}
	})

	account, err := manager.Open(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}

	record, err := CreateImport(context.Background(), account.Writer(), 1, SourcePlausible,
		filepath.Base(archivePath), fixtureNow)
	if err != nil {
		t.Fatal(err)
	}

	sources, closeArchive, err := SourcesFromUpload(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeArchive(); err != nil {
			t.Errorf("close Plausible archive: %v", err)
		}
	})

	if err := ImportCSV(context.Background(), account.Writer(), account.Intern, record, sources,
		time.UTC, func() time.Time { return fixtureNow }); err != nil {
		t.Fatal(err)
	}

	completed, err := GetImport(context.Background(), account.Reader(), 1, record.ID)
	if err != nil {
		t.Fatal(err)
	}

	return completed, account
}

// writeArchive creates a deterministic ZIP fixture from named CSV bodies.
func writeArchive(t *testing.T, path string, files map[string]string) {
	t.Helper()

	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	archive := zip.NewWriter(file)
	for name, body := range files {
		entry, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// compare runs the same question against the native site and the reconstructed
// one and insists on identical answers.
func compare(t *testing.T, engine *query.Engine, label string, dimensions []string, filters []query.Filter) {
	t.Helper()

	metrics := []string{"visitors", "visits", "pageviews"}

	// Every comparison is made at day grain, because a day is the grain a
	// roll-up holds. Distinct visitors cannot be re-derived from daily totals —
	// somebody who came on Tuesday and again on Wednesday is one visitor across
	// the week and two rows in any roll-up of days, here or anywhere else — so
	// asking across days would be asking the export to carry something no
	// export of this shape can carry.
	grouped := append([]string{"time:day"}, dimensions...)

	ask := func(siteID int64, imports bool) *query.Result {
		result, err := engine.Run(context.Background(), query.Query{
			SiteIDs:    []int64{siteID},
			Metrics:    metrics,
			Dimensions: grouped,
			Filters:    filters,
			DateRange: query.DateRange{
				Preset: query.RangeCustom,
				Start:  time.Date(2026, 8, 27, 0, 0, 0, 0, time.UTC),
				End:    time.Date(2026, 8, 30, 23, 0, 0, 0, time.UTC),
			},
			Include:    query.Include{ExcludeImports: !imports},
			Pagination: query.Pagination{Limit: 100},
		})
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}

		return result
	}

	native := ask(1, false)
	imported := ask(2, true)

	nativeRows := index(native)
	importedRows := index(imported)

	if len(nativeRows) != len(importedRows) {
		t.Fatalf("%s: the export produced %d rows and the import %d — %+v vs %+v",
			label, len(nativeRows), len(importedRows), native.Results, imported.Results)
	}

	for key, want := range nativeRows {
		got, ok := importedRows[key]
		if !ok {
			t.Errorf("%s: %q is missing from the re-imported site", label, key)
			continue
		}

		for i, name := range metrics {
			if got[i] != want[i] {
				t.Errorf("%s: %q %s = %v after the round trip, want %v", label, key, name, got[i], want[i])
			}
		}
	}
}

// index keys a result's rows by their dimension labels.
func index(result *query.Result) map[string][]float64 {
	rows := map[string][]float64{}

	for _, row := range result.Results {
		key := strings.Join(row.Dimensions, "|")

		// A gap-filled empty day exists on both sides or neither; skipping the
		// empty ones keeps the comparison about days that had traffic.
		empty := true
		for _, value := range row.Metrics {
			if value != 0 {
				empty = false
				break
			}
		}

		if empty {
			continue
		}

		rows[key] = row.Metrics
	}

	return rows
}

// assertArchiveShape checks the export contains all ten formats plus the raw
// events, which is the promise the settings page makes.
func assertArchiveShape(t *testing.T, path string) {
	t.Helper()

	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := archive.Close(); err != nil {
			t.Errorf("close export archive: %v", err)
		}
	}()

	found := map[string]bool{}
	for _, entry := range archive.File {
		found[entry.Name] = true
	}

	for _, sheet := range Sheets {
		if !found[sheet.Name+".csv"] {
			t.Errorf("the export is missing %s.csv", sheet.Name)
		}
	}

	if !found[RawEventsSheet+".csv"] {
		t.Error("the export is missing the raw events, which are included in every build rather than gated")
	}
}

// TestUnknownColumnIsRefused checks the import fails loudly. A column silently
// dropped is an import whose numbers are quietly too small, and nobody ever
// finds out.
func TestUnknownColumnIsRefused(t *testing.T) {
	_, err := planColumns("imported_pages.csv", []string{"date", "page", "wibble"})
	if err == nil {
		t.Fatal("an unrecognised column was accepted")
	}

	if !strings.Contains(err.Error(), "wibble") {
		t.Fatalf("the error does not name the column: %v", err)
	}

	if !strings.Contains(err.Error(), DateHeader) {
		t.Fatalf("the error does not list what is understood: %v", err)
	}
}

// TestHeaderSpellingsAreTolerated covers the files people actually upload:
// through a spreadsheet, with a byte order mark, capitals and spaces.
func TestHeaderSpellingsAreTolerated(t *testing.T) {
	_, err := planColumns("imported_pages.csv", []string{"\ufeffDate", "Page", "Page Views"})
	if err == nil {
		// "Page Views" is not one of ours, so this file is correctly refused —
		// the point of the case is that the date and page columns were read.
		t.Fatal("expected the unknown column to be refused")
	}

	plan, err := planColumns("imported_pages.csv", []string{"\ufeffDate", "Page", "Pageviews"})
	if err != nil {
		t.Fatal(err)
	}

	if plan.dateIndex != 0 {
		t.Fatalf("the date column was found at %d, want 0", plan.dateIndex)
	}

	if len(plan.dimensions) != 1 || plan.dimensions[0] != "event:page" {
		t.Fatalf("dimensions = %v, want event:page", plan.dimensions)
	}
}

// TestPlausibleSourcesDeriveTheirMissingChannel checks the provider's source
// shape grows the dimension its dashboard makes the default tab, including a
// spelled-out Direct label and campaign-tagged email traffic.
func TestPlausibleSourcesDeriveTheirMissingChannel(t *testing.T) {
	plan, err := planColumns("imported_sources_20260828_20260828.csv",
		[]string{"date", "source", "referrer", "utm_source", "utm_medium", "utm_campaign", "visitors"})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		fields []string
		want   string
	}{
		{[]string{"2026-08-28", "Google", "google.com", "", "", "", "2"}, "Organic Search"},
		{[]string{"2026-08-28", "Google", "google.com", "newsletter", "email", "launch", "2"}, "Email"},
		{[]string{"2026-08-28", "Microsoft Copilot", "", "copilot.com", "", "", "2"}, "AI Assistants"},
		{[]string{"2026-08-28", "ChatGPT", "", "chatgpt.com", "", "", "2"}, "AI Assistants"},
		{[]string{"2026-08-28", "Google Gemini", "gemini.google.com", "", "", "", "2"}, "AI Assistants"},
		{[]string{"2026-08-28", "X (Twitter)", "t.co", "", "", "", "2"}, "Organic Social"},
		{[]string{"2026-08-28", "Brave", "search.brave.com", "", "", "", "2"}, "Organic Search"},
		{[]string{"2026-08-28", "Direct", "", "", "", "", "2"}, "Direct"},
	}

	for _, tc := range cases {
		row, err := plan.row(tc.fields, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		if got := row.Dimensions["visit:channel"]; got != tc.want {
			t.Errorf("source row %v derived channel %q, want %q", tc.fields, got, tc.want)
		}
	}
}

// TestUploadsAreCopiedNeverRenamed is a regression guard for a real failure.
// rename(2) returns EXDEV across a device boundary, which is the normal shape
// of a Docker bind mount and of a data directory on a NAS; an incumbent shipped
// a rename here and it broke for exactly those installs.
func TestUploadsAreCopiedNeverRenamed(t *testing.T) {
	source := filepath.Join(t.TempDir(), "upload.csv")
	destination := filepath.Join(t.TempDir(), "imports", "000001-upload.csv")

	if err := os.WriteFile(source, []byte("date,pageviews\n2026-08-28,10\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := MoveFile(source, destination); err != nil {
		t.Fatal(err)
	}

	moved, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}

	if string(moved) != "date,pageviews\n2026-08-28,10\n" {
		t.Fatalf("the copied file reads %q", moved)
	}

	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatal("the original file was left behind")
	}

	// The behaviour above would also pass with a rename on a machine where both
	// paths happen to share a filesystem, which is every developer's laptop and
	// none of the installs that broke. The only reliable guard is that the call
	// is not in the source at all.
	body, err := os.ReadFile("upload.go")
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(body), "os.Rename") {
		t.Fatal("upload.go calls os.Rename — it fails with a cross-device error on a bind mount or a NAS")
	}
}

// TestSafeFilenameCannotEscape covers a filename a browser will happily send.
func TestSafeFilenameCannotEscape(t *testing.T) {
	for _, name := range []string{"../../etc/passwd", "/etc/passwd", "..", ".", ""} {
		got := SafeFilename(name)

		if strings.Contains(got, "/") || got == ".." || got == "." || got == "" {
			t.Errorf("SafeFilename(%q) = %q, which can still escape its directory", name, got)
		}
	}
}

// seedSite writes the fixture as real events and sessions.
func seedSite(t *testing.T, account *accounts.Account, siteID int64) {
	t.Helper()

	ctx := context.Background()

	id := func(dimension intern.Dimension, value string) int64 {
		got, err := account.Intern.ID(ctx, dimension, value)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	pageview := id(intern.EventName, "pageview")
	eventID := int64(0)

	for _, session := range fixtureVisits {
		entry := session.pages[0]
		exit := session.pages[len(session.pages)-1]

		_, err := account.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, site_id, user_id, started_at, last_seen_at, duration, is_bounce,
				pageviews, events, entry_page_id, exit_page_id, entry_hostname_id, exit_hostname_id,
				source_id, country_id, browser_id, device_type_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			session.id, siteID, session.user, session.startedAt, session.startedAt+int64(session.duration),
			session.duration, session.bounce, len(session.pages), len(session.pages),
			id(intern.Pathname, entry), id(intern.Pathname, exit),
			id(intern.Hostname, "example.com"), id(intern.Hostname, "example.com"),
			id(intern.Source, session.source), id(intern.Country, session.country),
			id(intern.Browser, session.browser), id(intern.DeviceType, session.device),
		)
		if err != nil {
			t.Fatal(err)
		}

		for i, page := range session.pages {
			eventID++

			_, err := account.Writer().ExecContext(ctx, `
				INSERT INTO events (id, site_id, timestamp, name_id, user_id, session_id,
					hostname_id, pathname_id, source_id, country_id, browser_id, device_type_id,
					scroll_depth, engagement_time)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,255,0)`,
				eventID, siteID, session.startedAt+int64(i), pageview, session.user, session.id,
				id(intern.Hostname, "example.com"), id(intern.Pathname, page),
				id(intern.Source, session.source), id(intern.Country, session.country),
				id(intern.Browser, session.browser), id(intern.DeviceType, session.device),
			)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestBotSessionsAreLeftOutOfAnExport covers a mixed bot/human session beside a
// human session across every roll-up. Human events from the mixed session stay
// exportable, but the whole session is excluded from session-grain metrics; the
// neighboring human session remains present everywhere it applies.
func TestBotSessionsAreLeftOutOfAnExport(t *testing.T) {
	ctx := context.Background()

	manager := accounts.NewManager(t.TempDir())
	t.Cleanup(func() {
		if err := manager.CloseAll(); err != nil {
			t.Errorf("close account manager: %v", err)
		}
	})

	account, err := manager.Open(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	seedSite(t, account, 1)
	seedBotExportVisits(t, account, 1)
	var detailedEventID int64
	if err := account.Reader().QueryRow(`
		SELECT e.id FROM events e
		JOIN dim_pathname path ON path.id = e.pathname_id
		WHERE e.site_id = 1 AND path.value = '/neighbor-page'
	`).Scan(&detailedEventID); err != nil {
		t.Fatal(err)
	}
	if _, err := account.Writer().Exec(`
		INSERT INTO event_details
			(event_id, props, revenue_amount, revenue_currency, full_url)
		VALUES (?, '{"plan":"yearly"}', 1299, 'USD',
		        'https://example.com/neighbor-page?campaign=launch')
	`, detailedEventID); err != nil {
		t.Fatal(err)
	}

	// The two rarer UTM tags are interned columns on the event, exactly like
	// the three beside them, so the export reaches them through a dim join.
	if _, err := account.Writer().Exec(`
		INSERT INTO dim_utm_content (value) VALUES ('hero');
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := account.Writer().Exec(`
		INSERT INTO dim_utm_term (value) VALUES ('privacy analytics');
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := account.Writer().Exec(`
		UPDATE events SET
			utm_content_id = (SELECT id FROM dim_utm_content WHERE value = 'hero'),
			utm_term_id    = (SELECT id FROM dim_utm_term WHERE value = 'privacy analytics')
		WHERE id = ?
	`, detailedEventID); err != nil {
		t.Fatal(err)
	}

	archivePath := filepath.Join(t.TempDir(), "export.zip")

	if _, err := BuildExport(ctx, account.Reader(), 1, time.UTC, archivePath); err != nil {
		t.Fatal(err)
	}

	neighborMarkers := map[string]string{
		"imported_sources":           "Neighbor Source",
		"imported_pages":             "/neighbor-page",
		"imported_entry_pages":       "/neighbor-page",
		"imported_exit_pages":        "/neighbor-page",
		"imported_locations":         "NZ",
		"imported_devices":           "Neighbor Device",
		"imported_browsers":          "Neighbor Browser",
		"imported_operating_systems": "Neighbor OS",
		"imported_custom_events":     "Neighbor Goal",
	}

	for _, sheet := range Sheets {
		body := sheetBody(t, archivePath, sheet.Name+".csv")
		if marker := neighborMarkers[sheet.Name]; marker != "" && !strings.Contains(body, marker) {
			t.Errorf("%s lost the neighboring human session marker %q", sheet.Name, marker)
		}
	}

	for _, check := range []struct {
		sheet string
		value string
	}{
		{sheet: "imported_pages", value: "/mixed-bot-entry"},
		{sheet: "imported_entry_pages", value: "/mixed-bot-entry"},
		{sheet: "imported_exit_pages", value: "/mixed-human-event"},
	} {
		if body := sheetBody(t, archivePath, check.sheet+".csv"); strings.Contains(body, check.value) {
			t.Errorf("%s carries mixed session-grain bot data %q", check.sheet, check.value)
		}
	}

	for _, check := range []struct {
		sheet  string
		marker string
	}{
		{sheet: "imported_sources", marker: "Mixed Source"},
		{sheet: "imported_locations", marker: "MX"},
		{sheet: "imported_devices", marker: "Mixed Device"},
		{sheet: "imported_browsers", marker: "Mixed Browser"},
		{sheet: "imported_operating_systems", marker: "Mixed OS"},
	} {
		records := sheetRecords(t, archivePath, check.sheet+".csv")
		record := recordContaining(t, records, check.marker)
		if got := recordValue(t, records[0], record, FieldBounces); got != "0" {
			t.Errorf("%s mixed-session bounces = %s, want 0", check.sheet, got)
		}
		if got := recordValue(t, records[0], record, FieldDuration); got != "0" {
			t.Errorf("%s mixed-session duration = %s, want 0", check.sheet, got)
		}
	}

	if body := sheetBody(t, archivePath, "imported_pages.csv"); !strings.Contains(body, "/mixed-human-event") {
		t.Error("the human event inside the mixed session was removed from the event-grain page sheet")
	}
	if body := sheetBody(t, archivePath, "imported_custom_events.csv"); !strings.Contains(body, "Mixed Human Goal") {
		t.Error("the human event inside the mixed session was removed from the custom-event sheet")
	}

	totals := sheetRecords(t, archivePath, "imported_visitors.csv")
	day30 := recordContaining(t, totals, "2026-08-30")
	for field, want := range map[string]string{
		FieldVisitors:  "2",
		FieldVisits:    "2",
		FieldPageviews: "1",
		FieldEvents:    "3",
		FieldBounces:   "0",
		FieldDuration:  "60",
	} {
		if got := recordValue(t, totals[0], day30, field); got != want {
			t.Errorf("day-30 %s = %s, want %s", field, got, want)
		}
	}

	// The raw events file is the deliberate exception: it is everything, with a
	// bot_reason column so the reader can tell which rows are which.
	records := sheetRecords(t, archivePath, RawEventsSheet+".csv")
	pageColumn, botColumn := -1, -1
	for i, name := range records[0] {
		switch name {
		case "page":
			pageColumn = i
		case "bot_reason":
			botColumn = i
		}
	}
	if pageColumn < 0 || botColumn < 0 {
		t.Fatalf("raw event columns = %v, want page and bot_reason", records[0])
	}
	header := records[0]
	detailed := recordContaining(t, records, "/neighbor-page")
	for column, want := range map[string]string{
		"custom_properties_json": `{"plan":"yearly"}`,
		"revenue_amount":         "1299", "revenue_currency": "USD", "utm_content": "hero",
		"utm_term": "privacy analytics", "full_url": "https://example.com/neighbor-page?campaign=launch",
	} {
		if got := recordValue(t, header, detailed, column); got != want {
			t.Errorf("raw event %s = %q, want %q", column, got, want)
		}
	}

	found := map[string]bool{}
	for _, record := range records[1:] {
		page := record[pageColumn]
		wantReason, ok := map[string]string{
			"/mixed-bot-entry":   "bot",
			"/mixed-human-event": "",
			"/neighbor-page":     "",
		}[page]
		if !ok {
			continue
		}

		found[page+record[botColumn]] = true
		if record[botColumn] != wantReason {
			t.Errorf("raw event %s has bot_reason %q, want %q", page, record[botColumn], wantReason)
		}
	}
	if !found["/mixed-bot-entrybot"] {
		t.Error("the raw events file dropped a bot event instead of labelling it")
	}
	if !found["/mixed-human-event"] || !found["/neighbor-page"] {
		t.Error("the raw events file lost or mislabeled a human event beside bot traffic")
	}
}

// seedBotExportVisits writes one mixed bot/human session and one neighboring
// human session with unique values for every exported dimension.
func seedBotExportVisits(t *testing.T, account *accounts.Account, siteID int64) {
	t.Helper()

	ctx := context.Background()

	id := func(dimension intern.Dimension, value string) int64 {
		got, err := account.Intern.ID(ctx, dimension, value)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	host := id(intern.Hostname, "example.com")
	pageview := id(intern.EventName, "pageview")
	bot := id(intern.BotReason, "bot")

	type dimensions struct {
		source, referrer, utmSource, utmMedium, utmCampaign int64
		country, region, city, device, screen               int64
		browser, browserVersion, os, osVersion, language    int64
	}

	// values interns one complete, uniquely named dimension set so every
	// applicable export sheet can prove which session contributed its row.
	values := func(prefix, country string) dimensions {
		return dimensions{
			source: id(intern.Source, prefix+" Source"), referrer: id(intern.Referrer, "https://"+strings.ToLower(prefix)+".example/start"),
			utmSource: id(intern.UTMSource, prefix+" UTM Source"), utmMedium: id(intern.UTMMedium, prefix+" UTM Medium"),
			utmCampaign: id(intern.UTMCampaign, prefix+" Campaign"), country: id(intern.Country, country),
			region: id(intern.Region, prefix+" Region"), city: id(intern.City, prefix+" City"),
			device: id(intern.DeviceType, prefix+" Device"), screen: id(intern.ScreenSize, prefix+" Screen"),
			browser: id(intern.Browser, prefix+" Browser"), browserVersion: id(intern.BrowserVersion, prefix+" Browser Version"),
			os: id(intern.OS, prefix+" OS"), osVersion: id(intern.OSVersion, prefix+" OS Version"),
			language: id(intern.Language, strings.ToLower(prefix)),
		}
	}

	mixed := values("Mixed", "MX")
	neighbor := values("Neighbor", "NZ")
	mixedEntry := id(intern.Pathname, "/mixed-bot-entry")
	mixedExit := id(intern.Pathname, "/mixed-human-event")
	neighborPage := id(intern.Pathname, "/neighbor-page")

	// insertSession writes a session carrying the supplied dimension set and
	// entry/exit paths without relying on the ingest session folder.
	insertSession := func(sessionID, userID, startedAt, lastSeenAt int64, duration, pageviews, events int, entryPage, exitPage int64, d dimensions) {
		t.Helper()

		_, err := account.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, site_id, user_id, started_at, last_seen_at, duration, is_bounce,
			pageviews, events, entry_page_id, exit_page_id, entry_hostname_id, exit_hostname_id,
			referrer_id, source_id, utm_source_id, utm_medium_id, utm_campaign_id,
			country_id, region_id, city_id, device_type_id, screen_size_id,
			browser_id, browser_version_id, os_id, os_version_id, language_id)
		VALUES (?,?,?,?,?,?,0, ?,?,?,?,?,?, ?,?,?,?,?, ?,?,?,?,?, ?,?,?,?,?)`,
			sessionID, siteID, userID, startedAt, lastSeenAt, duration,
			pageviews, events, entryPage, exitPage, host, host,
			d.referrer, d.source, d.utmSource, d.utmMedium, d.utmCampaign,
			d.country, d.region, d.city, d.device, d.screen,
			d.browser, d.browserVersion, d.os, d.osVersion, d.language)
		if err != nil {
			t.Fatal(err)
		}
	}

	// insertEvent writes one raw event whose bot reason and dimensions can be
	// asserted independently from the session-level export filters.
	insertEvent := func(eventID, timestamp, userID, sessionID, nameID, pageID, botReason int64, d dimensions) {
		t.Helper()

		_, err := account.Writer().ExecContext(ctx, `
		INSERT INTO events (id, site_id, timestamp, name_id, user_id, session_id,
			hostname_id, pathname_id, referrer_id, source_id, utm_source_id, utm_medium_id, utm_campaign_id,
			country_id, region_id, city_id, device_type_id, screen_size_id,
			browser_id, browser_version_id, os_id, os_version_id, language_id,
			bot_reason_id, scroll_depth, engagement_time)
		VALUES (?,?,?,?,?,?, ?,?,?,?,?,?,?, ?,?,?,?,?, ?,?,?,?,?, ?,0,0)`,
			eventID, siteID, timestamp, nameID, userID, sessionID,
			host, pageID, d.referrer, d.source, d.utmSource, d.utmMedium, d.utmCampaign,
			d.country, d.region, d.city, d.device, d.screen,
			d.browser, d.browserVersion, d.os, d.osVersion, d.language, botReason)
		if err != nil {
			t.Fatal(err)
		}
	}

	insertSession(90, 900, at(30, 10), at(30, 10)+60, 60, 1, 2, mixedEntry, mixedExit, mixed)
	insertEvent(9000, at(30, 10), 900, 90, pageview, mixedEntry, bot, mixed)
	insertEvent(9001, at(30, 10)+60, 900, 90, id(intern.EventName, "Mixed Human Goal"), mixedExit, 0, mixed)

	insertSession(91, 901, at(30, 11), at(30, 11)+60, 60, 1, 2, neighborPage, neighborPage, neighbor)
	insertEvent(9100, at(30, 11), 901, 91, pageview, neighborPage, 0, neighbor)
	insertEvent(9101, at(30, 11)+60, 901, 91, id(intern.EventName, "Neighbor Goal"), neighborPage, 0, neighbor)
}

// recordContaining returns the first CSV record carrying a value.
func recordContaining(t *testing.T, records [][]string, value string) []string {
	t.Helper()

	for _, record := range records[1:] {
		for _, field := range record {
			if field == value {
				return record
			}
		}
	}

	t.Fatalf("CSV records do not contain %q: %v", value, records)

	return nil
}

// recordValue reads one named field from a CSV record.
func recordValue(t *testing.T, header, record []string, name string) string {
	t.Helper()

	for index, field := range header {
		if field == name {
			return record[index]
		}
	}

	t.Fatalf("CSV header does not contain %q: %v", name, header)

	return ""
}

// sheetRecords parses one CSV entry out of an export archive.
func sheetRecords(t *testing.T, path, name string) [][]string {
	t.Helper()

	records, err := csv.NewReader(strings.NewReader(sheetBody(t, path, name))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 {
		t.Fatalf("%s is empty", name)
	}

	return records
}

// sheetBody reads one entry out of an export archive.
func sheetBody(t *testing.T, path, name string) string {
	t.Helper()

	archive, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := archive.Close(); err != nil {
			t.Errorf("close export archive: %v", err)
		}
	}()

	for _, entry := range archive.File {
		if entry.Name != name {
			continue
		}

		file, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := file.Close(); err != nil {
				t.Errorf("close export entry: %v", err)
			}
		}()

		body, err := io.ReadAll(file)
		if err != nil {
			t.Fatal(err)
		}

		return string(body)
	}

	t.Fatalf("the export has no %s", name)

	return ""
}

// TestArchiveBudgetIsSharedAcrossEntries pins the cap that has to hold when a
// zip's central directory lies about its sizes.
//
// Every size check before the read comes from the central directory, which an
// attacker writes, so an archive whose entries each under-declare themselves
// passes all of them. The inflated-byte budget is the only thing left, and one
// budget per entry would let a hundred entries expand to a hundred times the
// limit between them while each stayed individually within it.
func TestArchiveBudgetIsSharedAcrossEntries(t *testing.T) {
	const limit = 64

	// The budget is the limit plus one, as in production: an archive that
	// inflates to exactly the limit is allowed, and the extra byte is what
	// turns "one more than allowed" into a refusal rather than a clean EOF.
	budget := &archiveBudget{remaining: limit + 1}

	first := &limitedEntry{
		ReadCloser: io.NopCloser(strings.NewReader(strings.Repeat("a", limit))),
		name:       "first.csv",
		budget:     budget,
	}

	read, err := io.Copy(io.Discard, first)
	if err != nil {
		t.Fatalf("an entry inside the budget was refused: %v", err)
	}
	if read != limit {
		t.Fatalf("first entry read %d bytes, want %d", read, limit)
	}

	// On its own this entry is one byte long and could not trouble any
	// per-entry cap. It has to be refused because the archive as a whole has
	// now gone past the limit.
	second := &limitedEntry{
		ReadCloser: io.NopCloser(strings.NewReader("b")),
		name:       "second.csv",
		budget:     budget,
	}

	if _, err := io.Copy(io.Discard, second); err == nil {
		t.Fatal("a second entry inflated past the archive's shared budget")
	}
}

// TestTheSummaryCarriesEveryImportedColumn is the guard against the two tables
// drifting apart.
//
// A column in neither list is dropped from every summary with nothing to say
// so, and imported_rollups has gained columns before — five of them in one
// migration.
func TestTheSummaryCarriesEveryImportedColumn(t *testing.T) {
	manager := accounts.NewManager(t.TempDir())
	t.Cleanup(func() { _ = manager.CloseAll() })

	account, err := manager.Open(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}

	db := account.Reader()

	// What identifies a row rather than describing it. site_id and import_id
	// are written from the import being summarised, and id and grain and
	// timestamp are the summary's own.
	skip := map[string]bool{
		"id": true, "import_id": true, "site_id": true, "grain": true, "timestamp": true,
	}

	carried := map[string]bool{}
	for _, column := range append(append([]string(nil), wideKeys...), wideMetrics...) {
		carried[column] = true
	}

	for _, table := range []string{"imported_rollups", "imported_wide"} {
		for _, column := range tableColumns(t, db, table) {
			if skip[column] || carried[column] {
				continue
			}

			t.Errorf("%s.%s is in the schema and in neither summary list, so it is lost at week and month grain",
				table, column)
		}
	}

	// And nothing in the lists that the summary table does not hold, which would
	// fail at run time rather than here.
	wide := map[string]bool{}
	for _, column := range tableColumns(t, db, "imported_wide") {
		wide[column] = true
	}

	for column := range carried {
		if !wide[column] {
			t.Errorf("the summary carries %q, which imported_wide does not have", column)
		}
	}
}

// tableColumns lists a table's columns as the schema holds them.
func tableColumns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()

	rows, err := db.QueryContext(context.Background(), "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rows.Close() }()

	var columns []string

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}

		columns = append(columns, name)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	if len(columns) == 0 {
		t.Fatalf("%s has no columns, so this test proves nothing", table)
	}

	return columns
}

// TestAFailedImportLeavesNoSummaryBehind is the invariant FailImport exists for,
// extended to the rows it did not know about.
//
// An import can fail after its summaries were written. Left behind, that
// history reappears in exactly the reports wide enough to read a summary and in
// none of the others — the customer sees two different totals for one range.
func TestAFailedImportLeavesNoSummaryBehind(t *testing.T) {
	ctx := context.Background()
	db := summaryFixture(t)

	if err := SummariseImport(ctx, db, 1, 1, time.UTC); err != nil {
		t.Fatal(err)
	}

	if rows := countRows(t, db, "SELECT COUNT(*) FROM imported_wide"); rows == 0 {
		t.Fatal("the fixture summarised nothing, so this test proves nothing")
	}

	if err := FailImport(ctx, db, 1, "an invalid archive", fixtureNow); err != nil {
		t.Fatal(err)
	}

	if rows := countRows(t, db, "SELECT COUNT(*) FROM imported_wide"); rows != 0 {
		t.Errorf("%d summary rows survived a failed import", rows)
	}

	if bits := countRows(t, db, "SELECT wide_grains FROM imports WHERE id = 1"); bits != 0 {
		t.Errorf("a failed import still claims to be summarised (%d)", bits)
	}
}

// TestARetriedImportStartsWithNoSummary is the same for the other direction.
//
// A retry replays every row. Its old summaries describe a run that no longer
// exists, and until the retry finishes they are the only complete numbers in
// the database — which is exactly when a wide report would read them.
func TestARetriedImportStartsWithNoSummary(t *testing.T) {
	ctx := context.Background()
	db := summaryFixture(t)

	if err := SummariseImport(ctx, db, 1, 1, time.UTC); err != nil {
		t.Fatal(err)
	}

	if err := StartImport(ctx, db, 1, 1, fixtureNow); err != nil {
		t.Fatal(err)
	}

	if rows := countRows(t, db, "SELECT COUNT(*) FROM imported_wide"); rows != 0 {
		t.Errorf("%d summary rows survived a retry", rows)
	}

	if bits := countRows(t, db, "SELECT wide_grains FROM imports WHERE id = 1"); bits != 0 {
		t.Errorf("a restarted import still claims to be summarised (%d)", bits)
	}
}

// TestASummaryIsTiedToTheZoneItWasCutIn is the finding most likely to change a
// number somebody is looking at.
//
// A week is a week in one timezone and a different seven days in another, so a
// summary cut in Tokyo and read as UTC reports one month's traffic as the next
// one's. The summary has to name its zone, and a site that changed zone has to
// be re-cut rather than corrected.
func TestASummaryIsTiedToTheZoneItWasCutIn(t *testing.T) {
	ctx := context.Background()
	db := summaryFixture(t)

	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}

	if err := SummariseImport(ctx, db, 1, 1, tokyo); err != nil {
		t.Fatal(err)
	}

	var zone string
	if err := db.QueryRowContext(ctx, "SELECT wide_timezone FROM imports WHERE id = 1").Scan(&zone); err != nil {
		t.Fatal(err)
	}

	if zone != "Asia/Tokyo" {
		t.Errorf("the summary records its zone as %q, want Asia/Tokyo", zone)
	}

	// The site moves to UTC. The summary is not corrected in place — every
	// bucket is cut on the wrong days — so the backfill has to rebuild it.
	rebuilt, err := SummariseSite(ctx, db, 1, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if rebuilt != 1 {
		t.Errorf("the site rebuilt %d summaries after its zone changed, want 1", rebuilt)
	}

	// And now it is settled, so a second pass does nothing.
	again, err := SummariseSite(ctx, db, 1, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	if again != 0 {
		t.Errorf("a settled site rebuilt %d summaries, want none", again)
	}
}

// summaryFixture is one completed import with a fortnight of daily rows.
func summaryFixture(t *testing.T) *sql.DB {
	t.Helper()

	ctx := context.Background()

	manager := accounts.NewManager(t.TempDir())
	t.Cleanup(func() { _ = manager.CloseAll() })

	account, err := manager.Open(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	db := account.Writer()

	if _, err := db.ExecContext(ctx,
		"INSERT INTO imports (id, site_id, source, label, status, created_at) "+
			"VALUES (1, 1, 'csv', 'fixture', 'completed', 0)"); err != nil {
		t.Fatal(err)
	}

	day := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	for i := range 14 {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO imported_rollups (import_id, site_id, timestamp, visitors, visits, pageviews) "+
				"VALUES (1, 1, ?, 10, 12, 30)", day.AddDate(0, 0, i).Unix()); err != nil {
			t.Fatal(err)
		}
	}

	return db
}

// countRows reads one number out of the account database.
func countRows(t *testing.T, db *sql.DB, statement string) int64 {
	t.Helper()

	var count int64
	if err := db.QueryRowContext(context.Background(), statement).Scan(&count); err != nil {
		t.Fatal(err)
	}

	return count
}

// TestZIPExportNamesMatchLiveCollection runs one row per mapping through the
// ZIP importer and checks each lands on the name live collection stores for
// the same thing, so a report over imported and collected days has one row
// per browser, system and source.
func TestZIPExportNamesMatchLiveCollection(t *testing.T) {
	cases := []struct {
		sheet string
		row   map[string]string
		want  map[string]string
	}{
		{"imported_sources", map[string]string{"source": "X (Twitter)", "referrer": "t.co"}, map[string]string{"visit:source": "X", "visit:channel": "Organic Social"}},
		{"imported_sources", map[string]string{"source": "Google Gemini"}, map[string]string{"visit:source": "Gemini", "visit:channel": "AI Assistants"}},
		{"imported_sources", map[string]string{"source": "Brave"}, map[string]string{"visit:source": "Brave Search", "visit:channel": "Organic Search"}},
		{"imported_sources", map[string]string{"source": "Vkontakte"}, map[string]string{"visit:source": "VK"}},
		{"imported_sources", map[string]string{"source": "Sina Weibo"}, map[string]string{"visit:source": "Weibo"}},
		{"imported_sources", map[string]string{"source": "Outlook.com"}, map[string]string{"visit:source": "Outlook"}},
		{"imported_sources", map[string]string{"source": "ProtonMail"}, map[string]string{"visit:source": "Proton Mail"}},
		{"imported_sources", map[string]string{"source": "Wikipedia"}, map[string]string{"visit:source": "wikipedia.org"}},
		{"imported_sources", map[string]string{"source": "Grok"}, map[string]string{"visit:source": "Grok", "visit:channel": "AI Assistants"}},
		{"imported_sources", map[string]string{"source": "DeepSeek"}, map[string]string{"visit:source": "DeepSeek", "visit:channel": "AI Assistants"}},
		{"imported_sources", map[string]string{"source": "Phind"}, map[string]string{"visit:source": "phind.com"}},
		{"imported_sources", map[string]string{"source": "Youtube"}, map[string]string{"visit:source": "YouTube"}},
		{"imported_sources", map[string]string{"source": "Github"}, map[string]string{"visit:source": "GitHub"}},
		{"imported_sources", map[string]string{"source": "blog.example.com"}, map[string]string{"visit:source": "example.com"}},
		{"imported_sources", map[string]string{"source": "Direct"}, map[string]string{"visit:source": "", "visit:channel": "Direct"}},
		{"imported_sources", map[string]string{"source": "Direct / None"}, map[string]string{"visit:source": ""}},
		{"imported_sources", map[string]string{"source": "Hacker News", "referrer": "www.News.ycombinator.com/item/"},
			map[string]string{"visit:source": "Hacker News", "visit:referrer": "news.ycombinator.com/item"}},
		{"imported_sources", map[string]string{"source": "Google", "utm_medium": "(gclid)", "utm_campaign": "(not set)"},
			map[string]string{"visit:utm_medium": "", "visit:utm_campaign": ""}},
		{"imported_sources", map[string]string{"source": "Google", "utm_medium": "organic"}, map[string]string{"visit:utm_medium": "organic"}},
		{"imported_devices", map[string]string{"device": "Laptop"}, map[string]string{"visit:device": "Desktop"}},
		{"imported_devices", map[string]string{"device": "(not set)"}, map[string]string{"visit:device": ""}},
		{"imported_browsers", map[string]string{"browser": "Samsung Browser"}, map[string]string{"visit:browser": "Samsung Internet"}},
		{"imported_browsers", map[string]string{"browser": "DuckDuckGo Privacy Browser"}, map[string]string{"visit:browser": "DuckDuckGo"}},
		{"imported_browsers", map[string]string{"browser": "Opera GX"}, map[string]string{"visit:browser": "Opera"}},
		{"imported_browsers", map[string]string{"browser": "Chrome", "browser_version": "140.0"}, map[string]string{"visit:browser": "Chrome", "visit:browser_version": "140"}},
		{"imported_operating_systems", map[string]string{"operating_system": "Mac", "operating_system_version": "10.15"},
			map[string]string{"visit:os": "macOS", "visit:os_version": "10.15"}},
		{"imported_operating_systems", map[string]string{"operating_system": "Android", "operating_system_version": "14.0"},
			map[string]string{"visit:os": "Android", "visit:os_version": "14"}},
		{"imported_operating_systems", map[string]string{"operating_system": "Windows", "operating_system_version": "10.0"},
			map[string]string{"visit:os": "Windows", "visit:os_version": "10"}},
		{"imported_operating_systems", map[string]string{"operating_system": "iOS", "operating_system_version": "17.4.1"},
			map[string]string{"visit:os": "iOS", "visit:os_version": "17.4"}},
		{"imported_locations", map[string]string{"country": "us", "region": "(not set)"}, map[string]string{"visit:country": "US", "visit:region": ""}},
		{"imported_pages", map[string]string{"hostname": "www.Example.com", "page": "/café?ref=x"},
			map[string]string{"event:hostname": "example.com", "event:page": "/caf%C3%A9"}},
		{"imported_entry_pages", map[string]string{"entry_page": "/über/"}, map[string]string{"visit:entry_page": "/%C3%BCber/"}},
		{"imported_exit_pages", map[string]string{"exit_page": "/a b"}, map[string]string{"visit:exit_page": "/a%20b"}},
	}

	first := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	// One file per sheet, one dated line per case, so each case's rows are the
	// only ones on its day.
	columns := map[string]map[string]bool{}
	for _, tc := range cases {
		if columns[tc.sheet] == nil {
			columns[tc.sheet] = map[string]bool{}
		}
		for column := range tc.row {
			columns[tc.sheet][column] = true
		}
	}

	files := map[string]string{
		"imported_visitors_20260701_20261231.csv": "date,visitors\n2026-07-01,1\n",
	}
	bodies := map[string]*strings.Builder{}

	for i, tc := range cases {
		header := make([]string, 0, len(columns[tc.sheet]))
		for column := range columns[tc.sheet] {
			header = append(header, column)
		}
		sort.Strings(header)

		body, ok := bodies[tc.sheet]
		if !ok {
			body = &strings.Builder{}
			bodies[tc.sheet] = body
			writer := csv.NewWriter(body)
			_ = writer.Write(append(append([]string{"date"}, header...), "visitors"))
			writer.Flush()
		}

		line := []string{first.AddDate(0, 0, i).Format("2006-01-02")}
		for _, column := range header {
			line = append(line, tc.row[column])
		}

		writer := csv.NewWriter(body)
		_ = writer.Write(append(line, "1"))
		writer.Flush()
	}

	for sheet, body := range bodies {
		files[sheet+"_20260701_20261231.csv"] = body.String()
	}

	archivePath := filepath.Join(t.TempDir(), "export.zip")
	writeArchive(t, archivePath, files)

	record, account := importPlausibleArchive(t, archivePath)

	for i, tc := range cases {
		day := first.AddDate(0, 0, i).Unix()

		for dimension, want := range tc.want {
			if got := storedValue(t, account.Reader(), record.ID, day, dimension); got != want {
				t.Errorf("%s %v: %s = %q, want %q", tc.sheet, tc.row, dimension, got, want)
			}
		}
	}
}

// storedValue reads the value one dimension holds on an import's rows for one
// day, from the rows that carry that dimension. It fails the test unless every
// such row holds the same value.
func storedValue(t *testing.T, db *sql.DB, importID, day int64, dimension string) string {
	t.Helper()

	column, ok := query.ImportedColumn(dimension)
	if !ok {
		t.Fatalf("%s is not an imported dimension", dimension)
	}

	table, ok := query.ImportedInterned(dimension)
	if !ok {
		t.Fatalf("%s has no dimension table", dimension)
	}

	bit, err := query.ImportedCoverage([]string{dimension})
	if err != nil {
		t.Fatal(err)
	}

	rows, err := db.Query("SELECT DISTINCT COALESCE(d.value, '') FROM imported_rollups r "+
		"LEFT JOIN "+table.Table()+" d ON d.id = r."+column+" "+
		"WHERE r.import_id = ? AND r.timestamp = ? AND (r.covered & ?) != 0", importID, day, int64(bit))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	if len(values) != 1 {
		t.Fatalf("%s on day %d holds %q, want exactly one value", dimension, day, values)
	}

	return values[0]
}
