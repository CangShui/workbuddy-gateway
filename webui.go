package main

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// WebUI 是独立端口的管理台：鉴权设置、账号/模型开关允许受控写入配置。
// 开关通过配置名单影响调度，不删除凭据、不改变历史统计；凭据令牌一律脱敏。
//
//go:embed web/index.html web/app.js web/style.css
var webFS embed.FS

const (
	webUIPrefix      = "/ui"
	webUIPrefixSlash = "/ui/"
)

// webuiEnabled 返回当前进程是否启用管理台。
func webuiEnabled() bool { return cfg.WebUI }

// 管理 Key 可在首次本机访问时初始化，不能再强制开启模型 API 鉴权。
func webUIPreflightError() error {
	if cfg.WebUI && cfg.Port == cfg.WebPort {
		return errors.New("API 与 Web 端口不能相同")
	}
	return nil
}

// webUIIsExemptPath 判断该路径是否属于「无数据的静态外壳」，可免 API 密钥访问。
// 只有 /ui 与 /ui/ 下的静态资源免鉴权；/admin/api/* 一律需要密钥。
func webUIIsExemptPath(p string) bool {
	if !webuiEnabled() {
		return false
	}
	return p == webUIPrefix || p == webUIPrefixSlash || strings.HasPrefix(p, webUIPrefixSlash)
}

// registerWebUIRoutes 注册静态资源、只读数据与受鉴权保护的配置写入路由。
func registerWebUIRoutes(mux *http.ServeMux) {
	mux.HandleFunc(webUIPrefix, handleWebUIIndex)
	mux.HandleFunc(webUIPrefixSlash, handleWebUIIndex)
	mux.HandleFunc("/admin/api/status", handleWebUIStatus)
	mux.HandleFunc("/admin/api/models", handleWebUIModels)
	mux.HandleFunc("/admin/api/logs", handleWebUILogs)
	mux.HandleFunc("/admin/api/config", handleWebUIConfig)
	mux.HandleFunc("/admin/api/config-edit", handleWebUIConfigEdit)
	mux.HandleFunc("/admin/api/credentials", handleWebUICredentials)
	mux.HandleFunc("/admin/api/setup", handleWebUISetup)
	mux.HandleFunc("/admin/api/settings", handleWebUISettings)
	mux.HandleFunc("/admin/api/api-key-create", handleWebUIAPIKeyCreate)
	mux.HandleFunc("/admin/api/api-key-delete", handleWebUIAPIKeyDelete)
	mux.HandleFunc("/admin/api/api-key-reveal", handleWebUIAPIKeyReveal)
	mux.HandleFunc("/admin/api/client-events", handleWebUIClientEvent)
	mux.HandleFunc("/admin/api/account-toggle", handleWebUIAccountToggle)
	mux.HandleFunc("/admin/api/model-toggle", handleWebUIModelToggle)
	mux.HandleFunc("/admin/api/credential-edit", handleWebUICredentialEdit)
	mux.HandleFunc("/admin/api/log-settings", handleWebUILogSettings)
	mux.HandleFunc("/admin/api/log-cleanup", handleWebUILogCleanup)
	mux.HandleFunc("/admin/api/tasks", handleWebUITasks)
	mux.HandleFunc("/admin/api/rate-detail", handleWebUIRateDetail)
	mux.HandleFunc("/admin/api/stats", handleWebUIStats)
	mux.HandleFunc("/admin/api/account-alerts", handleWebUIAccountAlerts)
	mux.HandleFunc("/admin/api/account-add", handleWebUIAccountAdd)
	mux.HandleFunc("/admin/api/account-cancel", handleWebUIAccountCancel)
	mux.HandleFunc("/admin/api/account-delete", handleWebUIAccountDelete)
	mux.HandleFunc("/admin/api/account-checkin", handleWebUIAccountCheckin)
}

// 只读日志视图，不参与任务调度。
type scheduledTaskEvent struct {
	Task      string `json:"task"`
	Phase     string `json:"phase"`
	Status    string `json:"status,omitempty"`
	Trace     string `json:"trace"`
	PID       int    `json:"pid"`
	At        int64  `json:"at"`
	StartedAt int64  `json:"startedAt,omitempty"`
	NextAt    int64  `json:"nextAt,omitempty"`
	Detail    string `json:"detail,omitempty"`
	File      string `json:"logFile,omitempty"`
}

type scheduledTaskView struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Schedule        string `json:"schedule"`
	Enabled         bool   `json:"enabled"`
	IntervalSeconds int64  `json:"intervalSeconds,omitempty"`
	OneShot         bool   `json:"oneShot,omitempty"`
	LastRunAt       int64  `json:"lastRunAt,omitempty"`
	LastFinishedAt  int64  `json:"lastFinishedAt,omitempty"`
	PreviousProcess bool   `json:"previousProcess,omitempty"`
	NextRunAt       int64  `json:"nextRunAt,omitempty"`
	NextEstimated   bool   `json:"nextEstimated"`
	Status          string `json:"status"`
	Success         *bool  `json:"success"`
	Detail          string `json:"detail,omitempty"`
	LogFile         string `json:"logFile,omitempty"`
	TraceID         string `json:"traceId,omitempty"`
}

var taskLogBootAt = time.Now().UnixMilli()

const taskLogReadBudget int64 = 16 << 20

func taskViewDefinitions() []scheduledTaskView {
	keepaliveEnabled := len(cfg.KeepaliveHours) > 0
	return []scheduledTaskView{
		{ID: "config_reload", Name: "配置热加载", Schedule: "每1秒；高频日志每60秒汇总", Enabled: true, IntervalSeconds: 1},
		{ID: "credential_reload", Name: "凭据文件扫描", Schedule: fmt.Sprintf("每%d秒；高频日志每60秒汇总", cfg.ReloadInterval), Enabled: cfg.ReloadInterval > 0, IntervalSeconds: int64(cfg.ReloadInterval)},
		{ID: "status_snapshot", Name: "状态快照检查", Schedule: "每3秒检查；变化时写入，空闲每60秒写入一次", Enabled: true, IntervalSeconds: int64(statusCheckInterval / time.Second)},
		{ID: "token_check", Name: "令牌有效期检查", Schedule: "每5分钟；临近过期才续期", Enabled: true, IntervalSeconds: 300},
		{ID: "keepalive", Name: "主动续期保活", Schedule: "每日 " + formatKeepaliveHours(cfg.KeepaliveHours) + "（服务器本地时间）", Enabled: keepaliveEnabled},
		{ID: "keepalive_catchup", Name: "启动续期补跑", Schedule: "启动后90秒；只处理久未续期账号", Enabled: keepaliveEnabled, OneShot: true},
		{ID: "quota_scan", Name: "额度及套餐查询", Schedule: "每5分钟；启动/事件可能提前触发", Enabled: true, IntervalSeconds: 300},
		{ID: "daily_checkin", Name: "每日签到", Schedule: "每日上午随机签到，新增个人账号立即尝试", Enabled: true},
		{ID: "model_catalog", Name: "模型目录刷新", Schedule: fmt.Sprintf("每%d分钟；启动/事件可能提前触发", cfg.ModelsRefresh), Enabled: cfg.ModelsRefresh > 0, IntervalSeconds: int64(cfg.ModelsRefresh) * 60},
		{ID: "price_probe", Name: "模型价格探测", Schedule: "仅-allow-price-probes开启；启动后20秒；随后2或30分钟；单模型12小时限制", Enabled: cfg.automaticPriceProbesAllowed()},
		{ID: "log_cleanup", Name: "过期日志清理", Schedule: fmt.Sprintf("每小时；保留%d天，规则变化会提前执行", logRetentionDays.Load()), Enabled: logRetentionDays.Load() > 0, IntervalSeconds: 3600},
	}
}

func aggregateTaskViews(events []scheduledTaskEvent, now time.Time, pid int, bootAt int64, savedKeepalive scheduledTaskEvent) []scheduledTaskView {
	rows := taskViewDefinitions()
	latestAt := now.Add(time.Minute).UnixMilli()
	lastKeepalive := latestKeepaliveResult(events, savedKeepalive, latestAt)
	for i := range rows {
		row := &rows[i]
		row.Status = "unknown"
		var execution, schedule scheduledTaskEvent
		for _, event := range events {
			if event.Task != row.ID || event.PID != pid || event.At < bootAt || event.At > latestAt {
				continue
			}
			if event.Phase == "scheduled" || event.Phase == "disabled" || event.NextAt > 0 {
				if event.At >= schedule.At {
					schedule = event
				}
			}
			if event.Phase != "started" && event.Phase != "completed" {
				continue
			}
			oldStart := execution.StartedAt
			if oldStart == 0 {
				oldStart = execution.At
			}
			newStart := event.StartedAt
			if newStart == 0 {
				newStart = event.At
			}
			// 旧轮次稍后结束不能覆盖已经启动的新轮次。
			if newStart > oldStart || newStart == oldStart && event.At >= execution.At {
				execution = event
			}
		}
		if row.ID == "keepalive" && row.Enabled && lastKeepalive.At > 0 {
			sameRoundCompleted := execution.Phase == "started" && execution.Trace != "" &&
				execution.Trace == lastKeepalive.Trace && lastKeepalive.At >= execution.At
			if execution.At == 0 || sameRoundCompleted || execution.Phase == "completed" && lastKeepalive.At > execution.At {
				execution = lastKeepalive
				row.PreviousProcess = execution.PID != pid || execution.At < bootAt
			}
		}
		if execution.At > 0 {
			row.LastRunAt = execution.StartedAt / 1000
			if row.LastRunAt == 0 {
				row.LastRunAt = execution.At / 1000
			}
			row.Status, row.Detail, row.LogFile, row.TraceID = execution.Status, execution.Detail, execution.File, execution.Trace
			if execution.Phase == "completed" {
				row.LastFinishedAt = execution.At / 1000
			}
			switch row.Status {
			case "success":
				value := true
				row.Success = &value
			case "failed", "partial", "cancelled":
				value := false
				row.Success = &value
			}
		} else if !row.Enabled {
			row.Status = "disabled"
			row.Detail = "当前配置关闭该任务"
		}
		if row.Enabled && schedule.NextAt > 0 && schedule.Phase != "disabled" {
			next := schedule.NextAt
			if row.OneShot && execution.At > 0 {
				next = 0
			} else if next <= now.UnixMilli() && row.IntervalSeconds > 0 {
				step := row.IntervalSeconds * 1000
				next += ((now.UnixMilli()-next)/step + 1) * step
				row.NextEstimated = true
			} else if next <= now.UnixMilli() {
				next = 0
				if row.ID != "keepalive" {
					row.Detail += "；计划时间已过，等待新的调度日志"
				}
			}
			row.NextRunAt = next / 1000
		}
		if row.ID == "keepalive" && row.Enabled && row.NextRunAt == 0 {
			row.NextRunAt = nextKeepaliveTime(now, cfg.KeepaliveHours).Unix()
			row.NextEstimated = true
		}
	}
	return rows
}

// keepaliveHistory 只在缺少结果文件的启动时使用；逐个查阅保留日志，找到最近一次完成即停止。
func readTaskEvents(keepaliveHistory bool) ([]scheduledTaskEvent, int64, bool, error) {
	entries, err := os.ReadDir(logDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "gateway-") && logFilePattern.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	root, err := os.OpenRoot(logDir)
	if err != nil {
		return nil, 0, false, err
	}
	defer root.Close()
	var events []scheduledTaskEvent
	var scanned int64
	truncated := false
	tag := []byte("[定时任务] ")
	var lastKeepalive scheduledTaskEvent
	latestAt := time.Now().Add(time.Minute).UnixMilli()
	for index, name := range names {
		budget := taskLogReadBudget - scanned
		if !keepaliveHistory && budget <= 0 {
			truncated = true
			break
		}
		f, err := root.Open(name)
		if err != nil {
			return nil, scanned, true, err
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			f.Close()
			return nil, scanned, true, errors.New("任务日志不是可读普通文件")
		}
		size := st.Size()
		if !keepaliveHistory {
			size = min(size, budget)
		}
		start := st.Size() - size
		partRead, scanErr := scanLogRangeLines(f, start, size, start > 0, func(line []byte) {
			marker := bytes.Index(line, tag)
			if marker < 0 {
				return
			}
			raw := line[marker+len(tag):]
			if keepaliveHistory && !bytes.Contains(raw, []byte(`"keepalive"`)) {
				return
			}
			var event scheduledTaskEvent
			if json.Unmarshal(raw, &event) != nil || event.Task == "" || event.At <= 0 {
				return
			}
			event.File = name
			if keepaliveHistory {
				if isKeepaliveCompletion(event) && event.At <= latestAt && event.At > lastKeepalive.At {
					lastKeepalive = event
				}
				return
			}
			events = append(events, event)
		})
		f.Close()
		if scanErr != nil {
			return nil, scanned, true, scanErr
		}
		scanned += partRead
		if keepaliveHistory {
			if lastKeepalive.At > 0 {
				return []scheduledTaskEvent{lastKeepalive}, scanned, false, nil
			}
			continue
		}
		if start > 0 {
			truncated = true
		}
		if scanned >= taskLogReadBudget && index < len(names)-1 {
			truncated = true
		}
	}
	return events, scanned, truncated, nil
}

// scanLogRangeLines 以固定缓冲顺序扫描文件尾部区间，避免一次性分配 16 MiB 缓冲和整块 bytes.Split 切片。
// skipPartialFirst 为 true 时丢弃截断处的首个不完整行，与原整块读取语义完全一致。
func scanLogRangeLines(f *os.File, start, size int64, skipPartialFirst bool, visit func([]byte)) (int64, error) {
	if size <= 0 {
		return 0, nil
	}
	sr := io.NewSectionReader(f, start, size)
	br := bufio.NewReaderSize(sr, 64<<10)
	var total int64
	if skipPartialFirst {
		skipped, err := br.ReadBytes('\n')
		total += int64(len(skipped))
		if err != nil {
			if errors.Is(err, io.EOF) {
				if total != size {
					return total, errors.New("日志读取期间被截断，请重试")
				}
				return total, nil
			}
			return total, err
		}
	}
	var longLine []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 || isPrefix {
			if isPrefix || len(longLine) > 0 {
				longLine = append(longLine, frag...)
			}
		}
		if !isPrefix && (len(frag) > 0 || len(longLine) > 0 || err == nil) {
			line := frag
			if len(longLine) > 0 {
				line = longLine
			}
			total += int64(len(line))
			if err == nil {
				total++ // '\n'（若为 CRLF 则在下方修正字节数检查）
			}
			if len(line) > 0 {
				visit(line)
			}
			longLine = longLine[:0]
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return total, err
		}
	}
	// SectionReader 精确限制了最多读取 size 字节；用 Seek 当前偏移校验文件在读取期间未被并发截断。
	readBytes, seekErr := sr.Seek(0, io.SeekCurrent)
	if seekErr != nil {
		return total, seekErr
	}
	if readBytes != size {
		return readBytes, errors.New("日志读取期间被截断，请重试")
	}
	return readBytes, nil
}

// -----------------------------------------------------------------------------
// 倍率来源（只读日志视图）
//
// 与定时任务页同源：不新增调度器、状态文件或账本，全部从现有普通日志解析。
// 日志里没有任何记录的模型，页面直接显示「没有日志」，不猜测来源。
// -----------------------------------------------------------------------------

type rateLogRecord struct {
	Site      string `json:"site"`
	Model     string `json:"model"`
	Source    string `json:"source"`
	Explain   string `json:"explain"`
	UpdatedAt int64  `json:"updatedAt"`
	Value     string `json:"value"`
	Detail    string `json:"detail"`
	Unknown   bool   `json:"unknown"`
	Priority  int    `json:"priority"`
	LogFile   string `json:"logFile"`
	LogLine   string `json:"logLine"`
}

// 优先级与 modelDisplayMultiplier 的取值顺序一致，保证「感叹号」解释的是控制台真正显示的那个值。
const (
	ratePriorityLearnedFree = 1
	ratePriorityLearnedPaid = 1
	ratePriorityProbeFree   = 2
	ratePriorityProbePaid   = 3
	ratePriorityPromoStale  = 4
	ratePriorityOfficial    = 6
	// 正常请求实测的免费/收费结论都优先于缓存探测；二者同级时按更新时间取较新的一条。
)

var (
	rateOfficialRe   = regexp.MustCompile(`\[Models\] 官方倍率 站点=(\S+) 模型=(\S+) 原始credits="([^"]*)" 生效倍率=(\S+) 有倍率=(\S+) 促销="([^"]*)" 促销截止="([^"]*)" 促销已过期=(\S+) 来源=(\S+) 刷新时间=(\S+)`)
	rateProbeCacheRe = regexp.MustCompile(`\[ModelPrice\] 载入缓存结论 站点=(\S+) 模型=(\S+) 判定=(\S+) credit=(\S+) tokens=(\d+) 探测时间=(\S+) 说明=(.*?) 来源=缓存文件`)
	rateProbeLiveRe  = regexp.MustCompile(`\[ModelPrice\] 站点=(\S+) 账号=(\S+) 模型=(\S+) -> verdict=(\S+) credit=(\S+) tokens=(\d+) \((.*)\)\s*$`)
	rateLearnedRe    = regexp.MustCompile(`\[ModelCost\] requestId=\d+ 账号 (\S+) 站点=(\S+) 模型 (\S+) 实测 usage\.credit=(\S+?)，已学习为(免费|收费)模型`)
	rateProbeModeRe  = regexp.MustCompile(`\[ModelPrice\] .*阶段=自动探测调度 .*结果=(已关闭|已开启)`)
)

const rateLogReadBudget int64 = 16 << 20

// rateMaxOtherRecords 是「其他记录」最多列出的条数，避免同一结论重复刷屏。
const rateMaxOtherRecords = 4

func logLineTime(line string) int64 {
	if len(line) < 19 {
		return 0
	}
	if at, err := time.ParseInLocation("2006/01/02 15:04:05", line[:19], time.Local); err == nil {
		return at.Unix()
	}
	return 0
}

func probeValue(verdict string) (string, bool, int) {
	switch verdict {
	case "free":
		return "0.00x", false, ratePriorityProbeFree
	case "paid":
		return "收费(倍率未知)", true, ratePriorityProbePaid
	default:
		return "-", true, ratePriorityProbePaid
	}
}

func parseRateLine(line, file string) (rateLogRecord, bool) {
	// 先用三次子串判断挡掉绝大多数无关日志：脱敏正则和时间解析都很贵，
	// 不能对每一行都做，否则大日志下接口会超过调用方超时。
	if !strings.Contains(line, "[Models] 官方倍率") &&
		!strings.Contains(line, "[ModelPrice]") &&
		!strings.Contains(line, "[ModelCost]") {
		return rateLogRecord{}, false
	}
	at := logLineTime(line)
	if at == 0 {
		return rateLogRecord{}, false
	}
	base := rateLogRecord{UpdatedAt: at, LogFile: file}
	if m := rateOfficialRe.FindStringSubmatch(line); m != nil {
		record := base
		record.LogLine = redactSensitiveText(line)
		record.Site, record.Model = m[1], m[2]
		record.Source = "官方目录（" + m[9] + "）"
		if parsed, err := time.Parse(time.RFC3339, m[10]); err == nil {
			record.UpdatedAt = parsed.Unix()
		} else if parsed, err := time.ParseInLocation("2006-01-02T15:04:05", m[10], time.Local); err == nil {
			record.UpdatedAt = parsed.Unix()
		} else if m[10] == "未知" {
			record.UpdatedAt = 0
		}
		expired := m[8] == "true"
		switch {
		case m[5] != "true":
			record.Value, record.Unknown, record.Priority = "-", true, ratePriorityOfficial
			record.Detail = "官方目录未给出有效倍率，原始 credits=" + m[3]
			record.Explain = "官方接口没有给出有效倍率"
		case expired:
			record.Value, record.Unknown, record.Priority = "-", true, ratePriorityPromoStale
			record.Detail = "官方促销已过期，原始 credits=" + m[3] + "、促销=" + m[6] + "、截止=" + m[7] + "，该数值不可信"
			record.Explain = "官方促销已于 " + m[7] + " 结束，接口仍返回 " + m[4] + "x，该数值不可信"
		default:
			record.Value, record.Priority = m[4]+"x", ratePriorityOfficial
			record.Detail = "官方目录原始 credits=" + m[3]
			record.Explain = "官方接口给出的目录倍率"
			if m[6] != "" {
				record.Detail += "、促销=" + m[6] + "、截止=" + m[7]
				record.Explain = "官方促销 " + m[6] + " 折算后的倍率"
			}
		}
		return record, true
	}
	if m := rateProbeCacheRe.FindStringSubmatch(line); m != nil {
		record := base
		record.LogLine = redactSensitiveText(line)
		record.Site, record.Model = m[1], m[2]
		record.Source = "价格探测（缓存结论）"
		if parsed, err := time.Parse(time.RFC3339, m[6]); err == nil {
			record.UpdatedAt = parsed.Unix()
		} else if parsed, err := time.ParseInLocation("2006-01-02T15:04:05", m[6], time.Local); err == nil {
			record.UpdatedAt = parsed.Unix()
		} else if m[6] == "未知" {
			record.UpdatedAt = 0
		}
		record.Value, record.Unknown, record.Priority = probeValue(m[3])
		record.Detail = "判定=" + m[3] + " credit=" + m[4] + " tokens=" + m[5] + " 探测时间=" + m[6] + " " + m[7]
		record.Explain = "上次真实探测结论：收费（尚未复测）"
		if m[3] == "free" {
			record.Explain = "上次真实探测结论：免费（尚未复测）"
		}
		return record, true
	}
	if m := rateProbeLiveRe.FindStringSubmatch(line); m != nil {
		record := base
		record.LogLine = redactSensitiveText(line)
		record.Site, record.Model = m[1], m[3]
		record.Source = "价格探测（本机实测）"
		record.Value, record.Unknown, record.Priority = probeValue(m[4])
		record.Detail = "账号=" + m[2] + " 判定=" + m[4] + " credit=" + m[5] + " tokens=" + m[6] + " " + m[7]
		record.Explain = "网关发起真实请求实测：收费（官方未给出有效倍率）"
		if m[4] == "free" {
			record.Explain = "网关发起真实请求实测：免费"
		}
		return record, true
	}
	if m := rateLearnedRe.FindStringSubmatch(line); m != nil {
		record := base
		record.LogLine = redactSensitiveText(line)
		record.Site, record.Model = m[2], m[3]
		record.Source = "正常请求实测"
		record.Detail = "账号=" + m[1] + " usage.credit=" + m[4] + " 判定=" + m[5]
		if m[5] == "免费" {
			record.Value, record.Priority = "0.00x", ratePriorityLearnedFree
			record.Explain = "正常客户端请求返回 credit=0，判定免费"
		} else {
			record.Value, record.Priority = "实测收费", ratePriorityLearnedPaid
			record.Explain = "正常客户端请求实测收费，优先于缓存探测结论"
		}
		return record, true
	}
	return rateLogRecord{}, false
}

type rateLogScan struct {
	Records          []rateLogRecord
	AutoProbeEnabled bool
	AutoProbeKnown   bool
	Scanned          int64
	Truncated        bool
}

// readRateEvents 从现有普通日志尾部解析倍率来源记录；不读调试日志、不改动任何文件。
func readRateEvents() (rateLogScan, error) {
	var scan rateLogScan
	entries, err := os.ReadDir(logDir)
	if errors.Is(err, os.ErrNotExist) {
		if info, statErr := os.Stat(logDir); statErr == nil && !info.IsDir() {
			return scan, errors.New("普通日志路径不是目录")
		}
		return scan, nil
	}
	if err != nil {
		return scan, err
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "gateway-") && logFilePattern.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	root, err := os.OpenRoot(logDir)
	if err != nil {
		return scan, err
	}
	defer root.Close()
	for index, name := range names {
		budget := rateLogReadBudget - scan.Scanned
		if budget <= 0 {
			scan.Truncated = true
			break
		}
		f, err := root.Open(name)
		if err != nil {
			scan.Truncated = true
			return scan, err
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			f.Close()
			scan.Truncated = true
			return scan, errors.New("倍率日志不是可读普通文件")
		}
		size := min(st.Size(), budget)
		start := st.Size() - size
		tagModels := []byte("[Models] 官方倍率")
		tagPrice := []byte("[ModelPrice]")
		tagCost := []byte("[ModelCost]")
		tagAutoProbe := []byte("阶段=自动探测调度")
		partRead, scanErr := scanLogRangeLines(f, start, size, start > 0, func(raw []byte) {
			if !scan.AutoProbeKnown && bytes.Contains(raw, tagAutoProbe) {
				if m := rateProbeModeRe.FindStringSubmatch(string(raw)); m != nil {
					scan.AutoProbeEnabled, scan.AutoProbeKnown = m[1] == "已开启", true
				}
			}
			if !bytes.Contains(raw, tagModels) && !bytes.Contains(raw, tagPrice) && !bytes.Contains(raw, tagCost) {
				return
			}
			if record, ok := parseRateLine(string(raw), name); ok {
				scan.Records = append(scan.Records, record)
			}
		})
		f.Close()
		if scanErr != nil {
			scan.Truncated = true
			return scan, scanErr
		}
		scan.Scanned += partRead
		if start > 0 {
			scan.Truncated = true
		}
		if scan.Scanned >= rateLogReadBudget && index < len(names)-1 {
			scan.Truncated = true
		}
	}
	return scan, nil
}

func aggregateRateDetails(records []rateLogRecord) map[string]map[string]any {
	grouped := map[string][]rateLogRecord{}
	for _, record := range records {
		key := probeKey(record.Site, record.Model)
		record.Model = catalogDisplayModelID(record.Site, record.Model)
		grouped[key] = append(grouped[key], record)
	}
	out := make(map[string]map[string]any, len(grouped))
	for key, list := range grouped {
		sort.SliceStable(list, func(i, j int) bool { return list[i].UpdatedAt > list[j].UpdatedAt })
		bestIndex := 0
		for i, record := range list {
			if i == 0 {
				continue
			}
			if record.Priority < list[bestIndex].Priority ||
				record.Priority == list[bestIndex].Priority && record.UpdatedAt > list[bestIndex].UpdatedAt {
				bestIndex = i
			}
		}
		best := list[bestIndex]
		// 「其他记录」按来源+解释去重（多次重启会写出内容相同的记录），
		// 并且只保留最新的若干条，避免把同一句话重复堆给用户。
		others := make([]rateLogRecord, 0, len(list)-1)
		seenOthers := map[string]bool{}
		// 先把胜出记录的签名登记为已见，避免同一结论的旧记录又出现在「其他记录」里。
		seenOthers[best.Source+"|"+best.Explain+"|"+best.Value] = true
		for i, record := range list {
			if i != bestIndex {
				signature := record.Source + "|" + record.Explain + "|" + record.Value
				if seenOthers[signature] {
					continue
				}
				seenOthers[signature] = true
				others = append(others, record)
			}
		}
		if len(others) > rateMaxOtherRecords {
			others = others[:rateMaxOtherRecords]
		}
		out[key] = map[string]any{
			"site": best.Site, "model": best.Model, "source": best.Source,
			"updatedAt": best.UpdatedAt, "value": best.Value, "detail": best.Detail,
			"explain": best.Explain,
			"unknown": best.Unknown, "priority": best.Priority,
			"logFile": best.LogFile, "logLine": best.LogLine,
			"hasLog": true, "records": list, "others": others,
		}
	}
	return out
}

// 短暂缓存扫描结果：点击「感叹号」时按需拉取，避免每次点击都重扫日志。
var rateDetailCache struct {
	sync.Mutex
	at      time.Time
	payload map[string]any
}

const rateDetailCacheTTL = 20 * time.Second

func handleWebUIRateDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "只读数据，仅支持 GET")
		return
	}
	rateDetailCache.Lock()
	if rateDetailCache.payload != nil && time.Since(rateDetailCache.at) < rateDetailCacheTTL {
		payload := rateDetailCache.payload
		rateDetailCache.Unlock()
		log.Printf("[管理倍率来源] traceId=%s 结果=命中缓存 说明=仅读现有普通日志，不修改配置、不触发探测", debugTraceID(r))
		writeRateDetailResponse(w, r, payload)
		return
	}
	rateDetailCache.Unlock()
	scan, err := readRateEvents()
	logProblem := ""
	if err != nil {
		log.Printf("[管理倍率来源] traceId=%s 结果=原始日志读取失败 原因=%s 说明=继续展示已持久化的真实来源，原始日志标记不可读，不伪造记录", debugTraceID(r), safeDebugError(err))
		logProblem = "原始普通日志暂不可读；当前目录与已保存的实测来源仍可查看"
	}
	now := time.Now()
	rates := aggregateRateDetails(scan.Records)
	refreshHint := rateRefreshHint(scan.AutoProbeEnabled)
	for _, entry := range rates {
		if entry["unknown"] == true {
			entry["refreshHint"] = refreshHint
		}
	}
	payload := map[string]any{
		"generatedAt": now.Unix(), "timezone": now.Format("MST -07:00"),
		"rates": rates, "recordCount": len(scan.Records),
		"readBytes": scan.Scanned, "readBudgetBytes": rateLogReadBudget, "truncated": scan.Truncated,
		"autoProbeEnabled": scan.AutoProbeEnabled, "autoProbeKnown": scan.AutoProbeKnown,
		"refreshHint": refreshHint,
		"noLogHint":   "尚未找到该模型的目录或有效实测来源；缺失信息不代表免费，也不代表从未调用。",
		"source":      "当前目录与持久化实测来源；普通日志仅作原始证据",
		"note":        "数值与模型列表共用倍率决策；日志没有命中时不显示“没有调用”。原始日志默认折叠。",
		"logProblem":  logProblem,
	}
	rateDetailCache.Lock()
	rateDetailCache.payload, rateDetailCache.at = payload, now
	rateDetailCache.Unlock()
	log.Printf("[管理倍率来源] traceId=%s 结果=读取成功 记录=%d 站点模型=%d 扫描字节=%d 截断=%t 自动探测已开启=%t 说明=仅读现有普通日志，不触发探测或目录刷新", debugTraceID(r), len(scan.Records), len(rates), scan.Scanned, scan.Truncated, scan.AutoProbeEnabled)
	writeRateDetailResponse(w, r, payload)
}

func writeRateDetailResponse(w http.ResponseWriter, r *http.Request, cached map[string]any) {
	payload := make(map[string]any, len(cached)+2)
	for key, value := range cached {
		payload[key] = value
	}
	raw, _ := cached["rates"].(map[string]map[string]any)
	now := time.Now()
	rates, problem := currentRateDetails(raw, now)
	for _, entry := range rates {
		if entry["unknown"] == true {
			entry["refreshHint"] = rateRefreshHint(cfg.automaticPriceProbesAllowed())
		}
	}
	payload["rates"], payload["sourceProblem"] = rates, problem
	payload["autoProbeEnabled"], payload["autoProbeKnown"] = cfg.automaticPriceProbesAllowed(), true
	payload["refreshHint"] = rateRefreshHint(cfg.automaticPriceProbesAllowed())
	payload["generatedAt"], payload["revision"] = now.Unix(), rateDisplayRevision(now)
	log.Printf("[管理倍率来源] traceId=%s 阶段=统一倍率决策 站点模型=%d 版本=%s 日志窗口截断=%t 来源持久化异常=%t 说明=目录或实测变化立即生效，原始日志缓存不缓存倍率结论",
		debugTraceID(r), len(rates), rateDisplayRevision(now), cached["truncated"] == true, problem != "")
	writeAdminData(w, r, payload)
}

// rateRefreshHint 说明有效新证据怎样产生，不承诺缺少 usage 的请求也会改变结论。
func rateRefreshHint(autoProbeEnabled bool) string {
	if autoProbeEnabled {
		return "后台自动探测已开启，符合条件时会自动复测；也可让该站点账号请求模型，只有完整回复中的有效 usage.credit 才会更新实测结论，不保证能获得具体数值倍率。"
	}
	return "后台自动探测已关闭。可用该站点账号请求一次模型；只有完整回复中的有效 usage.credit 才会更新实测来源，未返回 usage 时保留上次结论，不能由积分推算倍率。"
}

// 短暂缓存任务日志扫描结果：避免连续轮询或刷新重复扫描 16 MiB 普通日志。
var taskEventsCache struct {
	sync.Mutex
	at        time.Time
	logKey    string
	events    []scheduledTaskEvent
	scanned   int64
	truncated bool
}

const taskEventsCacheTTL = 2 * time.Second

func currentLatestGatewayLogStamp() string {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return ""
	}
	latest := ""
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, "gateway-") && logFilePattern.MatchString(name) && name > latest {
			latest = name
		}
	}
	if latest == "" {
		return "empty"
	}
	info, err := os.Stat(filepath.Join(logDir, latest))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d", latest, info.Size(), info.ModTime().UnixNano())
}

func handleWebUITasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "只读页面，仅支持 GET")
		return
	}
	stamp := currentLatestGatewayLogStamp()
	var (
		events    []scheduledTaskEvent
		scanned   int64
		truncated bool
		err       error
		hitCache  bool
	)
	taskEventsCache.Lock()
	if stamp != "" && stamp == taskEventsCache.logKey && !taskEventsCache.at.IsZero() && time.Since(taskEventsCache.at) < taskEventsCacheTTL {
		events = taskEventsCache.events
		scanned = taskEventsCache.scanned
		truncated = taskEventsCache.truncated
		hitCache = true
	}
	taskEventsCache.Unlock()
	if !hitCache {
		events, scanned, truncated, err = readTaskEvents(false)
		if err == nil && stamp != "" {
			taskEventsCache.Lock()
			taskEventsCache.at = time.Now()
			taskEventsCache.logKey = stamp
			taskEventsCache.events = events
			taskEventsCache.scanned = scanned
			taskEventsCache.truncated = truncated
			taskEventsCache.Unlock()
		}
	}
	if err != nil {
		log.Printf("[管理定时任务] traceId=%s 结果=读取失败 原因=%s 说明=保留页面上次数据，不伪装成任务成功", debugTraceID(r), safeDebugError(err))
		writeJSONError(w, http.StatusServiceUnavailable, "任务日志暂不可读，请稍后重试")
		return
	}
	now := time.Now()
	saved, saveErr := readKeepaliveResult()
	if saveErr != nil && !errors.Is(saveErr, os.ErrNotExist) {
		log.Printf("[管理定时任务] traceId=%s 阶段=读取最近主动续期结果 结果=失败 原因=%s 说明=使用普通日志中的记录，不推断执行成功", debugTraceID(r), safeDebugError(saveErr))
	}
	rows := aggregateTaskViews(events, now, os.Getpid(), taskLogBootAt, saved)
	log.Printf("[管理定时任务] traceId=%s 结果=读取成功 命中缓存=%t 任务数=%d 日志记录=%d 扫描字节=%d 截断=%t 最近主动续期完成毫秒=%d 说明=只读结果，不触发任务或修改调度", debugTraceID(r), hitCache, len(rows), len(events), scanned, truncated, saved.At)
	writeAdminData(w, r, map[string]any{"tasks": rows, "generatedAt": now.Unix(), "timezone": now.Format("MST -07:00"), "readBytes": scanned, "readBudgetBytes": taskLogReadBudget, "truncated": truncated, "source": "gateway 日志；主动续期完成结果可跨重启", "note": "主动续期显示最近一次已完成的结果，并与启动补跑分别记录。执行中和实际调度计划只取当前进程；缺少计划时标注推算。"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// handleWebUIIndex 提供管理台静态外壳与静态资源。
// 访问 /ui 时跳到 /ui/，保证相对资源路径正确；/ui/<file> 按名读取嵌入资源。
func handleWebUIIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "仅支持 GET/HEAD")
		return
	}
	if r.URL.Path == webUIPrefix {
		http.Redirect(w, r, webUIPrefixSlash, http.StatusFound)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, webUIPrefixSlash)
	if name == "" {
		name = "index.html"
	}
	serveWebAsset(w, name)
}

// serveWebAsset 从嵌入资源读取单个静态文件，拒绝任何路径穿越。
func serveWebAsset(w http.ResponseWriter, name string) {
	name = path.Clean(name)
	if name == "." || strings.HasPrefix(name, "..") || strings.Contains(name, "/") {
		http.NotFound(w, nil)
		return
	}
	data, err := webFS.ReadFile("web/" + name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	switch path.Ext(name) {
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case ".js":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	_, _ = w.Write(data)
}

// webGatewayMeta 是管理台展示的网关运行元信息（不含任何密钥）。
type webGatewayMeta struct {
	Version       string `json:"version"`
	Listen        string `json:"listen"`
	APIKeyEnabled bool   `json:"apiKeyEnabled"`
	WebUIEnabled  bool   `json:"webuiEnabled"`
	ModelSource   string `json:"modelSource,omitempty"`
	WebListen     string `json:"webListen,omitempty"`
}

// webStatusResponse 是 /admin/api/status 的响应体。
type webStatusResponse struct {
	Gateway     webGatewayMeta            `json:"gateway"`
	UpdatedAt   int64                     `json:"updatedAt"`
	Summary     map[string]int            `json:"summary"`
	SiteSummary map[string]map[string]int `json:"siteSummary"`
	Accounts    []accountSnapshot         `json:"accounts"`
	Models      []modelStatSnapshot       `json:"models"`
	Stale       bool                      `json:"stale"`
	Health      accountHealth             `json:"health"`
}

type snapshotCache struct {
	sync.Mutex
	absPath     string
	size        int64
	modTimeNano int64
	valid       bool
	snap        statusSnapshot
}

var statusSnapshotMemCache snapshotCache

// matches 由持有缓存锁的调用方使用。
func (c *snapshotCache) matches(abs string, info os.FileInfo) bool {
	return info != nil && info.Mode().IsRegular() && c.valid &&
		c.absPath == abs && c.size == info.Size() && c.modTimeNano == info.ModTime().UnixNano()
}

func cloneStatusSnapshot(src statusSnapshot) statusSnapshot {
	out := src
	if src.Accounts != nil {
		out.Accounts = make([]accountSnapshot, len(src.Accounts))
		for i, a := range src.Accounts {
			cp := a
			if a.Alerts != nil {
				cp.Alerts = append([]accountAlertMark(nil), a.Alerts...)
			}
			if a.SchedulingEnabled != nil {
				v := *a.SchedulingEnabled
				cp.SchedulingEnabled = &v
			}
			if a.ModelStates != nil {
				cp.ModelStates = make(map[string]modelStateSnapshot, len(a.ModelStates))
				for k, st := range a.ModelStates {
					cp.ModelStates[k] = st
				}
			}
			out.Accounts[i] = cp
		}
	}
	if src.Models != nil {
		out.Models = make([]modelStatSnapshot, len(src.Models))
		for i, m := range src.Models {
			cp := m
			if m.Enabled != nil {
				v := *m.Enabled
				cp.Enabled = &v
			}
			out.Models[i] = cp
		}
	}
	if src.ModelCatalog != nil {
		out.ModelCatalog = make([]modelStatSnapshot, len(src.ModelCatalog))
		for i, m := range src.ModelCatalog {
			cp := m
			if m.Enabled != nil {
				v := *m.Enabled
				cp.Enabled = &v
			}
			out.ModelCatalog[i] = cp
		}
	}
	return out
}

// persistStatusSnapshot 只在内容变化或到了定期落盘时间时写文件。调用方串行化写入。
func persistStatusSnapshot(snap statusSnapshot) (bool, error) {
	abs, err := filepath.Abs(statusSnapshotFile)
	if err != nil {
		return false, err
	}
	info, _ := os.Stat(abs)
	checkedAt := snap.UpdatedAt
	statusSnapshotMemCache.Lock()
	if statusSnapshotMemCache.matches(abs, info) && statusSnapshotMemCache.snap.checkedAt > 0 {
		previous := statusSnapshotMemCache.snap
		elapsed := checkedAt - previous.UpdatedAt
		if elapsed >= 0 && elapsed < int64(statusWriteInterval/time.Second) {
			snap.UpdatedAt, previous.UpdatedAt, previous.checkedAt = 0, 0, 0
			if reflect.DeepEqual(snap, previous) {
				statusSnapshotMemCache.snap.checkedAt = checkedAt
				statusSnapshotMemCache.Unlock()
				return false, nil
			}
			snap.UpdatedAt = checkedAt
		}
	}
	statusSnapshotMemCache.Unlock()

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return false, err
	}
	tmp := abs + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, abs); err != nil {
		return false, err
	}
	info, err = os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return true, err
	}
	snap.checkedAt = checkedAt
	statusSnapshotMemCache.Lock()
	statusSnapshotMemCache.absPath = abs
	statusSnapshotMemCache.size = info.Size()
	statusSnapshotMemCache.modTimeNano = info.ModTime().UnixNano()
	statusSnapshotMemCache.snap = snap
	statusSnapshotMemCache.valid = true
	statusSnapshotMemCache.Unlock()
	return true, nil
}

func (snap statusSnapshot) isStale(now time.Time) bool {
	checkedAt := snap.checkedAt
	if checkedAt == 0 {
		checkedAt = snap.UpdatedAt
	}
	return now.Unix()-checkedAt > 15
}

// readStatusSnapshot 读取 serve 周期写入的状态快照（与 monitor 命令同一数据源）。
// 当快照文件的绝对路径、大小和修改时间未变时直接克隆内存缓存，避免轮询重复读盘与反序列化。
func readStatusSnapshot() (statusSnapshot, error) {
	abs, absErr := filepath.Abs(statusSnapshotFile)
	info, statErr := os.Stat(statusSnapshotFile)
	if absErr == nil && statErr == nil && info.Mode().IsRegular() {
		statusSnapshotMemCache.Lock()
		if statusSnapshotMemCache.matches(abs, info) {
			cached := cloneStatusSnapshot(statusSnapshotMemCache.snap)
			statusSnapshotMemCache.Unlock()
			return cached, nil
		}
		statusSnapshotMemCache.Unlock()
	}
	data, err := os.ReadFile(statusSnapshotFile)
	if err != nil {
		return statusSnapshot{}, err
	}
	var snap statusSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return statusSnapshot{}, err
	}
	if snap.UpdatedAt <= 0 {
		return statusSnapshot{}, errors.New("状态快照没有有效更新时间")
	}
	if absErr == nil {
		if freshInfo, freshErr := os.Stat(statusSnapshotFile); statErr == nil && freshErr == nil &&
			info.ModTime().Equal(freshInfo.ModTime()) && os.SameFile(info, freshInfo) && int64(len(data)) == freshInfo.Size() {
			statusSnapshotMemCache.Lock()
			if statusSnapshotMemCache.matches(abs, freshInfo) {
				snap.checkedAt = statusSnapshotMemCache.snap.checkedAt
			} else if statusSnapshotMemCache.absPath != abs || statusSnapshotMemCache.snap.checkedAt == 0 {
				// 保留本进程最后成功落盘的缓存，不用一次并发读盘的结果覆盖它。
				statusSnapshotMemCache.absPath = abs
				statusSnapshotMemCache.size = freshInfo.Size()
				statusSnapshotMemCache.modTimeNano = freshInfo.ModTime().UnixNano()
				statusSnapshotMemCache.snap = cloneStatusSnapshot(snap)
				statusSnapshotMemCache.valid = true
			}
			statusSnapshotMemCache.Unlock()
		}
	}
	return snap, nil
}

func summarizeAccounts(accs []accountSnapshot) map[string]int {
	summary := map[string]int{
		"total": len(accs), "active": 0, "cooldown": 0,
		"paidExhausted": 0, "expired": 0, "disabled": 0, "authInvalid": 0, "paused": 0,
	}
	for _, a := range accs {
		if a.State == "auth_invalid" {
			summary["authInvalid"]++
			continue
		}
		if a.SchedulingEnabled != nil && !*a.SchedulingEnabled {
			summary["paused"]++
			continue
		}
		switch a.State {
		case "active":
			summary["active"]++
		case "cooldown":
			summary["cooldown"]++
		case "quota_exhausted", "paid_exhausted":
			summary["paidExhausted"]++
		case "expired":
			summary["expired"]++
		case "disabled":
			summary["disabled"]++
		}
	}
	return summary
}

// summarizeAccountsBySite 按站点（cn/intl）分别汇总账号数量，供总览页分站点展示。
// 站点标识缺失时按国内站处理，与凭据默认站点保持一致。
func summarizeAccountsBySite(accs []accountSnapshot) map[string]map[string]int {
	sites := map[string][]accountSnapshot{}
	for _, a := range accs {
		key := a.Edition
		if key != "intl" {
			key = "cn"
		}
		sites[key] = append(sites[key], a)
	}
	return map[string]map[string]int{
		"cn":   summarizeAccounts(sites["cn"]),
		"intl": summarizeAccounts(sites["intl"]),
	}
}

func handleWebUIStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "仅支持 GET")
		return
	}
	snap, err := readStatusSnapshot()
	if err != nil {
		webSnapshotUnavailable(w, r, err)
		return
	}
	apiPort, webPort := currentGatewayPorts()
	resp := webStatusResponse{
		Gateway: webGatewayMeta{
			Version:       version,
			Listen:        net.JoinHostPort(cfg.Addr, strconv.Itoa(apiPort)),
			WebListen:     net.JoinHostPort(cfg.Addr, strconv.Itoa(webPort)),
			APIKeyEnabled: currentAPIKey() != "",
			WebUIEnabled:  webuiEnabled(),
			ModelSource:   modelSourceLabel(modelSourceFromSnapshots(snap.Models)),
		},
		UpdatedAt: snap.UpdatedAt,
		Accounts:  snap.Accounts,
		Models:    snap.Models,
		Stale:     snap.isStale(time.Now()),
	}
	if resp.Accounts == nil {
		resp.Accounts = []accountSnapshot{}
	}
	annotateAccountPolicies(resp.Accounts)
	if resp.Models == nil {
		resp.Models = []modelStatSnapshot{}
	}
	resp.Summary = summarizeAccounts(resp.Accounts)
	resp.SiteSummary = summarizeAccountsBySite(resp.Accounts)
	resp.Health = summarizeAccountHealth(resp.Accounts, resp.Stale)
	log.Printf("[管理状态] traceId=%s 结果=读取成功 账号数=%d 模型数=%d 快照过旧=%t 说明=只展示快照，不调用上游或改变账本", debugTraceID(r), len(resp.Accounts), len(resp.Models), resp.Stale)
	writeAdminData(w, r, resp)
}

func handleWebUIModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "仅支持 GET")
		return
	}
	rangeParam := strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeParam != "" && rangeParam != "5h" {
		writeJSONError(w, http.StatusBadRequest, "range 只能是 5h")
		return
	}
	snap, err := readStatusSnapshot()
	if err != nil {
		webSnapshotUnavailable(w, r, err)
		return
	}
	models := snap.ModelCatalog
	if models == nil {
		models = snap.Models // 兼容旧版本状态快照。
	}
	if models == nil {
		models = []modelStatSnapshot{}
	}
	for i := range models {
		disabled, reason := modelDisabled(models[i].ID)
		enabled := !disabled
		models[i].Enabled, models[i].PolicyReason = &enabled, reason
		if disabled {
			models[i].AvailableAccounts = 0
		}
		models[i].CNMultiplier = modelDisplayMultiplier("cn", models[i].ID, models[i].CNFree)
		models[i].IntlMultiplier = modelDisplayMultiplier("intl", models[i].ID, models[i].IntlFree)
	}
	if rangeParam == "5h" {
		now := time.Now()
		window := aggregateModelStatsWindow(now.Add(-5*time.Hour), now)
		for i := range models {
			// 请求 / Token / 首Token / 总耗时统一改读 stats.json 的近 5 小时窗口；
			// 模型目录、启停、倍率、可用账号与末次状态仍来自状态快照。
			models[i].Requests, models[i].Success, models[i].Failed, models[i].Tokens = 0, 0, 0, 0
			models[i].AvgTTFTMs, models[i].HasTTFT, models[i].TTFTMetric = 0, false, ""
			models[i].AvgLatencyMs, models[i].HasLatency = 0, false
			row, ok := window[models[i].ID]
			if !ok {
				continue
			}
			models[i].Requests, models[i].Success, models[i].Failed, models[i].Tokens = row.Requests, row.Success, row.Failed, row.Tokens
			if row.AvgTTFTMS != nil {
				models[i].AvgTTFTMs = int64(*row.AvgTTFTMS)
				models[i].HasTTFT = true
				models[i].TTFTMetric = ttftMetric
			}
			if row.AvgLatencyMS != nil {
				models[i].AvgLatencyMs = int64(*row.AvgLatencyMS)
				models[i].HasLatency = true
			}
		}
	}
	log.Printf("[管理模型] traceId=%s 结果=读取成功 模型数=%d", debugTraceID(r), len(models))
	writeAdminData(w, r, map[string]any{
		"source":       modelSourceLabel(modelSourceFromSnapshots(models)),
		"models":       models,
		"stale":        snap.isStale(time.Now()),
		"policyMode":   currentModelPolicyMode(),
		"range":        rangeParam,
		"rateRevision": rateDisplayRevision(time.Now()),
	})
}

func webSnapshotUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("[管理状态] traceId=%s 阶段=读取快照 结果=失败 原因=%v 状态码=503 业务影响=前端保留上次数据，不伪装成零账号", debugTraceID(r), err)
	writeJSONError(w, http.StatusServiceUnavailable, "状态快照暂不可用，请稍后重试；已有页面数据不是新的零账号结果")
}

var logFilePattern = managedLogPattern

type logFileInfo struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
}

// listLogFiles 仅列出 logs/ 下受限命名格式的日志文件，最新在前。
func listLogFiles() []logFileInfo {
	entries, err := os.ReadDir(logDir)
	if err != nil {
		return []logFileInfo{}
	}
	files := make([]logFileInfo, 0, len(entries))
	for _, e := range entries {
		if !e.Type().IsRegular() || !logFilePattern.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, logFileInfo{Name: e.Name(), Size: info.Size(), ModTime: info.ModTime().Unix()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name > files[j].Name })
	return files
}

func handleWebUILogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "仅支持 GET")
		return
	}
	files := listLogFiles()
	name := r.URL.Query().Get("file")
	if name != "" && (baseNameSafe(name) != name || !logFilePattern.MatchString(name)) {
		log.Printf("[管理日志] traceId=%s 结果=拒绝 原因=日志文件名不合法 状态码=400", debugTraceID(r))
		writeJSONError(w, http.StatusBadRequest, "非法的日志文件名")
		return
	}
	if name == "" && len(files) > 0 {
		name = files[0].Name
	}

	linesN := 200
	if raw := r.URL.Query().Get("lines"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 2000 {
				n = 2000
			}
			linesN = n
		}
	}

	resp := map[string]any{"files": files, "file": name, "lines": []string{}, "truncated": false, "readBudgetBytes": webUILogReadBudget}
	if name != "" {
		log.Printf("[管理日志] traceId=%s 阶段=读取 文件=%s 请求行数=%d 扫描字节预算=%d", debugTraceID(r), name, linesN, webUILogReadBudget)
		var lines []string
		var truncated bool
		var err error
		// 带 offset 时按告警定位到的字节偏移返回窗口，否则保持读取文件尾部。
		if focus := parseLogOffset(r.URL.Query().Get("offset")); focus >= 0 {
			var focusIndex int
			var resolved bool
			lines, focusIndex, resolved, err = readWebLogAround(name, focus, 64<<10)
			if err == nil {
				resp["focusIndex"], resp["resolved"] = focusIndex, resolved
			}
		} else {
			lines, truncated, err = readWebLog(name, linesN)
		}
		if err != nil {
			log.Printf("[管理日志] traceId=%s 结果=失败 文件=%s 原因=%v 状态码=503", debugTraceID(r), name, err)
			writeJSONError(w, http.StatusServiceUnavailable, "日志暂不可读，请刷新文件列表后重试")
			return
		}
		// 脱敏完整行副本，覆盖旧版本写出的日志；不改动文件或业务错误。
		if len(lines) > 0 {
			// 一批日志只建立一次秘密值替换器，避免逐行重复构建。
			lines = strings.Split(redactSensitiveText(strings.Join(lines, "\n")), "\n")
		}
		resp["lines"], resp["truncated"] = lines, truncated
		log.Printf("[管理日志] traceId=%s 结果=成功 返回行数=%d 预算截断=%t 秘密值已隐藏=true", debugTraceID(r), len(lines), truncated)
	}
	writeJSON(w, http.StatusOK, resp)
}

func readWebLog(name string, lines int) ([]string, bool, error) {
	root, err := os.OpenRoot(logDir)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return readTailLines(f, lines, webUILogReadBudget)
}

// baseNameSafe 只取基名，避免任何目录穿越意图进入后续校验。
func baseNameSafe(name string) string {
	name = strings.TrimSpace(name)
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == "/" || name == ".." {
		return ""
	}
	return name
}

func handleWebUIConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "仅支持 GET")
		return
	}
	runtimeConfigMu.Lock()
	data, err := os.ReadFile(runtimeConfigFile)
	runtimeConfigMu.Unlock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, map[string]any{"exists": false, "path": runtimeConfigFile, "content": ""})
		} else {
			log.Printf("[管理配置读取] traceId=%s 结果=失败 原因=%v", debugTraceID(r), err)
			writeJSONError(w, http.StatusServiceUnavailable, "配置文件暂不可读")
		}
		return
	}
	var parsed any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	if err := decoder.Decode(&parsed); err != nil || ensureJSONEOF(decoder) != nil {
		log.Printf("[管理配置读取] traceId=%s 结果=失败 原因=配置文件不是有效JSON，拒绝返回未脱敏原文", debugTraceID(r))
		writeJSONError(w, http.StatusServiceUnavailable, "配置文件暂不可解析")
		return
	}
	safe, err := json.MarshalIndent(redactDebugValue(parsed), "", "  ")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "配置展示编码失败")
		return
	}
	log.Printf("[管理配置读取] traceId=%s 结果=成功 管理Key与APIKey已隐藏=true 说明=磁盘配置仍按用户要求明文保存", debugTraceID(r))
	writeJSON(w, http.StatusOK, map[string]any{
		"exists":  true,
		"path":    runtimeConfigFile,
		"content": string(safe),
	})
}

// credentialView 是脱敏后的凭据视图：只保留非敏感字段，令牌仅显示前缀。
type credentialView struct {
	Path               string `json:"path"`
	Exists             bool   `json:"exists"`
	Error              string `json:"error,omitempty"`
	Edition            string `json:"edition,omitempty"`
	Nickname           string `json:"nickname,omitempty"`
	UID                string `json:"uid,omitempty"`
	EnterpriseID       string `json:"enterpriseId,omitempty"`
	Domain             string `json:"domain,omitempty"`
	ExpiresAt          int64  `json:"expiresAt,omitempty"`
	RefreshExpiresAt   int64  `json:"refreshExpiresAt,omitempty"`
	LastRefreshTime    int64  `json:"lastRefreshTime,omitempty"`
	AccessTokenMasked  string `json:"accessTokenMasked,omitempty"`
	RefreshTokenMasked string `json:"refreshTokenMasked,omitempty"`
}

// maskToken 仅保留令牌前 6 位用于识别，其余以星号替代；空值保持为空。
func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 6 {
		return "****"
	}
	return token[:6] + "****"
}

func handleWebUICredentials(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "仅支持 GET")
		return
	}
	views := make([]credentialView, 0)
	for _, p := range collectConfiguredAuthPaths() {
		view := credentialView{Path: p, Exists: false}
		data, err := os.ReadFile(p)
		if err != nil {
			views = append(views, view)
			continue
		}
		var sa StoredAuth
		if err := json.Unmarshal(data, &sa); err != nil {
			view.Exists = true
			view.Error = "凭据文件解析失败"
			views = append(views, view)
			continue
		}
		view.Exists = true
		view.Edition = sa.Edition
		view.Nickname = sa.Account.Nickname
		view.UID = sa.Account.UID
		view.EnterpriseID = sa.Account.EnterpriseID
		view.Domain = sa.Auth.Domain
		view.ExpiresAt = sa.Auth.ExpiresAt
		view.RefreshExpiresAt = sa.Auth.RefreshExpiresAt
		view.LastRefreshTime = sa.Auth.LastRefreshTime
		view.AccessTokenMasked = maskToken(sa.Auth.AccessToken)
		view.RefreshTokenMasked = maskToken(sa.Auth.RefreshToken)
		views = append(views, view)
	}
	log.Printf("[管理凭据] traceId=%s 结果=读取完成 文件数=%d 说明=只返回脱敏视图，不触发刷新或写入", debugTraceID(r), len(views))
	writeAdminData(w, r, map[string]any{
		"hint":  "列表令牌已脱敏；点击编辑可由管理员读取和保存完整凭据。完整令牌不会写入日志或浏览器持久存储。",
		"files": views,
		// 保留字段名便于前端展示生成时间
		"generatedAt": time.Now().Unix(),
	})
}
