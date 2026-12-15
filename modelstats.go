package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// -----------------------------------------------------------------------------
// 模型级统计（/v1/models 附表）
//
// 记录每个模型被请求的次数、成功/失败、上游 usage token 累计、首字响应时间（TTFT）、平均耗时、
// 最近请求时间、最近状态，以及该模型当前可服务账号数。
// 统计只服务于 monitor 展示，不参与调度决策。
// -----------------------------------------------------------------------------

// statsWindow 是"平均首字 / 平均总耗时"的滚动统计窗口。
const statsWindow = 5 * time.Hour

// hourlyBucket 保存某个整点小时内累计的 TTFT / 耗时样本。
type hourlyBucket struct {
	Hour           int64 // 该小时起点（Unix 秒）
	TTFTSum        time.Duration
	TTFTSamples    int64
	LatencySum     time.Duration
	LatencySamples int64
}

type modelStat struct {
	Requests      int64
	Success       int64
	Failed        int64
	Tokens        int64 // 上游 usage 累计的 total_tokens（无 usage 的请求不计入）
	LastRequestAt time.Time
	LastStatus    string
	// 最近 statsWindow 内按小时分桶的延迟样本（自动淘汰过期桶）。
	Buckets []hourlyBucket
	// 站点维度的免费/收费观测：同一个模型名在 cn 与 intl 可能一个免费一个收费。
	CNFreeSeen   bool
	CNPaidSeen   bool
	IntlFreeSeen bool
	IntlPaidSeen bool
}

var (
	modelStatsMu sync.Mutex
	modelStats   = map[string]*modelStat{}
)

func hourStart(t time.Time) int64 {
	return t.Truncate(time.Hour).Unix()
}

// bucketLocked 返回当前小时的桶，并淘汰窗口外的旧桶。
func (st *modelStat) bucketLocked(now time.Time) *hourlyBucket {
	cur := hourStart(now)
	// 淘汰超出窗口的桶
	kept := st.Buckets[:0]
	for _, b := range st.Buckets {
		if now.Unix()-b.Hour < int64(statsWindow/time.Second) {
			kept = append(kept, b)
		}
	}
	st.Buckets = kept
	for i := range st.Buckets {
		if st.Buckets[i].Hour == cur {
			return &st.Buckets[i]
		}
	}
	st.Buckets = append(st.Buckets, hourlyBucket{Hour: cur})
	return &st.Buckets[len(st.Buckets)-1]
}

// windowAveragesLocked 汇总窗口内的平均首字与平均总耗时。
func (st *modelStat) windowAveragesLocked(now time.Time) (ttft time.Duration, hasTTFT bool, latency time.Duration, hasLatency bool) {
	var tSum, lSum time.Duration
	var tN, lN int64
	cutoff := now.Unix() - int64(statsWindow/time.Second)
	for _, b := range st.Buckets {
		if b.Hour < cutoff {
			continue
		}
		tSum += b.TTFTSum
		tN += b.TTFTSamples
		lSum += b.LatencySum
		lN += b.LatencySamples
	}
	if tN > 0 {
		ttft, hasTTFT = tSum/time.Duration(tN), true
	}
	if lN > 0 {
		latency, hasLatency = lSum/time.Duration(lN), true
	}
	return
}

func modelStatLocked(model string) *modelStat {
	model = normalizeModelName(model)
	if model == "" {
		model = "(默认)"
	}
	stat := modelStats[model]
	if stat == nil {
		stat = &modelStat{}
		modelStats[model] = stat
	}
	return stat
}

func recordModelRequest(model string) {
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	stat.Requests++
	stat.LastRequestAt = time.Now()
	modelStatsMu.Unlock()
}

func recordModelSuccess(model string) {
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	stat.Success++
	stat.LastStatus = "成功"
	modelStatsMu.Unlock()
}

func recordModelFailure(model, reason string) {
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	stat.Failed++
	stat.LastStatus = "失败:" + reason
	modelStatsMu.Unlock()
}

func recordModelTTFT(model string, d time.Duration) {
	if d <= 0 {
		return
	}
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	stat.bucketLocked(time.Now()).TTFTSum += d
	stat.bucketLocked(time.Now()).TTFTSamples++
	modelStatsMu.Unlock()
}

func recordModelLatency(model string, d time.Duration) {
	if d <= 0 {
		return
	}
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	b := stat.bucketLocked(time.Now())
	b.LatencySum += d
	b.LatencySamples++
	modelStatsMu.Unlock()
}

// recordModelTokens 把一次成功响应的上游 usage token 数累加到该模型。
// 优先 usage.total_tokens；没有则用 prompt_tokens + completion_tokens。
// 上游没给 usage 时不估算，避免把猜的数字写进表里。
func recordModelTokens(model string, usage map[string]any, reqID uint64) {
	direct, hasDirect := usageNumber(usage, "total_tokens")
	prompt, hasPrompt := usageNumber(usage, "prompt_tokens")
	completion, hasCompletion := usageNumber(usage, "completion_tokens")
	n, ok := usageTotalTokens(usage)
	if !ok || n <= 0 {
		log.Printf("[模型Token累计] requestId=%d 模型=%s 结果=跳过 原因=上游usage无有效token 有total=%v 有prompt=%v 有completion=%v 业务影响=本次不计入总消耗",
			reqID, normalizeModelName(model), hasDirect, hasPrompt, hasCompletion)
		return
	}
	source := "usage.total_tokens"
	if !hasDirect {
		source = fmt.Sprintf("prompt_tokens(%d)+completion_tokens(%d)", prompt, completion)
	}
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	before := stat.Tokens
	stat.Tokens += n
	after := stat.Tokens
	modelStatsMu.Unlock()
	log.Printf("[模型Token累计] requestId=%d 模型=%s 来源=%s 本次token=%d 累计前=%d 累计后=%d 展示=%s 说明=已按上游usage计入总消耗",
		reqID, normalizeModelName(model), source, n, before, after, formatTokensM(after))
	if hasDirect && (hasPrompt || hasCompletion) && direct != prompt+completion {
		log.Printf("[模型Token累计] requestId=%d 模型=%s 分支=total与分项不一致 判断结果=仍采用total_tokens 原因=上游同时给了total和分项但不相等 total=%d prompt=%d completion=%d 合计=%d",
			reqID, normalizeModelName(model), direct, prompt, completion, prompt+completion)
	}
}

// recordModelCostClass 记录一次免费/收费观测，按站点分别累计。
func recordModelCostClass(model, edition string, free bool) {
	modelStatsMu.Lock()
	stat := modelStatLocked(model)
	if edition == "intl" {
		if free {
			stat.IntlFreeSeen = true
		} else {
			stat.IntlPaidSeen = true
		}
	} else {
		if free {
			stat.CNFreeSeen = true
		} else {
			stat.CNPaidSeen = true
		}
	}
	modelStatsMu.Unlock()
}

// TTFT v2：网关请求入口 → 首个有效内容/推理/工具调用增量被解析。
// 按 dsh 的 token-delta 规则，不计角色/心跳/usage/finish等控制帧。
const ttftMetric = "first_token_v2"

type ttftReader struct {
	r        io.Reader
	start    time.Time
	once     sync.Once
	d        time.Duration
	complete bool
}

func newTTFTReader(r io.Reader, start time.Time) *ttftReader {
	reader := &ttftReader{r: r, start: start}
	// 实验恢复可能已解析并暂存首段；沿用实际观测时间，不把释放缓存当成首Token。
	if observed, ok := r.(interface{ observedFirstToken() time.Duration }); ok {
		if duration := observed.observedFirstToken(); duration > 0 {
			reader.once.Do(func() { reader.d = duration })
		}
	}
	return reader
}

func (t *ttftReader) Read(p []byte) (int, error) {
	return t.r.Read(p) // 原始字节不代表Token，禁止在这里计时。
}

func (t *ttftReader) duration() time.Duration { return t.d }

func (t *ttftReader) text() string {
	if t.d <= 0 {
		return "未知（无有效Token）"
	}
	return t.d.String()
}

func hasFirstTokenDelta(chunk map[string]any) bool {
	choices, _ := chunk["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		for _, field := range []string{"content", "reasoning_content", "reasoning"} {
			// 与dsh相同：空字符串不算，但非空空白字符串是有效增量。
			if text, ok := delta[field].(string); ok && text != "" {
				return true
			}
		}
		calls, _ := delta["tool_calls"].([]any)
		if legacy, ok := delta["function_call"].(map[string]any); ok {
			calls = append(calls, map[string]any{"function": legacy})
		}
		for _, rawCall := range calls {
			call, _ := rawCall.(map[string]any)
			fn, _ := call["function"].(map[string]any)
			if _, named := fn["name"].(string); named {
				return true
			}
			if args, ok := fn["arguments"].(string); ok && args != "" {
				return true
			}
		}
	}
	return false
}

func observeFirstToken(reader io.Reader, chunk map[string]any) {
	if t, ok := reader.(*ttftReader); ok && hasFirstTokenDelta(chunk) {
		t.once.Do(func() { t.d = time.Since(t.start) })
	}
}

func completeTokenStream(reader io.Reader, complete bool) {
	if t, ok := reader.(*ttftReader); ok {
		t.complete = complete
	}
}

// 三种协议、流式/非流式统一结算。完整性只由上游流本身决定：
// 读取出错或没有结束原因都不计；已确认完整结束后，客户端收到 [DONE] 就断开连接属于正常行为，
// 不得因为事后看到请求 Context 已取消而追溯抹掉首 Token 样本。
func finishFirstToken(r *http.Request, model string, reqID uint64, body *ttftReader) {
	complete := body.complete
	known := complete && body.duration() > 0
	if known {
		recordModelTTFT(model, body.duration())
	}
	if p := statsAttemptFor(r); p != nil {
		p.ttft = nil
		if known {
			v := durationMilliseconds(body.duration())
			p.ttft = &v
		}
	}
	log.Printf("[首Token统计] traceId=%s requestId=%d 模型=%s 口径=%s 完整=%t 有样本=%t 耗时=%s 起点=网关请求入口 终点=有效文本/推理/工具增量 说明=完整性只看上游流是否正常结束；已完整结束后客户端断开不抹除样本；不计心跳或角色声明，不记录正文",
		debugTraceID(r), reqID, model, ttftMetric, complete, known, body.text())
}

// modelStatusFromError 从错误响应中提取简短状态标签（业务码优先，其次 HTTP 状态码）。
func modelStatusFromError(statusCode int, body string) string {
	if code := extractBusinessCode(body); code != "" {
		return code
	}
	if statusCode > 0 {
		return strconv.Itoa(statusCode)
	}
	return "error"
}

// extractBusinessCode 从响应体提取 "code":NNNN 形式的业务码。
func extractBusinessCode(body string) string {
	const marker = `"code":`
	idx := strings.Index(body, marker)
	if idx < 0 {
		return ""
	}
	rest := body[idx+len(marker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return ""
	}
	return rest[:end]
}

// modelStatSnapshot 是写入状态快照的单个模型统计。
type modelStatSnapshot struct {
	ID             string `json:"id"`
	Enabled        *bool  `json:"enabled,omitempty"`
	PolicyReason   string `json:"policyReason,omitempty"`
	Source         string `json:"source,omitempty"`
	CNFree         string `json:"cnFree,omitempty"`         // 国内站：是 | 否 | 混合 | -
	IntlFree       string `json:"intlFree,omitempty"`       // 国际站：是 | 否 | 混合 | -
	CNMultiplier   string `json:"cnMultiplier,omitempty"`   // 国内站倍率展示值，如 0.29x / 0.00x / -
	IntlMultiplier string `json:"intlMultiplier,omitempty"` // 国际站倍率展示值
	// AvailableAccounts 为两个站点合计的可服务账号数（已按模型账号黑白名单过滤）。
	AvailableAccounts int    `json:"availableAccounts"`
	Requests          int64  `json:"requests,omitempty"`
	Success           int64  `json:"success,omitempty"`
	Failed            int64  `json:"failed,omitempty"`
	Tokens            int64  `json:"tokens,omitempty"`
	AvgTTFTMs         int64  `json:"avgTtftMs,omitempty"`
	HasTTFT           bool   `json:"hasTtft,omitempty"`
	TTFTMetric        string `json:"ttftMetric,omitempty"`
	AvgLatencyMs      int64  `json:"avgLatencyMs,omitempty"`
	HasLatency        bool   `json:"hasLatency,omitempty"`
	LastRequestAt     int64  `json:"lastRequestAt,omitempty"`
	LastStatus        string `json:"lastStatus,omitempty"`
}

// modelServableLocked 只读判断账号当前能否服务该模型（不改变任何状态）。
// 与 nextAccountForModel 的可用性规则保持一致。
func modelServableLocked(acc *Account, model string, now time.Time) bool {
	if acc.Disabled || acc.CooldownUntil.After(now) {
		return false
	}
	state := acc.ModelStates[normalizeModelName(model)]
	if state == nil {
		if acc.QuotaExhausted {
			return true // 未知模型允许一次受控探测
		}
		return true
	}
	if state.CooldownUntil.After(now) || state.QuotaBlocked {
		return false
	}
	if !acc.QuotaExhausted {
		return true
	}
	switch state.CostClass {
	case modelCostFree:
		return true
	case modelCostPaid:
		return false
	default:
		return !now.Before(state.NextProbeAt)
	}
}

// modelSourceFromSnapshots 从模型统计行中取出目录来源版本（用于 monitor 标题）。
func modelSourceFromSnapshots(rows []modelStatSnapshot) string {
	for _, row := range rows {
		if row.Source != "" {
			return row.Source
		}
	}
	return ""
}

func freeLabel(freeSeen, paidSeen bool) string {
	switch {
	case freeSeen && paidSeen:
		return "混合"
	case freeSeen:
		return "是"
	case paidSeen:
		return "否"
	default:
		return "-"
	}
}

// freeModelDisplayCounts 只复用模型统计表最终显示的站点倍率。
// 不能用这个展示数量补写账号实测账本，或判断账号能否请求某个模型。
func freeModelDisplayCounts(rows []modelStatSnapshot) (cn, intl int) {
	for _, row := range rows {
		if row.CNMultiplier == "0.00x" {
			cn++
		}
		if row.IntlMultiplier == "0.00x" {
			intl++
		}
	}
	return cn, intl
}

// 调用方持有 accountMu，仅在展示数量发生变化时记录，避免每 3 秒重复刷日志。
var lastFreeModelDisplay struct {
	initialized bool
	cn, intl    int
}

// buildModelStatSnapshots 汇总「官方/静态模型目录 ∪ 有统计的模型」的统计行。
func buildModelStatSnapshots(now time.Time, accs []*Account) []modelStatSnapshot {
	return buildModelRows(now, accs, false)
}

func buildAllModelStatSnapshots(now time.Time, accs []*Account) []modelStatSnapshot {
	return buildModelRows(now, accs, true)
}

func buildModelRows(now time.Time, accs []*Account, includeDisabled bool) []modelStatSnapshot {
	ids, source := collectModelIDs(includeDisabled)
	if includeDisabled {
		var configured []string
		modelFilterMu.RLock()
		for id := range currentFilter.blocklist {
			configured = append(configured, id)
		}
		for id := range currentFilter.allowlist {
			configured = append(configured, id)
		}
		modelFilterMu.RUnlock()
		sort.Strings(configured)
		ids = append(ids, configured...)
	}
	seen := make(map[string]bool, len(ids))
	rows := make([]modelStatSnapshot, 0, len(ids))

	modelStatsMu.Lock()
	defer modelStatsMu.Unlock()

	appendRow := func(id string) {
		id = normalizeModelName(id)
		if id == "" || seen[id] {
			return
		}
		// 被配置禁用的模型在统计附表中直接隐藏（即使历史上有过请求）。
		disabled, reason := modelDisabled(id)
		if disabled && !includeDisabled {
			return
		}
		seen[id] = true
		row := modelStatSnapshot{ID: id, Source: source}
		enabled := !disabled
		row.Enabled, row.PolicyReason = &enabled, reason
		// 免费/收费按站点分别聚合：同一模型名在 cn 与 intl 结论可能不同，
		// 若混在一起会显示成无意义的“混合”。
		var cnFree, cnPaid, intlFree, intlPaid bool
		for _, acc := range accs {
			allowed, _ := modelAccountAllowed(id, acc, accs)
			if !disabled && allowed && modelServableLocked(acc, id, now) {
				row.AvailableAccounts++
			}
			state := acc.ModelStates[id]
			if state == nil {
				continue
			}
			isIntl := acc.Profile().Key == "intl"
			switch state.CostClass {
			case modelCostFree:
				if isIntl {
					intlFree = true
				} else {
					cnFree = true
				}
			case modelCostPaid:
				if isIntl {
					intlPaid = true
				} else {
					cnPaid = true
				}
			}
		}
		if stat := modelStats[id]; stat != nil {
			row.Requests = stat.Requests
			row.Success = stat.Success
			row.Failed = stat.Failed
			row.Tokens = stat.Tokens
			cnFree = cnFree || stat.CNFreeSeen
			cnPaid = cnPaid || stat.CNPaidSeen
			intlFree = intlFree || stat.IntlFreeSeen
			intlPaid = intlPaid || stat.IntlPaidSeen
			row.LastStatus = stat.LastStatus
			row.LastRequestAt = unixOrZero(stat.LastRequestAt)
			// 平均值按最近 statsWindow（5 小时）滚动窗口计算。
			if ttft, okT, latency, okL := stat.windowAveragesLocked(now); true {
				if okT {
					row.AvgTTFTMs = ttft.Milliseconds()
					row.HasTTFT = true
					row.TTFTMetric = ttftMetric
				}
				if okL {
					row.AvgLatencyMs = latency.Milliseconds()
					row.HasLatency = true
				}
			}
		}
		row.CNFree = freeLabel(cnFree, cnPaid)
		row.IntlFree = freeLabel(intlFree, intlPaid)
		row.CNMultiplier = modelDisplayMultiplier("cn", id, row.CNFree)
		row.IntlMultiplier = modelDisplayMultiplier("intl", id, row.IntlFree)
		rows = append(rows, row)
	}

	for _, id := range ids {
		appendRow(id)
	}
	for _, id := range modelAccountRuleIDs() {
		appendRow(id)
	}
	history := make([]string, 0, len(modelStats))
	for id := range modelStats {
		history = append(history, id)
	}
	sort.Strings(history)
	for _, id := range history {
		appendRow(id)
	}
	return rows
}

func formatMilliseconds(ms int64, has bool) string {
	if !has {
		return "-"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return fmt.Sprintf("%.1fs", float64(ms)/1000)
}

// formatTokensM 把 token 数格式化为百万单位，供模型统计表展示。
func formatTokensM(n int64) string {
	if n <= 0 {
		return "0.00M"
	}
	m := float64(n) / 1_000_000
	if m < 0.01 {
		return fmt.Sprintf("%.4fM", m)
	}
	return fmt.Sprintf("%.2fM", m)
}

// renderModelTable 渲染 /v1/models 统计附表。
func renderModelTable(rows []modelStatSnapshot) string {
	widths := []int{26, 16, 16, 8, 8, 19, 15, 10}
	headers := []string{"模型", "国内倍率", "国际倍率", "可用账号", "请求", "平均首Token(5h)", "平均总耗时(5h)", "总Token(M)"}
	border := func() string {
		var b strings.Builder
		b.WriteByte('+')
		for _, width := range widths {
			b.WriteString(strings.Repeat("-", width+2))
			b.WriteByte('+')
		}
		return b.String()
	}
	row := func(cells []string) string {
		var b strings.Builder
		b.WriteByte('|')
		for i, cell := range cells {
			b.WriteByte(' ')
			b.WriteString(fitCell(cell, widths[i]))
			b.WriteString(" |")
		}
		return b.String()
	}

	var b strings.Builder
	b.WriteString(border() + "\n")
	b.WriteString(row(headers) + "\n")
	b.WriteString(border() + "\n")
	for _, r := range rows {
		cnMult := r.CNMultiplier
		if cnMult == "" {
			cnMult = "-"
		}
		intlMult := r.IntlMultiplier
		if intlMult == "" {
			intlMult = "-"
		}
		b.WriteString(row([]string{
			r.ID, cnMult, intlMult, strconv.Itoa(r.AvailableAccounts),
			strconv.FormatInt(r.Requests, 10),
			formatMilliseconds(r.AvgTTFTMs, r.HasTTFT && r.TTFTMetric == ttftMetric),
			formatMilliseconds(r.AvgLatencyMs, r.HasLatency),
			formatTokensM(r.Tokens),
		}) + "\n")
	}
	b.WriteString(border())
	return b.String()
}

// modelRequestCount 返回某模型的客户端请求次数（用于判断是否值得做价格探测）。
func modelRequestCount(model string) int64 {
	modelStatsMu.Lock()
	defer modelStatsMu.Unlock()
	if stat := modelStats[normalizeModelName(model)]; stat != nil {
		return stat.Requests
	}
	return 0
}
