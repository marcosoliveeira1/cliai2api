package app

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSummary answers /v1/usage/summary with the sum of `spend` at or after
// `since`, like the upstream: cumulative cost since a timestamp.
func fakeSummary(t *testing.T, spend map[time.Time]float64) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since"))
		if r.URL.Path != "/v1/usage/summary" || err != nil {
			http.Error(w, "bad", 400)
			return
		}
		cost, count := 0.0, 0
		for at, c := range spend {
			if !at.Before(since) {
				cost += c
				count++
			}
		}
		fmt.Fprintf(w, `{"totalCost":%v,"totalCount":%d}`, cost, count)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestRefreshDailyCostsDiffsSummariesAndFinalizesClosedDays(t *testing.T) {
	pinUsageClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	d := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC) }
	periodStart := d(13, 18)
	srv, _ := fakeSummary(t, map[time.Time]float64{
		d(13, 10): 5, // previous billing period: must not count
		d(13, 20): 0.25,
		d(14, 1):  0.5,
		d(14, 23): 0.125,
		d(15, 9):  1,
	})
	u := &UsageTracker{}
	acct := &Account{ID: "a1", Name: "main", APIKey: "k"}
	refreshDailyCosts(context.Background(), srv.Client(), srv.URL, acct, "", &periodStart, u)

	got := u.DailyCosts("a1")
	want := map[string]DailyCost{
		"2026-12-13": {Cost: 0.25, Requests: 1, Final: true},
		"2026-12-14": {Cost: 0.625, Requests: 2, Final: true},
		"2026-12-15": {Cost: 1, Requests: 1, Final: false},
	}
	if len(got) != len(want) {
		t.Fatalf("days = %v, want %v", got, want)
	}
	for day, w := range want {
		g := got[day]
		if !near(g.Cost, w.Cost) || g.Requests != w.Requests || g.Final != w.Final {
			t.Fatalf("%s = %+v, want %+v", day, g, w)
		}
	}
}

func TestRefreshDailyCostsSkipsFinalDaysAndCapsFetches(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	pinUsageClock(t, now)
	srv, calls := fakeSummary(t, map[time.Time]float64{})
	u := &UsageTracker{}
	acct := &Account{ID: "a1", Name: "main", APIKey: "k"}
	start := now.AddDate(0, 0, -40)

	// A long backfill stops at the per-refresh cap.
	refreshDailyCosts(context.Background(), srv.Client(), srv.URL, acct, "", &start, u)
	if n := calls.Load(); n != dailyCostFetchesPerRefresh {
		t.Fatalf("first refresh calls = %d, want %d", n, dailyCostFetchesPerRefresh)
	}
	if n := len(u.DailyCosts("a1")); n != dailyCostFetchesPerRefresh {
		t.Fatalf("days filled = %d, want %d (one fetch per day, newest first)", n, dailyCostFetchesPerRefresh)
	}

	// Once the backfill is done, a refresh only refetches today.
	for i := 0; i < 10; i++ {
		refreshDailyCosts(context.Background(), srv.Client(), srv.URL, acct, "", &start, u)
	}
	calls.Store(0)
	refreshDailyCosts(context.Background(), srv.Client(), srv.URL, acct, "", &start, u)
	if n := calls.Load(); n != 1 {
		t.Fatalf("steady-state calls = %d, want 1", n)
	}
}

func TestQueryHistoryApportionsCostByTokens(t *testing.T) {
	pinUsageClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	u := &UsageTracker{}
	acct := &Account{ID: "a1"}
	u.RequestRecorder(GatewayCmdcode, acct, "kA", "cmdcode/x").Record(300, 0, 0, 0)
	u.RequestRecorder(GatewayCmdcode, acct, "kB", "cmdcode/y").Record(100, 0, 0, 0)
	u.setDailyCost("a1", "2026-12-15", DailyCost{Cost: 2})
	// Cost on a day with no recorded traffic is counted but not attributed.
	u.setDailyCost("a1", "2026-12-14", DailyCost{Cost: 0.5, Final: true})

	rows, _, cost := u.QueryHistoryWithCost("2026-12-01", "2026-12-15", usageHistoryGroup{Key: true})
	byKey := map[string]float64{}
	for _, r := range rows {
		byKey[r.ClientKeyID] = r.Cost
	}
	if !near(byKey["kA"], 1.5) || !near(byKey["kB"], 0.5) {
		t.Fatalf("per-key cost = %v, want kA 1.5, kB 0.5", byKey)
	}
	if !near(cost.Total, 2.5) || !near(cost.Attributed, 2) {
		t.Fatalf("cost = %+v, want total 2.5, attributed 2", cost)
	}
}

func TestDailyCostsPersist(t *testing.T) {
	pinUsageClock(t, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))
	old := usageFile
	usageFile = filepath.Join(t.TempDir(), "usage.json")
	t.Cleanup(func() { usageFile = old })

	u := &UsageTracker{}
	u.setDailyCost("a1", "2026-12-14", DailyCost{Cost: 0.75, Requests: 3, Final: true})
	if err := u.save(); err != nil {
		t.Fatal(err)
	}
	got := loadUsage().DailyCosts("a1")["2026-12-14"]
	if !near(got.Cost, 0.75) || got.Requests != 3 || !got.Final {
		t.Fatalf("restored = %+v", got)
	}
}
