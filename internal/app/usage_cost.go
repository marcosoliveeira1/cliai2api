package app

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Daily cost per Command Code account.
//
// The upstream never reports the cost of a single request, and its usage
// summary has no per-day breakdown or end date: it only answers "how much was
// spent since T". Since any T is accepted, the cost of UTC day D is
// summary(since=D) − summary(since=D+1), which works for days already gone
// too. Closed days are stored once and never fetched again; only today and
// days still settling are re-queried on each quota refresh.

// dailyCostSettle is how long after a day ends its total is still refetched,
// in case late requests are billed after midnight.
const dailyCostSettle = 2 * time.Hour

// dailyCostFetchesPerRefresh bounds the summary calls per account per quota
// refresh, so the first backfill of a billing period spreads over a few
// refreshes instead of bursting ~30 calls at once.
const dailyCostFetchesPerRefresh = 8

// DailyCost is what one account spent on one UTC day.
type DailyCost struct {
	Cost     float64 `json:"cost"`
	Requests int64   `json:"requests,omitempty"`
	// Final marks a closed day: it is never refetched.
	Final bool `json:"final,omitempty"`
}

// usageSummaryTotals is the subset of /v1/usage/summary used for daily costs.
type usageSummaryTotals struct {
	Cost  float64
	Count int64
}

func fetchUsageSince(ctx context.Context, client *http.Client, baseURL, apiKey, orgID string, since time.Time) (usageSummaryTotals, error) {
	params := url.Values{}
	if orgID != "" {
		params.Set("orgId", orgID)
	}
	params.Set("since", since.UTC().Format(time.RFC3339))
	resp, err := quotaGet(ctx, client, strings.TrimRight(baseURL, "/")+"/v1/usage/summary?"+params.Encode(), apiKey)
	if err != nil {
		return usageSummaryTotals{}, err
	}
	root := resp
	if nested := obj(resp["data"]); nested != nil {
		root = nested
	}
	cost, ok := numField(root, "totalCost", "total_cost", "totalCredits", "total_credits")
	if !ok {
		cost = 0
	}
	count, _ := numField(root, "totalCount", "total_count")
	return usageSummaryTotals{Cost: cost, Count: int64(count)}, nil
}

// DailyCosts returns a copy of accountID's stored days.
func (u *UsageTracker) DailyCosts(accountID string) map[string]DailyCost {
	u.accMu.Lock()
	defer u.accMu.Unlock()
	out := make(map[string]DailyCost, len(u.dailyCosts[accountID]))
	for day, c := range u.dailyCosts[accountID] {
		out[day] = c
	}
	return out
}

func (u *UsageTracker) setDailyCost(accountID, day string, c DailyCost) {
	u.accMu.Lock()
	defer u.accMu.Unlock()
	if u.dailyCosts == nil {
		u.dailyCosts = make(map[string]map[string]DailyCost)
	}
	if u.dailyCosts[accountID] == nil {
		u.dailyCosts[accountID] = make(map[string]DailyCost)
	}
	u.dailyCosts[accountID][day] = c
}

func (u *UsageTracker) dailyCostsSnapshot() map[string]map[string]DailyCost {
	u.accMu.Lock()
	defer u.accMu.Unlock()
	if len(u.dailyCosts) == 0 {
		return nil
	}
	out := make(map[string]map[string]DailyCost, len(u.dailyCosts))
	for id, days := range u.dailyCosts {
		cp := make(map[string]DailyCost, len(days))
		for d, c := range days {
			cp[d] = c
		}
		out[id] = cp
	}
	return out
}

// restoreDailyCostsLocked loads persisted costs, dropping days past retention.
func (u *UsageTracker) restoreDailyCostsLocked(in map[string]map[string]DailyCost) {
	if len(in) == 0 {
		return
	}
	cutoff := usageDay(usageNow().AddDate(0, 0, -usageHistoryRetentionDays))
	u.dailyCosts = make(map[string]map[string]DailyCost, len(in))
	for id, days := range in {
		kept := make(map[string]DailyCost, len(days))
		for d, c := range days {
			if _, err := time.Parse(usageDayLayout, d); err != nil || d < cutoff {
				continue
			}
			kept[d] = c
		}
		if len(kept) > 0 {
			u.dailyCosts[id] = kept
		}
	}
}

// refreshDailyCosts fills accountID's costs from the start of the current
// billing period (or the retention window, whichever is later) up to today.
// Days are walked newest first so a capped backfill always leaves a
// contiguous recent range filled.
func refreshDailyCosts(ctx context.Context, client *http.Client, baseURL string, acct *Account, orgID string, periodStart *time.Time, usage *UsageTracker) {
	now := usageNow().UTC()
	today := now.Truncate(24 * time.Hour)
	first := today.AddDate(0, 0, -(usageHistoryRetentionDays - 1))
	if periodStart != nil {
		if ps := periodStart.UTC().Truncate(24 * time.Hour); ps.After(first) {
			first = ps
		}
	}
	// sinceFor clamps the period's first day to the period start, so a
	// previous period's usage on that day is not counted twice.
	sinceFor := func(day time.Time) time.Time {
		if periodStart != nil && day.Before(*periodStart) {
			return *periodStart
		}
		return day
	}

	stored := usage.DailyCosts(acct.ID)
	sums := map[time.Time]usageSummaryTotals{}
	fetches := 0
	get := func(day time.Time) (usageSummaryTotals, bool) {
		if s, ok := sums[day]; ok {
			return s, true
		}
		if fetches >= dailyCostFetchesPerRefresh {
			return usageSummaryTotals{}, false
		}
		fetches++
		s, err := fetchUsageSince(ctx, client, baseURL, acct.APIKey, orgID, sinceFor(day))
		if err != nil {
			log.Printf("[WARN] daily cost for account %s on %s: %v", acct.Name, usageDay(day), err)
			fetches = dailyCostFetchesPerRefresh // stop this round on errors
			return usageSummaryTotals{}, false
		}
		sums[day] = s
		return s, true
	}

	for day := today; !day.Before(first); day = day.AddDate(0, 0, -1) {
		key := usageDay(day)
		if stored[key].Final {
			continue
		}
		start, ok := get(day)
		if !ok {
			return
		}
		next := usageSummaryTotals{}
		nextDay := day.AddDate(0, 0, 1)
		if !nextDay.After(today) {
			if next, ok = get(nextDay); !ok {
				return
			}
		}
		c := DailyCost{Cost: start.Cost - next.Cost, Requests: start.Count - next.Count}
		if c.Cost < 0 {
			c.Cost = 0
		}
		if c.Requests < 0 {
			c.Requests = 0
		}
		c.Final = !now.Before(nextDay.Add(dailyCostSettle))
		usage.setDailyCost(acct.ID, key, c)
	}
}

// historyCostIndex maps day → account → exact cost and the tokens recorded
// for that account and day, used to apportion the cost across rows.
type historyCostIndex map[string]map[string]*struct {
	cost   float64
	tokens int64
}

// costIndexLocked builds the index for [from, to]; callers hold accMu.
func (u *UsageTracker) costIndexLocked(from, to string) historyCostIndex {
	idx := historyCostIndex{}
	for acct, days := range u.dailyCosts {
		for day, c := range days {
			if day < from || day > to || c.Cost <= 0 {
				continue
			}
			if idx[day] == nil {
				idx[day] = map[string]*struct {
					cost   float64
					tokens int64
				}{}
			}
			idx[day][acct] = &struct {
				cost   float64
				tokens int64
			}{cost: c.Cost}
		}
	}
	for day, bucket := range u.history {
		accts := idx[day]
		if accts == nil {
			continue
		}
		for hk, c := range bucket {
			_, _, _, acct := usageHistorySplit(hk)
			if e := accts[acct]; e != nil {
				e.tokens += c.PromptTokens.Load() + c.CompletionTokens.Load()
			}
		}
	}
	return idx
}

// share is the part of day/account's cost carried by `tokens` of it.
func (idx historyCostIndex) share(day, acct string, tokens int64) float64 {
	e := idx[day][acct]
	if e == nil || e.tokens <= 0 || tokens <= 0 {
		return 0
	}
	return e.cost * float64(tokens) / float64(e.tokens)
}

// exactTotal sums every stored cost in the index (attributed or not).
func (idx historyCostIndex) exactTotal() float64 {
	total := 0.0
	for _, accts := range idx {
		for _, e := range accts {
			total += e.cost
		}
	}
	return total
}
