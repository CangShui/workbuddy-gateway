package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/skip2/go-qrcode"
)

const (
	version = "1.14.51"

	// 状态快照文件名：serve 后台周期写入，monitor 前台命令实时读取展示
	statusSnapshotFile  = "workbuddy-status.json"
	logDir              = "logs"
	statusCheckInterval = 3 * time.Second
	statusWriteInterval = time.Minute

	// defaultSystemPrompt 是当客户端首条消息不是 system 时注入的保底系统提示，
	// 用于满足腾讯上游「首条消息必须是 system prompt」的硬性要求 (code 11128)。
	defaultSystemPrompt = "You are a helpful assistant."

	// upstreamHeaderTimeout 限定「请求发送完成 → 收到上游响应头」的等待上限。
	//
	// 该值必须足够宽松：上游对 3MB+ 大请求的排队与预处理本身就可能接近 1 分钟
	// （实测 2.3MB 请求出现过 50.8s 才回响应头）。早期版本用 60s 会误杀这类
	// 正常但缓慢的请求，表现为 502「timeout awaiting response headers」。
	// 默认 5 分钟，只用于兜底「上游彻底无响应」；长时间无数据的流由
	// upstreamIdleTimeout 的空闲看门狗负责中断。可在 config.json 覆盖。
	upstreamHeaderTimeoutDefault = 5 * time.Minute

	// upstreamIdleTimeoutDefault 是流式响应的「空闲读超时」：只要持续有数据到达
	// 就永不超时，一旦超过该时长没有任何新数据，才判定上游卡死并中断。
	upstreamIdleTimeoutDefault = 120 * time.Second

	// defaultRequestTimeout 用于令牌刷新、额度查询、模型目录等控制类短请求。
	defaultRequestTimeout = 60 * time.Second

	// upstreamTransientRetries 是「请求体发送阶段」遇到瞬时网络错误的额外重试次数。
	//
	// 背景：网关与上游 CDN 边缘节点之间的单条 TCP 连接可能被对端重置
	// （connection reset by peer）、被关闭（use of closed network connection）、
	// 或命中已被回收的 keep-alive 连接。这类错误属于瞬时故障，且与请求体大小无关
	// （实测 >5MB 请求 95% 成功，而 0.5MB 请求也会偶发失败）。
	//
	// 只有确认请求头尚未写出时才重试；没有收到响应头不能证明上游没处理 POST。
	// 重试强制使用新连接，默认最多额外尝试 2 次，可在 config.json 覆盖。
	upstreamTransientRetriesDefault = 2

	// upstreamRetryBackoff 是两次重试之间的等待，给上游边缘节点留出恢复时间。
	upstreamRetryBackoffDefault = 300 * time.Millisecond

	// streamKeepaliveDefault 是等待上游首个有效数据期间向下游发送 SSE 注释的间隔。
	// 腾讯边缘节点对「响应头已发出但长时间无首个字节」的连接较敏感，默认 15s。
	streamKeepaliveDefault = 15 * time.Second
	// enableFirstByteRetryDefault 允许在客户端尚未收到任何有效数据时安全重放一次。
	enableFirstByteRetryDefault = true
)

var errModelAccountPolicy = errors.New("model account policy rejected all accounts")

// errStreamClosedWithoutFinish 表示上游连接正常读完（没有读错误），
// 但整段流里从未出现非空 finish_reason。空串不算：上游会在每个中间分片上带 finish_reason:""。
// 这种结束不能当成完整回复，否则下游会把残缺输出当成成功结果。
var errStreamClosedWithoutFinish = errors.New("上游流正常结束，但没有 finish_reason，不能当成完整回复")

// 生效的超时值（默认取上面的 Default，可由 config.json 的 upstream 段覆盖）。
// 定义为变量既便于测试调小阈值，也便于运维按网络状况调整。
var (
	upstreamHeaderTimeout = upstreamHeaderTimeoutDefault
	upstreamIdleTimeout   = upstreamIdleTimeoutDefault
	// upstreamTransientRetries 为生效的瞬时网络错误重试次数。
	upstreamTransientRetries = upstreamTransientRetriesDefault
	// upstreamRetryBackoff 为生效的重试间隔（测试可调小）。
	upstreamRetryBackoff = upstreamRetryBackoffDefault
	// streamKeepalive 为生效的流式心跳间隔（0 表示关闭）。
	streamKeepalive = streamKeepaliveDefault
	// enableFirstByteRetry 为生效的首字节前重放开关。
	enableFirstByteRetry = enableFirstByteRetryDefault
)

// isTransientNetworkError 判断错误是否为「瞬时网络故障」，这类错误值得重试。
//
// 覆盖：连接被重置/中止（RST）、连接被对端关闭、管道破裂、连接被强制关闭，
// 以及 Go 在复用 keep-alive 连接时常见的 "server closed idle connection"。
// 注意：context.Canceled 与 DeadlineExceeded 不属于此类——前者是客户端主动断开，
// 后者是明确超时，重试都无意义甚至有害。
//
// Windows 上同一类故障的文案与 POSIX 不同：Winsock 的发送/接收失败表现为
// "An existing connection was forcibly closed by the remote host"（WSAECONNRESET，
// 常带 wsasend:/wsarecv: 前缀）或 "An established connection was aborted by the
// software in your host machine"（WSAECONNABORTED），都不包含 "connection reset
// by peer"。两套文案必须同时匹配，否则 Windows 上的 RST 会被当成永久错误：
// doUpstreamRequest 不会重试，canReplayStream 也会因此拒绝首字节前重放。
func isTransientNetworkError(err error) bool {
	if err == nil {
		return false
	}
	// 客户端取消或超时：不重试
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		// 网络层超时（如 ResponseHeaderTimeout）说明上游确实没响应，可重试
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection reset by peer",
		"connection reset",
		"broken pipe",
		"use of closed network connection",
		"connection refused",
		"server closed idle connection",
		"unexpected eof",
		"http2: server sent goaway",
		"stream error",
		// Windows Winsock：WSAECONNRESET / WSAECONNABORTED 的文案与 POSIX 不同，
		// 不含 "connection reset by peer"。msg 已转小写，此处必须小写。
		"forcibly closed",
		"an established connection was aborted",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// legacyLargeBodyWarnBytes 是提示「未压缩大请求体」的阈值。
// 出站请求体在 legacy profile 下不压缩，其上传耗时随体积线性增长，
// 上行抖动时被对端中断的概率随之升高，因此超过该阈值时提示一次配置项。
const legacyLargeBodyWarnBytes = 512 * 1024

// legacyLargeBodyWarned 保证该提示在一个进程内只输出一次，避免逐请求刷屏。
var legacyLargeBodyWarned atomic.Bool

// doUpstreamRequest 发送上游请求，并对瞬时网络错误做有界重试。
//
// 仅在「尚未写出完整请求头」时重试；已发送 POST 后收到 EOF 无法判定上游
// 是否执行过生成，不能安全重放。每次重试都重建请求对象与请求体 reader。
//
// 返回的 cancel 用于在流式读取结束后取消上游 context（调用方负责）。
func doUpstreamRequest(r *http.Request, acc *Account, prof *upstreamProfile, upstreamBytes []byte, reqID uint64, traceID string) (*http.Response, context.CancelFunc, error) {
	// A consistent credential snapshot is shared by all retries of this request.
	// Hot reload must not mix token fields across concurrent sends.
	accountMu.Lock()
	var auth *StoredAuth
	if acc != nil && acc.Auth != nil {
		value := *acc.Auth
		auth = &value
	}
	accountMu.Unlock()
	// 兼容直接调用与测试；正常入口已经在协议转换前准备完成。只生成一次，不能在 try 循环里重建。
	prepareConversationContext(r, nil)
	profile := requestProfileFor(r)
	wireBytes, encodeErr := encodeModelRequest(upstreamBytes, profile, prof)
	if encodeErr != nil {
		log.Printf("[出站兼容] traceId=%s requestId=%d 阶段=请求编码 结果=失败 业务影响=未发送上游", traceID, reqID)
		debugEvent(r, "error", "upstream_body_encode_failed", map[string]any{"status_code": 502})
		return nil, nil, encodeErr
	}
	if profile == requestProfileLegacy && len(wireBytes) >= legacyLargeBodyWarnBytes && legacyLargeBodyWarned.CompareAndSwap(false, true) {
		log.Printf("[出站兼容] traceId=%s requestId=%d 请求体=%d字节 profile=legacy 未压缩 说明=出站请求体未压缩，上传耗时随体积线性增长，上行抖动时更容易被对端中断；如需启用出站 gzip 请在 config.json 设置 upstream.requestProfile=official",
			traceID, reqID, len(wireBytes))
		debugEvent(r, "info", "outbound_body_uncompressed_large", map[string]any{
			"wire_body_bytes": len(wireBytes), "profile": profile,
			"business_impact": "仅提示配置项，不改变出站行为",
		})
	}
	var lastErr error
	_, _, retries := upstreamSettings()
	for try := 0; try <= retries; try++ {
		upstreamCtx, upstreamCancel := context.WithCancel(r.Context())
		var headersWritten, bodyWritten atomic.Bool
		trace := &httptrace.ClientTrace{
			WroteHeaders: func() { headersWritten.Store(true) },
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					bodyWritten.Store(true)
				}
			},
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(upstreamCtx, trace), http.MethodPost, prof.chatURL(), bytes.NewReader(wireBytes))
		if err != nil {
			upstreamCancel()
			return nil, nil, err
		}
		backendHeaders(req, auth, prof)
		applyObservedDesktopHeaders(req, prof, profile)
		if usesObservedDesktopHeaders(profile, prof) {
			req.Header.Set("Content-Encoding", "gzip")
		}
		debugEvent(r, "debug", "upstream_request_profile_applied", map[string]any{
			"profile": profile, "desktop_headers": usesObservedDesktopHeaders(profile, prof),
			"decoded_body_bytes": len(upstreamBytes), "wire_body_bytes": len(wireBytes),
			"site": prof.Key, "business_impact": "仅模型出站；国际站沿用原请求头，不记录认证或正文",
		})
		if debugLoggingEnabled() && !usesObservedDesktopHeaders(profile, prof) {
			req.Header.Set("X-Trace-ID", debugTraceID(r))
			req.Header.Set("X-Parent-Request-ID", strconv.FormatUint(reqID, 10))
		}
		if try > 0 {
			// 重试时不复用已被对端关闭的空闲连接。
			req.Close = true
			cfg.HttpClient.CloseIdleConnections()
			log.Printf("[网络重试] traceId=%s requestId=%d 账号=%s 第 %d/%d 次重试，上一尝试请求头未写出，已重建连接（错误: %s）",
				traceID, reqID, acc.Path, try, retries, safeDebugError(lastErr))
		}

		debugFullUpstreamRequest(r, req, upstreamBytes, try)
		resp, err := cfg.HttpClient.Do(req)
		debugFullUpstreamResponse(r, req, resp, try, headersWritten.Load(), bodyWritten.Load(), err)
		if err == nil {
			return resp, upstreamCancel, nil
		}
		upstreamCancel()
		lastErr = err
		if !isTransientNetworkError(err) {
			return nil, nil, err
		}
		if headersWritten.Load() || bodyWritten.Load() {
			log.Printf("[网络重试跳过] traceId=%s requestId=%d 账号=%s 请求头已写出=%t 请求体已写完=%t 原因=上游可能已处理POST，重放可能重复生成 错误=%s",
				traceID, reqID, acc.Path, headersWritten.Load(), bodyWritten.Load(), safeDebugError(err))
			debugEvent(r, "warn", "upstream_retry_skipped", map[string]any{
				"reason": "request_may_have_reached_upstream", "headers_written": headersWritten.Load(),
				"body_written": bodyWritten.Load(), "business_impact": "避免重复执行模型请求",
			})
			return nil, nil, err
		}
		if try < retries {
			debugEvent(r, "warn", "upstream_send_retry", map[string]any{
				"retry": try + 1, "reason": "request_headers_not_written",
				"business_impact": "换新连接重试尚未发出的模型请求",
			})
			select {
			case <-r.Context().Done():
				return nil, nil, err
			case <-time.After(upstreamRetryBackoff):
			}
		}
	}
	return nil, nil, lastErr
}

// -----------------------------------------------------------------------------
// 上游站点 Profile（国内站 / 国际站）
//
// 国际站 www.workbuddy.ai 与国内站 copilot.tencent.com 走同一套 /v2/plugin/* 协议
// （实测：auth/state、auth/token、login/account、auth/token/refresh、chat/completions
// 的路径与响应包络完全一致），差异仅在：
//   - 上游域名与 Web Origin（国际站位于腾讯 EdgeOne 国际 CDN）
//   - 登录 platform 参数（workbuddy-ai 而非 VSCode），登录在浏览器内完成（邮箱/验证码/SSO）
//   - 等待授权期间 auth/token 轮询返回 code 11217 (login ing...)
// 每个账号凭据文件通过 edition 字段记录所属站点，账号池支持国内/国际混挂轮询。
// -----------------------------------------------------------------------------

type upstreamProfile struct {
	Key         string        // 存储于凭据文件 edition 字段的站点标识
	Label       string        // 控制台展示名
	Base        string        // 认证、刷新、额度等 API 基础地址
	DefaultBase string        // 生产默认 Base；测试/本地可覆盖 Base 时不用 ChatBase
	ChatBase    string        // 仅模型请求使用的基础地址
	Origin      string        // Origin/Referer 伪装来源（各站 Web 控制台）
	Platform    string        // auth/state 的 platform 参数
	ClientUA    string        // User-Agent
	ClientID    string        // X-Client-ID
	ClientVer   string        // X-Client-Version
	Product     string        // X-Product
	LoginTTL    time.Duration // login 命令等待授权完成的超时
}

var (
	profileCN = upstreamProfile{
		Key: "cn", Label: "国内站",
		Base: "https://copilot.tencent.com", DefaultBase: "https://copilot.tencent.com",
		ChatBase: "https://copilot.tencent.com", Origin: "https://www.codebuddy.cn",
		Platform: "CLI", ClientUA: "CLI/2.191.3 CodeBuddy/2.191.3",
		ClientID: "codebuddy-cli", ClientVer: "2.191.3", Product: "SaaS",
		LoginTTL: 5 * time.Minute,
	}
	profileINTL = upstreamProfile{
		Key: "intl", Label: "国际站",
		Base: "https://www.workbuddy.ai", DefaultBase: "https://www.workbuddy.ai",
		ChatBase: "https://www.workbuddy.ai", Origin: "https://www.workbuddy.ai",
		Platform: "workbuddy-ai", ClientUA: "CLI/2.143.1 CodeBuddy/2.143.1",
		ClientID: "codebuddy-cli", ClientVer: "2.143.1", Product: "SaaS",
		LoginTTL: 15 * time.Minute, // 浏览器内登录（邮箱/验证码/SSO）比扫码慢，放宽超时
	}
)

// profileForEdition 根据凭据文件中的 edition 标识返回上游站点参数；空值/未知值回退国内站。
func profileForEdition(edition string) *upstreamProfile {
	switch strings.ToLower(strings.TrimSpace(edition)) {
	case "intl", "international", "global", "workbuddy.ai":
		return &profileINTL
	default:
		return &profileCN
	}
}

func (p *upstreamProfile) authStateURL() string {
	return p.Base + "/v2/plugin/auth/state?platform=" + url.QueryEscape(p.Platform)
}

func (p *upstreamProfile) loginAcctURL(state string) string {
	return p.Base + "/v2/plugin/login/account?state=" + url.QueryEscape(state)
}

func (p *upstreamProfile) authTokenURL(state string) string {
	return p.Base + "/v2/plugin/auth/token?state=" + url.QueryEscape(state)
}

func (p *upstreamProfile) tokenRefreshURL() string { return p.Base + "/v2/plugin/auth/token/refresh" }

func (p *upstreamProfile) chatURL() string {
	base := p.Base
	// 测试或本地会把 Base 指向假上游；只有生产默认 Base 才切到 ChatBase。
	if p.ChatBase != "" && (p.DefaultBase == "" || p.Base == p.DefaultBase) {
		base = p.ChatBase
	}
	return base + "/v2/chat/completions"
}

func (p *upstreamProfile) quotaSummaryURL() string {
	return p.Origin + "/billing/meter/get-user-resource-summary"
}

func (p *upstreamProfile) enterpriseUsageURL() string {
	// 外部项目的企业号实测表明，get-user-resource* 对 enterpriseId 返回空包，
	// 必须改问分配额度：credit=本周期已用，limitNum=分配额度。
	return p.Origin + "/v2/billing/meter/get-enterprise-user-usage"
}

func (p *upstreamProfile) dailyCheckinURL() string {
	return p.Origin + "/v2/billing/meter/daily-checkin"
}

// checkinActivityStatusURL 是国际站签到活动状态查询地址（国内站单步领取，不使用该探测）。
// 上游约定该探测路径没有 /v2 前缀，领取路径仍为 /v2/billing/meter/daily-checkin。
func (p *upstreamProfile) checkinActivityStatusURL() string {
	return p.Origin + "/billing/meter/checkin-activity-status"
}

// -----------------------------------------------------------------------------
// 数据结构定义
// -----------------------------------------------------------------------------

type StoredAuth struct {
	Auth    StoredTokens  `json:"auth"`
	Account StoredAccount `json:"account"`
	Edition string        `json:"edition,omitempty"` // 站点标识：cn（国内站，默认）| intl（国际站 www.workbuddy.ai）
}

type StoredTokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
	Domain       string `json:"domain"`
	// 以下为本地续期元数据，官方客户端不读；旧凭据文件缺省为 0，不影响解析。
	RefreshExpiresAt int64 `json:"refreshExpiresAt,omitempty"` // 刷新令牌到期时间（Unix 秒），0=未知
	LastRefreshTime  int64 `json:"lastRefreshTime,omitempty"`  // 最近一次续期成功时间（Unix 秒），0=从未续期
}

type StoredAccount struct {
	UID          string `json:"uid"`
	EnterpriseID string `json:"enterpriseId"`
	Nickname     string `json:"nickname"`
}

type apiEnvelope struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

type tokenData struct {
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	ExpiresIn        int64  `json:"expiresIn"`
	RefreshExpiresIn int64  `json:"refreshExpiresIn"`
	Domain           string `json:"domain"`
}

type accountData struct {
	UID          string `json:"uid"`
	EnterpriseID string `json:"enterpriseId"`
	Nickname     string `json:"nickname"`
}

type authStateData struct {
	State   string `json:"state"`
	AuthURL string `json:"authUrl"`
}

type quotaPackage struct {
	CycleTotalCapacity  string `json:"CycleTotalCapacity"`
	CycleUsedCapacity   string `json:"CycleUsedCapacity"`
	CycleRemainCapacity string `json:"CycleRemainCapacity"`
}

type quotaSummaryData struct {
	Packages []quotaPackage `json:"Packages"`
	// IsPaidUser 为上游「正式付费订阅」标记；Pro 试用用户该字段同样为 false。
	IsPaidUser bool `json:"IsPaidUser"`
	// ProTrialStatus 不能单独证明试用仍有效；必须结合当前权益资源。
	ProTrialStatus any `json:"ProTrialStatus"`
	// SubscriptionPackageCode 为当前订阅包编码，非空表示存在订阅包。
	SubscriptionPackageCode string `json:"SubscriptionPackageCode"`
}

// -----------------------------------------------------------------------------
// 全局状态与配置
// -----------------------------------------------------------------------------

type Config struct {
	Addr               string
	Port               int
	PortExplicit       bool
	WebPort            int
	AdminKey           string
	AuthFile           string
	AuthDir            string
	AuthExplicit       bool // 用户是否显式指定了 -auth（未指定时自动扫描目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json）
	LoginIntl          bool // login -intl：登录国际站 (www.workbuddy.ai，浏览器内完成登录)
	APIKey             string
	APIKeys            []string // 运行时生效的多条模型 Key；cfg.APIKey 是第一条的兼容镜像
	ProxyURL           string
	Verbose            bool
	DebugEnabled       bool   // 仅由工作目录 config.json 的 debug.enabled 控制
	ReloadInterval     int    // 账号池热加载扫描间隔（秒），0 关闭
	MonitorInterval    int    // monitor 状态刷新间隔（秒）
	LogFile            string // monitor 附加展示的日志文件路径
	JournalService     string // monitor 附加展示的 systemd 服务名（journalctl -u）
	LogLines           int    // monitor 展示的最近日志行数
	ModelsRefresh      int    // 官方模型目录刷新间隔（分钟），0 关闭
	AllowPriceProbes   bool   // 仅显式开启后台价格探测；真实生成请求可能消耗积分
	DisablePriceProbes bool   // 旧禁用参数兼容，优先于 AllowPriceProbes；不影响客户端请求及显式 probe 命令
	KeepaliveHours     []int  // 主动续期时刻（本地小时），空表示关闭；到点主动刷新全部账号
	ProbeModels        string // probe 专用：逗号分隔的模型列表
	ProbeLimit         int    // probe 专用：未显式指定模型时的取用数量
	WebUI              bool   // 仅显式 -webui 才启动独立管理端口
	HttpClient         *http.Client
}

// Account 表示一个 CodeBuddy 账号凭据及其运行时状态。
type Account struct {
	Path           string                        // 凭据文件路径
	Auth           *StoredAuth                   // 凭据内容（失效标记恢复时可能为 nil）
	CooldownUntil  time.Time                     // 冷却截止时间（429 频率限制后自动屏蔽到该时间）
	CooldownMsg    string                        // 触发冷却的原因/上游提示
	Disabled       bool                          // 授权失效（token 过期且无法刷新/已撤销）：禁止调度
	AuthInvalid    bool                          // 上游明确判定刷新令牌已撤销：登录失效，优先级高于其他账号状态
	DisabledReason string                        // 失效原因，用于控制台展示
	Nickname       string                        // 失效标记持久化字段：昵称（Auth 为 nil 时使用）
	UID            string                        // 失效标记持久化字段：UID
	Edition        string                        // 站点标识（cn/intl）：失效标记恢复时 Auth 为 nil 也可见
	QuotaTotal     float64                       // 最近一次额度查询返回的周期总额度
	QuotaUsed      float64                       // 最近一次额度查询返回的已用额度
	QuotaRemaining float64                       // 最近一次额度查询返回的剩余额度
	IsPaidUser     bool                          // 是否为付费用户（上游 IsPaidUser 原值）
	PlanLabel      string                        // 官方套餐名称或已知套餐短名称
	PlanCheckedAt  int64                         // 最近成功校验权益的时间；旧快照为0
	PlanStale      bool                          // 最近查询失败，展示时标记旧结果
	QuotaKnown     bool                          // 是否已成功获取过额度
	QuotaExhausted bool                          // 已确认额度为 0；额度扫描发现恢复后自动解除
	QuotaUnlimited bool                          // 企业版 limitNum=-1：分配额度不限，禁止按 0 余额阻断
	ModelStates    map[string]*modelRuntimeState // 按模型隔离的成本、限流和额度阻断状态
	fingerprint    string                        // 凭据文件变更指纹（mtime+size，凭据热加载用）
	lock           sync.RWMutex                  // 凭据维护写锁；模型发送共享读锁，并发数由 concurrent 控制
	refreshRound   uint64                        // 由 lock 保护，同一轮并发 401 共享续期结果

	creditSinceQuota float64 // 额度查询后累计的实际消费，仅供调度估算
	// 续期失败计数（仅内存，重启清零）：单次失败可能是上游抖动，连续失败才判定登录态失效。
	RefreshFailCount int
	LastRefreshError string
}

const (
	modelCostUnknown = "unknown"
	modelCostFree    = "free"
	modelCostPaid    = "paid"
	modelProbeDelay  = 5 * time.Minute

	// modelFreeMinTokens 判定“免费模型”所需的最小样本：上游对极小请求也可能记
	// credit=0（例如探针请求），那不是真正的免费，不能据此让零余额账号请求收费模型。
	modelFreeMinTokens = 100
)

type modelRuntimeState struct {
	CostClass     string
	CooldownUntil time.Time
	QuotaBlocked  bool
	NextProbeAt   time.Time
	LastReason    string
	ObservedAt    time.Time
}

type accountSelectionKind string

const (
	selectionNormal         accountSelectionKind = "normal"
	selectionFreeExhausted  accountSelectionKind = "free_exhausted"
	selectionProbeExhausted accountSelectionKind = "probe_exhausted"
)

// Profile 返回该账号对应的上游站点参数（国内站/国际站）。
func (acc *Account) Profile() *upstreamProfile {
	if acc.Auth != nil {
		return profileForEdition(acc.Auth.Edition)
	}
	return profileForEdition(acc.Edition)
}

// disabledMarker 是授权失效账号的持久化标记（凭据文件删除后用于控制台提示重新登录）。
type disabledMarker struct {
	Path        string `json:"path"`
	Reason      string `json:"reason"`
	DisabledAt  int64  `json:"disabledAt"`
	AuthInvalid bool   `json:"authInvalid,omitempty"`
	Nickname    string `json:"nickname,omitempty"`
	UID         string `json:"uid,omitempty"`
	Edition     string `json:"edition,omitempty"` // 站点标识（cn/intl），用于控制台展示
}

// markerPath 返回与凭据文件同目录的失效标记文件路径。
func markerPath(authPath string) string {
	return authPath + ".disabled"
}

var (
	cfg        Config
	authLock   sync.RWMutex
	currAuth   *StoredAuth
	reqCounter uint64

	accountMu           sync.Mutex        // 账号池保护锁
	accounts            []*Account        // 多账号池（单账号时长度为 1，行为与旧版完全一致）
	rrIndex             int               // 轮询游标
	reloadParseFailures map[string]string // 上次扫描中每个凭据的解析错误，由 accountMu 保护

	quotaScanTrigger = make(chan struct{}, 1)
)

// -----------------------------------------------------------------------------
// 主入口与命令行控制
// -----------------------------------------------------------------------------

func registerAutomaticPriceProbeFlags(fs *flag.FlagSet, target *Config) {
	fs.BoolVar(&target.AllowPriceProbes, "allow-price-probes", false, "允许后台自动价格探测（默认关闭；真实生成请求可能消耗积分）")
	// 兼容旧 systemd / 启动脚本，但不再出现在主要用法说明中。
	// 即使传入 -disable-price-probes=false，也不能绕过显式开启的要求。
	fs.BoolVar(&target.DisablePriceProbes, "disable-price-probes", false, "")
}

func (c Config) automaticPriceProbesAllowed() bool {
	// 两个参数同时出现时，禁用优先，且不依赖命令行参数的排列顺序。
	return c.AllowPriceProbes && !c.DisablePriceProbes
}

func main() {
	if len(os.Args) > 1 {
		first := os.Args[1]
		if first == "help" || first == "-h" || first == "--help" {
			printHelp()
			return
		}
		if first == "version" || first == "-v" || first == "--version" {
			fmt.Printf("WorkBuddy Local Gateway v%s\n", version)
			return
		}
	}

	command := "serve"
	args := os.Args[1:]
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		command = os.Args[1]
		args = os.Args[2:]
	}

	fs := flag.NewFlagSet(command, flag.ExitOnError)
	// legacyAPIKeyFlag 仅用于吞掉旧启动命令里的 -api-key，避免升级后报未知参数而启动失败。
	// 该值不会被任何逻辑读取，也不会产生任何日志或状态变化；用法说明留空，
	// 使其不出现在 --help 与默认参数列表中。
	// TODO(remove): 纯兼容占位，计划在后续版本连同下面这行注册一起删除。
	var legacyAPIKeyFlag string
	fs.StringVar(&cfg.Addr, "addr", "127.0.0.1", "网关监听地址")
	fs.IntVar(&cfg.Port, "port", defaultAPIPort, "API 监听端口（显式传入时覆盖 config.json 的 gateway.apiPort）")
	fs.StringVar(&cfg.AuthFile, "auth", "workbuddy.json", "凭据存储文件路径（支持逗号分隔多个文件实现多账号）")
	fs.StringVar(&cfg.AuthDir, "auth-dir", "", "凭据目录：自动加载目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json 作为多账号池")
	fs.StringVar(&cfg.ProxyURL, "proxy", "", "可选：上游请求代理 (如 http://127.0.0.1:7890)")
	fs.StringVar(&legacyAPIKeyFlag, "api-key", "", "")
	// 自定义参数错误提示，避免默认 PrintDefaults 把兼容占位参数列出来。
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "参数有误，请运行 %s --help 查看可用参数\n", os.Args[0])
	}
	fs.BoolVar(&cfg.Verbose, "verbose", false, "输出详细调试日志")
	fs.BoolVar(&cfg.LoginIntl, "intl", false, "login 专用：登录国际站 (www.workbuddy.ai，浏览器内完成登录)；默认登录国内站")
	fs.IntVar(&cfg.MonitorInterval, "interval", 3, "monitor 状态刷新间隔（秒）")
	fs.IntVar(&cfg.ReloadInterval, "reload-interval", 5, "账号池热加载扫描间隔（秒），0 关闭：运行期自动发现新增/更新/删除的凭据文件，免重启")
	fs.StringVar(&cfg.LogFile, "logfile", "", "monitor 附加跟随的日志文件路径（如 -logfile /var/log/workbuddy-gateway.log）")
	fs.StringVar(&cfg.JournalService, "journal", "", "monitor 附加跟随的 systemd 服务名（Linux 下用 journalctl -u <服务> -f 跟随）")
	fs.IntVar(&cfg.LogLines, "lines", 15, "monitor 每次刷新展示的最近日志行数")
	fs.IntVar(&cfg.ModelsRefresh, "models-refresh", 60, "模型目录刷新间隔（分钟），0 关闭（实时接口 + npm 合并）")
	registerAutomaticPriceProbeFlags(fs, &cfg)
	keepaliveHours := hourList{22}
	fs.Var(&keepaliveHours, "keepalive-hours", "主动续期时刻（本地小时，逗号分隔，默认 22）；留空关闭")
	fs.StringVar(&cfg.ProbeModels, "models", "", "probe 专用：逗号分隔的待探测模型（默认取目录前几个）")
	fs.IntVar(&cfg.ProbeLimit, "limit", 5, "probe 专用：未指定 -models 时探测的模型数量上限")
	fs.BoolVar(&cfg.WebUI, "webui", false, "启用独立网页控制台；管理 Key、API 鉴权与端口由 config.json 配置")
	_ = fs.Parse(args)
	cfg.KeepaliveHours = []int(keepaliveHours)

	// 检测 -auth 是否被显式指定：
	// 若未指定 -auth 且未指定 -auth-dir，则自动扫描当前目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json 组成账号池，
	// 这样把多个凭据文件放进工作目录即可自动多账号，无需手写参数。
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "auth" {
			cfg.AuthExplicit = true
		}
		if f.Name == "port" {
			cfg.PortExplicit = true
		}
	})
	serveCommand := command == "serve" || command == "run" || command == "start"
	if serveCommand || command == "probe" {
		if err := ensureRuntimeConfigFile(runtimeConfigFile); err != nil {
			fmt.Fprintf(os.Stderr, "配置初始化警告: %v（继续使用内存默认值）\n", err)
		}
		if err := loadRuntimeConfig(runtimeConfigFile); err != nil {
			fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
			os.Exit(1)
		}
		ignoreLegacyAPIKeyFlag(legacyAPIKeyFlag)
	}

	// 初始化 HTTP 客户端
	initHTTPClient()
	closeLog := initFileLogging(command)
	defer closeLog()
	if serveCommand || command == "probe" {
		// Config is loaded before logging is initialized. Persist its effective
		// runtime settings now as well, rather than leaving them console-only.
		trace := newTraceID()
		logConcurrentConfig(trace)
		logIdentityRuntimeConfig(trace)
		identityEnabled, identityTarget, identityRules := identitySettingsSummary()
		log.Printf("[配置就绪] traceId=%s identity启用=%t identity目标=%s identity规则数=%d 说明=启动配置已加载，后续修改可热加载；未记录Key或配置正文",
			trace, identityEnabled, identityTarget, identityRules)
	}
	closeDebug := func() {}
	if serveCommand {
		var err error
		closeDebug, err = initDebugLogging()
		if err != nil {
			log.Fatalf("[Debug] 调试日志初始化失败: %v", err)
		}
	}
	defer closeDebug()

	switch command {
	case "serve", "run", "start":
		runServe()
	case "login":
		runLogin()
	case "status":
		runStatus()
	case "refresh":
		runRefresh()
	case "monitor":
		runMonitor()
	case "probe":
		runProbe()
	case "reset":
		runReset()
	case "version", "-v", "--version":
		fmt.Printf("WorkBuddy Local Gateway v%s\n", version)
	default:
		fmt.Printf("未知命令: %s\n\n", command)
		printHelp()
		os.Exit(1)
	}
}

// initFileLogging 将运行日志同时写入控制台和按日期命名的项目日志文件。
func initFileLogging(command string) func() {
	gatewayConfigMu.RLock()
	secrets := append([]string{cfg.AdminKey}, activeAPIKeysLocked()...)
	if gatewaySettings.APIKey != "" {
		secrets = append(secrets, gatewaySettings.APIKey)
	}
	for _, k := range gatewaySettings.APIKeys {
		secrets = append(secrets, k.APIKey)
	}
	gatewayConfigMu.RUnlock()
	registerSecrets(secrets...)
	// 文件初始化失败时，控制台仍要隐藏秘密值。
	log.SetOutput(&redactingLogWriter{writer: os.Stderr})
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		log.Printf("[Log] 无法创建日志目录 %s，将仅输出到控制台: %v", logDir, err)
		return func() {}
	}
	path := filepath.Join(logDir, "gateway-"+time.Now().Format("2006-01-02")+".log")
	f, err := newDailyLogWriter("gateway", ".log")
	if err != nil {
		log.Printf("[Log] 无法打开日志文件 %s，将仅输出到控制台: %v", path, err)
		return func() {}
	}
	log.SetOutput(&redactingLogWriter{writer: io.MultiWriter(os.Stderr, f)})
	log.Printf("[Log] 审计日志已启用，文件=%s，命令=%s，版本=%s", path, command, version)
	// 不在脱敏器内部写日志，避免日志写入再次进入脱敏器。
	log.Printf("[日志脱敏] traceId=%s 阶段=初始化 结果=启用不可变替换器缓存 业务影响=新秘密注册后失效重建；重复注册复用；旧秘密继续保护，不淘汰令牌或裁剪统计",
		newTraceID())
	return func() { _ = f.Close() }
}

func printHelp() {
	fmt.Println(`WorkBuddy Local Gateway - 轻量化跨平台本地 AI 网关
将腾讯 CodeBuddy / 混元反代为标准 OpenAI 协议，支持直接透传任意模型到上游。
支持多账号池：轮询使用多个账号均衡额度；账号触发 429 频率限制后自动冷却屏蔽，
由其余账号代偿，冷却到期自动恢复。

用法:
  workbuddy-gateway [command] [options]

命令:
  serve       启动本地网关 (默认操作)
  login       登录并获取/更新凭据：国内站微信扫码；-intl 登录国际站 (浏览器内完成)
  status      查看账号池状态（含站点、冷却状态与过期时间）
  refresh     手动立即刷新所有账号访问令牌 (Access Token)
  monitor     前台实时监控：周期刷新展示账号状态 + 最近日志 (Ctrl+C 退出)
  probe       主动探测账号对指定模型的免费/收费属性（需 serve 正在运行）
  reset       清空除登录凭据外的全部本地数据（状态/缓存/日志/失效标记），并重新拉取模型与倍率
  version     查看版本信息
  help        查看帮助说明

参数选项:
  -addr <ip>        网关监听地址 (默认: 127.0.0.1)
  -port <port>      网关监听端口 (默认: 8317)
  -auth <path>      凭据文件路径；支持逗号分隔多个文件实现多账号
                    (默认: 自动发现当前目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json)
  -auth-dir <dir>   凭据目录：自动加载目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json 作为账号池
  -intl             login 专用：登录国际站 www.workbuddy.ai（浏览器内完成登录）
  -reload-interval <sec>
                    账号池热加载扫描间隔（默认 5 秒，0 关闭）：运行期自动发现
                    新增/更新/删除的凭据文件，免重启生效
  -models-refresh <min>
                    模型目录刷新间隔（默认 60 分钟，0 关闭）
                    （目录来源：实时接口 + npm 静态包，合并去重）
  -allow-price-probes
                    开启后台自动价格探测（默认关闭）；
                    会发起真实模型生成请求，可能消耗积分，请确认后开启；
                    不影响客户端请求、目录刷新及显式 probe 命令
  -keepalive-hours <h,h,...>
                    主动续期时刻（本地小时，逗号分隔，默认 22）
                    到点主动刷新全部账号登录凭据，不等访问令牌临近过期；
                    留空关闭。只调刷新接口，不请求模型、不消耗额度
  -webui            启用独立网页控制台 (默认 http://<addr>:8316/ui/)：
                    展示账号池/模型统计/日志/config.json/凭据（令牌脱敏），
                    并可切换模型 API Key 校验；管理 Key 与端口在 config.json
                    的 gateway 段配置，管理 Key 为空时可在服务器本机首次生成

probe 选项:
  -auth <path>      只探测指定凭据文件（文件名或路径均可）；默认探测全部账号
  -models <m1,m2>   指定要探测的模型；默认取模型目录前几个
  -limit <n>        未指定 -models 时探测的模型数量（默认 5，上限 50）
  -addr/-port       需与运行中的 serve 一致；模型 API 开启 Key 校验时 probe 自动携带 gateway.apiKey
  -proxy <url>      设置上游转发代理 (例如 http://127.0.0.1:7890 或 socks5://...)
  -verbose          输出详细调试日志 (请求/响应体)

monitor 选项:
  -interval <sec>   状态刷新间隔秒数 (默认: 3)
  -journal <svc>    同时展示 systemd 服务最近日志 (Linux, 如 -journal workbuddy-gateway)
  -logfile <path>   同时展示指定日志文件最近内容 (如 -logfile /var/log/wb.log)
  -lines <n>        每次刷新展示的最近日志行数 (默认: 15)

多账号说明:
  # 默认 login 自动编号 WB001.json 至 WB999.json，也可指定文件
  workbuddy-gateway login -auth workbuddy2.json

  # 登录国际站账号（www.workbuddy.ai，浏览器内完成登录）
  workbuddy-gateway login -intl -auth workbuddy-intl.json

  # 自动发现：把多个凭据文件放进工作目录即可自动多账号（无需任何参数）
  workbuddy-gateway serve        # 自动加载 WB001.json 至 WB999.json 和 workbuddy*.json

  # 启动时指定多个凭据文件（轮询 + 429 自动冷却代偿；国内/国际可混挂）
  workbuddy-gateway serve -auth workbuddy.json,workbuddy2.json

  # 或使用目录模式：目录内所有 WB001.json 至 WB999.json 和 workbuddy*.json 自动组成账号池
  workbuddy-gateway serve -auth-dir ./auths

  # 运行期新增/更新/删除凭据文件会自动热加载（默认每 5 秒），无需重启 serve

示例:
  # 首次使用扫码登录（国内站）
  workbuddy-gateway login

  # 登录国际站（www.workbuddy.ai）
  workbuddy-gateway login -intl

  # 启动本地网关 (监听 127.0.0.1:8317)
  workbuddy-gateway serve

  # 启动网关并指定端口和代理
  workbuddy-gateway serve -port 9000 -proxy http://127.0.0.1:7890`)
}

func initHTTPClient() {
	jar, _ := cookiejar.New(nil)
	headerTimeout, _, _ := upstreamSettings()
	transport := &http.Transport{
		MaxIdleConns:        50,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConnsPerHost: 10,
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: false},
		// 只约束到「收到响应头」为止；流式响应体的长时间传输由 upstreamIdleTimeout 的空闲看门狗保护。
		ResponseHeaderTimeout: headerTimeout,
	}
	if cfg.ProxyURL != "" {
		pURL, err := url.Parse(cfg.ProxyURL)
		if err != nil {
			log.Fatalf("错误: 无效的代理地址 %s: %v", cfg.ProxyURL, err)
		}
		transport.Proxy = http.ProxyURL(pURL)
	}
	// 注意：这里刻意不设置 http.Client.Timeout。
	// 总超时会给整条流设一个硬上限（原为 180s），大请求长时间但持续有输出的流会被中途掐断，
	// 导致上游 usage 丢失、客户端收到不完整响应，并被 CPA 判为 provider 故障而触发 503。
	cfg.HttpClient = &http.Client{
		Transport: &hotConfigTransport{transport: transport},
		Jar:       jar,
	}
}

// idleReadCloser 为上游流式响应体提供「空闲读超时」保护。
// 只要持续有数据到达就不断顺延截止时间；一旦超过 timeout 没有任何新数据，
// 就取消上游请求上下文，使阻塞中的 Read 立即返回错误，从而中断卡死的流。
type idleReadCloser struct {
	rc      io.ReadCloser
	timeout time.Duration
	cancel  context.CancelFunc
	mu      sync.Mutex
	timer   *time.Timer
	last    time.Time // 最近一次读到数据的时刻
	stopped bool
}

func newIdleReadCloser(rc io.ReadCloser, timeout time.Duration, cancel context.CancelFunc) *idleReadCloser {
	b := &idleReadCloser{rc: rc, timeout: timeout, cancel: cancel, last: time.Now()}
	b.mu.Lock()
	b.timer = time.AfterFunc(timeout, b.check)
	b.mu.Unlock()
	return b
}

// check 在计时到期时判断是否真的空闲超时；若期间有新数据到达则按剩余时间续期，
// 避免「数据刚好到达」与「计时器触发」之间的竞态导致误杀活跃流。
func (b *idleReadCloser) check() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return
	}
	idle := time.Since(b.last)
	if idle >= b.timeout {
		b.stopped = true
		b.cancel()
		return
	}
	b.timer.Reset(b.timeout - idle)
}

func (b *idleReadCloser) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.mu.Lock()
		b.last = time.Now() // 有数据到达即视为活跃
		b.mu.Unlock()
	}
	return n, err
}

func (b *idleReadCloser) Close() error {
	b.mu.Lock()
	b.stopped = true
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	b.cancel()
	return b.rc.Close()
}

// -----------------------------------------------------------------------------
// 凭据加载、保存与自动续期
// -----------------------------------------------------------------------------

func loadAuth() (*StoredAuth, error) {
	authLock.RLock()
	if currAuth != nil {
		defer authLock.RUnlock()
		return currAuth, nil
	}
	authLock.RUnlock()

	data, err := os.ReadFile(cfg.AuthFile)
	if err != nil {
		return nil, fmt.Errorf("读取凭据文件失败 (%s): %w", cfg.AuthFile, err)
	}
	var sa StoredAuth
	if err := json.Unmarshal(data, &sa); err != nil {
		return nil, fmt.Errorf("解析凭据文件失败: %w", err)
	}
	if sa.Auth.AccessToken == "" {
		return nil, fmt.Errorf("凭据文件中缺少 AccessToken")
	}
	registerCredentialSecrets(&sa)

	authLock.Lock()
	currAuth = &sa
	authLock.Unlock()
	return &sa, nil
}

func saveAuth(sa *StoredAuth) error {
	registerCredentialSecrets(sa)
	traceID := newTraceID()
	log.Printf("[凭据保存] traceId=%s 文件=%s 阶段=开始 说明=先写入磁盘，成功后再更新当前内存凭据", traceID, cfg.AuthFile)
	dir := filepath.Dir(cfg.AuthFile)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	data, err := json.MarshalIndent(sa, "", "  ")
	if err != nil {
		log.Printf("[凭据保存] traceId=%s 阶段=编码 结果=失败 原因=%v 业务影响=当前内存凭据未切换", traceID, err)
		return err
	}
	if err := os.WriteFile(cfg.AuthFile, data, 0o600); err != nil {
		log.Printf("[凭据保存] traceId=%s 阶段=写入磁盘 结果=失败 原因=%v 业务影响=当前内存凭据未切换", traceID, err)
		return err
	}
	clearDisabledMarker(cfg.AuthFile)
	authLock.Lock()
	currAuth = sa
	authLock.Unlock()
	log.Printf("[凭据保存] traceId=%s 文件=%s 结果=成功 说明=磁盘写入完成，当前内存凭据已更新", traceID, cfg.AuthFile)
	return nil
}

// saveAuthTo 将凭据写入指定路径（多账号模式使用）。
// 写入成功后清除该路径的失效标记（表示账号已重新登录）。
func saveAuthTo(path string, sa *StoredAuth) error {
	return writeAccountAuth(path, sa, true)
}

func writeAccountAuth(path string, sa *StoredAuth, overwrite bool) error {
	registerCredentialSecrets(sa)
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	data, err := json.MarshalIndent(sa, "", "  ")
	if err != nil {
		return err
	}
	// 扫码期间另一个登录可能已写入同名文件。仅显式重新登录和续期允许覆盖。
	flags := os.O_WRONLY | os.O_CREATE
	if overwrite {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("同名凭据已存在，请换一个名字")
		}
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	clearDisabledMarker(path)
	return nil
}

// loadAccountFile 从指定路径读取并解析凭据（不修改全局缓存）。
func loadAccountFile(path string) (*StoredAuth, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取凭据文件失败 (%s): %w", path, err)
	}
	var sa StoredAuth
	if err := json.Unmarshal(data, &sa); err != nil {
		return nil, fmt.Errorf("解析凭据文件失败 (%s): %w", path, err)
	}
	if sa.Auth.AccessToken == "" {
		return nil, fmt.Errorf("凭据文件缺少 AccessToken (%s)", path)
	}
	registerCredentialSecrets(&sa)
	return &sa, nil
}

// isCredentialFile 判断自动发现模式下文件名是否为凭据文件。
// 排除运行时产物：workbuddy-status.json（monitor 状态快照）等。
func isCredentialFile(name string) bool {
	if wbCredentialNumber(name) > 0 {
		return true
	}
	if !strings.HasPrefix(name, "workbuddy") || !strings.HasSuffix(name, ".json") {
		return false
	}
	return name != statusSnapshotFile
}

// collectConfiguredAuthPaths 解析应加载的凭据路径列表：
//  1. -auth-dir 指定目录 → 目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json
//  2. 显式 -auth → 逗号分隔的凭据文件列表（保持用户顺序）
//  3. 均未指定（自动发现模式）→ 扫描当前目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json，
//     这样把多个凭据文件放进工作目录即可自动组成多账号池；若一个都没有则回退默认 cfg.AuthFile
func collectConfiguredAuthPaths() []string {
	var paths []string

	if cfg.AuthDir != "" {
		entries, err := os.ReadDir(cfg.AuthDir)
		if err == nil {
			for _, e := range entries {
				if e.IsDir() || !isCredentialFile(e.Name()) {
					continue
				}
				paths = append(paths, filepath.Join(cfg.AuthDir, e.Name()))
			}
			sort.Strings(paths)
		}
		return paths
	}

	if cfg.AuthExplicit {
		for _, p := range strings.Split(cfg.AuthFile, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				paths = append(paths, p)
			}
		}
		return paths
	}

	// 自动发现模式：扫描当前工作目录（systemd WorkingDirectory 即凭据目录）
	entries, err := os.ReadDir(".")
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !isCredentialFile(e.Name()) {
				continue
			}
			paths = append(paths, e.Name())
		}
		sort.Strings(paths)
	}
	if len(paths) == 0 {
		// 无任何凭据文件时回退默认路径，便于给出"请先 login"的友好提示
		paths = append(paths, cfg.AuthFile)
	}
	return paths
}

// loadAccounts 构建账号池。
// -auth 支持逗号分隔多个凭据文件；-auth-dir 自动加载目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json；
// 两者都未指定时自动发现当前目录下所有 WB001.json 至 WB999.json 和 workbuddy*.json（多账号免参数）。
func loadAccounts() error {
	accountMu.Lock()
	defer accountMu.Unlock()

	accounts = nil
	rrIndex = 0

	for _, p := range collectConfiguredAuthPaths() {
		sa, err := loadAccountFile(p)
		if err != nil {
			log.Printf("[Auth] 跳过无效凭据文件 %s: %v", p, err)
			continue
		}
		fp := ""
		if st, statErr := os.Stat(p); statErr == nil {
			fp = accountFingerprint(st)
		}
		accounts = append(accounts, &Account{Path: p, Auth: sa, Edition: profileForEdition(sa.Edition).Key, fingerprint: fp})
	}

	// 恢复持久化的失效账号标记（凭据文件已删除，仅供控制台提示重新登录）
	loadDisabledMarkers()
	restoreAccountRuntimeStateLocked()
	restoreStatsAccountStatesLocked()

	if len(accounts) == 0 {
		return fmt.Errorf("未找到有效凭据，请先执行 login 命令扫码登录")
	}
	return nil
}

// restoreAccountRuntimeStateLocked 从 monitor 快照恢复额度与模型级账本；调用方持有 accountMu。
func restoreAccountRuntimeStateLocked() {
	data, err := os.ReadFile(statusSnapshotFile)
	if err != nil {
		return
	}
	var snap statusSnapshot
	if json.Unmarshal(data, &snap) != nil {
		return
	}
	byPath := make(map[string]accountSnapshot, len(snap.Accounts))
	for _, state := range snap.Accounts {
		byPath[state.Path] = state
	}
	for _, acc := range accounts {
		state, ok := byPath[acc.Path]
		if !ok || acc.Disabled {
			continue
		}
		acc.QuotaTotal = state.QuotaTotal
		acc.QuotaUsed = state.QuotaUsed
		acc.QuotaRemaining = state.QuotaRemaining
		acc.IsPaidUser = state.IsPaidUser
		acc.PlanLabel = state.PlanLabel
		acc.PlanCheckedAt = state.PlanCheckedAt
		acc.PlanStale = state.PlanStale || state.PlanCheckedAt == 0 ||
			time.Now().Unix()-state.PlanCheckedAt >= 300
		if acc.PlanCheckedAt == 0 {
			acc.PlanLabel = planUnknown // 不沿用旧版本仅凭试用标记猜出的标签。
		}
		acc.QuotaKnown = state.QuotaKnown
		acc.QuotaUnlimited = state.QuotaUnlimited
		acc.QuotaExhausted = state.QuotaExhausted && !state.QuotaUnlimited
		if len(state.ModelStates) == 0 {
			continue
		}
		acc.ModelStates = make(map[string]*modelRuntimeState, len(state.ModelStates))
		for model, saved := range state.ModelStates {
			restored := &modelRuntimeState{
				CostClass: saved.CostClass, CooldownUntil: timeFromUnix(saved.CooldownUntil),
				QuotaBlocked: saved.QuotaBlocked, NextProbeAt: timeFromUnix(saved.NextProbeAt),
				LastReason: saved.LastReason, ObservedAt: timeFromUnix(saved.ObservedAt),
			}
			sanitizeRestoredModelState(restored)
			acc.ModelStates[normalizeModelName(model)] = restored
		}
	}
}

// sanitizeRestoredModelState 修正历史版本写入快照的脏数据。
//
// 旧版本在收到 14018（账号额度耗尽）时会错误地把 CostClass 覆盖成 paid，
// 但 14018 只说明该账号没额度，不能证明模型收费。快照里若出现
// 「QuotaBlocked=true + CostClass=paid + 原因是 14018」这一旧版本特征组合，
// 就把收费属性降回 unknown，交给后续 usage.credit 证据重新学习。
// 新版本不会再产生这种组合（markModelQuotaBlocked 不再改 CostClass）。
func sanitizeRestoredModelState(state *modelRuntimeState) {
	if state == nil || !state.QuotaBlocked || state.CostClass != modelCostPaid {
		return
	}
	reason := strings.ToLower(state.LastReason)
	if strings.Contains(reason, "14018") || strings.Contains(reason, "credits exhausted") ||
		strings.Contains(state.LastReason, "额度已用尽") {
		state.CostClass = modelCostUnknown
	}
}

func timeFromUnix(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	return time.Unix(value, 0)
}

func unixOrZero(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.Unix()
}

// -----------------------------------------------------------------------------
// 凭据热加载：serve 运行期间自动发现凭据文件的新增/更新/删除，免重启收敛账号池
// -----------------------------------------------------------------------------

// accountFingerprint 基于文件 mtime+size 生成凭据文件变更指纹。
func accountFingerprint(st os.FileInfo) string {
	return fmt.Sprintf("%d:%d", st.ModTime().UnixNano(), st.Size())
}

// reloadAccounts 将磁盘上的凭据文件与内存账号池原地收敛（热加载）：
//   - 新增凭据文件 → 自动加入账号池；
//   - 凭据内容变化（重新登录/手动更新）→ 原地替换凭据、清除冷却/失效状态并恢复调度；
//   - 凭据文件被删除 → 移出账号池（已写入失效标记的幻影账号保留，用于提示重新登录）。
//
// 返回本次是否发生变更。调用方需自行处理 accountMu 之外的快照刷新。
func reloadAccounts() bool {
	changed, _ := reloadAccountsResult(newTraceID())
	return changed
}

func reloadAccountsResult(trace string) (bool, error) {
	accountMu.Lock()
	defer accountMu.Unlock()
	if cfg.AuthDir != "" || !cfg.AuthExplicit {
		dir := cfg.AuthDir
		if dir == "" {
			dir = "."
		}
		if _, err := os.ReadDir(dir); err != nil {
			return false, fmt.Errorf("凭据目录不可读取，账号池保持不变")
		}
	}

	changed := false
	var failures []error
	var parseFailures map[string]string
	seen := make(map[string]bool)
	recordParseFailure := func(path string, err error, detail string) {
		failures = append(failures, errors.New(detail))
		if parseFailures == nil {
			parseFailures = make(map[string]string)
		}
		reason := err.Error()
		if reloadParseFailures[path] != reason {
			log.Printf("[Reload] traceId=%s 凭据=%s 阶段=解析 结果=失败 原因=%s 业务影响=%s", trace, path, reason, detail)
		}
		parseFailures[path] = reason
	}

	for _, p := range collectConfiguredAuthPaths() {
		st, err := os.Stat(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, fmt.Errorf("凭据文件无法读取"))
			}
			continue
		}
		seen[p] = true
		fp := accountFingerprint(st)

		var existing *Account
		for _, acc := range accounts {
			if acc.Path == p {
				existing = acc
				break
			}
		}

		if existing == nil {
			// 新凭据文件：加载并加入账号池（文件可能正在写入，失败则下轮重试）
			sa, err := loadAccountFile(p)
			if err != nil {
				recordParseFailure(p, err, "新增凭据不可解析，等待下轮重试")
				continue
			}
			accounts = append(accounts, &Account{
				Path:        p,
				Auth:        sa,
				Edition:     profileForEdition(sa.Edition).Key,
				fingerprint: fp,
			})
			log.Printf("[Reload] traceId=%s 发现新账号凭据 %s（%s），已自动加入账号池", trace, p, profileForEdition(sa.Edition).Label)
			changed = true
			continue
		}

		if existing.fingerprint == fp {
			continue // 未变化
		}

		// 内容变化：原地替换凭据（重新登录或手动更新）
		sa, err := loadAccountFile(p)
		if err != nil {
			// 不更新指纹，下一轮重试（正常写入窗口极短，几乎必在下轮成功）
			recordParseFailure(p, err, "已更新凭据不可解析，保留旧内容，下轮重试")
			continue
		}
		recovered := existing.Disabled
		existing.Auth = sa
		existing.Edition = profileForEdition(sa.Edition).Key
		existing.Disabled = false
		existing.AuthInvalid = false
		existing.RefreshFailCount = 0
		existing.LastRefreshError = ""
		existing.DisabledReason = ""
		existing.CooldownUntil = time.Time{}
		existing.CooldownMsg = ""
		existing.QuotaKnown = false
		existing.creditSinceQuota = 0
		existing.QuotaExhausted = false
		existing.QuotaUnlimited = false
		existing.ModelStates = nil
		existing.fingerprint = fp
		clearDisabledMarker(p)
		if recovered {
			log.Printf("[Reload] traceId=%s 账号 %s 重新登录成功，已自动恢复调度", trace, p)
		} else {
			log.Printf("[Reload] traceId=%s 账号 %s 凭据已更新（热加载，无需重启）", trace, p)
		}
		changed = true
	}

	// 收敛：移除已删除的凭据（失效幻影账号保留）
	kept := make([]*Account, 0, len(accounts))
	for _, acc := range accounts {
		if !seen[acc.Path] && !acc.Disabled {
			log.Printf("[Reload] traceId=%s 凭据文件 %s 已删除，已移出账号池", trace, acc.Path)
			changed = true
			continue
		}
		kept = append(kept, acc)
	}
	accounts = kept
	if len(accounts) > 0 {
		rrIndex %= len(accounts)
	} else {
		rrIndex = 0
	}
	reloadParseFailures = parseFailures
	return changed, errors.Join(failures...)
}

// accountReloaderLoop serve 后台凭据热加载协程：周期扫描凭据变化并原地收敛账号池。
func accountReloaderLoop() {
	interval := time.Duration(cfg.ReloadInterval) * time.Second
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastLogged time.Time
	var previousStatus string
	logScheduledTask("credential_reload", "scheduled", "", newTraceID(), time.Time{}, time.Now().Add(interval), "")
	for tick := range ticker.C {
		next := tick.Add(interval)
		started := time.Now()
		trace := newTraceID()
		changed, err := reloadAccountsResult(trace)
		if changed {
			writeStatusSnapshot() // 立即刷新 monitor 状态文件
			requestQuotaScan()
			// 目录刷新成功后会自动触发价格探测；这里再直接触发一次，
			// 保证「原本没有某站点账号、后来加入」时也能立刻对该站点模型探测。
			requestModelsScan()
			requestModelsProbe()
		}
		status, detail := "success", "扫描完成，凭据没有变化"
		if changed {
			detail = "账号池变化已应用，相关刷新已通知"
		}
		if err != nil {
			status, detail = "partial", safeDebugError(err)
			if strings.HasPrefix(err.Error(), "凭据目录不可读取") {
				status = "failed"
			}
		}
		if shouldLogFrequentTask(status, &lastLogged, &previousStatus, changed) {
			logScheduledTask("credential_reload", "completed", status, trace, started, next, detail)
		}
	}
}

func normalizeModelName(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

func modelStateLocked(acc *Account, model string) *modelRuntimeState {
	if acc.ModelStates == nil {
		acc.ModelStates = make(map[string]*modelRuntimeState)
	}
	model = normalizeModelName(model)
	state := acc.ModelStates[model]
	if state == nil {
		state = &modelRuntimeState{CostClass: modelCostUnknown}
		acc.ModelStates[model] = state
	}
	return state
}

func usableForModelLocked(acc *Account, model string, now time.Time) (accountSelectionKind, bool) {
	if acc.Disabled || acc.CooldownUntil.After(now) {
		return "", false
	}
	model = normalizeModelName(model)
	state := acc.ModelStates[model]
	if state == nil {
		if !acc.QuotaExhausted {
			return selectionNormal, true
		}
		return selectionProbeExhausted, true
	}
	if state.CooldownUntil.After(now) {
		return "", false
	}
	if state.QuotaBlocked {
		return "", false
	}
	if !acc.QuotaExhausted {
		return selectionNormal, true
	}
	if state.CostClass == modelCostFree && !state.QuotaBlocked {
		return selectionFreeExhausted, true
	}
	if state.CostClass == modelCostPaid || now.Before(state.NextProbeAt) {
		return "", false
	}
	return selectionProbeExhausted, true
}

// 调度余额不修改额度快照，未知余额最后使用。
func schedulingBalanceLocked(acc *Account) float64 {
	if acc.QuotaUnlimited {
		return math.Inf(1)
	}
	if !acc.QuotaKnown {
		return -1
	}
	return math.Max(0, acc.QuotaRemaining-acc.creditSinceQuota)
}

// nextAccountForModel 按「免费耗尽账号优先 → 有余额账号 → 零余额未知模型受控探测」选号。
func nextAccountForModel(model string, attempted map[*Account]bool) (*Account, accountSelectionKind, error) {
	// 站点优先级必须在加锁前计算：schedulingSites 会读取账号账本并自行获取 accountMu，
	// 若在持锁期间调用会自锁。语义：该模型「一个站点免费、另一个站点收费」时优先用免费站点，
	// 直到该站点账号全部不可用；收费候选按调度余额选择。
	preferred, paidSites := schedulingSites(model)

	accountMu.Lock()
	defer accountMu.Unlock()

	if len(accounts) == 0 {
		return nil, "", fmt.Errorf("账号池为空")
	}
	allowed := 0
	for _, acc := range accounts {
		if ok, _ := modelAccountAllowed(model, acc, accounts); ok {
			allowed++
		}
	}
	if allowed == 0 && modelAccountRuleConfigured(model) {
		return nil, "", fmt.Errorf("%w: 模型 %s 没有符合账号黑白名单的凭据文件", errModelAccountPolicy, model)
	}
	now := time.Now()

	pick := func(siteFilter func(string) bool) (*Account, accountSelectionKind, bool) {
		for _, wanted := range []accountSelectionKind{selectionFreeExhausted, selectionNormal, selectionProbeExhausted} {
			first, best := -1, -1
			paid := false
			for i := 0; i < len(accounts); i++ {
				idx := (rrIndex + i) % len(accounts)
				acc := accounts[idx]
				if attempted != nil && attempted[acc] {
					continue
				}
				if ok, _ := modelAccountAllowed(model, acc, accounts); !ok {
					continue
				}
				if siteFilter != nil && !siteFilter(accSiteLocked(acc)) {
					continue
				}
				kind, ok := usableForModelLocked(acc, model, now)
				if !ok || kind != wanted {
					continue
				}
				if first < 0 {
					first = idx
				}
				// 免费站点、免费耗尽账号与受控探测维持原轮询。
				if siteFilter != nil || wanted != selectionNormal {
					break
				}
				state := acc.ModelStates[normalizeModelName(model)]
				if paidSites[accSiteLocked(acc)] || state != nil && state.CostClass == modelCostPaid {
					paid = true
				}
				if best < 0 || schedulingBalanceLocked(acc) > schedulingBalanceLocked(accounts[best]) {
					best = idx
				}
			}
			if first < 0 {
				continue
			}
			idx := first
			if paid {
				idx = best
			}
			acc := accounts[idx]
			if wanted == selectionProbeExhausted {
				modelStateLocked(acc, model).NextProbeAt = now.Add(modelProbeDelay)
			}
			rrIndex = (idx + 1) % len(accounts)
			return acc, wanted, true
		}
		return nil, "", false
	}

	if len(preferred) > 0 {
		if acc, kind, ok := pick(func(site string) bool { return preferred[site] }); ok {
			return acc, kind, nil
		}
		log.Printf("[FreeSite] 模型 %s 的免费站点账号当前均不可用，回退到其余站点代偿", model)
	}
	if acc, kind, ok := pick(nil); ok {
		return acc, kind, nil
	}

	disabled, accountCooling, modelCooling, quotaBlocked, probeWaiting, policyBlocked := 0, 0, 0, 0, 0, 0
	earliest := time.Time{}
	for _, acc := range accounts {
		if ok, _ := modelAccountAllowed(model, acc, accounts); !ok {
			policyBlocked++
			continue
		}
		switch {
		case acc.Disabled:
			disabled++
		case acc.CooldownUntil.After(now):
			accountCooling++
			if earliest.IsZero() || acc.CooldownUntil.Before(earliest) {
				earliest = acc.CooldownUntil
			}
		default:
			state := acc.ModelStates[normalizeModelName(model)]
			if state == nil {
				if acc.QuotaExhausted {
					probeWaiting++
				}
				continue
			}
			if state.CooldownUntil.After(now) {
				modelCooling++
				if earliest.IsZero() || state.CooldownUntil.Before(earliest) {
					earliest = state.CooldownUntil
				}
			} else if state.QuotaBlocked || acc.QuotaExhausted && state.CostClass == modelCostPaid {
				quotaBlocked++
			} else if acc.QuotaExhausted && now.Before(state.NextProbeAt) {
				probeWaiting++
			}
		}
	}
	msg := fmt.Sprintf("当前模型 %s 暂无可用账号：账号名单排除=%d，授权失效=%d，账号冷却=%d，模型冷却=%d，额度阻断=%d，等待探测=%d", model, policyBlocked, disabled, accountCooling, modelCooling, quotaBlocked, probeWaiting)
	if !earliest.IsZero() {
		msg += "，最早恢复=" + earliest.Format("2006-01-02 15:04:05")
	}
	return nil, "", fmt.Errorf("%s", msg)
}

func nextAccount() (*Account, error) {
	acc, _, err := nextAccountForModel("", nil)
	return acc, err
}

// markCooldown 将账号屏蔽至指定时间。
func markCooldown(acc *Account, until time.Time, msg string) {
	accountMu.Lock()
	acc.CooldownUntil = until
	acc.CooldownMsg = msg
	accountMu.Unlock()
	log.Printf("[Cooldown] 账号 %s 触发频率限制，自动屏蔽至 %s (提示: %s)",
		acc.Path, until.Format("2006-01-02 15:04:05"), msg)
}

func markModelCooldown(acc *Account, model string, until time.Time, msg string) {
	accountMu.Lock()
	state := modelStateLocked(acc, model)
	state.CooldownUntil = until
	state.LastReason = msg
	accountMu.Unlock()
	log.Printf("[ModelCooldown] 账号 %s 模型 %s 触发模型级频率限制，仅屏蔽该模型至 %s；其他模型仍可调度", acc.Path, model, until.Format("2006-01-02 15:04:05"))
	writeStatusSnapshot()
}

// markModelQuotaBlocked 记录一次「账号额度耗尽」观测。
//
// 注意：14018 的语义是「该账号的额度用光了」，与模型是否收费无关。
// 上游对额度为 0 的账号会整体拒绝（实测连免费模型也返回 14018），
// 因此这里只标记 QuotaBlocked（该账号暂时无法服务该模型），
// 绝不覆盖 CostClass —— 模型收费属性只能由 usage.credit 证据决定。
func markModelQuotaBlocked(acc *Account, model, msg string) {
	accountMu.Lock()
	state := modelStateLocked(acc, model)
	oldClass := state.CostClass
	state.QuotaBlocked = true
	state.LastReason = msg
	state.ObservedAt = time.Now()
	accountMu.Unlock()
	log.Printf("[ModelQuota] 账号 %s 模型 %s 返回额度耗尽(14018)：仅阻断该账号对该模型的调度，账号额度恢复后自动解除；模型收费属性保持=%s，未被本次错误覆盖",
		acc.Path, model, ifEmpty(oldClass, modelCostUnknown))
	writeStatusSnapshot()
}

// markAccountLoginInvalid 停止调度并落盘失效状态，原凭据留待用户重新登录或显式删除。
func markAccountLoginInvalid(acc *Account, reason, trace string) {
	accountMu.Lock()
	if acc.AuthInvalid {
		accountMu.Unlock()
		return
	}
	acc.Disabled = true
	acc.AuthInvalid = true
	acc.DisabledReason = reason
	acc.CooldownUntil = time.Time{}
	path := acc.Path
	nickname := ""
	uid := ""
	edition := ""
	if acc.Auth != nil {
		nickname = acc.Auth.Account.Nickname
		uid = acc.Auth.Account.UID
		edition = profileForEdition(acc.Auth.Edition).Key
		acc.Nickname = nickname
		acc.UID = uid
		acc.Edition = edition
	}
	accountMu.Unlock()

	marker := disabledMarker{
		Path:        path,
		Reason:      reason,
		DisabledAt:  time.Now().Unix(),
		AuthInvalid: true,
		Nickname:    nickname,
		UID:         uid,
		Edition:     edition,
	}
	if data, err := json.MarshalIndent(marker, "", "  "); err == nil {
		if werr := os.WriteFile(markerPath(path), data, 0o600); werr != nil {
			log.Printf("[Auth] traceId=%s 账号=%s 阶段=保存登录失效标记 结果=失败 错误=%v 业务影响=当前进程已停止调度，重启后可能恢复调度", trace, path, werr)
		}
	}
	log.Printf("[Auth] 账号 %s 登录失效，已立即停止调度；凭据保留，请重新登录 traceId=%s 判定依据=%s", path, trace, reason)
	if err := writeStatusSnapshot(); err != nil {
		log.Printf("[Auth] traceId=%s 账号=%s 阶段=刷新状态快照 结果=失败 错误=%v 业务影响=界面需等待下次刷新", trace, path, err)
	}
}

// loadDisabledMarkers 扫描失效标记文件，将其恢复为账号池中的失效账号（Auth 为 nil）。
func loadDisabledMarkers() {
	// 收集标记文件路径：
	// - AuthDir 模式：目录下 *.json.disabled 即为标记文件
	// - 显式 -auth 模式：<凭据路径>.disabled 为标记文件
	// - 自动发现模式：扫描当前目录下所有 *.json.disabled 标记文件
	var markerPaths []string
	if cfg.AuthDir != "" {
		entries, err := os.ReadDir(cfg.AuthDir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(name, ".json.disabled") {
				markerPaths = append(markerPaths, filepath.Join(cfg.AuthDir, name))
			}
		}
	} else if cfg.AuthExplicit {
		for _, p := range strings.Split(cfg.AuthFile, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				markerPaths = append(markerPaths, markerPath(p))
			}
		}
	} else {
		// 自动发现模式：扫描当前工作目录
		entries, err := os.ReadDir(".")
		if err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				name := e.Name()
				if strings.HasSuffix(name, ".json.disabled") && isCredentialFile(strings.TrimSuffix(name, ".disabled")) {
					markerPaths = append(markerPaths, name)
				}
			}
			sort.Strings(markerPaths)
		}
	}

	for _, mp := range markerPaths {
		data, err := os.ReadFile(mp)
		if err != nil {
			continue
		}
		var m disabledMarker
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		// 凭据文件比标记更新，说明用户已重新登录或手动续期，旧标记已过期。
		if fi, statErr := os.Stat(m.Path); statErr == nil {
			if mi, mErr := os.Stat(mp); mErr == nil && fi.ModTime().After(mi.ModTime()) {
				log.Printf("[Auth] 账号 %s 凭据文件比失效标记更新，视为已重新登录，清除失效标记", m.Path)
				_ = os.Remove(mp)
				continue
			}
		}
		// 凭据文件仍在时，标记负责把该账号重新置为失效（保留文件是为了可恢复）。
		// 旧版网页登录可能把绝对路径写进标记，而自动发现使用相对路径。
		markerTarget, markerErr := filepath.Abs(m.Path)
		applied := false
		for _, a := range accounts {
			if a.Path != m.Path {
				loadedTarget, err := filepath.Abs(a.Path)
				if markerErr != nil || err != nil || loadedTarget != markerTarget {
					continue
				}
			}
			a.Disabled = true
			a.AuthInvalid = m.AuthInvalid
			a.DisabledReason = m.Reason
			if a.Nickname == "" {
				a.Nickname = m.Nickname
			}
			if a.UID == "" {
				a.UID = m.UID
			}
			applied = true
			break
		}
		if applied {
			continue
		}
		accounts = append(accounts, &Account{
			Path:           m.Path,
			Disabled:       true,
			AuthInvalid:    m.AuthInvalid,
			DisabledReason: m.Reason,
			Nickname:       m.Nickname,
			UID:            m.UID,
			Edition:        m.Edition,
		})
	}
}

// clearDisabledMarker 在重新登录成功后清除失效标记。
func clearDisabledMarker(path string) {
	mp := markerPath(path)
	if err := os.Remove(mp); err != nil && !os.IsNotExist(err) {
		log.Printf("[Auth] 失效标记清除失败 (%s): %v", mp, err)
	}
}

var resetTimeRe = regexp.MustCompile(`将在\s*(\d{4}-\d{2}-\d{2})\s+(\d{2}:\d{2}:\d{2})\s*(UTC[+-]\d+(?::\d{2})?)?`)

// resetTimeGenericRe 兜底匹配任意「日期 + 时间(可选 UTC 偏移)」片段，
// 用于国际站等英文限流消息（如 "will reset at 2026-09-05 01:57:00 UTC+8"）。
var resetTimeGenericRe = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})[T ](\d{2}:\d{2}:\d{2})(?:\s*(UTC[+-]\d+(?::\d{2})?))?`)

// parseResetTime 从上游 429 错误消息中解析频率限制重置时间。
// 国内站示例: "您的使用量已超出频率限制，将在 2026-09-04 07:48:15 UTC+8 重置"
// 国际站示例: "Your usage has exceeded the rate limit. It will reset at 2026-09-05 01:57:00 UTC+8."
func parseResetTime(s string) (time.Time, bool) {
	m := resetTimeRe.FindStringSubmatch(s)
	if m == nil {
		m = resetTimeGenericRe.FindStringSubmatch(s)
	}
	if m == nil {
		return time.Time{}, false
	}
	return parseDateTimeTZ(m[1], m[2], m[3])
}

// parseDateTimeTZ 按「日期 时间 (可选 UTC 偏移)」解析时间；未提供时区时默认按 UTC+8。
func parseDateTimeTZ(date, clock, zone string) (time.Time, bool) {
	offset := 8 * 3600 // 默认按 UTC+8 解析
	if zone != "" {
		z := zone
		z = strings.TrimPrefix(z, "UTC")
		z = strings.TrimPrefix(z, "utc")
		var h, mi int
		if _, err := fmt.Sscanf(z, "%d:%d", &h, &mi); err == nil {
			offset = h*3600 + mi*60
		} else if _, err := fmt.Sscanf(z, "%d", &h); err == nil {
			offset = h * 3600
		}
	}
	loc := time.FixedZone("UTC", offset)
	t, err := time.ParseInLocation("2006-01-02 15:04:05", date+" "+clock, loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// isRateLimited 判断上游响应是否属于频率限制（429 或 code 6004 / 频率限制提示，含中英文）。
func isRateLimited(statusCode int, body string) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	if strings.Contains(body, `"code":6004`) || strings.Contains(body, "频率限制") || strings.Contains(body, "frequency limit") {
		return true
	}
	low := strings.ToLower(body)
	if strings.Contains(low, "rate limit") || strings.Contains(low, "ratelimit") || strings.Contains(low, "too many requests") {
		return true
	}
	return false
}

func isModelRateLimited(statusCode int, body string) bool {
	// 500/11134 等服务不可用响应也会带 "switch to another model" 文案，
	// 但那是上游模型故障，不是模型级限流；只有 429 才允许进入模型冷却，
	// 否则会逐个账号重试同一请求并放大上游错误。
	if statusCode != http.StatusTooManyRequests {
		return false
	}
	low := strings.ToLower(body)
	return strings.Contains(body, `"code":6004`) || strings.Contains(body, `"code":14003`) ||
		strings.Contains(body, "切换其他模型") || strings.Contains(low, "switch to another model") ||
		strings.Contains(body, "模型繁忙") || strings.Contains(low, "model busy")
}

func isQuotaExhausted(statusCode int, body string) bool {
	if statusCode != http.StatusTooManyRequests && !strings.Contains(body, `"code":14018`) {
		return false
	}
	low := strings.ToLower(body)
	return strings.Contains(body, `"code":14018`) || strings.Contains(body, "额度已用尽") || strings.Contains(low, "credits exhausted")
}

// ensureValidTokenFor 对指定账号检查并刷新令牌（多账号版）。
// 失效账号（Disabled 或 Auth 为 nil）直接跳过，不参与调度。
func ensureValidTokenFor(acc *Account, trace string) error {
	if acc == nil {
		return nil
	}
	accountMu.Lock()
	disabled := acc.Disabled
	hasAuth := acc.Auth != nil
	expiresAt := int64(0)
	if hasAuth {
		expiresAt = acc.Auth.Auth.ExpiresAt
	}
	accountMu.Unlock()
	if disabled || !hasAuth {
		return nil
	}
	now := time.Now()
	if now.Unix() > expiresAt-900 {
		log.Printf("[Auth] traceId=%s 账号 %s Token 需要续期，当前过期时间=%s，刷新阈值=过期前15分钟，开始调用上游刷新接口", trace, acc.Path, time.Unix(expiresAt, 0).Format("2006-01-02 15:04:05"))
		if err := refreshAccountToken(acc, "按需续期", trace); err != nil {
			accountMu.Lock()
			isDisabled := acc.Disabled
			accountMu.Unlock()
			if !isDisabled {
				markCooldown(acc, now.Add(time.Minute), "Token 自动续期失败: "+safeDebugError(err))
				log.Printf("[Auth] traceId=%s 账号=%s 阶段=按需续期 结果=暂时失败 业务影响=本轮跳过该账号，账号短暂冷却，原凭据保留", trace, acc.Path)
			}
			return err
		}
	}
	return nil
}

func ensureValidToken() error {
	sa, err := loadAuth()
	if err != nil {
		return err
	}
	// 如果距过期不足 15 分钟，则自动刷新
	if time.Now().Unix() > sa.Auth.ExpiresAt-900 {
		log.Printf("[Auth] 访问令牌即将或已经过期 (ExpiresAt=%s)，正在自动刷新...", time.Unix(sa.Auth.ExpiresAt, 0).Format("2006-01-02 15:04:05"))
		return doRefreshToken(sa)
	}
	return nil
}

func doRefreshToken(sa *StoredAuth) error {
	if sa == nil || sa.Auth.RefreshToken == "" {
		return fmt.Errorf("无法刷新：缺少 RefreshToken")
	}
	_, observedExpiry, err := refreshTokenPayload(sa)
	if err != nil {
		return err
	}
	if err := saveAuth(sa); err != nil {
		return fmt.Errorf("写回凭据失败: %w", err)
	}
	log.Printf("[Auth] Token 刷新成功！新过期时间: %s", observedExpiryText(observedExpiry))
	return nil
}

// doRefreshTokenFor 刷新指定账号的令牌并保存回其凭据文件（多账号版）。
func doRefreshTokenFor(acc *Account) error {
	return refreshAccountToken(acc, "按需续期", newTraceID())
}

// refreshAccountToken 刷新指定账号的登录凭据并原子写回。
//
// 只有上游明确确认会话失效才停止调度。普通网络错误、5xx 以及未命中标志的
// 401/403 只累计计数并保留原凭据，避免一次抖动就删掉用户凭据。
func refreshAccountToken(acc *Account, reason, trace string) error {
	if acc == nil {
		return fmt.Errorf("无法刷新：账号缺少 RefreshToken 或已失效")
	}

	// 与该账号的上游请求串行，避免刷新过程中请求读到一半更新的 Token。
	acc.lock.Lock()
	defer acc.lock.Unlock()
	return refreshAccountTokenLocked(acc, reason, trace)
}

func refreshAccountTokenLocked(acc *Account, reason, trace string) error {
	accountMu.Lock()
	if acc.Disabled || acc.Auth == nil || acc.Auth.Auth.RefreshToken == "" {
		accountMu.Unlock()
		return fmt.Errorf("无法刷新：账号缺少 RefreshToken 或已失效")
	}
	if reason == "按需续期" && time.Now().Unix() <= acc.Auth.Auth.ExpiresAt-900 {
		accountMu.Unlock()
		log.Printf("[Auth] traceId=%s 账号 %s 按需续期跳过：等待期间其他请求已完成刷新，继续使用有效凭据", trace, acc.Path)
		return nil
	}
	original := acc.Auth
	refreshed := *original
	oldTokens := refreshed.Auth // 覆盖前校验要比对旧凭据，先留存副本。
	path := acc.Path
	oldExpiresAt := refreshed.Auth.ExpiresAt
	accountMu.Unlock()
	acc.refreshRound++

	log.Printf("[Auth] traceId=%s 账号 %s 开始刷新 Token，触发方式=%s，站点=%s，刷新前访问令牌过期时间=%s",
		trace, path, reason, profileForEdition(refreshed.Edition).Label, time.Unix(oldExpiresAt, 0).Format("2006-01-02 15:04:05"))
	status, newExpiresAt, err := refreshTokenPayload(&refreshed)
	if err != nil {
		accountMu.Lock()
		replaced := acc.Auth != original
		accountMu.Unlock()
		if replaced {
			log.Printf("[Auth] traceId=%s 账号 %s 刷新返回前凭据已被重新登录替换，丢弃旧刷新结果，不改变新会话状态", trace, path)
			return nil
		}
		kind := refreshFailureTransient
		if isUpstreamJSONAuthFailure(status, err) {
			kind = refreshFailureSessionDead
		}
		summary := refreshFailureSummary(kind, status, err)
		count := recordRefreshFailure(acc, summary)
		if kind == refreshFailureSessionDead {
			log.Printf("[续期拒绝] traceId=%s 账号=%s HTTP=%d 业务码=%s 原因=%s",
				trace, filepath.Base(path), status, refreshRejectionCode(err), refreshRejectionReason(err))
			markAccountLoginInvalid(acc, "上游拒绝续期：登录失效，请重新登录", trace)
		} else {
			log.Printf("[Auth] traceId=%s 账号=%s 阶段=刷新凭据 结果=临时失败 连续失败=%d 判定=%s 业务影响=未停用账号，保留原凭据等待后续续期",
				trace, path, count, summary)
		}
		return err
	}
	// 覆盖前校验：新凭据必须仍属于同一账号且确实可用，否则保留旧凭据不覆盖。
	err = validateRefreshedCredential(path, &refreshed, oldTokens, trace)
	accountMu.Lock()
	if acc.Auth != original {
		accountMu.Unlock()
		log.Printf("[Auth] traceId=%s 账号 %s 续期期间凭据已替换，忽略旧结果", trace, path)
		return nil
	}
	if err != nil {
		acc.LastRefreshError = "新凭据未通过覆盖前校验: " + err.Error()
		accountMu.Unlock()
		log.Printf("[Auth] traceId=%s 账号 %s 新凭据未通过覆盖前校验，已放弃本次覆盖并保留原凭据；原因=%v 业务影响=账号继续使用原凭据，不销毁、不降级",
			trace, path, err)
		return err
	}
	if err := saveAuthTo(path, &refreshed); err != nil {
		accountMu.Unlock()
		log.Printf("[Auth] traceId=%s 账号 %s Token 已从上游刷新，但写回凭据失败，内存与磁盘均保留旧凭据: %v", trace, path, err)
		return fmt.Errorf("写回凭据失败: %w", err)
	}
	fingerprint := ""
	if st, statErr := os.Stat(path); statErr == nil {
		fingerprint = accountFingerprint(st)
	}
	if !acc.Disabled {
		acc.Auth = &refreshed
		acc.Edition = profileForEdition(refreshed.Edition).Key
		acc.fingerprint = fingerprint
		acc.RefreshFailCount = 0
		acc.LastRefreshError = ""
	}
	accountMu.Unlock()
	log.Printf("[Auth] traceId=%s 账号 %s Token 刷新成功，访问令牌过期时间由 %s 更新为 %s，触发方式=%s，凭据已安全写回，访问期限=%s，刷新期限=%s",
		trace, path, observedExpiryText(oldExpiresAt), observedExpiryText(newExpiresAt), reason,
		expiryChange(oldTokens.AccessToken, oldExpiresAt, refreshed.Auth.AccessToken, newExpiresAt),
		expiryChange(oldTokens.RefreshToken, oldTokens.RefreshExpiresAt, refreshed.Auth.RefreshToken, refreshed.Auth.RefreshExpiresAt))
	writeStatusSnapshot()
	return nil
}

// recordRefreshFailure 累计连续刷新失败次数并返回当前次数。
func recordRefreshFailure(acc *Account, summary string) int {
	accountMu.Lock()
	defer accountMu.Unlock()
	acc.RefreshFailCount++
	acc.LastRefreshError = summary
	return acc.RefreshFailCount
}

// refreshTokenPayload 调用上游刷新接口并更新内存中的令牌字段（不落盘）。
// 按凭据文件中的 edition 路由到对应站点（国内站/国际站）的刷新接口。
// 返回上游 HTTP 状态码（成功或失败时均为实际状态；网络错误为 0）。
// 第二个返回值仅表示本次获得的访问期限，0 表示未知，旧调度时间仍保留。
func refreshTokenPayload(sa *StoredAuth) (int, int64, error) {
	registerCredentialSecrets(sa)
	prof := profileForEdition(sa.Edition)
	var body io.Reader
	headers := func(r *http.Request) {
		if prof.Key == "cn" {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/plain, */*")
			r.Header.Set("X-Requested-With", "XMLHttpRequest")
			r.Header.Set("User-Agent", prof.ClientUA)
			r.Header.Set("X-Product", prof.Product)
			r.Header.Set("X-Client-Version", prof.ClientVer)
			r.Header.Set("X-Client-Platform", "linux")
			r.Header.Set("X-Client-Product", "CodeBuddy")
			r.Header.Set("X-Request-ID", strings.ReplaceAll(uuid.NewString(), "-", ""))
			r.Header.Set("X-Refresh-Token", sa.Auth.RefreshToken)
			r.Header.Set("X-Auth-Refresh-Source", "plugin")
			domain := strings.TrimSpace(sa.Auth.Domain)
			if domain == "" {
				domain = "copilot.tencent.com"
			}
			r.Header.Set("X-Domain", domain)
			if sa.Account.EnterpriseID != "" {
				r.Header.Set("X-Enterprise-Id", sa.Account.EnterpriseID)
			}
			return
		}
		commonHeaders(r, prof)
		r.Header.Set("X-Refresh-Token", sa.Auth.RefreshToken)
		if sa.Account.EnterpriseID != "" {
			r.Header.Set("X-Enterprise-Id", sa.Account.EnterpriseID)
		}
		r.Header.Set("X-Auth-Refresh-Source", "workbuddy")
	}
	if prof.Key == "cn" {
		body = bytes.NewReader([]byte("{}"))
	}

	data, status, err := doJSON(cfg.HttpClient, http.MethodPost, prof.tokenRefreshURL(), headers, body)
	if err != nil {
		return status, 0, fmt.Errorf("上游刷新拒绝 (HTTP %d): %w", status, err)
	}
	var tok tokenData
	if err := json.Unmarshal(data, &tok); err != nil || tok.AccessToken == "" {
		return status, 0, fmt.Errorf("解析新 Token 失败: %w", err)
	}
	registerSecrets(tok.AccessToken, tok.RefreshToken)

	now := time.Now()
	sa.Auth.AccessToken = tok.AccessToken
	refreshRotated := tok.RefreshToken != "" && tok.RefreshToken != sa.Auth.RefreshToken
	if tok.RefreshToken != "" {
		sa.Auth.RefreshToken = tok.RefreshToken
	}
	if tok.Domain != "" {
		sa.Auth.Domain = tok.Domain
	}
	// 缺少相对期限时，使用新令牌的 exp 辅助调度，不能据此代替上游鉴权。
	var observedExpiry int64
	if tok.ExpiresIn > 0 {
		observedExpiry = now.Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	} else if exp, ok := jwtExpiry(tok.AccessToken); ok {
		observedExpiry = exp.Unix()
	}
	if observedExpiry > 0 {
		sa.Auth.ExpiresAt = observedExpiry
	}
	// 刷新令牌到期时间：优先用接口返回的 refreshExpiresIn；接口没给时，
	// 从当前刷新令牌未验签的令牌声明读取，避免在界面上显示成未知。
	if tok.RefreshExpiresIn > 0 {
		sa.Auth.RefreshExpiresAt = now.Add(time.Duration(tok.RefreshExpiresIn) * time.Second).Unix()
	} else if exp, ok := jwtExpiry(sa.Auth.RefreshToken); ok {
		sa.Auth.RefreshExpiresAt = exp.Unix()
	} else if refreshRotated {
		sa.Auth.RefreshExpiresAt = 0
	}
	sa.Auth.LastRefreshTime = now.Unix()
	return status, observedExpiry, nil
}

func parseQuotaCapacity(value string) (float64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	return strconv.ParseFloat(value, 64)
}

// summary 只有额度与历史标记，不能独立判定有效套餐。
// 由完整权益查询成功后替换“待确认”，禁止据试用标记猜成Pro试用。
func planLabelFromSummary(summary quotaSummaryData) string {
	return planUnknown
}

func parseQuotaSummary(data []byte) (total, used, remaining float64, paid bool, plan string, err error) {
	var summary quotaSummaryData
	if err = json.Unmarshal(data, &summary); err != nil {
		return 0, 0, 0, false, "", fmt.Errorf("解析额度响应失败: %w", err)
	}
	for _, pkg := range summary.Packages {
		pkgTotal, parseErr := parseQuotaCapacity(pkg.CycleTotalCapacity)
		if parseErr != nil {
			return 0, 0, 0, false, "", fmt.Errorf("解析总额度 %q 失败: %w", pkg.CycleTotalCapacity, parseErr)
		}
		pkgUsed, parseErr := parseQuotaCapacity(pkg.CycleUsedCapacity)
		if parseErr != nil {
			return 0, 0, 0, false, "", fmt.Errorf("解析已用额度 %q 失败: %w", pkg.CycleUsedCapacity, parseErr)
		}
		pkgRemaining, parseErr := parseQuotaCapacity(pkg.CycleRemainCapacity)
		if parseErr != nil {
			return 0, 0, 0, false, "", fmt.Errorf("解析剩余额度 %q 失败: %w", pkg.CycleRemainCapacity, parseErr)
		}
		total += pkgTotal
		used += pkgUsed
		remaining += pkgRemaining
	}
	return total, used, remaining, summary.IsPaidUser, planLabelFromSummary(summary), nil
}

// parseEnterpriseUsage 把企业分配额度换成网关的总额/已用/剩余。
// credit（或 used_num）是本周期已用，和个人口径的「剩余」相反；
// limitNum（或 limit_num）是分给这个成员的额度。limitNum=-1 表示不限量。
func parseEnterpriseUsage(data []byte) (total, used, remaining float64, unlimited bool, err error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return 0, 0, 0, false, fmt.Errorf("企业额度响应为空")
	}
	var raw map[string]json.RawMessage
	if err = json.Unmarshal(trimmed, &raw); err != nil {
		return 0, 0, 0, false, fmt.Errorf("解析企业额度响应失败: %w", err)
	}
	limit, hasLimit, err := firstEnterpriseNumber(raw, "limitNum", "limit_num")
	if err != nil {
		return 0, 0, 0, false, err
	}
	if !hasLimit {
		return 0, 0, 0, false, fmt.Errorf("企业额度响应缺少 limitNum")
	}
	used, hasUsed, err := firstEnterpriseNumber(raw, "credit", "used_num", "usedNum")
	if err != nil {
		return 0, 0, 0, false, err
	}
	if !hasUsed {
		return 0, 0, 0, false, fmt.Errorf("企业额度响应缺少 credit/used_num")
	}
	if used < 0 || (limit < 0 && limit != -1) {
		return 0, 0, 0, false, fmt.Errorf("企业额度响应包含无效负数")
	}
	if limit == -1 {
		// 不限量没有「剩余<=0」这回事。总额/剩余用 -1 作哨兵，展示层显示「不限」。
		return -1, used, -1, true, nil
	}
	remaining = limit - used
	if remaining < 0 {
		remaining = 0
	}
	return limit, used, remaining, false, nil
}

func firstEnterpriseNumber(raw map[string]json.RawMessage, keys ...string) (float64, bool, error) {
	var value float64
	var present bool
	for _, key := range keys {
		val, ok := raw[key]
		if !ok || string(bytes.TrimSpace(val)) == "null" {
			continue
		}
		num, err := parseEnterpriseJSONNumber(val)
		if err != nil {
			return 0, true, fmt.Errorf("企业额度字段 %s 无法解析", key)
		}
		if present && value != num {
			return 0, true, fmt.Errorf("企业额度同义字段数值冲突")
		}
		value, present = num, true
	}
	return value, present, nil
}

func parseEnterpriseJSONNumber(raw json.RawMessage) (float64, error) {
	raw = bytes.TrimSpace(raw)
	var num float64
	if err := json.Unmarshal(raw, &num); err == nil && !math.IsNaN(num) && !math.IsInf(num, 0) {
		return num, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		num, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err == nil && !math.IsNaN(num) && !math.IsInf(num, 0) {
			return num, nil
		}
	}
	return 0, fmt.Errorf("not a number")
}

// applyQuotaObservation 写入额度并在余额恢复或不限量时解除模型额度阻断。
// 调用方可以持有账号锁；这里只取账号池锁。
func applyQuotaObservation(acc *Account, total, used, remaining float64, unlimited, paid bool, plan string, planOK bool, now time.Time) (wasExhausted, exhausted bool, display string) {
	accountMu.Lock()
	defer accountMu.Unlock()
	wasExhausted = acc.QuotaExhausted
	acc.QuotaTotal = total
	acc.QuotaUsed = used
	acc.QuotaRemaining = remaining
	acc.creditSinceQuota = 0
	acc.QuotaUnlimited = unlimited
	acc.IsPaidUser = paid
	if planOK {
		acc.PlanLabel = plan
		acc.PlanCheckedAt = now.Unix()
		acc.PlanStale = false
	} else {
		if acc.PlanCheckedAt == 0 {
			acc.PlanLabel = planUnknown
		}
		acc.PlanStale = true
	}
	display = planDisplayLabel(acc.PlanLabel, acc.PlanStale)
	acc.QuotaKnown = true
	exhausted = !unlimited && remaining <= 0
	acc.QuotaExhausted = exhausted
	if unlimited || remaining > 0 {
		for _, state := range acc.ModelStates {
			if state == nil {
				continue
			}
			state.QuotaBlocked = false
			state.NextProbeAt = time.Time{}
		}
	}
	return wasExhausted, exhausted, display
}

func formatQuota(value float64) string {
	if value > -0.005 && value < 0.005 {
		value = 0
	}
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(value, 'f', 2, 64), "0"), ".")
}

func formatQuotaAmount(unlimited bool, kind string, value float64) string {
	if unlimited && (kind == "total" || kind == "remaining") {
		return "不限"
	}
	return formatQuota(value)
}

func usageCredit(usage map[string]any) (float64, bool) {
	if usage == nil {
		return 0, false
	}
	value, exists := usage["credit"]
	if !exists {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func usageFromCompletion(data []byte) map[string]any {
	var completion map[string]any
	if json.Unmarshal(data, &completion) != nil {
		return nil
	}
	usage, _ := completion["usage"].(map[string]any)
	return usage
}

func usageNumber(usage map[string]any, key string) (int64, bool) {
	if usage == nil {
		return 0, false
	}
	switch v := usage[key].(type) {
	case float64:
		return int64(v), true
	case float32:
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	case json.Number:
		n, err := v.Int64()
		if err == nil {
			return n, true
		}
		f, err := v.Float64()
		return int64(f), err == nil
	case string:
		s := strings.TrimSpace(v)
		n, err := strconv.ParseInt(s, 10, 64)
		if err == nil {
			return n, true
		}
		f, err := strconv.ParseFloat(s, 64)
		return int64(f), err == nil
	default:
		return 0, false
	}
}

func usageTotalTokens(usage map[string]any) (int64, bool) {
	if n, ok := usageNumber(usage, "total_tokens"); ok {
		return n, true
	}
	prompt, hasPrompt := usageNumber(usage, "prompt_tokens")
	completion, hasCompletion := usageNumber(usage, "completion_tokens")
	if hasPrompt || hasCompletion {
		return prompt + completion, true
	}
	return 0, false
}

func observeModelCredit(r *http.Request, acc *Account, model string, usage map[string]any, reqID uint64) {
	trace := debugTraceID(r)
	if trace == "" {
		trace = newTraceID()
	}
	credit, ok := usageCredit(usage)
	if !ok || acc == nil || !validRateCredit(credit) {
		log.Printf("[倍率来源] traceId=%s requestId=%d 阶段=实测校验 模型=%s 结果=跳过 原因=缺少有效usage.credit或账号 业务影响=保留上次可信来源，缺失不当作免费", trace, reqID, normalizeModelName(model))
		return
	}
	// credit=0 只有样本足够大时才判定为免费：极小请求（例如探针）上游也可能记 0，
	// 那不代表该模型真的免费，不能据此让零余额账号去请求收费模型。
	if credit <= 0 {
		total, hasTotal := usageTotalTokens(usage)
		if !hasTotal || total < modelFreeMinTokens {
			log.Printf("[ModelCost] requestId=%d 账号 %s 模型 %s credit=0 但样本过小（total_tokens=%d < %d），忽略本次免费判定 traceId=%s",
				reqID, acc.Path, model, total, modelFreeMinTokens, trace)
			return
		}
	}
	accountMu.Lock()
	state := modelStateLocked(acc, model)
	oldClass := state.CostClass
	if credit <= 0 {
		state.CostClass = modelCostFree
		state.QuotaBlocked = false
	} else {
		state.CostClass = modelCostPaid
		if acc.QuotaKnown && !acc.QuotaUnlimited {
			acc.creditSinceQuota += credit
		}
	}
	state.ObservedAt = time.Now()
	quotaExhausted := acc.QuotaExhausted
	path := acc.Path
	site := acc.Profile().Key
	accountMu.Unlock()
	recordModelCostClass(model, site, credit <= 0)
	total, _ := usageTotalTokens(usage)
	recordRateUsage(site, model, credit, total, time.Now(), reqID, trace)

	if credit <= 0 {
		if oldClass != modelCostFree {
			log.Printf("[ModelCost] requestId=%d 账号 %s 站点=%s 模型 %s 实测 usage.credit=0，已学习为免费模型 traceId=%s", reqID, path, site, model, trace)
		}
		if quotaExhausted {
			log.Printf("[FreeModel] requestId=%d 站点=%s 请求的是免费模型 %s，已明确使用付费余额耗尽账号 %s 完成请求，usage.credit=0", reqID, site, model, path)
		}
	} else if oldClass != modelCostPaid {
		log.Printf("[ModelCost] requestId=%d 账号 %s 站点=%s 模型 %s 实测 usage.credit=%s，已学习为收费模型 traceId=%s", reqID, path, site, model, formatQuota(credit), trace)
	}
	writeStatusSnapshot()
}

// refreshAccountQuota 通过用户中心只读计费接口刷新账号额度，不记录或回传 Token。
func refreshAccountQuota(ctx context.Context, acc *Account) error {
	if acc == nil {
		return nil
	}
	if !lockAccountWithContext(ctx, &acc.lock) {
		return ctx.Err()
	}
	defer acc.lock.Unlock()

	accountMu.Lock()
	if acc.Disabled || acc.Auth == nil || acc.Auth.Auth.AccessToken == "" {
		accountMu.Unlock()
		return nil
	}
	auth := *acc.Auth
	path := acc.Path
	prof := acc.Profile()
	accountMu.Unlock()

	traceID := uuid.NewString()
	enterpriseID := strings.TrimSpace(auth.Account.EnterpriseID)
	if enterpriseID != "" {
		return refreshEnterpriseAccountQuota(ctx, acc, auth, path, prof, traceID, enterpriseID)
	}
	log.Printf("[Quota] traceId=%s 账号 %s 开始查询额度，站点=%s，接口=%s", traceID, path, prof.Label, prof.quotaSummaryURL())
	headers := func(r *http.Request) {
		commonHeaders(r, prof)
		r.Header.Set("Authorization", "Bearer "+auth.Auth.AccessToken)
		r.Header.Set("X-Client-Platform", "web")
		r.Header.Set("X-Trace-ID", traceID)
	}
	data, status, err := doJSONContext(ctx, cfg.HttpClient, http.MethodPost, prof.quotaSummaryURL(), headers, strings.NewReader("{}"))
	if err != nil {
		markAccountPlanStale(acc)
		log.Printf("[Quota] traceId=%s 账号 %s 查询额度失败，HTTP=%d，保留上一次额度数据，套餐标记待刷新", traceID, path, status)
		return err
	}
	total, used, remaining, paid, plan, err := parseQuotaSummary(data)
	if err != nil {
		markAccountPlanStale(acc)
		log.Printf("[Quota] traceId=%s 账号 %s 查询额度响应无法解析，保留上一次额度数据，套餐标记待刷新", traceID, path)
		return err
	}
	var summary quotaSummaryData
	_ = json.Unmarshal(data, &summary) // parseQuotaSummary 已校验。
	now := time.Now()
	resources, planErr := fetchPlanResources(ctx, prof, headers, traceID, path, now)
	if planErr == nil {
		plan, planErr = identifyPlan(prof.Key, summary, resources, now)
	}
	wasExhausted, exhausted, plan := applyQuotaObservation(acc, total, used, remaining, false, paid, plan, planErr == nil, now)
	if planErr != nil {
		log.Printf("[套餐判断] traceId=%s 账号=%s 结果=待确认 原因=%v 显示=%s 业务影响=额度仍更新，不把接口失败误报为免费或试用", traceID, path, planErr, plan)
	} else {
		log.Printf("[套餐判断] traceId=%s 账号=%s 有效期校验时间=%s 资源数=%d 显示=%s 结果=完整权益校验成功", traceID, path, now.Format(time.RFC3339), len(resources), plan)
	}
	switch {
	case !wasExhausted && exhausted:
		log.Printf("[Quota] traceId=%s 账号 %s 额度查询成功，总额度=%s，已用=%s，剩余=%s，付费用户=%t，套餐=%s；账号已冻结调度，等待额度恢复", traceID, path, formatQuota(total), formatQuota(used), formatQuota(remaining), paid, plan)
	case wasExhausted && !exhausted:
		log.Printf("[Quota] traceId=%s 账号 %s 额度已恢复，总额度=%s，已用=%s，剩余=%s，付费用户=%t，套餐=%s；账号已自动解除冻结并恢复调度", traceID, path, formatQuota(total), formatQuota(used), formatQuota(remaining), paid, plan)
	default:
		log.Printf("[Quota] traceId=%s 账号 %s 额度查询成功，总额度=%s，已用=%s，剩余=%s，付费用户=%t，套餐=%s", traceID, path, formatQuota(total), formatQuota(used), formatQuota(remaining), paid, plan)
	}
	return nil
}

// refreshEnterpriseAccountQuota 只查询企业成员被分配的额度。
// 外部项目实测个人 get-user-resource* 对企业号为空，不能据此把账号判成剩余 0。
// 调用方已持有 acc.lock。
func refreshEnterpriseAccountQuota(ctx context.Context, acc *Account, auth StoredAuth, path string, prof *upstreamProfile, traceID, enterpriseID string) error {
	endpoint := prof.enterpriseUsageURL()
	log.Printf("[Quota] traceId=%s 账号 %s 开始查询企业分配额度，站点=%s，接口=%s，企业身份=已识别，说明=不请求个人资源包 get-user-resource，避免空包被当成剩余 0", traceID, path, prof.Label, endpoint)
	headers := func(r *http.Request) {
		commonHeaders(r, prof)
		r.Header.Set("Authorization", "Bearer "+auth.Auth.AccessToken)
		r.Header.Set("X-Client-Platform", "web")
		r.Header.Set("X-Trace-ID", traceID)
		r.Header.Set("X-Enterprise-Id", enterpriseID)
		r.Header.Set("X-Tenant-Id", enterpriseID)
		if auth.Account.UID != "" {
			r.Header.Set("X-User-Id", strings.TrimSpace(auth.Account.UID))
		}
		if auth.Auth.Domain != "" {
			r.Header.Set("X-Domain", auth.Auth.Domain)
		}
	}
	data, status, err := doJSONContext(ctx, cfg.HttpClient, http.MethodPost, endpoint, headers, strings.NewReader("{}"))
	if err != nil {
		markAccountPlanStale(acc)
		log.Printf("[Quota] traceId=%s 账号 %s 企业额度查询失败，HTTP=%d，保留上一次额度，业务影响=不把失败当成剩余 0，本轮不解除也不新增强制阻断", traceID, path, status)
		return err
	}
	total, used, remaining, unlimited, err := parseEnterpriseUsage(data)
	if err != nil {
		markAccountPlanStale(acc)
		log.Printf("[Quota] traceId=%s 账号 %s 企业额度响应无法解析，保留上一次额度，原因=%v，业务影响=不把坏数据当成剩余 0", traceID, path, err)
		return err
	}
	now := time.Now()
	wasExhausted, exhausted, plan := applyQuotaObservation(acc, total, used, remaining, unlimited, false, planEnterprise, true, now)
	log.Printf("[套餐判断] traceId=%s 账号=%s 结果=%s 说明=企业号没有个人套餐资源包，不调用 get-user-resource，显示=%s", traceID, path, planEnterprise, plan)
	totalText := formatQuotaAmount(unlimited, "total", total)
	remainText := formatQuotaAmount(unlimited, "remaining", remaining)
	switch {
	case !wasExhausted && exhausted:
		log.Printf("[Quota] traceId=%s 账号 %s 企业额度计算=limitNum %s - credit %s，剩余=%s，不限量=%t，套餐=%s；分配额度已用完，收费模型暂停调度", traceID, path, totalText, formatQuota(used), remainText, unlimited, plan)
	case wasExhausted && !exhausted:
		log.Printf("[Quota] traceId=%s 账号 %s 企业额度已恢复，计算=limitNum %s - credit %s，剩余=%s，不限量=%t，套餐=%s；已解除此前因个人空包或 14018 造成的额度阻断", traceID, path, totalText, formatQuota(used), remainText, unlimited, plan)
	default:
		log.Printf("[Quota] traceId=%s 账号 %s 企业额度查询成功，计算=limitNum %s - credit %s，剩余=%s，不限量=%t，套餐=%s", traceID, path, totalText, formatQuota(used), remainText, unlimited, plan)
	}
	return nil
}

func lockAccountWithContext(ctx context.Context, mu interface{ TryLock() bool }) bool {
	return tryAccountLockWithContext(ctx, mu.TryLock)
}

func tryAccountLockWithContext(ctx context.Context, tryLock func() bool) bool {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return false
		}
		if tryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func refreshAllAccountQuotas(ctx context.Context, done chan<- struct{}, schedule ...time.Time) {
	defer close(done)
	next := time.Time{}
	if len(schedule) > 0 {
		next = schedule[0]
	}
	trace, started := startScheduledTask("quota_scan", next)
	accountMu.Lock()
	accs := append([]*Account(nil), accounts...)
	accountMu.Unlock()
	log.Printf("[Quota] 开始批量更新额度，账号数=%d", len(accs))
	processed, failed := 0, 0
	for _, acc := range accs {
		if err := ctx.Err(); err != nil {
			log.Printf("[Quota] 本轮额度更新被取消，尚未扫描的账号将等待下一轮: %v", err)
			break
		}
		accountCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := refreshAccountQuota(accountCtx, acc)
		processed++
		cancel()
		if err != nil {
			failed++
			log.Printf("[Quota] 账号 %s 本轮额度更新未完成: %v", acc.Path, err)
		} else {
			accountMu.Lock()
			if acc != nil && !acc.Disabled && acc.PlanStale {
				failed++
			}
			accountMu.Unlock()
		}
	}
	wroteSnapshot, snapshotErr := refreshStatusSnapshot(trace)
	log.Printf("[Quota] traceId=%s 本轮额度更新完成 快照已写入=%t 快照错误=%s", trace, wroteSnapshot, safeDebugError(snapshotErr))
	status := "success"
	if ctx.Err() != nil {
		status = "cancelled"
	} else if len(accs) == 0 {
		status = "skipped"
	} else if failed == len(accs) {
		status = "failed"
	} else if failed > 0 || snapshotErr != nil {
		status = "partial"
	}
	logScheduledTask("quota_scan", "completed", status, trace, started, next, fmt.Sprintf("账号=%d，已检查=%d，额度/套餐异常=%d，快照失败=%t", len(accs), processed, failed, snapshotErr != nil))
}

func backgroundQuotaRefresher() {
	const interval = 300 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	next := time.Now().Add(interval)
	var cancel context.CancelFunc
	var done chan struct{}
	start := func() {
		if cancel != nil && done != nil {
			select {
			case <-done:
			default:
				log.Printf("[Quota] 新一轮额度扫描到达，正在强制取消上一轮未完成的请求")
				cancel()
			}
		}
		ctx, nextCancel := context.WithCancel(context.Background())
		cancel = nextCancel
		done = make(chan struct{})
		go refreshAllAccountQuotas(ctx, done, next)
	}
	start()
	for {
		select {
		case tick := <-ticker.C:
			next = tick.Add(interval)
			start()
		case <-quotaScanTrigger:
			log.Printf("[Quota] 凭据池发生变化，立即触发一轮额度扫描")
			start()
		}
	}
}

func requestQuotaScan() {
	select {
	case quotaScanTrigger <- struct{}{}:
	default:
	}
}

func isAlreadyCheckedIn(status int, message string) bool {
	if status == 0 && message == "" {
		return false
	}
	low := strings.ToLower(message)
	return strings.Contains(message, `"code":10001`) || strings.Contains(message, `"code":14001`) ||
		strings.Contains(message, "已签到") || strings.Contains(low, "already checked in")
}

// checkinAccount is the single-attempt transport. Only the persisted scheduler
// calls it automatically; credential events never invoke it directly.
func checkinAccount(ctx context.Context, acc *Account) (string, error) {
	return checkinAccountWithTrace(ctx, acc, newTraceID())
}

// -----------------------------------------------------------------------------
// CLI 子命令实现: login, status, refresh
// -----------------------------------------------------------------------------

// formatAccountStatus 生成单个账号的完整状态文本（status 命令与 serve 启动横幅共用）。
// idx 从 1 开始的账号序号；now 为当前时间（用于冷却/过期判定）。
func formatAccountStatus(acc *Account, idx int, now time.Time) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("\n--- 账号 #%d ---\n", idx))
	sb.WriteString(fmt.Sprintf("凭据文件:     %s\n", acc.Path))
	prof := acc.Profile()
	sb.WriteString(fmt.Sprintf("站点:         %s (%s)\n", prof.Label, strings.TrimPrefix(prof.Base, "https://")))
	sb.WriteString(fmt.Sprintf("签到:         %s（北京时间 %s）\n", checkinDisplay(dailyCheckins.view(checkinTargetLocked(acc), now), prof.Key, now), checkinDay(now)))

	if acc.Disabled {
		// 失效账号（Auth 可能为 nil：凭据文件已删除，信息来自失效标记）
		nickname := acc.Nickname
		uid := acc.UID
		if acc.Auth != nil {
			nickname = acc.Auth.Account.Nickname
			uid = acc.Auth.Account.UID
		}
		sb.WriteString(fmt.Sprintf("用户昵称:     %s\n", ifEmpty(nickname, "(未知)")))
		sb.WriteString(fmt.Sprintf("用户 UID:     %s\n", ifEmpty(uid, "(未知)")))
		if acc.AuthInvalid {
			sb.WriteString("账号状态:     登录失效（禁止调度）\n")
		} else {
			sb.WriteString("账号状态:     授权失效（禁止调度）\n")
		}
		sb.WriteString(fmt.Sprintf("失效原因:     %s\n", truncate(acc.DisabledReason, 200)))
		sb.WriteString(fmt.Sprintf("处理建议:     请重新执行: workbuddy-gateway login -auth %s\n", acc.Path))
		return sb.String()
	}

	if acc.Auth == nil {
		return sb.String()
	}

	expTime := time.Unix(acc.Auth.Auth.ExpiresAt, 0)
	remaining := time.Until(expTime)
	statusStr := "有效"
	if remaining <= 0 {
		statusStr = "已过期"
	}

	sb.WriteString(fmt.Sprintf("用户昵称:     %s\n", acc.Auth.Account.Nickname))
	sb.WriteString(fmt.Sprintf("用户 UID:     %s\n", acc.Auth.Account.UID))
	sb.WriteString(fmt.Sprintf("企业 ID:      %s\n", ifEmpty(acc.Auth.Account.EnterpriseID, "(个人账号)")))
	sb.WriteString(fmt.Sprintf("认证域名:     %s\n", ifEmpty(acc.Auth.Auth.Domain, "www.codebuddy.cn")))
	sb.WriteString(formatRenewalStatus(acc))
	sb.WriteString(fmt.Sprintf("套餐:         %s\n", planDisplayLabel(acc.PlanLabel, acc.PlanStale)))
	if acc.PlanStale {
		sb.WriteString("              * 权益查询失败，待刷新；名称可能是上次成功结果。\n")
	}
	if acc.QuotaKnown {
		sb.WriteString(fmt.Sprintf("额度:         总额度 %s / 已用 %s / 剩余 %s\n",
			formatQuotaAmount(acc.QuotaUnlimited, "total", acc.QuotaTotal),
			formatQuotaAmount(acc.QuotaUnlimited, "used", acc.QuotaUsed),
			formatQuotaAmount(acc.QuotaUnlimited, "remaining", acc.QuotaRemaining)))
	}
	if acc.CooldownUntil.After(now) {
		sb.WriteString(fmt.Sprintf("冷却状态:     冷却中 (解封: %s, 剩余 %v)\n",
			acc.CooldownUntil.Format("2006-01-02 15:04:05"),
			time.Until(acc.CooldownUntil).Round(time.Minute)))
		sb.WriteString(fmt.Sprintf("冷却原因:     %s\n", truncate(acc.CooldownMsg, 120)))
	} else {
		sb.WriteString("冷却状态:     可用\n")
	}
	sb.WriteString(fmt.Sprintf("Token 状态:   %s\n", statusStr))
	sb.WriteString(fmt.Sprintf("过期时间:     %s (剩余 %v)\n", expTime.Format("2006-01-02 15:04:05"), remaining.Round(time.Minute)))
	return sb.String()
}

func runStatus() {
	if err := loadAccounts(); err != nil {
		fmt.Printf("未找到有效凭据: %v\n请先执行: workbuddy-gateway login 扫码登录。\n", err)
		return
	}

	accountMu.Lock()
	defer accountMu.Unlock()

	fmt.Println("================== WorkBuddy 账号池状态 ==================")
	fmt.Printf("账号总数: %d\n", len(accounts))
	now := time.Now()
	for i, acc := range accounts {
		fmt.Print(formatAccountStatus(acc, i+1, now))
	}
	fmt.Println("\n=======================================================")
}

func runRefresh() {
	if err := loadAccounts(); err != nil {
		fmt.Printf("读取凭据失败: %v\n", err)
		return
	}
	accountMu.Lock()
	accs := append([]*Account(nil), accounts...)
	accountMu.Unlock()
	if len(accs) == 0 {
		fmt.Println("账号池为空")
		return
	}
	ok := 0
	fail := 0
	skipped := 0
	for i, acc := range accs {
		fmt.Printf("正在刷新账号 #%d (%s)... ", i+1, acc.Path)
		accountMu.Lock()
		disabled := acc.Disabled || acc.Auth == nil
		accountMu.Unlock()
		if disabled {
			fmt.Printf("跳过（授权失效，请重新登录）\n")
			skipped++
			continue
		}
		if err := doRefreshTokenFor(acc); err != nil {
			fmt.Printf("失败: %v\n", err)
			fail++
		} else {
			fmt.Println("成功")
			ok++
		}
	}
	fmt.Printf("\n刷新完成: 成功 %d 个，失败 %d 个，跳过 %d 个（授权失效）\n", ok, fail, skipped)
}

// -----------------------------------------------------------------------------
// 状态快照与前台实时监控 (monitor)
// -----------------------------------------------------------------------------

// accountSnapshot 是写入状态快照文件的单个账号状态。
type accountSnapshot struct {
	Alerts            []accountAlertMark `json:"alerts,omitempty"`
	Path              string             `json:"path"`
	SchedulingEnabled *bool              `json:"schedulingEnabled,omitempty"`
	SchedulingReason  string             `json:"schedulingReason,omitempty"`
	Edition           string             `json:"edition,omitempty"` // 站点标识（cn/intl）
	Nickname          string             `json:"nickname"`
	UID               string             `json:"uid"`
	State             string             `json:"state"` // active | cooldown | paid_exhausted | expired | auth_invalid | disabled
	CooldownUntil     int64              `json:"cooldownUntil,omitempty"`
	CooldownMsg       string             `json:"cooldownMsg,omitempty"`
	DisabledReason    string             `json:"disabledReason,omitempty"`
	TokenExpiresAt    int64              `json:"tokenExpiresAt,omitempty"`
	QuotaTotal        float64            `json:"quotaTotal,omitempty"`
	QuotaUsed         float64            `json:"quotaUsed,omitempty"`
	QuotaRemaining    float64            `json:"quotaRemaining"`
	IsPaidUser        bool               `json:"isPaidUser"`
	PlanLabel         string             `json:"planLabel,omitempty"` // 官方套餐名称或已知短名称
	PlanCheckedAt     int64              `json:"planCheckedAt,omitempty"`
	PlanStale         bool               `json:"planStale,omitempty"`
	// 登录续期状态：刷新令牌到期时间与最近成功续期时间，便于提前发现需要重新登录的账号。
	RefreshExpiresAt int64                         `json:"refreshExpiresAt,omitempty"`
	LastRefreshTime  int64                         `json:"lastRefreshTime,omitempty"`
	RefreshFailCount int                           `json:"refreshFailCount,omitempty"`
	QuotaKnown       bool                          `json:"quotaKnown,omitempty"`
	QuotaExhausted   bool                          `json:"quotaExhausted,omitempty"`
	QuotaUnlimited   bool                          `json:"quotaUnlimited,omitempty"`
	ModelStates      map[string]modelStateSnapshot `json:"modelStates,omitempty"`
	FreeModels       int                           `json:"freeModels,omitempty"` // 旧版快照兼容字段；账号表不再显示，不参与调度
	ModelCooldowns   int                           `json:"modelCooldowns,omitempty"`
	Checkin          checkinStatusSnapshot         `json:"checkin"`
}

type modelStateSnapshot struct {
	CostClass     string `json:"costClass,omitempty"`
	CooldownUntil int64  `json:"cooldownUntil,omitempty"`
	QuotaBlocked  bool   `json:"quotaBlocked,omitempty"`
	NextProbeAt   int64  `json:"nextProbeAt,omitempty"`
	LastReason    string `json:"lastReason,omitempty"`
	ObservedAt    int64  `json:"observedAt,omitempty"`
}

// statusSnapshot 是写入 workbuddy-status.json 的完整快照。
type statusSnapshot struct {
	AlertSource  string              `json:"alertSource,omitempty"`
	UpdatedAt    int64               `json:"updatedAt"`
	Accounts     []accountSnapshot   `json:"accounts"`
	Models       []modelStatSnapshot `json:"models,omitempty"`
	ModelCatalog []modelStatSnapshot `json:"modelCatalog,omitempty"` // 管理页完整模型目录，含停用项。
	checkedAt    int64               // 最近一次成功检查，仅用于进程内新鲜度，不写入 JSON。
}

// writeStatusSnapshot 立即检查状态；变更时原子更新 monitor 读取的文件。
func writeStatusSnapshot() error {
	_, err := refreshStatusSnapshot(newTraceID())
	return err
}

func refreshStatusSnapshot(trace string) (bool, error) {
	statusSnapshotWriteMu.Lock()
	defer statusSnapshotWriteMu.Unlock()
	now := time.Now()
	return persistStatusSnapshot(buildStatusSnapshot(now, trace))
}

func buildStatusSnapshot(now time.Time, trace string) statusSnapshot {
	accountMu.Lock()
	snap := statusSnapshot{UpdatedAt: now.Unix()}
	for _, acc := range accounts {
		as := accountSnapshot{Path: acc.Path, Edition: acc.Profile().Key}
		as.Checkin = dailyCheckins.view(checkinTargetLocked(acc), now)
		as.QuotaTotal = acc.QuotaTotal
		as.QuotaUsed = acc.QuotaUsed
		as.QuotaRemaining = acc.QuotaRemaining
		as.IsPaidUser = acc.IsPaidUser
		as.PlanLabel = acc.PlanLabel
		as.PlanCheckedAt = acc.PlanCheckedAt
		as.PlanStale = acc.PlanStale
		as.RefreshFailCount = acc.RefreshFailCount
		if acc.Auth != nil {
			as.RefreshExpiresAt = acc.Auth.Auth.RefreshExpiresAt
			as.LastRefreshTime = acc.Auth.Auth.LastRefreshTime
			if as.RefreshExpiresAt == 0 {
				// 旧凭据或手工导入的凭据没有该字段，从未验签的令牌声明补一个展示值。
				if exp, ok := jwtExpiry(acc.Auth.Auth.RefreshToken); ok {
					as.RefreshExpiresAt = exp.Unix()
				}
			}
		}
		as.QuotaKnown = acc.QuotaKnown
		as.QuotaExhausted = acc.QuotaExhausted
		as.QuotaUnlimited = acc.QuotaUnlimited
		if len(acc.ModelStates) > 0 {
			as.ModelStates = make(map[string]modelStateSnapshot, len(acc.ModelStates))
			for model, state := range acc.ModelStates {
				if state.CooldownUntil.After(now) {
					as.ModelCooldowns++
				}
				as.ModelStates[model] = modelStateSnapshot{
					CostClass: state.CostClass, CooldownUntil: unixOrZero(state.CooldownUntil),
					QuotaBlocked: state.QuotaBlocked, NextProbeAt: unixOrZero(state.NextProbeAt),
					LastReason: state.LastReason, ObservedAt: unixOrZero(state.ObservedAt),
				}
			}
		}
		switch {
		case acc.Disabled:
			as.State = "disabled"
			if acc.AuthInvalid {
				as.State = "auth_invalid"
			}
			as.DisabledReason = acc.DisabledReason
			if acc.Auth != nil {
				as.Nickname = acc.Auth.Account.Nickname
				as.UID = acc.Auth.Account.UID
			} else {
				as.Nickname = acc.Nickname
				as.UID = acc.UID
			}
		case acc.CooldownUntil.After(now):
			as.State = "cooldown"
			as.CooldownUntil = acc.CooldownUntil.Unix()
			as.CooldownMsg = acc.CooldownMsg
			if acc.Auth != nil {
				as.Nickname = acc.Auth.Account.Nickname
				as.UID = acc.Auth.Account.UID
				as.TokenExpiresAt = acc.Auth.Auth.ExpiresAt
			}
		case acc.Auth != nil && acc.Auth.Auth.ExpiresAt > 0 && acc.Auth.Auth.ExpiresAt <= now.Unix():
			as.State = "expired"
			as.Nickname = acc.Auth.Account.Nickname
			as.UID = acc.Auth.Account.UID
			as.TokenExpiresAt = acc.Auth.Auth.ExpiresAt
		case acc.QuotaExhausted:
			as.State = "paid_exhausted"
			if acc.Auth != nil {
				as.Nickname = acc.Auth.Account.Nickname
				as.UID = acc.Auth.Account.UID
				as.TokenExpiresAt = acc.Auth.Auth.ExpiresAt
			}
		default:
			as.State = "active"
			if acc.Auth != nil {
				as.Nickname = acc.Auth.Account.Nickname
				as.UID = acc.Auth.Account.UID
				as.TokenExpiresAt = acc.Auth.Auth.ExpiresAt
			}
		}
		snap.Accounts = append(snap.Accounts, as)
	}
	annotateAccountPolicies(snap.Accounts)
	snap.ModelCatalog = buildAllModelStatSnapshots(now, accounts)
	captureAccountStatsLocked()
	for _, row := range snap.ModelCatalog {
		if disabled, _ := modelDisabled(row.ID); !disabled {
			snap.Models = append(snap.Models, row)
		}
	}
	cnFree, intlFree := freeModelDisplayCounts(snap.Models)
	for i := range snap.Accounts {
		if profileForEdition(snap.Accounts[i].Edition).Key == "intl" {
			snap.Accounts[i].FreeModels = intlFree
		} else {
			snap.Accounts[i].FreeModels = cnFree
		}
	}
	if !lastFreeModelDisplay.initialized || lastFreeModelDisplay.cn != cnFree || lastFreeModelDisplay.intl != intlFree {
		lastFreeModelDisplay.initialized = true
		lastFreeModelDisplay.cn, lastFreeModelDisplay.intl = cnFree, intlFree
		log.Printf("[兼容统计] traceId=%s 来源=模型统计站点倍率 国内=%d 国际=%d 模型行数=%d 规则=只计0.00x 业务影响=仅保留旧快照兼容字段，账号表不展示，不改实测账本、调度或计费判断",
			trace, cnFree, intlFree, len(snap.Models))
	}
	accountMu.Unlock()

	// 告警标记与快照同一次写入，避免出现「快照已异常、日志还没扫到」的时间差。
	marks := recordAccountAlertMarks(snap.Accounts, snap.UpdatedAt, trace)
	for i := range snap.Accounts {
		snap.Accounts[i].Alerts = marks[snap.Accounts[i].Path]
	}
	snap.AlertSource = alertSourceSnapshot

	return snap
}

func displayWidth(s string) int {
	width := 0
	for _, r := range s {
		if r >= 0x1100 && (r <= 0x115f || r == 0x2329 || r == 0x232a ||
			(r >= 0x2e80 && r <= 0xa4cf) || (r >= 0xac00 && r <= 0xd7a3) ||
			(r >= 0xf900 && r <= 0xfaff) || (r >= 0xfe10 && r <= 0xfe6f) ||
			(r >= 0xff00 && r <= 0xff60) || (r >= 0xffe0 && r <= 0xffe6)) {
			width += 2
		} else {
			width++
		}
	}
	return width
}

func fitCell(s string, width int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	if displayWidth(s) <= width {
		return s + strings.Repeat(" ", width-displayWidth(s))
	}
	limit := width - 3
	var b strings.Builder
	used := 0
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		rw := displayWidth(string(r))
		if used+rw > limit {
			break
		}
		b.WriteRune(r)
		used += rw
		s = s[size:]
	}
	return b.String() + "..." + strings.Repeat(" ", width-used-3)
}

func renderAccountTable(accs []accountSnapshot) string {
	now := time.Now()
	headers := []string{"序号", "凭据文件", "账号", "站点", "状态", "Token 有效期", "总额度", "已用", "剩余", "套餐", "签到", "模型冷却"}
	// 列宽随当前数据收紧，只保留必要的表头与内容宽度。长账号/文件名仍有
	// 上限，避免一个异常值把整张表撑得过宽。
	caps := []int{4, 28, 36, 8, 10, 19, 12, 12, 12, 24, 6, 8}
	rows := make([][]string, 0, len(accs))
	for i, a := range accs {
		status := "可用"
		expires := "-"
		total, used, remaining, plan := "-", "-", "-", "-"
		if a.QuotaKnown {
			total = formatQuotaAmount(a.QuotaUnlimited, "total", a.QuotaTotal)
			used = formatQuotaAmount(a.QuotaUnlimited, "used", a.QuotaUsed)
			remaining = formatQuotaAmount(a.QuotaUnlimited, "remaining", a.QuotaRemaining)
			plan = planDisplayLabel(a.PlanLabel, a.PlanStale)
		}
		if a.TokenExpiresAt > 0 {
			expires = time.Unix(a.TokenExpiresAt, 0).Format("2006-01-02 15:04:05")
		}
		switch a.State {
		case "auth_invalid":
			status = "登录失效"
		case "cooldown":
			status = "冷却"
		case "expired":
			status = "已过期"
		case "quota_exhausted", "paid_exhausted":
			status = "付费耗尽"
		case "disabled":
			status = "失效"
		}
		rows = append(rows, []string{
			strconv.Itoa(i + 1), filepath.Base(a.Path), ifEmpty(a.Nickname, "-"),
			profileForEdition(a.Edition).Label, status, expires, total, used, remaining, plan,
			checkinDisplay(a.Checkin, a.Edition, now), strconv.Itoa(a.ModelCooldowns),
		})
	}
	widths := make([]int, len(headers))
	for i, header := range headers {
		widths[i] = displayWidth(header)
	}
	for _, cells := range rows {
		for i, cell := range cells {
			widths[i] = max(widths[i], min(caps[i], displayWidth(cell)))
		}
	}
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
	for _, cells := range rows {
		b.WriteString(row(cells) + "\n")
	}
	b.WriteString(border())
	for _, a := range accs {
		if a.PlanStale {
			b.WriteString("\n* 套餐权益查询失败，待刷新；名称可能是上次成功结果。")
			break
		}
	}
	for _, a := range accs {
		if a.RefreshExpiresAt <= 0 {
			continue
		}
		exp := time.Unix(a.RefreshExpiresAt, 0)
		switch {
		case !exp.After(now):
			b.WriteString(fmt.Sprintf("\n! %s 刷新令牌已过期，需要重新登录。", filepath.Base(a.Path)))
		case exp.Sub(now) < 7*24*time.Hour:
			b.WriteString(fmt.Sprintf("\n! %s 刷新令牌 %s 到期（剩余 %s），建议尽快重新登录。",
				filepath.Base(a.Path), exp.Format("2006-01-02 15:04:05"), humanDuration(time.Until(exp))))
		}
	}
	for _, a := range accs {
		if a.RefreshFailCount > 0 && a.State != "auth_invalid" {
			b.WriteString(fmt.Sprintf("\n! %s 续期连续失败 %d 次，将继续尝试续期。", filepath.Base(a.Path), a.RefreshFailCount))
		}
	}
	return b.String()
}

// statusSnapshotLoop 每 3 秒检查状态，内容不变时不必重写文件。
func statusSnapshotLoop() {
	var lastLogged time.Time
	var previousStatus string
	write := func(next time.Time) {
		started := time.Now()
		trace := newTraceID()
		wrote, err := refreshStatusSnapshot(trace)
		status, detail := "success", "检查完成，状态未变化，沿用上次磁盘快照"
		switch {
		case err != nil:
			status, detail = "failed", "快照写入失败，保留上次结果，下轮重试："+safeDebugError(err)
		case wrote:
			detail = "检查完成，因状态变化或到达定期落盘间隔，已写入快照"
		}
		if shouldLogFrequentTask(status, &lastLogged, &previousStatus, false) {
			logScheduledTask("status_snapshot", "completed", status, trace, started, next, detail)
		}
	}
	write(time.Now().Add(statusCheckInterval))
	ticker := time.NewTicker(statusCheckInterval)
	defer ticker.Stop()
	for tick := range ticker.C {
		write(tick.Add(statusCheckInterval))
	}
}

// tailLines 读取文件末尾 n 行（用于 monitor 展示最近日志）。
func tailLines(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	lines, _, err := readTailLines(f, n, 0)
	return lines, err
}

// journalLines 获取 systemd 服务最近 n 行日志（Linux journalctl）。
func journalLines(service string, n int) ([]string, error) {
	cmd := exec.Command("journalctl", "-u", service, "-n", strconv.Itoa(n), "--no-pager", "-o", "short")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return nil, nil
	}
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// runMonitor 前台实时监控：周期刷新展示账号池状态 + 最近日志（Ctrl+C 退出）。
func runMonitor() {
	interval := time.Duration(cfg.MonitorInterval) * time.Second
	if interval <= 0 {
		interval = 3 * time.Second
	}
	logN := cfg.LogLines
	if logN <= 0 {
		logN = 15
	}

	// 判断 stdout 是否为终端（是则用 ANSI 清屏重绘，否则滚动输出）
	isTTY := false
	if fi, err := os.Stdout.Stat(); err == nil {
		isTTY = fi.Mode()&os.ModeCharDevice != 0
	}

	fmt.Println("================ WorkBuddy 实时监控 ================")
	fmt.Println("按 Ctrl+C 退出 | 状态文件: " + statusSnapshotFile)
	fmt.Println("---------------------------------------------------------------")

	for {
		if isTTY {
			fmt.Print("\033[H\033[2J") // 清屏
		} else {
			fmt.Println()
		}
		fmt.Printf("更新时间: %s\n", time.Now().Format("2006-01-02 15:04:05"))

		data, err := os.ReadFile(statusSnapshotFile)
		if err != nil {
			fmt.Printf("未找到状态文件 %s（服务是否在运行？请确认已在服务工作目录执行 monitor）\n", statusSnapshotFile)
		} else {
			var snap statusSnapshot
			if err := json.Unmarshal(data, &snap); err == nil {
				active, cooldown, exhausted, expired, disabled, loginInvalid := 0, 0, 0, 0, 0, 0
				for _, a := range snap.Accounts {
					switch a.State {
					case "active":
						active++
					case "cooldown":
						cooldown++
					case "expired":
						expired++
					case "quota_exhausted", "paid_exhausted":
						exhausted++
					case "auth_invalid":
						loginInvalid++
					case "disabled":
						disabled++
					}
				}
				fmt.Printf("账号池: 共 %d 个 | 可用 %d | 冷却 %d | 付费耗尽 %d | 过期 %d | 失效 %d | 登录失效 %d\n",
					len(snap.Accounts), active, cooldown, exhausted, expired, disabled, loginInvalid)
				fmt.Println(renderAccountTable(snap.Accounts))
				if len(snap.Models) > 0 {
					fmt.Printf("\n模型统计 (来源 %s):\n", modelSourceLabel(modelSourceFromSnapshots(snap.Models)))
					fmt.Println(renderModelTable(snap.Models))
				}
			} else {
				fmt.Println("状态文件解析失败")
			}
		}

		// 最近日志
		if cfg.JournalService != "" {
			if lines, err := journalLines(cfg.JournalService, logN); err == nil && len(lines) > 0 {
				fmt.Printf("\n最近日志 (journalctl -u %s):\n", cfg.JournalService)
				for _, l := range lines {
					fmt.Println("  " + l)
				}
			}
		} else if cfg.LogFile != "" {
			if lines, err := tailLines(cfg.LogFile, logN); err == nil && len(lines) > 0 {
				fmt.Printf("\n最近日志 (%s):\n", cfg.LogFile)
				for _, l := range lines {
					fmt.Println("  " + l)
				}
			}
		}

		fmt.Println("---------------------------------------------------------------")
		time.Sleep(interval)
	}
}

func runLogin() {
	site := "cn"
	if cfg.LoginIntl {
		site = "intl"
	}
	prof := profileForEdition(site)

	fmt.Println("================ WorkBuddy 登录 ================")
	fmt.Printf("目标站点:     %s (%s)\n", prof.Label, strings.TrimPrefix(prof.Base, "https://"))
	if cfg.LoginIntl {
		fmt.Println("国际站登录将在浏览器中完成（邮箱 / 验证码 / SSO 等），凭据由网关自动接管。")
	}
	fmt.Println("正在生成登录凭据与二维码...")

	// 与网页「添加账号」共用同一条登录流程，避免 CLI 与网页两套实现漂移。
	target := cfg.AuthFile
	if !cfg.AuthExplicit {
		name := suggestCredentialFileName()
		if name == "" {
			fmt.Println("无可用 WB 编号或凭据目录不可读，请检查目录或使用 -auth 指定文件。")
			return
		}
		target = filepath.Join(cfg.AuthDir, name)
	}
	s, err := beginAccountLogin(site, target, cfg.AuthExplicit)
	if err != nil {
		fmt.Printf("%v\n", err)
		return
	}

	if qr, qrErr := qrcode.New(s.AuthURL, qrcode.Medium); qrErr == nil {
		if cfg.LoginIntl {
			fmt.Println("\n请用手机扫描下方二维码，并在浏览器中完成登录（邮箱 / 验证码 / SSO 等）：")
		} else {
			fmt.Println("\n请使用 微信 或 企业微信 扫描下方二维码登录：")
		}
		fmt.Println(qr.ToSmallString(false))
	}
	fmt.Println("如无法扫码，也可在浏览器中直接打开以下链接：")
	fmt.Printf("%s\n\n", s.AuthURL)
	fmt.Println("等待登录授权完成 (按 Ctrl+C 可取消)...")

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		snap := s.snapshot()
		switch snap["status"] {
		case "done":
			fmt.Println("\n登录成功")
			fmt.Printf("站点:         %s (%s)\n", prof.Label, strings.TrimPrefix(prof.Base, "https://"))
			if acct, ok := snap["account"].(map[string]any); ok {
				fmt.Printf("欢迎，%v (UID: %v)\n", acct["nickname"], acct["uid"])
				if exp, ok := acct["tokenExpiresAt"].(int64); ok && exp > 0 {
					fmt.Printf("访问令牌有效期至: %s\n", time.Unix(exp, 0).Format("2006-01-02 15:04:05"))
				}
			}
			fmt.Printf("凭据已成功保存到: %s\n", target)
			fmt.Println("\n现在可以启动网关服务：")
			fmt.Println("  workbuddy-gateway serve")
			return
		case "failed":
			fmt.Printf("\n%v\n", snap["error"])
			return
		case "expired":
			fmt.Println("\n登录已超时，请重新执行 login 命令。")
			return
		case "cancelled":
			fmt.Println("\n登录已取消。")
			return
		}
	}
}

// -----------------------------------------------------------------------------
// 本地 HTTP API 网关服务 (OpenAI 协议兼容)
// -----------------------------------------------------------------------------

func runServe() {
	// 先绑定全部所需端口；任一失败就释放已经绑定的端口，不启动半套服务。
	servers, listeners, err := prepareGatewayServers()
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	gatewayServers.register(servers, listeners)
	configCtx, stopConfigReload := context.WithCancel(context.Background())
	defer stopConfigReload()
	loadModelsCache()
	loadOptionalStats()
	if err := loadAccounts(); err != nil {
		fmt.Printf("警告: 未检测到有效凭据 (%v)。\n请先执行: workbuddy-gateway login 扫码登录，或确保凭据文件存在。\n\n", err)
	} else {
		accountMu.Lock()
		accs := append([]*Account(nil), accounts...)
		accountMu.Unlock()
		for _, acc := range accs {
			if acc.Disabled || acc.Auth == nil {
				continue
			}
			_ = ensureValidTokenFor(acc, newTraceID())
		}
	}

	restoreRateUsageFromAccounts()

	// 启动后台自动刷新协程
	go backgroundTokenRefresher()
	// 主动续期（保活）：到点刷新全部账号登录凭据，不等访问令牌临近过期
	go keepaliveLoop()
	go backgroundQuotaRefresher()
	checkinCtx, stopCheckin := context.WithCancel(configCtx)
	checkinDone := make(chan struct{})
	go func() {
		defer close(checkinDone)
		backgroundDailyCheckin(checkinCtx)
	}()
	defer func() {
		stopCheckin()
		<-checkinDone
	}()
	if cfg.ModelsRefresh > 0 {
		go modelsRefreshLoop(time.Duration(cfg.ModelsRefresh) * time.Minute)
	} else {
		logScheduledTask("model_catalog", "disabled", "disabled", newTraceID(), time.Time{}, time.Time{}, "模型目录自动刷新已关闭")
	}
	// 价格探测独立于目录刷新：即使关闭目录刷新，也仍可基于缓存探测价格。
	go modelPriceProbeLoop()

	// 启动状态快照协程（monitor 命令实时读取展示）
	go statusSnapshotLoop()
	statsCtx, stopStats := context.WithCancel(context.Background())
	statsDone := make(chan struct{})
	go func() {
		defer close(statsDone)
		statsPersistenceLoop(statsCtx)
	}()
	defer func() {
		stopStats()
		<-statsDone
	}()

	// 启动凭据热加载协程（新增/更新/删除凭据文件免重启生效）
	if cfg.ReloadInterval > 0 {
		go accountReloaderLoop()
	} else {
		logScheduledTask("credential_reload", "disabled", "disabled", newTraceID(), time.Time{}, time.Time{}, "凭据自动扫描已关闭")
	}

	listenAddr := servers[0].Addr

	fmt.Println("================================================================")
	fmt.Printf("WorkBuddy 本地网关已启动\n")
	fmt.Printf("   服务监听地址:  http://%s\n", listenAddr)
	fmt.Printf("   Chat 接口地址: http://%s/v1/chat/completions\n", listenAddr)
	fmt.Printf("   Claude Code:   http://%s/v1/messages (ANTHROPIC_BASE_URL 指向本网关)\n", listenAddr)
	fmt.Printf("   Models 接口:   http://%s/v1/models\n", listenAddr)
	fmt.Printf("   模型转发策略:  【完全透传】客户端请求的任意 model 原样中继至上游\n")
	_, modelSource := mergedModelIDs()
	fmt.Printf("   模型列表来源:  %s\n", modelSourceLabel(modelSource))
	if cfg.ReloadInterval > 0 {
		fmt.Printf("   凭据热加载:    每 %ds 自动扫描，新增/更新/删除凭据免重启生效\n", cfg.ReloadInterval)
	} else {
		fmt.Printf("   凭据热加载:    已关闭 (-reload-interval 0)\n")
	}
	if currentAPIKey() != "" {
		printAPIAuthBanner(os.Stdout)
	} else {
		fmt.Printf("   API 鉴权:      未启用 (任何客户端均可直连)\n")
	}
	if cfg.WebUI {
		fmt.Printf("   网页控制台:    已启用 http://%s/ui/ (独立管理 Key)\n", servers[1].Addr)
		if currentAdminKey() == "" {
			fmt.Println("   管理初始化:    请在本机或 SSH 隧道打开网页生成管理 Key，保存成功后仅弹窗展示一次")
		}
	} else {
		fmt.Println("   网页控制台:    未启用 (-webui 可开启)")
	}
	if cfg.ProxyURL != "" {
		fmt.Printf("   上游出口代理:  %s\n", cfg.ProxyURL)
	}
	if cfg.DebugEnabled {
		fmt.Printf("   JSON 调试日志: 已开启 (%s)\n", filepath.Join(logDir, "debug-YYYY-MM-DD.jsonl"))
	} else {
		fmt.Printf("   JSON 调试日志: 已关闭 (%s 中 debug.enabled=false)\n", runtimeConfigFile)
	}
	fmt.Printf("   上游超时:      响应头等待 %v / 流空闲 %v (%s 可覆盖)\n",
		upstreamHeaderTimeout, upstreamIdleTimeout, runtimeConfigFile)
	fmt.Printf("   网络容错:      瞬时错误重试 %d 次 / 间隔 %v（仅未输出前重试，%s 可覆盖）\n",
		upstreamTransientRetries, upstreamRetryBackoff, runtimeConfigFile)
	if modelFilterConfigured() {
		blocked, allowed := modelFilterSummary()
		fmt.Printf("   模型黑白名单:  已启用 (黑名单 %d 个 / 白名单 %d 个，被禁模型已从列表隐藏并拒绝请求)\n", blocked, allowed)
	} else {
		fmt.Printf("   模型黑白名单:  未启用 (%s 中 models 段可配置)\n", runtimeConfigFile)
	}
	fmt.Printf("   模型账号名单:  %d 个模型配置了凭据文件规则（%s）\n", modelAccountRuleCount(), runtimeConfigFile)
	fmt.Println("   配置热生效:    每 1s 扫描 config.json；监听端口可热切换，已有连接和流不受影响")

	// 启动时展示所有账号状态（与 status 命令一致）
	accountMu.Lock()
	accCount := len(accounts)
	activeCount := 0
	disabledCount := 0
	now := time.Now()
	for _, acc := range accounts {
		if acc.Disabled || acc.Auth == nil {
			disabledCount++
		} else {
			activeCount++
		}
	}
	fmt.Printf("   账号池:        %d 个账号 (有效 %d, 失效 %d)\n", accCount, activeCount, disabledCount)
	if accCount > 0 {
		fmt.Println("   ----------------------------------------------------------")
		for i, acc := range accounts {
			fmt.Print(formatAccountStatus(acc, i+1, now))
		}
		fmt.Println("   ----------------------------------------------------------")
	}
	// 末尾汇总：加载到的凭据文件清单（即使上方日志被截断也能确认）
	fileList := make([]string, 0, len(accounts))
	for _, acc := range accounts {
		fileList = append(fileList, acc.Path)
	}
	if len(fileList) > 0 {
		fmt.Printf("   已加载凭据文件 (%d): %s\n", len(fileList), strings.Join(fileList, ", "))
	} else {
		fmt.Println("   未加载到任何凭据文件，请先执行 login 命令扫码登录")
	}
	accountMu.Unlock()

	fmt.Println("================================================================")
	fmt.Println("等待客户端请求中 (按 Ctrl+C 安全停止)...")
	go runtimeConfigLoop(configCtx)

	stopChan := make(chan os.Signal, 1)
	signal.Notify(stopChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stopChan)
	serveErrors := make(chan error, len(servers))
	gatewayServers.start(serveErrors)
	select {
	case <-stopChan:
	case err := <-serveErrors:
		log.Printf("[服务异常] traceId=%s 原因=%v 说明=同时关闭API与管理监听，避免半可用状态", newTraceID(), err)
	}
	fmt.Println("\n正在关闭网关服务...")
	stopCheckin() // Stop scheduled writes before draining the HTTP listeners.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gatewayServers.shutdown(ctx)
	fmt.Println("网关已安全停止。")
}

func printAPIAuthBanner(w io.Writer) {
	if count := len(currentAPIKeys()); count > 1 {
		fmt.Fprintf(w, "   API 鉴权:      已启用 (%d 条密钥已隐藏)\n", count)
		return
	}
	fmt.Fprintln(w, "   API 鉴权:      已启用 (密钥已隐藏)")
}

func backgroundTokenRefresher() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	logScheduledTask("token_check", "scheduled", "", newTraceID(), time.Time{}, time.Now().Add(5*time.Minute), "")
	for tick := range ticker.C {
		next := tick.Add(5 * time.Minute)
		trace, started := startScheduledTask("token_check", next)
		accountMu.Lock()
		accs := make([]*Account, len(accounts))
		copy(accs, accounts)
		accountMu.Unlock()
		failed := 0
		for _, acc := range accs {
			if err := ensureValidTokenFor(acc, newTraceID()); err != nil {
				failed++
				log.Printf("[BackgroundAuth] 账号 %s 自动检查/续期令牌异常: %v", acc.Path, err)
			}
		}
		status := "success"
		if len(accs) == 0 {
			status = "skipped"
		} else if failed == len(accs) {
			status = "failed"
		} else if failed > 0 {
			status = "partial"
		}
		logScheduledTask("token_check", "completed", status, trace, started, next, fmt.Sprintf("检查账号=%d，异常=%d；仅临近过期时续期", len(accs), failed))
	}
}

type auditResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *auditResponseWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *auditResponseWriter) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

func (w *auditResponseWriter) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func requestAuditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		traceID := r.Header.Get("X-Trace-ID")
		if traceID == "" {
			traceID = uuid.NewString()
		}
		w.Header().Set("X-Trace-ID", traceID)
		// 普通落盘审计也需要稳定的 TraceID / requestID；不能依赖可选 JSON 日志。
		ensureDebugRequestContext(r, traceID, start)
		r = r.WithContext(context.WithValue(r.Context(), statsRequestContextKey{}, &statsAttempt{}))
		if debugLoggingEnabled() {
			debugEvent(r, "info", "request_received", map[string]any{
				"message": "请求已进入网关，准备执行中间件与路由处理",
			})
		}
		debugFullIncomingHeaders(r)
		aw := &auditResponseWriter{ResponseWriter: w}
		log.Printf("[请求到达] traceId=%s 方法=%s 路径=%s 来源=%s 说明=请求已进入网关", traceID, r.Method, r.URL.Path, r.RemoteAddr)
		next.ServeHTTP(aw, r)
		if aw.status == 0 {
			aw.status = http.StatusOK
		}
		statsFinishAttempt(r, aw.status)
		debugEvent(r, "info", "response_returned", map[string]any{
			"status_code": aw.status,
			"result":      http.StatusText(aw.status),
		})
		log.Printf("[响应返回] traceId=%s 状态码=%d 耗时=%v 结果=%s", traceID, aw.status, time.Since(start), http.StatusText(aw.status))
	})
}

// -----------------------------------------------------------------------------
// 中间件: CORS 与可选 APIKey 校验
// -----------------------------------------------------------------------------

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			debugEvent(r, "info", "cors_preflight_completed", map[string]any{
				"result":  "allowed",
				"message": "CORS 预检已直接返回，请求未进入业务逻辑",
			})
			log.Printf("[中间件-CORS] traceId=%s 结果=通过并直接响应 说明=预检请求未进入业务方法", w.Header().Get("X-Trace-ID"))
			w.WriteHeader(http.StatusOK)
			return
		}
		debugEvent(r, "debug", "cors_check_passed", map[string]any{"result": "allowed"})
		log.Printf("[中间件-CORS] traceId=%s 结果=通过", w.Header().Get("X-Trace-ID"))
		next.ServeHTTP(w, r)
	})
}

// API 端口只保留原有健康与根路径免鉴权；管理端口使用独立鉴权链。
func isAuthExemptPath(p string) bool {
	return p == "/health" || p == "/ping" || p == "/"
}

// apiKeyAccepted 判断请求携带的 Key 是否命中任意一条已配置 Key。
// 先各自做 SHA-256 再常量时间比较：比较开销与 Key 长度、命中位置无关。
func apiKeyAccepted(token string, keys []string) bool {
	if token == "" {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	matched := 0
	for _, key := range keys {
		candidate := sha256.Sum256([]byte(key))
		if subtle.ConstantTimeCompare(digest[:], candidate[:]) == 1 {
			matched = 1
		}
	}
	return matched == 1
}

func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiKeys := currentAPIKeys()
		if len(apiKeys) > 0 && !isAuthExemptPath(r.URL.Path) {
			authHeader := r.Header.Get("Authorization")
			token := strings.TrimPrefix(authHeader, "Bearer ")
			// Anthropic 客户端（Claude Code 等）用 x-api-key 头携带密钥。
			if token == "" {
				token = r.Header.Get("x-api-key")
			}
			if !apiKeyAccepted(token, apiKeys) {
				debugEvent(r, "warn", "authentication_rejected", map[string]any{
					"status_code":     http.StatusUnauthorized,
					"reason":          "invalid_api_key",
					"business_impact": "请求未进入业务逻辑",
				})
				log.Printf("[请求被拦截] traceId=%s 拦截层=API鉴权 结果=拒绝 原因=未提供有效API密钥 返回状态码=401 业务影响=请求未进入业务方法", w.Header().Get("X-Trace-ID"))
				writeUpstreamError(w, r, http.StatusUnauthorized, "invalid_api_key", "未提供有效 API 密钥")
				return
			}
		}
		debugEvent(r, "debug", "authentication_passed", map[string]any{"result": "allowed"})
		log.Printf("[中间件-鉴权] traceId=%s 结果=通过", w.Header().Get("X-Trace-ID"))
		next.ServeHTTP(w, r)
	})
}

// -----------------------------------------------------------------------------
// 路由处理: /v1/chat/completions (支持任意 model 透传)
// -----------------------------------------------------------------------------

// upstreamChat 完成多账号轮询、限流代偿和登录失效判定。
// 成功时返回 200 响应（调用方负责关闭 Body）与命中的账号/站点；失败时函数内部已写回
// 错误响应并返回 ok=false。Chat Completions 与 Responses 两个入口共用此逻辑。
func upstreamChat(w http.ResponseWriter, r *http.Request, reqID uint64, modelName string, upstreamBytes []byte, startTime time.Time) (*http.Response, *Account, *upstreamProfile, bool) {
	prepareConversationContext(r, nil)
	traceID := w.Header().Get("X-Trace-ID")
	log.Printf("[业务入口] traceId=%s requestId=%d 业务=上游模型调用 请求体字节数=%d", traceID, reqID, len(upstreamBytes))
	recordModelRequest(modelName)
	accountMu.Lock()
	poolSize := len(accounts)
	accountMu.Unlock()
	if poolSize == 0 {
		debugEvent(r, "warn", "request_rejected_no_account", map[string]any{
			"status_code":     http.StatusUnauthorized,
			"reason":          "no_auth",
			"business_impact": "没有可用登录凭据，未调用上游模型",
		})
		recordModelFailure(modelName, "no_auth")
		writeUpstreamError(w, r, http.StatusUnauthorized, "no_auth", "未找到有效登录凭据，请先执行 login 命令扫码登录")
		return nil, nil, nil, false
	}

	var lastRateErr string
	var lastAccountErr string
	var lastUnconfirmedStatus int
	writeUnconfirmedRejection := func() {
		recordModelFailure(modelName, "upstream_rejected")
		log.Printf("[模型鉴权判定] traceId=%s requestId=%d HTTP=%d 结果=没有候选账号成功，返回上游拒绝 业务影响=不将未确认的拒绝记为登录失效",
			traceID, reqID, lastUnconfirmedStatus)
		writeUpstreamError(w, r, lastUnconfirmedStatus, "upstream_rejected",
			fmt.Sprintf("上游拒绝请求（HTTP %d），未确认登录失效", lastUnconfirmedStatus))
	}
	attempted := make(map[*Account]bool, poolSize)
	for attempt := 0; attempt < poolSize; attempt++ {
		acc, selection, err := nextAccountForModel(modelName, attempted)
		if err != nil {
			if errors.Is(err, errModelAccountPolicy) {
				log.Printf("[请求被拒绝] traceId=%s requestId=%d 模型=%s 原因=账号黑白名单没有匹配的凭据 返回状态码=403 业务影响=未进入上游", traceID, reqID, modelName)
				debugEvent(r, "warn", "model_account_policy_rejected", map[string]any{
					"status_code": http.StatusForbidden, "reason": "没有符合模型账号名单的凭据", "business_impact": "未进入上游调用",
				})
				recordModelFailure(modelName, "账号名单拒绝")
				writeUpstreamError(w, r, http.StatusForbidden, "model_account_disabled", fmt.Sprintf("模型 %s 没有可用的凭据文件：已被账号黑白名单禁用", modelName))
				return nil, nil, nil, false
			}
			if lastUnconfirmedStatus != 0 {
				writeUnconfirmedRejection()
				return nil, nil, nil, false
			}
			// 所有账号均不可用（冷却或失效）
			msg := fmt.Sprintf("无可用账号: %v", err)
			if lastAccountErr != "" {
				msg += " | 最近一次账号不可用: " + lastAccountErr
			}
			if lastRateErr != "" {
				msg += " | 最近一次频率限制: " + truncate(lastRateErr, 200)
			}
			log.Printf("[#%d] %s", reqID, msg)
			debugEvent(r, "warn", "request_rejected_no_available_account", map[string]any{
				"status_code":     http.StatusServiceUnavailable,
				"reason":          "no_available_account",
				"business_impact": "未调用上游模型",
			})
			recordModelFailure(modelName, "无可用账号")
			writeUpstreamError(w, r, http.StatusServiceUnavailable, "no_available_account", msg)
			return nil, nil, nil, false
		}
		attempted[acc] = true
		debugSetAccount(r, acc.Path)
		debugEvent(r, "debug", "account_selected", map[string]any{
			"selection": string(selection),
			"attempt":   attempt + 1,
		})
		if modelAccountRuleConfigured(modelName) {
			// 仅在实际命中账号的日志里附一个短标记，不再逐账号刷名单日志。
			log.Printf("[#%d] 账号名单命中: 模型=%s 凭据=%s（已按 config.json 账号黑白名单筛选）", reqID, modelName, filepath.Base(acc.Path))
			debugEvent(r, "debug", "model_account_policy_hit", map[string]any{
				"model": modelName, "account_file": filepath.Base(acc.Path),
			})
		}
		switch selection {
		case selectionFreeExhausted:
			log.Printf("[FreeModel] requestId=%d 请求的是已知免费模型 %s，选择付费余额耗尽账号 %s 发起请求", reqID, modelName, acc.Path)
		case selectionProbeExhausted:
			log.Printf("[ModelProbe] requestId=%d 账号 %s 付费余额已耗尽，但模型 %s 收费属性未知；执行一次受控探测，5分钟内不重复探测", reqID, acc.Path, modelName)
		}
		retriedAuth := false
	sendModel:
		releaseSlot, slotErr := acquireModelConcurrency(r, acc, reqID, traceID)
		if slotErr != nil {
			recordModelFailure(modelName, "concurrent_wait_canceled")
			writeUpstreamError(w, r, http.StatusServiceUnavailable, "concurrent_wait_canceled", "等待模型并发名额时请求已取消，未发送上游")
			return nil, nil, nil, false
		}
		if !retriedAuth && ensureValidTokenFor(acc, traceID) != nil {
			releaseSlot()
			lastAccountErr = "本次无法完成凭据续期"
			continue
		}
		if !tryAccountLockWithContext(r.Context(), acc.lock.TryRLock) {
			releaseSlot()
			log.Printf("[模型并发] traceId=%s requestId=%d 阶段=凭据等待取消 结果=未发送上游", traceID, reqID)
			writeUpstreamError(w, r, http.StatusServiceUnavailable, "concurrent_wait_canceled", "等待账号凭据维护结束时请求已取消，未发送上游")
			return nil, nil, nil, false
		}
		// 令牌刷新时若发现授权失效会禁用账号；若被禁用则跳过换下一个
		accountMu.Lock()
		disabled := acc.Disabled
		disabledReason := acc.DisabledReason
		prof := acc.Profile()
		sentAuth, round := acc.Auth, acc.refreshRound
		accountMu.Unlock()
		if disabled {
			acc.lock.RUnlock()
			releaseSlot()
			lastAccountErr = truncate(disabledReason, 200)
			continue
		}

		debugEvent(r, "info", "upstream_request_started", map[string]any{
			"upstream_host": prof.chatURL(),
			"attempt":       attempt + 1,
			"payload_bytes": len(upstreamBytes),
		})
		// 注入 CodeBuddy 凭据与指纹 Header
		// Model sends share the credential read lock; maintenance remains exclusive.
		// Concurrency slots are retained until the response stream ends.
		statsSelectAccount(r, acc, modelName)
		resp, upstreamCancel, err := doUpstreamRequest(r, acc, prof, upstreamBytes, reqID, traceID)
		acc.lock.RUnlock()
		if err != nil {
			releaseSlot()
			debugEvent(r, "error", "upstream_request_failed", map[string]any{
				"upstream_host": prof.chatURL(),
				"error_type":    debugErrorType(err),
				"error":         safeDebugError(err),
			})
			log.Printf("[异常] traceId=%s requestId=%d 发生阶段=上游网络调用 账号=%s 异常=%v 业务影响=本次模型请求失败 是否已处理=是", traceID, reqID, acc.Path, err)
			log.Printf("[#%d] 账号 %s [%s] 上游请求失败: %v", reqID, acc.Path, prof.Label, err)
			recordModelFailure(modelName, "网络错误")
			writeUpstreamError(w, r, http.StatusBadGateway, "upstream_network_error", fmt.Sprintf("网络转发失败: %v", err))
			return nil, nil, nil, false
		}
		upstreamCancel = bindModelConcurrency(r, resp, upstreamCancel, releaseSlot)

		// 上游非 200 响应处理
		if resp.StatusCode >= 400 {
			statsFinishAttempt(r, resp.StatusCode)
			errBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			upstreamCancel()
			errStr := string(errBody)
			logAuthChallenge(resp, traceID)
			debugFullUpstreamError(r, resp, errBody)
			debugEvent(r, "warn", "upstream_response_rejected", map[string]any{
				"upstream_host": prof.chatURL(),
				"status_code":   resp.StatusCode,
				"error_code":    modelStatusFromError(resp.StatusCode, errStr),
			})
			log.Printf("[#%d] 账号 %s [%s] 上游返回 HTTP %d: %s (耗时 %v)", reqID, acc.Path, prof.Label, resp.StatusCode, errStr, time.Since(startTime))
			log.Printf("[外部接口] traceId=%s requestId=%d 上游=%s 状态码=%d 结果=失败 账号=%s", traceID, reqID, prof.chatURL(), resp.StatusCode, acc.Path)

			if isAccountRestrictionPayload(errBody) {
				markAccountRestricted(r, acc, reqID, modelName)
				writeUpstreamError(w, r, http.StatusForbidden, "account_restricted", errUpstreamAccountRestricted.Error())
				return nil, nil, nil, false
			}

			if isQuotaExhausted(resp.StatusCode, errStr) {
				markModelQuotaBlocked(acc, modelName, errStr)
				if selection == selectionProbeExhausted {
					msg := fmt.Sprintf("当前模型 %s 已在余额耗尽账号 %s 上完成受控探测并确认需要付费额度，本次不再探测其他耗尽账号", modelName, acc.Path)
					log.Printf("[#%d] %s", reqID, msg)
					recordModelFailure(modelName, modelStatusFromError(resp.StatusCode, errStr))
					writeUpstreamError(w, r, http.StatusServiceUnavailable, "model_requires_quota", msg)
					return nil, nil, nil, false
				}
				lastRateErr = errStr
				continue
			}

			if isModelRateLimited(resp.StatusCode, errStr) {
				until, ok := parseResetTime(errStr)
				if !ok {
					until = time.Now().Add(60 * time.Second)
				}
				markModelCooldown(acc, modelName, until, errStr)
				if selection == selectionProbeExhausted {
					msg := fmt.Sprintf("当前模型 %s 在余额耗尽账号 %s 的受控探测中触发模型级限流，本次不再探测其他耗尽账号", modelName, acc.Path)
					recordModelFailure(modelName, modelStatusFromError(resp.StatusCode, errStr))
					writeUpstreamError(w, r, http.StatusServiceUnavailable, "model_rate_limited", msg)
					return nil, nil, nil, false
				}
				lastRateErr = errStr
				continue
			}

			authRejection := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
			if (!authRejection || json.Valid(errBody)) && isRateLimited(resp.StatusCode, errStr) {
				// 429 频率限制：解析重置时间并屏蔽该账号，交由其他账号代偿
				until, ok := parseResetTime(errStr)
				if !ok {
					until = time.Now().Add(60 * time.Second) // 无法解析时默认冷却 60 秒
				}
				markCooldown(acc, until, errStr)
				lastRateErr = errStr
				continue // 尝试下一个账号
			}

			if resp.StatusCode == http.StatusUnauthorized && authChallengeCode(resp.Header) == "invalid_token" && !parseRestrictionEnvelope(errBody).usesCode() {
				if !retriedAuth && refreshRejectedAccess(r.Context(), acc, sentAuth, round, traceID) {
					retriedAuth = true
					log.Printf("[Auth] traceId=%s 账号=%s 已更新访问令牌，原账号重试一次", traceID, acc.Path)
					goto sendModel
				}
				accountMu.Lock()
				invalid := acc.AuthInvalid
				accountMu.Unlock()
				if invalid {
					lastAccountErr = "上游拒绝续期，登录失效，请重新登录"
					continue
				}
			} else if isAuthFailure(resp.StatusCode, errStr) {
				lastAccountErr = fmt.Sprintf("上游确认登录失效（HTTP %d），请重新登录", resp.StatusCode)
				markAccountLoginInvalid(acc, lastAccountErr, traceID)
				continue
			}
			// 非账号风控的 11140（如内容审核）保持原样返回，不应通过换号重试。
			if authRejection && !parseRestrictionEnvelope(errBody).usesCode() {
				lastUnconfirmedStatus = resp.StatusCode
				log.Printf("[模型鉴权判定] traceId=%s requestId=%d 账号=%s HTTP=%d 结果=未确认登录失效 业务影响=仅本请求跳过该账号，凭据与调度状态不变",
					traceID, reqID, acc.Path, resp.StatusCode)
				continue
			}

			recordModelFailure(modelName, modelStatusFromError(resp.StatusCode, errStr))
			writeUpstreamError(w, r, resp.StatusCode, "upstream_error", fmt.Sprintf("upstream %d: %s", resp.StatusCode, errStr))
			return nil, nil, nil, false
		}

		debugEvent(r, "info", "upstream_response_received", map[string]any{
			"upstream_host": prof.chatURL(),
			"status_code":   resp.StatusCode,
		})
		log.Printf("[外部接口] traceId=%s requestId=%d 上游=%s 状态码=%d 结果=成功 账号=%s", traceID, reqID, prof.chatURL(), resp.StatusCode, acc.Path)
		recordModelSuccess(modelName)
		// 用空闲看门狗包装响应体：持续有数据就永不超时，超过 upstreamIdleTimeout 无数据才中断。
		// 关闭响应体时会一并取消上游 context，完成清理。
		resp.Body = newIdleReadCloser(resp.Body, currentIdleTimeout(), upstreamCancel)
		return resp, acc, prof, true
	}

	if lastUnconfirmedStatus != 0 {
		writeUnconfirmedRejection()
		return nil, nil, nil, false
	}
	if lastAccountErr != "" {
		recordModelFailure(modelName, "无可用账号")
		writeUpstreamError(w, r, http.StatusServiceUnavailable, "no_available_account", lastAccountErr)
		return nil, nil, nil, false
	}
	recordModelFailure(modelName, "all_cooldown")
	debugEvent(r, "warn", "request_rejected_all_cooldown", map[string]any{
		"status_code":     http.StatusTooManyRequests,
		"reason":          "all_accounts_cooldown",
		"business_impact": "未调用上游模型",
	})
	writeUpstreamError(w, r, http.StatusTooManyRequests, "all_accounts_cooldown", "所有账号均处于冷却状态")
	return nil, nil, nil, false
}

func handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST 请求")
		return
	}

	reqID := requestIDFor(r)
	startTime := requestStartFor(r)

	readStarted := debugBodyReadStarted(r)
	bodyBytes, err := io.ReadAll(r.Body)
	readDuration := debugElapsedSince(readStarted)
	if err != nil {
		debugBodyReadFailed(r, bodyBytes, readStarted, err)
		writeOpenAIError(w, http.StatusBadRequest, "read_error", "读取请求体失败")
		return
	}
	defer r.Body.Close()

	var reqObj map[string]any
	decodeStarted := time.Now()
	decodeErr := json.Unmarshal(bodyBytes, &reqObj)
	decodeDuration := time.Since(decodeStarted)
	if decodeErr != nil {
		debugBodyReadCompleted(r, bodyBytes, readDuration, decodeDuration, false, decodeErr)
		writeOpenAIError(w, http.StatusBadRequest, "invalid_json", "无效的 JSON 请求体")
		return
	}

	// 核心特性：完全透传 model 字段
	// 客户端传什么 model，我们就透传什么 model 给上游，不做任何硬编码限制！
	modelName, _ := reqObj["model"].(string)
	if modelName == "" {
		modelName = "hy4-preview" // 默认保底
		reqObj["model"] = modelName
	}

	isStream, _ := reqObj["stream"].(bool)
	debugSetModelAndStream(r, modelName, isStream)
	debugBodyReadCompleted(r, bodyBytes, readDuration, decodeDuration, true, nil)
	// 身份还原只读取入站原始请求；出站请求体与入站替换保持原样。
	planIdentityRestore(r, reqObj)
	prepareConversationContext(r, reqObj)

	// 模型黑白名单拦截：命中即拒绝，不消耗任何上游账号额度。
	if disabled, reason := modelDisabled(modelName); disabled {
		log.Printf("[请求被拒绝] traceId=%s requestId=%d 拦截层=模型黑白名单 模型=%s 结果=拒绝 原因=%s 返回状态码=403 业务影响=请求未进入上游调用",
			w.Header().Get("X-Trace-ID"), reqID, modelName, reason)
		debugEvent(r, "warn", "model_blocked_by_config", map[string]any{
			"status_code":     http.StatusForbidden,
			"reason":          reason,
			"business_impact": "模型被网关配置禁用，请求未进入上游调用",
		})
		writeOpenAIError(w, http.StatusForbidden, "model_disabled", reason)
		return
	}

	// 腾讯上游强制要求 stream 必须为 true，非流式会被拦截 (code 11101)
	reqObj["stream"] = true

	prepareUpstreamChatRequest(reqObj, r, reqID, modelName)

	upstreamBytes, err := json.Marshal(reqObj)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "encode_error", "序列化请求失败")
		return
	}

	if cfg.Verbose {
		log.Printf("[#%d][Req] Model: %s | Stream: %v | BodyLen: %d", reqID, modelName, isStream, len(upstreamBytes))
	} else {
		log.Printf("[#%d] POST /v1/chat/completions -> Upstream [Model: %s, Stream: %v]", reqID, modelName, isStream)
	}

	resp, acc, prof, ok := upstreamChat(w, r, reqID, modelName, upstreamBytes, startTime)
	if !ok {
		return
	}
	resp = recoverEmptyResponse(w, r, resp, acc, prof, upstreamBytes, modelName, reqID, startTime, isStream)
	if isStream {
		streamChatResponseResilient(w, r, resp, modelName, reqID, acc, prof, startTime, upstreamBytes)
	} else {
		writeChatAggregate(w, r, resp, modelName, reqID, acc, prof, startTime)
	}
}

// streamChatResponse 将上游 SSE 逐行透传为 OpenAI Chat Completions 流式响应。
func streamChatResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, modelName string, reqID uint64, acc *Account, prof *upstreamProfile, startTime time.Time) {
	streamChatResponseWithReplay(w, r, resp, modelName, reqID, acc, prof, startTime, nil)
}

// streamChatResponseResilient 在流式空闲期发送 SSE 注释，并允许在首个有效
// 数据下发前对瞬时网络中断安全重放一次。
func streamChatResponseResilient(w http.ResponseWriter, r *http.Request, resp *http.Response, modelName string, reqID uint64, acc *Account, prof *upstreamProfile, startTime time.Time, upstreamBytes []byte) {
	streamChatResponseWithReplay(w, r, resp, modelName, reqID, acc, prof, startTime, upstreamBytes)
}

func streamChatResponseWithReplay(w http.ResponseWriter, r *http.Request, resp *http.Response, modelName string, reqID uint64, acc *Account, prof *upstreamProfile, startTime time.Time, upstreamBytes []byte) {
	defer func() {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "streaming_unsupported", "服务器不支持流式响应 Flush")
		return
	}

	guard := &streamWriteGuard{w: w, flusher: flusher}
	heartbeat := startStreamHeartbeat(guard, currentStreamKeepalive())
	defer heartbeat.Stop()

	var finalBody *ttftReader
	defer func() {
		if finalBody != nil {
			finishFirstToken(r, modelName, reqID, finalBody)
		}
	}()

	replayBudget := 0
	if upstreamBytes != nil && currentFirstByteRetry() {
		replayBudget = 1
	}
	replays := 0

	for attempt := 0; ; attempt++ {
		body := newTTFTReader(resp.Body, startTime)
		finalBody = body
		scanner := newUpstreamSSEScanner(body, r)
		var usage map[string]any
		var output completionOutput
		finishReason := ""
		sawDone := false
		commentLines, metadataLines := 0, 0
		// 每个通道的还原缓存都属于本次尝试；重放时从干净状态重新累积。
		restorePlan := identityRestoreFor(r)
		var restorers map[chatRestoreKey]*identityRestorer
		if restorePlan.active() {
			restorers = map[chatRestoreKey]*identityRestorer{}
		}
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, ":") {
				// SSE 注释是保活信号，不是 JSON。不能包装成 data: : heartbeat，
				// 否则 CPA 的 JSON/SSE 解析器会拒绝首帧并取消整个请求。
				commentLines++
				guard.writeUpstreamComment(line)
				continue
			}
			if !strings.HasPrefix(line, "data:") && !strings.HasPrefix(line, "{") && line != "[DONE]" {
				// event/id/retry 及未知 SSE 字段不属于 Chat Completions 的数据。
				// 保留既有裸 JSON 和重复 data: 前缀的兼容性。
				metadataLines++
				continue
			}
			cleanData := stripDataPrefix(line)
			if cleanData == "" {
				continue
			}
			if cleanData == "[DONE]" {
				// 先记住，等确认有真实 finish_reason 再转发。
				sawDone = true
				break
			}
			var chunk map[string]any
			if json.Unmarshal([]byte(cleanData), &chunk) == nil {
				observeFirstToken(body, chunk)
				output.observe(chunk)
				if u, ok := chunk["usage"].(map[string]any); ok {
					usage = u
				}
				finishReason = noteFinishReason(finishReason, chunk)
			}
			if output.emptyLimit(finishReason) {
				// 暂不发送空正文的 length 终止帧；继续读取独立 usage 帧，
				// 收尾时只返回预算错误，避免客户端先把空结果当作成功。
				continue
			}
			if restorePlan.active() {
				if cleanedChunk := cleanChunkObject(cleanData, restorePlan, restorers); cleanedChunk != "" {
					writeRestoredChatChunk(guard, cleanedChunk, chunk, restorers)
				}
			} else if cleanedChunk := cleanChunkJSON(cleanData); cleanedChunk != "" {
				guard.writeData(cleanedChunk)
			}
		}
		scanErr := scanner.Err()
		// 只有确认上游正常完成时才补发剩余尾部；中断或缺少 finish_reason
		// 时保持残缺语义，不能把尾部伪造成完整回复。
		if restorePlan.active() && scanErr == nil && finishReason != "" {
			flushAllChatRestorers(guard, restorers)
		}
		if commentLines > 0 || metadataLines > 0 {
			debugEvent(r, "debug", "stream_sse_framing_checked", map[string]any{
				"comment_lines": commentLines, "metadata_lines": metadataLines,
				"business_impact": "心跳按SSE注释转发，元数据不包装为JSON数据帧，避免CPA拒绝首包",
			})
			log.Printf("[流式协议] traceId=%s requestId=%d 阶段=Chat流转发 心跳注释数=%d 忽略元数据行数=%d 结果=已按SSE字段区分 业务影响=心跳不混入JSON数据帧；不记录正文",
				debugTraceID(r), reqID, commentLines, metadataLines)
		}

		if canReplayStream(scanErr, guard.hasData(), replays < replayBudget, r.Context().Err() != nil) {
			replays++
			log.Printf("[首字节前重放] traceId=%s requestId=%d 模型=%s 账号=%s 原因=首个有效字节前上游连接中断（%v），客户端尚未收到内容，安全重放 第%d次",
				debugTraceID(r), reqID, modelName, acc.Path, safeDebugError(scanErr), replays)
			debugEvent(r, "warn", "stream_first_byte_replay", map[string]any{
				"reason":          safeDebugError(scanErr),
				"attempt":         attempt + 1,
				"business_impact": "客户端未收到任何有效内容，重放可规避边缘节点静默期误杀；会额外消耗一次上游额度",
			})
			_ = resp.Body.Close()
			resp = nil
			newResp, newAcc, newProf, ok := replayUpstreamChat(w, r, reqID, modelName, upstreamBytes, startTime, guard)
			if !ok {
				return
			}
			resp, acc, prof = newResp, newAcc, newProf
			continue
		}

		completeTokenStream(body, scanErr == nil && finishReason != "")
		if scanErr != nil {
			if errors.Is(scanErr, errUpstreamAccountRestricted) {
				markAccountRestricted(r, acc, reqID, modelName)
				payload, _ := json.Marshal(map[string]any{"error": accountRestrictionError()})
				guard.writeData(string(payload))
				statsObserveUsage(r, usage, false)
				recordModelTokens(modelName, usage, reqID)
				recordModelLatency(modelName, time.Since(startTime))
				return
			}
			if failure := upstreamSSEClientError(scanErr); failure != nil {
				payload, _ := json.Marshal(map[string]any{"error": failure})
				guard.writeData(string(payload))
				statsObserveUsage(r, usage, false)
				recordModelTokens(modelName, usage, reqID)
				recordModelLatency(modelName, time.Since(startTime))
				return
			}
			// 流被中断（上游卡死 / 超时 / 客户端取消）时，绝不补发 [DONE]：
			// 补发等于告诉下游「正常结束」，会让残缺的工具调用被当成完整结果执行。
			debugEvent(r, "error", "stream_response_failed", map[string]any{
				"error_type": debugErrorType(scanErr),
				"error":      safeDebugError(scanErr),
			})
			reason := "上游流式响应中断，本次回复不完整"
			if errors.Is(scanErr, context.DeadlineExceeded) {
				reason = fmt.Sprintf("上游超过 %v 无数据，判定连接卡死并中断，本次回复不完整", currentIdleTimeout())
			}
			errPayload, _ := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": reason,
					"type":    "upstream_stream_interrupted",
					"code":    "stream_interrupted",
				},
			})
			guard.writeData(string(errPayload))
			log.Printf("[异常] traceId=%s requestId=%d 发生阶段=上游流式读取 账号=%s 异常=%v 业务影响=本次响应不完整，已向客户端下发中断错误而非伪造结束", debugTraceID(r), reqID, acc.Path, scanErr)
		} else if finishReason == "" {
			// 连接是正常关掉的（没有读错误），但整段流没有非空 finish_reason。
			// 这不是成功：不能补 [DONE]，也不能记成 stream_response_completed。
			debugEvent(r, "error", "stream_closed_without_finish", map[string]any{
				"error_type":      "stream_closed_without_finish",
				"finish_reason":   "",
				"saw_done":        sawDone,
				"business_impact": "上游干净结束但没有 finish_reason，已拒绝当成成功，未补发 [DONE]",
			})
			errPayload, _ := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": errStreamClosedWithoutFinish.Error(),
					"type":    "upstream_stream_incomplete",
					"code":    "stream_closed_without_finish",
				},
			})
			guard.writeData(string(errPayload))
			log.Printf("[异常] traceId=%s requestId=%d 发生阶段=上游流结束 账号=%s 结果=拒绝当成成功 原因=连接正常关闭但没有非空 finish_reason 是否看到DONE=%t 业务影响=不补发 [DONE]，客户端收到 stream_closed_without_finish 是否已处理=是",
				debugTraceID(r), reqID, acc.Path, sawDone)
		} else if output.emptyLimit(finishReason) {
			payload, _ := json.Marshal(outputBudgetErrorPayload(usage, false))
			guard.writeData(string(payload))
		} else {
			if sawDone {
				guard.writeData("[DONE]")
			}
			event := "stream_response_completed"
			if finishReason == "length" {
				event = "stream_response_incomplete"
			}
			debugEvent(r, "info", event, map[string]any{
				"status_code":   http.StatusOK,
				"finish_reason": finishReason,
				"saw_done":      sawDone,
			})
		}
		if scanErr == nil && finishReason != "" {
			logOutputBudget(r, reqID, modelName, finishReason, output, usage)
			observeModelCredit(r, acc, modelName, usage, reqID)
		}
		statsObserveUsage(r, usage, scanErr == nil && finishReason != "" && finishReason != "length")
		recordModelTokens(modelName, usage, reqID)
		recordModelLatency(modelName, time.Since(startTime))
		if scanErr == nil && finishReason != "" {
			log.Printf("[#%d] 流式输出完成 (账号 %s [%s], 结束原因=%s, 耗时 %v, 首Token(v2) %s)", reqID, acc.Path, prof.Label, finishReason, time.Since(startTime), body.text())
		}
		return
	}
}

// writeChatAggregate 聚合上游 SSE 为完整 Chat Completions JSON 响应。
func writeChatAggregate(w http.ResponseWriter, r *http.Request, resp *http.Response, modelName string, reqID uint64, acc *Account, prof *upstreamProfile, startTime time.Time) {
	defer resp.Body.Close()
	body := newTTFTReader(resp.Body, startTime)
	defer finishFirstToken(r, modelName, reqID, body)
	completionJSON, err := aggregateCompletion(body, modelName, r)
	if err != nil {
		if errors.Is(err, errUpstreamAccountRestricted) {
			markAccountRestricted(r, acc, reqID, modelName)
			writeUpstreamError(w, r, http.StatusForbidden, "account_restricted", err.Error())
			return
		}
		if failure := upstreamSSEClientError(err); failure != nil {
			writeUpstreamError(w, r, http.StatusBadGateway, "upstream_error", strOf(failure["message"]))
			return
		}
		debugEvent(r, "error", "aggregate_response_failed", map[string]any{
			"error_type": debugErrorType(err),
			"error":      safeDebugError(err),
		})
		logAggregateFailure(r, reqID, err)
		writeOpenAIError(w, http.StatusInternalServerError, "aggregate_error", "聚合上游流式响应失败: "+err.Error())
		return
	}
	completionJSON = restoreChatCompletionIdentity(r, completionJSON)
	usage := usageFromCompletion(completionJSON)
	output, finish := completionOutputFromJSON(completionJSON)
	statsObserveUsage(r, usage, finish != "length")
	logOutputBudget(r, reqID, modelName, finish, output, usage)
	observeModelCredit(r, acc, modelName, usage, reqID)
	recordModelTokens(modelName, usage, reqID)
	recordModelLatency(modelName, time.Since(startTime))
	if output.emptyLimit(finish) {
		writeOutputBudgetError(w, usage, false)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(completionJSON)
	event := "aggregate_response_completed"
	if finish == "length" {
		event = "aggregate_response_incomplete"
	}
	debugEvent(r, "info", event, map[string]any{
		"status_code":    http.StatusOK,
		"response_bytes": len(completionJSON),
	})
	log.Printf("[#%d] 非流式响应完成 (账号 %s [%s], 耗时 %v, 首Token(v2) %s)", reqID, acc.Path, prof.Label, time.Since(startTime), body.text())
}

// -----------------------------------------------------------------------------
// 路由处理: /v1/models (OpenAI 兼容模型目录)
// -----------------------------------------------------------------------------

func handleModels(w http.ResponseWriter, r *http.Request) {
	modelIDs, source := mergedModelIDs()
	modelsList := make([]map[string]any, 0, len(modelIDs))
	for _, id := range modelIDs {
		entry := map[string]any{
			"id": id, "object": "model", "owned_by": "workbuddy", "permission": []any{},
		}
		// 能力扩展字段：只透传目录里真实存在的值，未知一律省略，不做 1M 之类兜底。
		// context_length 是模型能力上限，default_context_length 是客户端默认预算，
		// 两者语义不同，必须分开给，不能合并成一个值。
		// 这里只补充描述信息，不注入上游请求参数、不截断消息，也不改变输出预算逻辑。
		mc, ok := modelCapabilityFor(id)
		if ok {
			if mc.Ceiling > 0 {
				entry["context_length"] = mc.Ceiling
			}
			if mc.MaxOutput > 0 {
				entry["max_output_tokens"] = mc.MaxOutput
			}
			if mc.Default > 0 {
				entry["default_context_length"] = mc.Default
			}
			if len(mc.Options) >= 2 {
				entry["context_length_options"] = mc.Options
			}
			if len(mc.BySite) > 1 {
				// 站点之间能力不一致：顶层已留空，明细在此，避免下游按较大值预留。
				entry["capabilities_by_site"] = mc.BySite
			}
		}
		modelsList = append(modelsList, entry)
	}
	writeModelCatalogResponse(w, source, map[string]any{"object": "list", "data": modelsList})
}

func handleCodexModels(w http.ResponseWriter, r *http.Request) {
	modelIDs, source := mergedModelIDs()
	models := make([]map[string]any, 0, len(modelIDs))
	for i, id := range modelIDs {
		capability, _ := modelCapabilityFor(id)
		models = append(models, codexModelEntry(id, i+1, capability))
	}
	writeModelCatalogResponse(w, source, map[string]any{"models": models})
}

func writeModelCatalogResponse(w http.ResponseWriter, source string, resp map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Model-Source", modelSourceLabel(source))
	_ = json.NewEncoder(w).Encode(resp)
}

// codexModelEntry 生成 Codex 原生目录条目，并沿用网关汇总的上下文数据。
func codexModelEntry(id string, priority int, mc modelCapability) map[string]any {
	entry := map[string]any{
		"slug":                                 id,
		"display_name":                         id,
		"description":                          "",
		"base_instructions":                    "You are Codex, an AI coding agent running in the Codex CLI.",
		"supported_reasoning_levels":           []any{},
		"shell_type":                           "unified_exec",
		"visibility":                           "list",
		"supported_in_api":                     true,
		"priority":                             priority,
		"availability_nux":                     nil,
		"upgrade":                              nil,
		"support_verbosity":                    false,
		"default_verbosity":                    nil,
		"apply_patch_tool_type":                "freeform",
		"truncation_policy":                    map[string]any{"mode": "tokens", "limit": 10000},
		"experimental_supported_tools":         []string{},
		"input_modalities":                     []string{"text"},
		"supports_reasoning_summary_parameter": false,
	}
	if mc.Ceiling > 0 {
		entry["max_context_window"] = mc.Ceiling
		entry["context_window"] = mc.Ceiling
		if mc.Default > 0 && mc.Default <= mc.Ceiling {
			entry["context_window"] = mc.Default
		}
	}
	return entry
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	modelIDs, source := mergedModelIDs()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":       "healthy",
		"timestamp":    time.Now().Unix(),
		"version":      version,
		"model_count":  len(modelIDs),
		"model_source": modelSourceLabel(source),
	})
}

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintf(w, "WorkBuddy Local Gateway v%s is running.\n\nEndpoints:\n- POST /v1/chat/completions\n- POST /v1/responses\n- POST /v1/messages (Anthropic)\n- POST /v1/messages/count_tokens\n- GET  /v1/models\n- GET  /v1/codex/models\n- GET  /health\n", version)
}

// -----------------------------------------------------------------------------
// 请求转译与净化工具函数
// -----------------------------------------------------------------------------

func applyThinkingRules(obj map[string]any, modelName string) {
	// 遵循 CodeBuddy 规范：仅当客户端显式设置了 reasoning_effort 时才传递与规范化
	// 绝不可强行对普通请求注入 reasoning_effort，否则极易触发腾讯内容与安全策略拦截 (code 11128)
	currEff, exists := obj["reasoning_effort"].(string)
	if !exists || currEff == "" || currEff == "off" || currEff == "none" {
		delete(obj, "reasoning_effort")
		delete(obj, "reasoning_summary")
		return
	}
	// 客户端显式请求思考时，只在未指定摘要粒度时补 auto；
	// Codex 的 detailed 等显式值必须保留，不能被网关降档。
	if summary, ok := obj["reasoning_summary"].(string); !ok || strings.TrimSpace(summary) == "" {
		obj["reasoning_summary"] = "auto"
	}
}

// ensureLeadingSystemMessage 保证 messages 的首条消息符合腾讯上游的会话结构校验。
//
// 上游要求首条消息为 system prompt，否则返回 HTTP 400
// {"code":11128,"msg":"first message is not system prompt"}。实测国内站对 user 开头较宽容，
// 但国际站（workbuddy.ai）严格校验；账号池混挂时表现为约 50% 请求随机失败。部分非 harness
// 客户端在续写或仅回传工具结果时还会以 assistant / tool 作为首条消息。此处统一归一化为：
//  1. 首条已是 system：原样透传；
//  2. 首条是 developer（OpenAI 新版 system 别名）：重命名为 system；
//  3. 后续存在 system/developer：提升到首位（developer 归一化为 system），其余保持原序；
//  4. 其余情况（user / assistant / tool 开头且无 system）：在最前注入一条保底 system。
//
// 返回值只表示本次是否注入了保底 system，用于不记录提示词正文的审计日志。
func ensureLeadingSystemMessage(obj map[string]any) bool {
	messages, ok := obj["messages"].([]any)
	if !ok || len(messages) == 0 {
		obj["messages"] = []any{map[string]any{"role": "system", "content": configuredFallbackSystemPrompt()}}
		return true
	}

	switch roleOfMessage(messages[0]) {
	case "system":
		return false
	case "developer":
		if msg, ok := messages[0].(map[string]any); ok {
			msg["role"] = "system"
		}
		return false
	}

	// 后续存在 system/developer：提升到首位，其余保持原序
	for i := 1; i < len(messages); i++ {
		switch roleOfMessage(messages[i]) {
		case "system", "developer":
			if msg, ok := messages[i].(map[string]any); ok {
				msg["role"] = "system"
			}
			reordered := make([]any, 0, len(messages))
			reordered = append(reordered, messages[i])
			reordered = append(reordered, messages[:i]...)
			reordered = append(reordered, messages[i+1:]...)
			obj["messages"] = reordered
			return false
		}
	}

	// 无任何 system：在最前注入保底 system（兼容国内站/国际站）
	injected := make([]any, 0, len(messages)+1)
	injected = append(injected, map[string]any{"role": "system", "content": configuredFallbackSystemPrompt()})
	injected = append(injected, messages...)
	obj["messages"] = injected
	return true
}

// roleOfMessage 读取消息的 role 字段并归一化为小写去空格；非法结构返回空串。
func roleOfMessage(m any) string {
	msg, ok := m.(map[string]any)
	if !ok {
		return ""
	}
	role, _ := msg["role"].(string)
	return strings.ToLower(strings.TrimSpace(role))
}

// backendHeaders 设置 CodeBuddy 上游专用指纹与鉴权 Header（按站点 Profile 生成）
func backendHeaders(req *http.Request, sa *StoredAuth, prof *upstreamProfile) {
	commonHeaders(req, prof)
	reqID := uuid.New().String()
	req.Header.Set("X-Request-ID", reqID)
	req.Header.Set("X-Trace-ID", reqID)
	setConversationHeaders(req)
	req.Header.Set("X-Client-ID", prof.ClientID)
	req.Header.Set("X-Client-Version", prof.ClientVer)

	if sa != nil && sa.Auth.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+sa.Auth.AccessToken)
	} else {
		req.Header.Set("X-No-Authorization", "1")
	}
	if sa != nil && sa.Account.UID != "" {
		req.Header.Set("X-User-Id", sa.Account.UID)
	} else {
		req.Header.Set("X-No-User-Id", "1")
	}
	if sa != nil && sa.Account.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", sa.Account.EnterpriseID)
	} else {
		req.Header.Set("X-No-Enterprise-Id", "1")
	}
	if sa != nil && sa.Auth.RefreshToken != "" {
		req.Header.Set("X-Refresh-Token", sa.Auth.RefreshToken)
	}
	if sa != nil && sa.Auth.Domain != "" {
		req.Header.Set("X-Domain", sa.Auth.Domain)
	} else {
		req.Header.Set("X-No-Department-Info", "1")
	}
	req.Header.Set("X-Product", prof.Product)
}

// commonHeaders 按站点 Profile 设置通用伪装 Header（Origin/Referer/UA 因站点而异）。
func commonHeaders(req *http.Request, prof *upstreamProfile) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", prof.Origin)
	req.Header.Set("Referer", prof.Origin+"/")
	req.Header.Set("User-Agent", prof.ClientUA)
}

func doJSON(client *http.Client, method, fullURL string, headers func(*http.Request), body io.Reader) (json.RawMessage, int, error) {
	// 控制类请求（令牌刷新、额度查询、模型目录等）必须有明确上限，避免卡死；
	// 上游对话流不经过这里，因此不会误伤长流。
	ctx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
	defer cancel()
	return doJSONContext(ctx, client, method, fullURL, headers, body)
}

func doJSONContext(ctx context.Context, client *http.Client, method, fullURL string, headers func(*http.Request), body io.Reader) (json.RawMessage, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, 0, err
	}
	if headers != nil {
		headers(req)
	} else {
		commonHeaders(req, &profileCN) // 兜底默认（当前所有调用方均显式传入站点 Profile）
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		logAuthChallenge(resp, req.Header.Get("X-Trace-ID"))
		return nil, resp.StatusCode, &upstreamJSONError{body: raw, message: fmt.Sprintf("http_error: upstream %d: %s", resp.StatusCode, raw)}
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("解析上游 JSON 失败: %w", err)
	}
	if env.Code != 0 {
		return nil, resp.StatusCode, &upstreamJSONError{body: raw, message: fmt.Sprintf("code=%d msg=%s", env.Code, env.Msg)}
	}
	return env.Data, resp.StatusCode, nil
}

type upstreamJSONError struct {
	body    json.RawMessage
	message string
}

func (e *upstreamJSONError) Error() string { return e.message }

// -----------------------------------------------------------------------------
// 流式聚合与格式清理
// -----------------------------------------------------------------------------

// mergedToolCall 累积合并上游按 index 分片下发的工具调用增量。
type mergedToolCall struct {
	ID   string
	Type string
	Name string
	Args strings.Builder
}

// applyToolCallDelta 将上游 tool_calls 增量按 index 归并进 map；order 记录首次出现的
// index 顺序，保证最终输出顺序稳定。Chat Completions 聚合与 Responses 流式共用。
func applyToolCallDelta(toolCalls map[int]*mergedToolCall, order *[]int, tcs []any) {
	for _, tcAny := range tcs {
		tc, ok := tcAny.(map[string]any)
		if !ok {
			continue
		}
		idx := 0
		if v, ok := tc["index"].(float64); ok {
			idx = int(v)
		}
		st, exists := toolCalls[idx]
		if !exists {
			st = &mergedToolCall{Type: "function"}
			toolCalls[idx] = st
			*order = append(*order, idx)
		}
		if id, ok := tc["id"].(string); ok && id != "" {
			st.ID = id
		}
		if t, ok := tc["type"].(string); ok && t != "" {
			st.Type = t
		}
		if fn, ok := tc["function"].(map[string]any); ok {
			if n, ok := fn["name"].(string); ok && n != "" {
				st.Name = n
			}
			if a, ok := fn["arguments"].(string); ok && a != "" {
				st.Args.WriteString(a)
			}
		}
	}
}

// logAggregateFailure 记录非流式聚合失败。没有 finish_reason 的干净结束单独说明，
// 避免和网络中断混在同一句「聚合失败」里。
func logAggregateFailure(r *http.Request, reqID uint64, err error) {
	if errors.Is(err, errStreamClosedWithoutFinish) {
		log.Printf("[异常] traceId=%s requestId=%d 发生阶段=聚合上游流 结果=拒绝当成成功 原因=上游连接正常结束但没有 finish_reason 返回状态码=500 业务影响=不把残缺输出伪装成完整回复 是否已处理=是",
			debugTraceID(r), reqID)
		return
	}
	log.Printf("[#%d] 聚合响应失败: %v", reqID, err)
}

// noteFinishReason 记下分片里的真实结束原因。
// 空串必须忽略：上游会在每一个中间分片上都带 finish_reason:""，那不是结束。
func noteFinishReason(current string, chunk map[string]any) string {
	if chunk == nil {
		return current
	}
	choices, _ := chunk["choices"].([]any)
	for _, c := range choices {
		choice, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if v, ok := choice["finish_reason"].(string); ok && v != "" {
			return v
		}
	}
	return current
}

type chatRestoreKey struct {
	choice  int
	channel string
}

func chatRestoreKeyFor(choice int, channel string) chatRestoreKey {
	return chatRestoreKey{choice: choice, channel: channel}
}

// writeRestoredChatChunk 保持以下顺序：本片正文/工具增量、被还原器扣留的尾部、
// 纯 finish_reason 终止帧。终止片自身带正文时不能先 flush，否则正文会倒序。
func writeRestoredChatChunk(guard *streamWriteGuard, cleaned string, original map[string]any, restorers map[chatRestoreKey]*identityRestorer) {
	contentChunk, terminalChunk := splitFinishedChatChunk(cleaned)
	if contentChunk != "" {
		guard.writeData(contentChunk)
	}
	if terminalChunk == "" {
		return
	}
	flushFinishedChatChoices(guard, restorers, original)
	guard.writeData(terminalChunk)
}

// splitFinishedChatChunk 把带 finish_reason 的 Chat 分片拆成内容片和纯终止片。
// usage 等顶层元数据留在内容片，终止片只保留 id/model 与 choices 的结束信息。
func splitFinishedChatChunk(cleaned string) (string, string) {
	var obj map[string]any
	if json.Unmarshal([]byte(cleaned), &obj) != nil {
		return cleaned, ""
	}
	choices, _ := obj["choices"].([]any)
	terminal := make([]any, 0, len(choices))
	for _, raw := range choices {
		choice, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		finish := strOf(choice["finish_reason"])
		if finish == "" {
			continue
		}
		terminal = append(terminal, map[string]any{
			"index":         intFloat(choice["index"]),
			"delta":         map[string]any{},
			"finish_reason": finish,
		})
		choice["finish_reason"] = nil
	}
	if len(terminal) == 0 {
		return cleaned, ""
	}
	content, err := json.Marshal(obj)
	if err != nil {
		return cleaned, ""
	}
	terminalObj := map[string]any{"choices": terminal}
	for _, key := range []string{"id", "object", "created", "model", "system_fingerprint"} {
		if value, ok := obj[key]; ok {
			terminalObj[key] = value
		}
	}
	end, err := json.Marshal(terminalObj)
	if err != nil {
		return cleaned, ""
	}
	return string(content), string(end)
}

// flushFinishedChatChoices 在某个 choice 的 finish_reason 帧之前吐出它的尾部。
// Chat 的 n>1 场景中每个 choice 必须使用独立缓存，否则不同 choice 的正文会串流。
func flushFinishedChatChoices(guard *streamWriteGuard, restorers map[chatRestoreKey]*identityRestorer, chunk map[string]any) {
	choices, _ := chunk["choices"].([]any)
	for _, c := range choices {
		choice, ok := c.(map[string]any)
		if !ok || strOf(choice["finish_reason"]) == "" {
			continue
		}
		choiceIndex := intFloat(choice["index"])
		for _, channel := range []string{"content", "reasoning_content"} {
			key := chatRestoreKeyFor(choiceIndex, channel)
			if restorer := restorers[key]; restorer != nil {
				if tail := restorer.Flush(); tail != "" {
					guard.writeData(tailChunkJSON(choiceIndex, channel, tail))
				}
			}
		}
	}
}

// flushAllChatRestorers 处理没有 finish_reason 但正常 EOF 的边界情况，以及
// finish_reason 之后才出现的尾部。正常路径应在终止帧前调用上面的函数。
func flushAllChatRestorers(guard *streamWriteGuard, restorers map[chatRestoreKey]*identityRestorer) {
	for key, restorer := range restorers {
		if tail := restorer.Flush(); tail != "" {
			guard.writeData(tailChunkJSON(key.choice, key.channel, tail))
		}
	}
}

// tailChunkJSON 把收尾时补发的尾部包装成最小的 Chat 分片。
func tailChunkJSON(choiceIndex int, channel, text string) string {
	payload, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"index": choiceIndex, "delta": map[string]any{channel: text}, "finish_reason": nil}},
	})
	if err != nil {
		return ""
	}
	return string(payload)
}

// restoreChatCompletionIdentity 对本地聚合出的 Chat 回复做身份还原。
// 只处理 message.content 与 message.reasoning_content 两个可见文本通道；
// 工具调用、角色、用量和分片结构保持原样。未开启还原时原样返回输入字节。
func restoreChatCompletionIdentity(r *http.Request, completionJSON []byte) []byte {
	plan := identityRestoreFor(r)
	if !plan.active() {
		return completionJSON
	}
	var completion map[string]any
	if json.Unmarshal(completionJSON, &completion) != nil {
		return completionJSON
	}
	choices, _ := completion["choices"].([]any)
	changed := false
	for _, raw := range choices {
		choice, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		message, ok := choice["message"].(map[string]any)
		if !ok {
			continue
		}
		for _, channel := range []string{"content", "reasoning_content"} {
			text, ok := message[channel].(string)
			if !ok || text == "" {
				continue
			}
			if next := restoreIdentityText(plan.rules, text); next != text {
				message[channel] = next
				changed = true
			}
		}
	}
	if !changed {
		return completionJSON
	}
	out, err := json.Marshal(completion)
	if err != nil {
		return completionJSON
	}
	return out
}

func aggregateCompletion(r io.Reader, model string, requests ...*http.Request) ([]byte, error) {
	var content, reasoning, role, respModel, respID, finish string
	var created int64
	var usage map[string]any
	toolCalls := map[int]*mergedToolCall{}
	var toolOrder []int

	scanner := newUpstreamSSEScanner(r, requests...)
	for scanner.Scan() {
		data := stripDataPrefix(scanner.Text())
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		observeFirstToken(r, chunk)
		if v, ok := chunk["id"].(string); ok && v != "" {
			respID = v
		}
		if v, ok := chunk["model"].(string); ok && v != "" {
			respModel = v
		}
		if v, ok := chunk["created"].(float64); ok {
			created = int64(v)
		}
		if v, ok := chunk["usage"].(map[string]any); ok {
			usage = v
		}
		choices, _ := chunk["choices"].([]any)
		for _, c := range choices {
			choice, _ := c.(map[string]any)
			if delta, ok := choice["delta"].(map[string]any); ok {
				if v, ok := delta["role"].(string); ok && v != "" {
					role = v
				}
				if v, ok := delta["content"].(string); ok {
					content += v
				}
				if v, ok := delta["reasoning_content"].(string); ok {
					reasoning += v
				}
				if tcs, ok := delta["tool_calls"].([]any); ok {
					applyToolCallDelta(toolCalls, &toolOrder, tcs)
				}
			}
			finish = noteFinishReason(finish, map[string]any{"choices": []any{choice}})
		}
	}
	if err := scanner.Err(); err != nil {
		if len(requests) > 0 {
			statsObserveUsage(requests[0], usage, false)
		}
		return nil, fmt.Errorf("读取上游流失败: %w", err)
	}
	if finish == "" {
		return nil, errStreamClosedWithoutFinish
	}
	completeTokenStream(r, true)

	message := map[string]any{"role": ifEmpty(role, "assistant"), "content": content}
	if reasoning != "" {
		message["reasoning_content"] = reasoning
	}
	if len(toolOrder) > 0 {
		calls := make([]map[string]any, 0, len(toolOrder))
		for _, idx := range toolOrder {
			st := toolCalls[idx]
			id := st.ID
			if id == "" {
				id = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), idx)
			}
			calls = append(calls, map[string]any{
				"id":    id,
				"type":  ifEmpty(st.Type, "function"),
				"index": idx,
				"function": map[string]any{
					"name":      st.Name,
					"arguments": st.Args.String(),
				},
			})
		}
		message["tool_calls"] = calls
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	result := map[string]any{
		"id":      ifEmpty(respID, fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())),
		"object":  "chat.completion",
		"created": created,
		"model":   ifEmpty(respModel, model),
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
	}
	if usage != nil {
		result["usage"] = usage
	}
	return json.Marshal(result)
}

// cleanChunkJSON 清洗单个上游 chat 分片，使其符合 OpenAI 流式分片规范后再透传。
//
// 上游是「类 OpenAI」实现，分片里带有若干偏离规范的噪声。普通 OpenAI 客户端能忍，
// 但 Anthropic 协议翻译层（Claude Code 链路）会据此误判流状态，导致工具不执行：
//
//  1. finish_reason:"" → null（本 bug 的直接原因）。规范要求中间分片为 null、只有终止分片
//     给出真实原因；上游却在整条流的每一个分片上都下发 finish_reason:""。
//     翻译层会取流中「第一个非 null 的 finish_reason」作为最终 stop_reason，
//     于是首个分片就把 stop_reason 锁成 end_turn，真实终止分片的 "tool_calls" 不再被采纳。
//     Claude Code 只在 stop_reason=tool_use 时才执行工具，表现为「网关日志成功但客户端没结果」。
//  2. 旧版 function_call 空壳：上游在含工具调用的终止片追加
//     {"function_call":{"name":"","arguments":""}}，属同类非规范噪声，一并清除。
//  3. delta 中的空值字段（content:""、tool_calls:[] 等）。
//
// cleanChunkJSON 清洗单个 Chat 分片，使其符合 OpenAI 流式分片规范后再透传。
func cleanChunkJSON(s string) string {
	return cleanChunkObject(s, identityRestore{}, nil)
}

// cleanChunkObject 清洗单个 Chat 分片，并对正文与推理正文两个通道做身份还原。
// restorers 由流式调用方跨分片复用；工具参数、角色和元数据不参与还原。
func cleanChunkObject(s string, plan identityRestore, restorers map[chatRestoreKey]*identityRestorer) string {
	var obj map[string]any
	if json.Unmarshal([]byte(s), &obj) != nil {
		return s
	}
	if choices, ok := obj["choices"].([]any); ok {
		for _, c := range choices {
			choice, ok := c.(map[string]any)
			if !ok {
				continue
			}
			// 空 finish_reason 归一化为 null：只有终止分片才应携带真实原因。
			if fr, ok := choice["finish_reason"].(string); ok && fr == "" {
				choice["finish_reason"] = nil
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				// 工具增量的身份字段可省略；空值表示本片没有更新。
				// 保留 index、参数片段和扩展字段，供客户端完整累计。
				calls, _ := delta["tool_calls"].([]any)
				for _, raw := range calls {
					call, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					for _, key := range []string{"id", "type"} {
						if value, ok := call[key].(string); ok && value == "" {
							delete(call, key)
						}
					}
					if function, ok := call["function"].(map[string]any); ok {
						if name, ok := function["name"].(string); ok && name == "" {
							delete(function, "name")
						}
					}
				}
				for k, v := range delta {
					if k == "function_call" && isEmptyFunctionCall(v) {
						delete(delta, k)
						continue
					}
					if isEmptyValue(v) {
						delete(delta, k)
					}
				}
				if plan.active() {
					for _, channel := range []string{"content", "reasoning_content"} {
						text, ok := delta[channel].(string)
						if !ok || text == "" {
							continue
						}
						key := chatRestoreKeyFor(intFloat(choice["index"]), channel)
						restorer := restorers[key]
						if restorer == nil {
							restorer = newIdentityRestorer(plan)
							restorers[key] = restorer
						}
						next := restorer.Write(text)
						if next == "" {
							delete(delta, channel)
						} else if next != text {
							delta[channel] = next
						}
					}
				}
			}
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return s
	}
	return string(out)
}

// isEmptyFunctionCall 判断是否为旧版 function_call 空壳（name 与 arguments 均为空）。
// 真正的旧版函数调用会带 name 或 arguments，不应误删。
func isEmptyFunctionCall(v any) bool {
	fc, ok := v.(map[string]any)
	if !ok {
		return false
	}
	name, _ := fc["name"].(string)
	args, _ := fc["arguments"].(string)
	return strings.TrimSpace(name) == "" && strings.TrimSpace(args) == ""
}

func isEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

func stripDataPrefix(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "data:") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "data:"))
	}
	return s
}

func writeOpenAIError(w http.ResponseWriter, statusCode int, errType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    statusCode,
		},
	})
}

func ifEmpty(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return val
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// accSiteLocked 返回账号所属站点 key；调用方需持有 accountMu。
func accSiteLocked(acc *Account) string {
	if acc == nil {
		return ""
	}
	if acc.Auth != nil {
		return profileForEdition(acc.Auth.Edition).Key
	}
	return profileForEdition(acc.Edition).Key
}
