package app

import (
	"sort"
	"strings"
	"time"
)

// Usage history: per-UTC-day counters split by client key, gateway and model.
//
// The lifetime counters in UsageTracker answer "how much has key X used since
// it was created", but not "who burned this month's credits": a billing period
// is a time window, and the upstream (Command Code /alpha/usage/summary) only
// reports the account-wide total. Daily buckets keyed by client key + model let
// the admin API sum any window and attribute it.

// usageHistoryRetentionDays bounds how many UTC days persist in usage.json.
// Command Code bills monthly, so ~4 months keeps the current and the previous
// periods with room to spare while the file stays small (one entry per active
// key/model per day).
const usageHistoryRetentionDays = 120

// usageNow is a var so tests can pin the clock.
var usageNow = time.Now

const usageDayLayout = "2006-01-02"

func usageDay(t time.Time) string { return t.UTC().Format(usageDayLayout) }

// noClientKey marks usage recorded without an authenticated client key
// (e.g. internal calls); it can never collide with a real "k…" key ID.
const noClientKey = "-"

// unknownHistoryAccount groups history recorded before the account dimension
// existed (or without an account), so it can never collide with a real ID.
const unknownHistoryAccount = "-"

// usageHistoryKey joins the history dimensions. "|" never appears in client
// key IDs, gateway names or account IDs; it is replaced in model IDs
// defensively so the key always splits back into its parts. The upstream
// account is the 4th part: entries persisted before it existed have only three
// parts and read back with an empty account.
func usageHistoryKey(clientKeyID, gateway, model, accountID string) string {
	if clientKeyID == "" {
		clientKeyID = noClientKey
	}
	return clientKeyID + "|" + gateway + "|" + strings.ReplaceAll(model, "|", "/") + "|" + accountID
}

func usageHistorySplit(key string) (clientKeyID, gateway, model, accountID string) {
	parts := strings.SplitN(key, "|", 4)
	for len(parts) < 4 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2], parts[3]
}

// historyGateway normalizes gateway names the same way account counters do
// (the legacy "opencode" name is the zen gateway).
func historyGateway(gateway string) string {
	switch gateway {
	case "":
		return GatewayCmdcode
	case GatewayOpencode:
		return GatewayZen
	}
	return gateway
}

// recordHistory adds one request to today's bucket for the given dimensions.
func (u *UsageTracker) recordHistory(clientKeyID, gateway, model, accountID string, prompt, completion, cacheRead, cacheWrite int) {
	now := usageNow()
	day := usageDay(now)
	key := usageHistoryKey(clientKeyID, historyGateway(gateway), model, accountID)
	u.accMu.Lock()
	defer u.accMu.Unlock()
	if u.history == nil {
		u.history = make(map[string]map[string]*UsageCounters)
	}
	bucket := u.history[day]
	if bucket == nil {
		bucket = make(map[string]*UsageCounters)
		u.history[day] = bucket
		// A new day is the only moment old days can fall out of retention.
		u.pruneHistoryLocked(now)
	}
	c := bucket[key]
	if c == nil {
		c = &UsageCounters{}
		bucket[key] = c
	}
	c.add(prompt, completion, cacheRead, cacheWrite)
}

func (u *UsageTracker) pruneHistoryLocked(now time.Time) {
	cutoff := usageDay(now.AddDate(0, 0, -usageHistoryRetentionDays))
	for day := range u.history {
		if day < cutoff {
			delete(u.history, day)
		}
	}
}

// historySnapshot copies the history for persistence.
func (u *UsageTracker) historySnapshot() map[string]map[string]UsageSnapshotEntry {
	u.accMu.Lock()
	defer u.accMu.Unlock()
	if len(u.history) == 0 {
		return nil
	}
	out := make(map[string]map[string]UsageSnapshotEntry, len(u.history))
	for day, bucket := range u.history {
		entries := make(map[string]UsageSnapshotEntry, len(bucket))
		for key, c := range bucket {
			entries[key] = c.snapshot()
		}
		out[day] = entries
	}
	return out
}

// restoreHistoryLocked loads persisted history; callers hold accMu.
func (u *UsageTracker) restoreHistoryLocked(history map[string]map[string]UsageSnapshotEntry) {
	if len(history) == 0 {
		return
	}
	if u.history == nil {
		u.history = make(map[string]map[string]*UsageCounters)
	}
	for day, entries := range history {
		if _, err := time.Parse(usageDayLayout, day); err != nil {
			continue
		}
		bucket := make(map[string]*UsageCounters, len(entries))
		for key, entry := range entries {
			c := &UsageCounters{}
			c.restore(entry)
			bucket[key] = c
		}
		u.history[day] = bucket
	}
	u.pruneHistoryLocked(usageNow())
}

// UsageHistoryRow is one aggregated slice of the history. Dimensions that are
// not part of the grouping are left empty.
type UsageHistoryRow struct {
	Day         string `json:"day,omitempty"`
	ClientKeyID string `json:"key_id,omitempty"`
	KeyName     string `json:"key_name,omitempty"`
	Gateway     string `json:"gateway,omitempty"`
	Model       string `json:"model,omitempty"`
	AccountID   string `json:"account_id,omitempty"`
	AccountName string `json:"account_name,omitempty"`
	UsageSnapshotEntry
	// Cost is the Command Code cost apportioned to this row by tokens: exact
	// per account and day, estimated for any finer split (key, model).
	Cost float64 `json:"cost,omitempty"`
}

// usageHistoryGroup selects which dimensions a query keeps.
type usageHistoryGroup struct {
	Day, Key, Gateway, Model, Account bool
}

func parseUsageHistoryGroup(raw string) (usageHistoryGroup, bool) {
	var g usageHistoryGroup
	if strings.TrimSpace(raw) == "" {
		g.Key = true
		return g, true
	}
	for _, part := range strings.Split(raw, ",") {
		switch strings.TrimSpace(strings.ToLower(part)) {
		case "day":
			g.Day = true
		case "key":
			g.Key = true
		case "gateway":
			g.Gateway = true
		case "model":
			g.Model = true
		case "account":
			g.Account = true
		case "":
		default:
			return g, false
		}
	}
	return g, true
}

func (g usageHistoryGroup) String() string {
	var parts []string
	if g.Day {
		parts = append(parts, "day")
	}
	if g.Key {
		parts = append(parts, "key")
	}
	if g.Gateway {
		parts = append(parts, "gateway")
	}
	if g.Model {
		parts = append(parts, "model")
	}
	if g.Account {
		parts = append(parts, "account")
	}
	return strings.Join(parts, ",")
}

// QueryHistory sums the UTC days in [from, to] (inclusive, YYYY-MM-DD) by the
// requested dimensions. Rows come sorted by day, then by tokens descending.
func (u *UsageTracker) QueryHistory(from, to string, group usageHistoryGroup) ([]UsageHistoryRow, UsageSnapshotEntry) {
	rows, total, _ := u.QueryHistoryWithCost(from, to, group)
	return rows, total
}

// HistoryCost totals the window's Command Code cost: Total is exact (every
// stored account day), Attributed is the part that matched recorded traffic
// and so shows up in the rows.
type HistoryCost struct {
	Total      float64 `json:"total"`
	Attributed float64 `json:"attributed"`
}

// QueryHistoryWithCost is QueryHistory plus each row's apportioned cost.
func (u *UsageTracker) QueryHistoryWithCost(from, to string, group usageHistoryGroup) ([]UsageHistoryRow, UsageSnapshotEntry, HistoryCost) {
	type rowKey struct{ day, key, gateway, model, account string }
	sums := map[rowKey]*UsageSnapshotEntry{}
	costs := map[rowKey]float64{}
	var total UsageSnapshotEntry
	var cost HistoryCost

	u.accMu.Lock()
	costIdx := u.costIndexLocked(from, to)
	cost.Total = costIdx.exactTotal()
	for day, bucket := range u.history {
		if day < from || day > to {
			continue
		}
		for hk, c := range bucket {
			keyID, gateway, model, accountID := usageHistorySplit(hk)
			rk := rowKey{}
			if group.Day {
				rk.day = day
			}
			if group.Key {
				rk.key = keyID
			}
			if group.Gateway {
				rk.gateway = gateway
			}
			if group.Model {
				rk.model = model
			}
			if group.Account {
				rk.account = accountID
				if rk.account == "" {
					rk.account = unknownHistoryAccount
				}
			}
			e := c.snapshot()
			acc := sums[rk]
			if acc == nil {
				acc = &UsageSnapshotEntry{}
				sums[rk] = acc
			}
			acc.addEntry(e)
			total.addEntry(e)
			if share := costIdx.share(day, accountID, e.PromptTokens+e.CompletionTokens); share > 0 {
				costs[rk] += share
				cost.Attributed += share
			}
		}
	}
	u.accMu.Unlock()

	rows := make([]UsageHistoryRow, 0, len(sums))
	for rk, e := range sums {
		rows = append(rows, UsageHistoryRow{Day: rk.day, ClientKeyID: rk.key, Gateway: rk.gateway, Model: rk.model, AccountID: rk.account, UsageSnapshotEntry: *e, Cost: costs[rk]})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Day != rows[j].Day {
			return rows[i].Day < rows[j].Day
		}
		ti := rows[i].PromptTokens + rows[i].CompletionTokens
		tj := rows[j].PromptTokens + rows[j].CompletionTokens
		if ti != tj {
			return ti > tj
		}
		if rows[i].ClientKeyID != rows[j].ClientKeyID {
			return rows[i].ClientKeyID < rows[j].ClientKeyID
		}
		if rows[i].AccountID != rows[j].AccountID {
			return rows[i].AccountID < rows[j].AccountID
		}
		return rows[i].Model < rows[j].Model
	})
	return rows, total, cost
}

func (e *UsageSnapshotEntry) addEntry(o UsageSnapshotEntry) {
	e.Requests += o.Requests
	e.PromptTokens += o.PromptTokens
	e.CompletionTokens += o.CompletionTokens
	e.CacheReadTokens += o.CacheReadTokens
	e.CacheWriteTokens += o.CacheWriteTokens
}
