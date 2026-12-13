package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

const (
	usageQuotaCacheTTL      = 5 * time.Minute
	usageQuotaTimeout       = 40 * time.Second
	usageQuotaErrorCacheTTL = 15 * time.Second
	usageTopSessionSize     = 5
)

const (
	quotaTimeoutError   = "余量查询超时，请稍后重试"
	quotaStaleCacheNote = "本次刷新超时/失败，显示上次缓存"
)

// usageState holds the process-wide live quota cache shared by every client.
type usageState struct {
	mu       sync.Mutex
	cached   []driver.DriverQuota
	cachedAt time.Time
	loading  bool
	waiters  []chan struct{}
}

type usageTotals struct {
	TotalTokens   int64   `json:"totalTokens"`
	InputTokens   int64   `json:"inputTokens"`
	OutputTokens  int64   `json:"outputTokens"`
	CachedTokens  int64   `json:"cachedTokens"`
	ThoughtTokens int64   `json:"thoughtTokens"`
	Turns         int     `json:"turns"`
	Sessions      int     `json:"sessions"`
	CacheHitRate  float64 `json:"cacheHitRate"`
}

type usageDriver struct {
	DriverID     string  `json:"driverId"`
	Name         string  `json:"name,omitempty"`
	TotalTokens  int64   `json:"totalTokens"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CachedTokens int64   `json:"cachedTokens"`
	Turns        int     `json:"turns"`
	Sessions     int     `json:"sessions"`
	CacheHitRate float64 `json:"cacheHitRate"`
}

type usageSession struct {
	SessionID   string `json:"sessionId"`
	Title       string `json:"title,omitempty"`
	DriverID    string `json:"driverId,omitempty"`
	TotalTokens int64  `json:"totalTokens"`
	Turns       int    `json:"turns"`
	LastAt      string `json:"lastAt,omitempty"`
}

type usageRange struct {
	Totals      usageTotals    `json:"totals"`
	ByDriver    []usageDriver  `json:"byDriver"`
	TopSessions []usageSession `json:"topSessions"`
}

type usageDailyPoint struct {
	Date        string `json:"date"`
	Turns       int    `json:"turns"`
	TotalTokens int64  `json:"totalTokens"`
}

type usageResponse struct {
	GeneratedAt  string                `json:"generatedAt"`
	QuotaPending bool                  `json:"quotaPending"`
	Quotas       []driver.DriverQuota  `json:"quotas"`
	Ranges       map[string]usageRange `json:"ranges"`
	Daily        []usageDailyPoint     `json:"daily"`
}

// handleUsage serves the unified local token analytics + live quota snapshot.
//
//	?quota=cached  return immediately with the cached quota snapshot (or
//	               placeholders + quotaPending when the cache is cold)
//	?refresh=1     bypass the 5-minute cache and query every QuotaProvider live
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	cachedOnly := query.Get("quota") == "cached"
	refresh := query.Get("refresh") == "1"

	var (
		quotas  []driver.DriverQuota
		pending bool
	)
	if cachedOnly {
		quotas, pending = s.cachedQuotas()
	} else {
		var err error
		quotas, err = s.quotaSnapshot(r.Context(), refresh)
		if err != nil && len(quotas) == 0 {
			quotas = s.placeholderQuotas("余量查询失败")
		}
	}

	resp, err := s.buildUsageResponse(r.Context(), quotas, pending)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) cachedQuotas() ([]driver.DriverQuota, bool) {
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	if !s.usage.cachedAt.IsZero() {
		return cloneQuotas(s.usage.cached), false
	}
	return s.placeholderQuotas("正在查询余量…"), s.hasQuotaProviders()
}

func (s *Server) hasQuotaProviders() bool {
	for _, id := range s.registry.IDs() {
		d, ok := s.registry.Get(id)
		if !ok {
			continue
		}
		if _, ok := d.(driver.QuotaProvider); ok {
			return true
		}
	}
	return len(s.quotaProviderSources()) > 0
}

// quotaSnapshot returns a cached quota list when it is still fresh, otherwise
// coalesces concurrent callers behind one live query.
func (s *Server) quotaSnapshot(ctx context.Context, refresh bool) ([]driver.DriverQuota, error) {
	s.usage.mu.Lock()
	if !refresh && !s.usage.cachedAt.IsZero() && time.Since(s.usage.cachedAt) < usageQuotaCacheTTL {
		out := cloneQuotas(s.usage.cached)
		s.usage.mu.Unlock()
		return out, nil
	}
	if s.usage.loading {
		ch := make(chan struct{})
		s.usage.waiters = append(s.usage.waiters, ch)
		s.usage.mu.Unlock()
		select {
		case <-ch:
			s.usage.mu.Lock()
			out := cloneQuotas(s.usage.cached)
			s.usage.mu.Unlock()
			return out, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.usage.loading = true
	s.usage.mu.Unlock()

	qctx, cancel := context.WithTimeout(ctx, usageQuotaTimeout)
	defer cancel()
	quotas := s.queryQuotas(qctx)

	// Preserve the last good quota data for cards that failed this refresh
	// (transient timeout / busy host) instead of wiping them out.
	s.usage.mu.Lock()
	prev := s.usage.cached
	s.usage.mu.Unlock()
	quotas = mergeQuotasWithPrevious(quotas, prev)

	now := time.Now()
	cachedAt := now
	// If every supported card still errored there is nothing worth pinning for
	// the full 5-minute TTL: only cache errors briefly so the next tap retries
	// cleanly instead of serving a cached all-error snapshot.
	if allQuotasErrored(quotas) {
		cachedAt = now.Add(usageQuotaErrorCacheTTL - usageQuotaCacheTTL)
	}

	s.usage.mu.Lock()
	s.usage.cached = cloneQuotas(quotas)
	s.usage.cachedAt = cachedAt
	s.usage.loading = false
	for _, ch := range s.usage.waiters {
		close(ch)
	}
	s.usage.waiters = nil
	s.usage.mu.Unlock()
	return quotas, nil
}

// mergeQuotasWithPrevious keeps the last good quota card for any card that
// errored in `fresh` (e.g. a transient timeout or a busy host). The cached card
// is returned without an Error so the UI keeps rendering every progress bar,
// with a note explaining that the values are stale.
func mergeQuotasWithPrevious(fresh, prev []driver.DriverQuota) []driver.DriverQuota {
	if len(fresh) == 0 {
		return fresh
	}
	prevByID := make(map[string]driver.DriverQuota, len(prev))
	for _, p := range prev {
		if p.DriverID == "" {
			continue
		}
		prevByID[p.DriverID] = p
	}
	out := make([]driver.DriverQuota, len(fresh))
	for i, q := range fresh {
		out[i] = q
		if q.Error == "" {
			continue
		}
		p, ok := prevByID[q.DriverID]
		if !ok || p.Error != "" {
			continue
		}
		if len(p.Buckets) == 0 && len(p.ExtraBuckets) == 0 {
			continue
		}
		fallback := p
		fallback.Error = ""
		fallback.Note = appendQuotaNote(p.Note, quotaStaleCacheNote)
		out[i] = fallback
	}
	return out
}

func appendQuotaNote(existing, extra string) string {
	existing = strings.TrimSpace(existing)
	if existing == "" {
		return extra
	}
	if strings.Contains(existing, extra) {
		return existing
	}
	return existing + "；" + extra
}

// allQuotasErrored reports whether every supported card in the snapshot failed
// and therefore should only be cached briefly.
func allQuotasErrored(quotas []driver.DriverQuota) bool {
	seen := false
	for _, q := range quotas {
		if !q.Supported {
			continue
		}
		seen = true
		if q.Error == "" {
			return false
		}
	}
	return seen
}

// queryQuotas probes every registered QuotaProvider AND every external
// quota-provider source concurrently, bounds the whole batch with ctx, then
// drops empty unsupported driver cards already covered by a provider's
// LinkedDrivers (e.g. Codex once the Bailian Token Plan card links it).
func (s *Server) queryQuotas(ctx context.Context) []driver.DriverQuota {
	ids := s.registry.IDs()
	driverCards := make([]driver.DriverQuota, len(ids))
	pending := make(map[int]struct{})

	sources := s.quotaProviderSources()
	providerCards := make([]driver.DriverQuota, len(sources))
	// Pre-populate every provider card with its identity so a provider that
	// times out still shows up (with an error) instead of silently vanishing.
	providerPending := make(map[int]struct{}, len(sources))
	for i, src := range sources {
		providerCards[i] = driver.DriverQuota{
			DriverID:      src.ID(),
			Kind:          "provider",
			Name:          src.Name(),
			LinkedDrivers: src.LinkedDrivers(),
			Supported:     true,
		}
		providerPending[i] = struct{}{}
	}

	type quotaResult struct {
		index int // [0,len(ids)) = driver card, >=len(ids) = provider card
		quota driver.DriverQuota
	}
	total := 0
	results := make(chan quotaResult, len(ids)+len(sources))
	// Gentle cap so AGY + Qoder + Bailian CLI probes don't stampede a busy
	// small host all at once.
	sem := make(chan struct{}, 2)

	for i, id := range ids {
		d, ok := s.registry.Get(id)
		name := quotaDisplayName(id, "")
		if ok {
			name = quotaDisplayName(id, d.Info().Name)
		}
		base := driver.DriverQuota{DriverID: id, Kind: "driver", Name: name, Supported: false}
		if !ok {
			base.Note = quotaUnsupportedNote(id)
			driverCards[i] = base
			continue
		}
		provider, supported := d.(driver.QuotaProvider)
		if !supported {
			base.Note = quotaUnsupportedNote(id)
			driverCards[i] = base
			continue
		}
		base.Supported = true
		driverCards[i] = base
		pending[i] = struct{}{}
		total++
		go func(index int, id, name string, p driver.QuotaProvider) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			results <- quotaResult{index: index, quota: queryDriverQuota(ctx, id, name, p)}
		}(i, id, name, provider)
	}

	for i, src := range sources {
		total++
		go func(index int, src quotaProviderSource) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			results <- quotaResult{index: len(ids) + index, quota: s.queryQuotaProvider(ctx, src)}
		}(i, src)
	}

	for total > 0 {
		select {
		case res := <-results:
			if res.index < len(ids) {
				driverCards[res.index] = res.quota
				delete(pending, res.index)
			} else {
				providerCards[res.index-len(ids)] = res.quota
				delete(providerPending, res.index-len(ids))
			}
			total--
		case <-ctx.Done():
			for index := range pending {
				driverCards[index].Error = quotaTimeoutError
			}
			for index := range providerPending {
				providerCards[index].Error = quotaTimeoutError
			}
			total = 0
		}
	}

	combined := make([]driver.DriverQuota, 0, len(driverCards)+len(sources))
	combined = append(combined, driverCards...)
	combined = append(combined, providerCards...)
	return omitLinkedUnsupported(combined)
}

// queryDriverQuota converts a driver QuotaProvider response into a card.
func queryDriverQuota(ctx context.Context, id, name string, p driver.QuotaProvider) driver.DriverQuota {
	q, err := p.QueryQuota(ctx)
	result := driver.DriverQuota{DriverID: id, Kind: "driver", Name: name, Supported: true}
	switch {
	case errors.Is(err, driver.ErrUnsupported):
		result.Supported = false
		result.Note = quotaUnsupportedNote(id)
	case err != nil:
		result.Error = err.Error()
	case q == nil:
		result.Error = "empty quota response"
	default:
		result = *q
		if result.DriverID == "" {
			result.DriverID = id
		}
		if result.Kind == "" {
			result.Kind = "driver"
		}
		if result.Name == "" {
			result.Name = name
		}
		result.Supported = true
		if result.FetchedAt == "" {
			result.FetchedAt = time.Now().UTC().Format(time.RFC3339)
		}
	}
	if result.Kind == "" {
		result.Kind = "driver"
	}
	return result
}

// queryQuotaProvider converts an external quota-provider response into a card.
func (s *Server) queryQuotaProvider(ctx context.Context, src quotaProviderSource) driver.DriverQuota {
	base := driver.DriverQuota{
		DriverID:      src.ID(),
		Kind:          "provider",
		Name:          src.Name(),
		LinkedDrivers: src.LinkedDrivers(),
		Supported:     true,
	}
	q, err := src.Query(ctx)
	switch {
	case err != nil:
		base.Error = err.Error()
		return base
	case q == nil:
		base.Error = "empty quota response"
		return base
	}
	out := *q
	if out.DriverID == "" {
		out.DriverID = src.ID()
	}
	if out.Kind == "" {
		out.Kind = "provider"
	}
	if out.Name == "" {
		out.Name = src.Name()
	}
	if len(out.LinkedDrivers) == 0 {
		out.LinkedDrivers = src.LinkedDrivers()
	}
	out.Supported = true
	if out.FetchedAt == "" {
		out.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return out
}

// omitLinkedUnsupported removes empty unsupported driver cards (e.g. Codex)
// when a provider card already represents those drivers.
func omitLinkedUnsupported(cards []driver.DriverQuota) []driver.DriverQuota {
	linked := make(map[string]bool)
	for _, q := range cards {
		if q.Kind != "provider" {
			continue
		}
		for _, id := range q.LinkedDrivers {
			linked[strings.ToLower(strings.TrimSpace(id))] = true
		}
	}
	if len(linked) == 0 {
		return cards
	}
	out := make([]driver.DriverQuota, 0, len(cards))
	for _, q := range cards {
		if q.Kind != "provider" && !q.Supported && linked[strings.ToLower(q.DriverID)] {
			continue
		}
		out = append(out, q)
	}
	return out
}

func (s *Server) placeholderQuotas(note string) []driver.DriverQuota {
	ids := s.registry.IDs()
	out := make([]driver.DriverQuota, 0, len(ids))
	for _, id := range ids {
		d, ok := s.registry.Get(id)
		// Avoid probing driver binaries on the hot cached path: known ids get
		// a constant display name, unknown ids fall back to their id.
		name := quotaDisplayName(id, "")
		q := driver.DriverQuota{DriverID: id, Kind: "driver", Name: name, Supported: false}
		if ok {
			if _, supported := d.(driver.QuotaProvider); supported {
				q.Supported = true
				q.Note = note
			} else {
				q.Note = quotaUnsupportedNote(id)
			}
		} else {
			q.Note = quotaUnsupportedNote(id)
		}
		out = append(out, q)
	}
	for _, src := range s.quotaProviderSources() {
		out = append(out, driver.DriverQuota{
			DriverID:      src.ID(),
			Kind:          "provider",
			Name:          src.Name(),
			LinkedDrivers: src.LinkedDrivers(),
			Supported:     true,
			Note:          note,
		})
	}
	out = omitLinkedUnsupported(out)
	if out == nil {
		out = []driver.DriverQuota{}
	}
	return out
}

func quotaDisplayName(id, fallback string) string {
	switch strings.ToLower(id) {
	case "agy":
		return "Antigravity"
	case "qoder":
		return "Qoder CLI"
	case "codex":
		return "Codex CLI"
	}
	if strings.TrimSpace(fallback) != "" {
		return fallback
	}
	return id
}

func quotaUnsupportedNote(id string) string {
	if strings.EqualFold(id, "codex") {
		return "Codex CLI 暂未提供余量查询接口"
	}
	return "该 Agent 暂未提供余量查询接口"
}

func cloneQuotas(in []driver.DriverQuota) []driver.DriverQuota {
	if in == nil {
		return nil
	}
	out := make([]driver.DriverQuota, len(in))
	for i, q := range in {
		out[i] = q
		if q.Buckets != nil {
			out[i].Buckets = append([]driver.QuotaBucket(nil), q.Buckets...)
		}
		if q.ExtraBuckets != nil {
			out[i].ExtraBuckets = append([]driver.QuotaBucket(nil), q.ExtraBuckets...)
		}
		if q.LinkedDrivers != nil {
			out[i].LinkedDrivers = append([]string(nil), q.LinkedDrivers...)
		}
	}
	return out
}

func (s *Server) buildUsageResponse(ctx context.Context, quotas []driver.DriverQuota, pending bool) (usageResponse, error) {
	rows, err := s.store.ListUsageEvents(ctx)
	if err != nil {
		return usageResponse{}, err
	}
	now := time.Now()
	if quotas == nil {
		quotas = []driver.DriverQuota{}
	}
	return usageResponse{
		GeneratedAt:  now.UTC().Format(time.RFC3339),
		QuotaPending: pending,
		Quotas:       quotas,
		Ranges:       buildUsageRanges(rows, now),
		Daily:        buildDailySeries(rows, now),
	}, nil
}

func buildUsageRanges(rows []store.UsageEventRow, now time.Time) map[string]usageRange {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	weekStart := today.AddDate(0, 0, -6)
	specs := []struct {
		key   string
		start time.Time
		all   bool
	}{
		{key: "today", start: today},
		{key: "7d", start: weekStart},
		{key: "all", all: true},
	}
	out := make(map[string]usageRange, len(specs))
	for _, spec := range specs {
		out[spec.key] = aggregateUsage(rows, spec.start, spec.all)
	}
	return out
}

func aggregateUsage(rows []store.UsageEventRow, start time.Time, all bool) usageRange {
	totals := usageTotals{}
	sessions := make(map[string]struct{})
	drivers := make(map[string]*usageDriver)
	sessionRows := make(map[string]*usageSession)
	lastAt := make(map[string]time.Time)

	for _, row := range rows {
		if !all && row.CreatedAt.Before(start) {
			continue
		}
		counts := parseUsageTokens(row.Payload)
		totals.Turns++
		totals.TotalTokens += counts.total
		totals.InputTokens += counts.input
		totals.OutputTokens += counts.output
		totals.CachedTokens += counts.cached
		totals.ThoughtTokens += counts.thought
		sessions[row.SessionID] = struct{}{}

		d := drivers[row.DriverID]
		if d == nil {
			d = &usageDriver{DriverID: row.DriverID, Name: strings.ToUpper(row.DriverID)}
			drivers[row.DriverID] = d
		}
		d.Turns++
		d.TotalTokens += counts.total
		d.InputTokens += counts.input
		d.OutputTokens += counts.output
		d.CachedTokens += counts.cached
		d.Sessions++

		sess := sessionRows[row.SessionID]
		if sess == nil {
			sess = &usageSession{SessionID: row.SessionID, Title: row.Title, DriverID: row.DriverID}
			sessionRows[row.SessionID] = sess
		}
		sess.Turns++
		sess.TotalTokens += counts.total
		if row.CreatedAt.After(lastAt[row.SessionID]) {
			lastAt[row.SessionID] = row.CreatedAt
			sess.LastAt = row.CreatedAt.UTC().Format(time.RFC3339)
		}
	}

	totals.Sessions = len(sessions)
	totals.CacheHitRate = cacheHitRate(totals.CachedTokens, totals.InputTokens)

	byDriver := make([]usageDriver, 0, len(drivers))
	for _, d := range drivers {
		// d.Sessions was incremented per turn above; replace it with the
		// distinct session count for this range.
		distinct := make(map[string]struct{})
		for _, row := range rows {
			if !all && row.CreatedAt.Before(start) {
				continue
			}
			if row.DriverID == d.DriverID {
				distinct[row.SessionID] = struct{}{}
			}
		}
		d.Sessions = len(distinct)
		d.CacheHitRate = cacheHitRate(d.CachedTokens, d.InputTokens)
		byDriver = append(byDriver, *d)
	}
	sort.Slice(byDriver, func(i, j int) bool {
		if byDriver[i].TotalTokens == byDriver[j].TotalTokens {
			return byDriver[i].DriverID < byDriver[j].DriverID
		}
		return byDriver[i].TotalTokens > byDriver[j].TotalTokens
	})

	top := make([]usageSession, 0, len(sessionRows))
	for _, sess := range sessionRows {
		top = append(top, *sess)
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].TotalTokens == top[j].TotalTokens {
			if top[i].LastAt == top[j].LastAt {
				return top[i].SessionID < top[j].SessionID
			}
			return top[i].LastAt > top[j].LastAt
		}
		return top[i].TotalTokens > top[j].TotalTokens
	})
	if len(top) > usageTopSessionSize {
		top = top[:usageTopSessionSize]
	}

	return usageRange{Totals: totals, ByDriver: byDriver, TopSessions: top}
}

func buildDailySeries(rows []store.UsageEventRow, now time.Time) []usageDailyPoint {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	start := today.AddDate(0, 0, -6)
	days := make([]usageDailyPoint, 7)
	index := make(map[string]int, 7)
	for i := 0; i < 7; i++ {
		day := start.AddDate(0, 0, i)
		days[i].Date = day.Format("2006-01-02")
		index[days[i].Date] = i
	}
	for _, row := range rows {
		key := row.CreatedAt.In(now.Location()).Format("2006-01-02")
		i, ok := index[key]
		if !ok {
			continue
		}
		counts := parseUsageTokens(row.Payload)
		days[i].Turns++
		days[i].TotalTokens += counts.total
	}
	return days
}

type usageTokenCounts struct {
	input   int64
	output  int64
	cached  int64
	thought int64
	total   int64
}

// parseUsageTokens understands both camelCase gateway/ACP usage payloads and
// snake_case Codex payloads. totalTokens falls back to input+output when the
// source omits it.
func parseUsageTokens(payload json.RawMessage) usageTokenCounts {
	var raw map[string]any
	if len(payload) == 0 || json.Unmarshal(payload, &raw) != nil {
		return usageTokenCounts{}
	}
	usage := raw
	if nested, ok := raw["usage"].(map[string]any); ok {
		usage = nested
	}
	counts := usageTokenCounts{
		input:   pickToken(usage, "inputTokens", "input_tokens"),
		output:  pickToken(usage, "outputTokens", "output_tokens"),
		cached:  pickToken(usage, "cachedReadTokens", "cached_input_tokens", "cacheReadTokens", "cache_read_tokens"),
		thought: pickToken(usage, "thoughtTokens", "reasoning_output_tokens", "thinkingTokens", "thinking_tokens"),
		total:   pickToken(usage, "totalTokens", "total_tokens"),
	}
	if counts.total == 0 {
		counts.total = counts.input + counts.output
	}
	return counts
}

func pickToken(values map[string]any, keys ...string) int64 {
	for _, key := range keys {
		value, ok := values[key]
		if !ok || value == nil {
			continue
		}
		switch n := value.(type) {
		case float64:
			return int64(n)
		case float32:
			return int64(n)
		case int:
			return int64(n)
		case int64:
			return n
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i
			}
			if f, err := n.Float64(); err == nil {
				return int64(f)
			}
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
				return int64(f)
			}
		}
	}
	return 0
}

func cacheHitRate(cached, input int64) float64 {
	denominator := input + cached
	if denominator <= 0 {
		return 0
	}
	return float64(cached) / float64(denominator)
}
