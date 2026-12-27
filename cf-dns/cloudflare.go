package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// defaultAPIBase 是 Cloudflare REST API v4 的根地址。
const defaultAPIBase = "https://api.cloudflare.com/client/v4"

const maxResponseBody = 2 << 20 // 2 MiB，防御异常大的响应

// 重试策略做成变量，便于测试把退避时间压到毫秒级。
var (
	maxRetryAttempts = 4
	retryBaseDelay   = time.Second
)

// DNSRecord 对应 Cloudflare API 返回的一条 DNS 记录。
type DNSRecord struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Content    string   `json:"content"`
	TTL        int      `json:"ttl"`
	Proxied    bool     `json:"proxied"`
	Comment    string   `json:"comment,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	CreatedOn  string   `json:"created_on,omitempty"`
	ModifiedOn string   `json:"modified_on,omitempty"`
}

// Zone 对应 Cloudflare 的一个 zone（站点）。
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RecordInput 是创建/更新记录时的请求体。ttl 与 proxied 总是显式发送，
// 因为 Cloudflare 的 PUT 语义会把缺省字段重置为默认值。
type RecordInput struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
}

// APIError 汇总 HTTP 状态码与 Cloudflare 的业务错误码，便于上层区分处理。
type APIError struct {
	Op      string
	Status  int
	Code    int
	Message string
}

func (e *APIError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%s: HTTP %d (code %d): %s", e.Op, e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Op, e.Status, e.Message)
}

// IsNotFound 判断是否为“记录/zone 不存在”，与网络故障等临时错误区分开。
func IsNotFound(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status == http.StatusNotFound
	}
	return false
}

// IsNotFoundOrDuplicate 用于创建路径上的可容忍错误。
func IsNotFoundOrDuplicate(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.Status == http.StatusNotFound {
			return true
		}
		// 8105: Duplicate records found; 10009: Already exists
		return apiErr.Code == 8105 || apiErr.Code == 10009
	}
	return false
}

type apiEnvelope struct {
	Success    bool            `json:"success"`
	Errors     []apiProblem    `json:"errors"`
	Messages   []apiProblem    `json:"messages"`
	Result     json.RawMessage `json:"result"`
	ResultInfo *resultInfo     `json:"result_info"`
}

type apiProblem struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type resultInfo struct {
	Page       int `json:"page"`
	PerPage    int `json:"per_page"`
	Count      int `json:"count"`
	TotalCount int `json:"total_count"`
	TotalPages int `json:"total_pages"`
}

// CFClient 是带超时、重试与分页处理的 Cloudflare API 客户端。
type CFClient struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// NewCFClient 创建一个客户端；timeout 是单次请求（含读取响应体）的上限。
func NewCFClient(base, token string, timeout time.Duration) *CFClient {
	if base == "" {
		base = defaultAPIBase
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        16,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &CFClient{
		Base:  strings.TrimRight(base, "/"),
		Token: token,
		HTTP:  &http.Client{Timeout: timeout, Transport: transport},
	}
}

// RecordFilter 用于 ListRecords 的查询条件。
type RecordFilter struct {
	Name           string
	Type           string
	Content        string
	MatchRecursive bool
	PerPage        int
}

// ZoneByName 按域名查找 zone，方便 CLI 用域名而不是 zone id 操作。
func (c *CFClient) ZoneByName(ctx context.Context, name string) (*Zone, error) {
	q := url.Values{"name": {name}, "per_page": {"1"}}
	raw, _, err := c.request(ctx, "查询 zone", http.MethodGet, "/zones", q, nil)
	if err != nil {
		return nil, err
	}
	var zones []Zone
	if err := json.Unmarshal(raw, &zones); err != nil {
		return nil, fmt.Errorf("解析 zone 列表失败: %w", err)
	}
	if len(zones) == 0 {
		return nil, &APIError{Op: "查询 zone", Status: http.StatusNotFound, Message: "找不到域名 " + name}
	}
	return &zones[0], nil
}

// ZoneName 返回 zone 的域名，用于把 "www" 这类相对名字补全成 FQDN。
func (c *CFClient) ZoneName(ctx context.Context, zoneID string) (string, error) {
	raw, _, err := c.request(ctx, "查询 zone", http.MethodGet, "/zones/"+url.PathEscape(zoneID), nil, nil)
	if err != nil {
		return "", err
	}
	var z Zone
	if err := json.Unmarshal(raw, &z); err != nil {
		return "", fmt.Errorf("解析 zone 信息失败: %w", err)
	}
	if z.Name == "" {
		return "", fmt.Errorf("zone %s 的域名为空", zoneID)
	}
	return z.Name, nil
}

// ListRecords 拉取一个 zone 的记录，自动翻页。
func (c *CFClient) ListRecords(ctx context.Context, zoneID string, f RecordFilter) ([]DNSRecord, error) {
	perPage := f.PerPage
	if perPage <= 0 || perPage > 100 {
		perPage = 100
	}

	var all []DNSRecord
	for page := 1; ; page++ {
		q := url.Values{"per_page": {strconv.Itoa(perPage)}, "page": {strconv.Itoa(page)}, "order": {"name"}, "dir": {"asc"}}
		if f.Name != "" {
			// Cloudflare 对 zone 记录列表默认就是按 name 精确匹配；
			// match=exact 会被 API 拒绝（9203），只有需要包含子域名时才传 recursive。
			q.Set("name", f.Name)
			if f.MatchRecursive {
				q.Set("match", "recursive")
			}
		}
		if f.Type != "" {
			q.Set("type", f.Type)
		}
		if f.Content != "" {
			q.Set("content", f.Content)
		}

		raw, info, err := c.request(ctx, "列出记录", http.MethodGet,
			"/zones/"+url.PathEscape(zoneID)+"/dns_records", q, nil)
		if err != nil {
			return nil, err
		}

		var batch []DNSRecord
		if err := json.Unmarshal(raw, &batch); err != nil {
			return nil, fmt.Errorf("解析记录列表失败: %w", err)
		}
		all = append(all, batch...)

		if info == nil || info.Page >= info.TotalPages || len(batch) == 0 {
			return all, nil
		}
		if page > 100 { // 防御异常的分页信息导致死循环
			return all, fmt.Errorf("分页超过 100 页，提前结束（zone %s）", zoneID)
		}
	}
}

// FindRecords 按 name + type 精确查找。返回空切片表示记录确实不存在，
// 网络/权限等故障会返回 error，二者不再混淆。
func (c *CFClient) FindRecords(ctx context.Context, zoneID, recType, name string) ([]DNSRecord, error) {
	return c.ListRecords(ctx, zoneID, RecordFilter{Name: name, Type: recType, MatchRecursive: false})
}

// GetRecord 按记录 id 获取一条记录。
func (c *CFClient) GetRecord(ctx context.Context, zoneID, recordID string) (*DNSRecord, error) {
	raw, _, err := c.request(ctx, "查询记录", http.MethodGet,
		"/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(recordID), nil, nil)
	if err != nil {
		return nil, err
	}
	var rec DNSRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("解析记录失败: %w", err)
	}
	return &rec, nil
}

// CreateRecord 创建一条记录。
func (c *CFClient) CreateRecord(ctx context.Context, zoneID string, in RecordInput) (*DNSRecord, error) {
	raw, _, err := c.request(ctx, "创建记录", http.MethodPost,
		"/zones/"+url.PathEscape(zoneID)+"/dns_records", nil, in)
	if err != nil {
		return nil, err
	}
	var rec DNSRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("解析创建响应失败: %w", err)
	}
	return &rec, nil
}

// UpdateRecord 用 PUT 全量更新一条记录。
func (c *CFClient) UpdateRecord(ctx context.Context, zoneID, recordID string, in RecordInput) (*DNSRecord, error) {
	raw, _, err := c.request(ctx, "更新记录", http.MethodPut,
		"/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(recordID), nil, in)
	if err != nil {
		return nil, err
	}
	var rec DNSRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("解析更新响应失败: %w", err)
	}
	return &rec, nil
}

// DeleteRecord 删除一条记录。
func (c *CFClient) DeleteRecord(ctx context.Context, zoneID, recordID string) (*DNSRecord, error) {
	raw, _, err := c.request(ctx, "删除记录", http.MethodDelete,
		"/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(recordID), nil, nil)
	if err != nil {
		return nil, err
	}
	var rec DNSRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("解析删除响应失败: %w", err)
	}
	return &rec, nil
}

// request 执行一次 API 调用：注入鉴权、解析响应信封、区分错误类型，
// 并对可重试的错误（网络故障 / 5xx / 429）做指数退避重试。
func (c *CFClient) request(ctx context.Context, op, method, path string, query url.Values, payload any) (json.RawMessage, *resultInfo, error) {
	var body []byte
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: 序列化请求体失败: %w", op, err)
		}
		body = buf
	}

	u := c.Base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	var lastErr error
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}

		req, err := http.NewRequestWithContext(ctx, method, u, reader)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: 构造请求失败: %w", op, err)
		}
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("%s: 请求失败: %w", op, err)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if wait, ok := backoff(attempt); ok {
				if err := sleepCtx(ctx, wait); err != nil {
					return nil, nil, err
				}
				continue
			}
			return nil, nil, lastErr
		}

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
		resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests {
			lastErr = &APIError{Op: op, Status: resp.StatusCode, Message: "请求过于频繁"}
			wait := retryAfter(resp.Header.Get("Retry-After"), attempt)
			if attempt < maxRetryAttempts {
				if err := sleepCtx(ctx, wait); err != nil {
					return nil, nil, err
				}
				continue
			}
			return nil, nil, lastErr
		}

		if resp.StatusCode >= 500 {
			lastErr = &APIError{Op: op, Status: resp.StatusCode, Message: summarizeBody(data)}
			if attempt < maxRetryAttempts {
				if wait, ok := backoff(attempt); ok {
					if err := sleepCtx(ctx, wait); err != nil {
						return nil, nil, err
					}
					continue
				}
			}
			return nil, nil, lastErr
		}

		if readErr != nil {
			return nil, nil, fmt.Errorf("%s: 读取响应失败: %w", op, readErr)
		}

		var env apiEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, nil, fmt.Errorf("%s: 解析响应失败 (HTTP %d): %w | 响应片段: %s",
				op, resp.StatusCode, err, truncate(string(data), 300))
		}

		if !env.Success {
			apiErr := &APIError{Op: op, Status: resp.StatusCode}
			if len(env.Errors) > 0 {
				apiErr.Code = env.Errors[0].Code
				apiErr.Message = env.Errors[0].Message
				if len(env.Errors) > 1 {
					extra := make([]string, 0, len(env.Errors)-1)
					for _, p := range env.Errors[1:] {
						extra = append(extra, fmt.Sprintf("%d: %s", p.Code, p.Message))
					}
					apiErr.Message += " | " + strings.Join(extra, "; ")
				}
			} else {
				apiErr.Message = summarizeBody(data)
			}
			if apiErr.Status == http.StatusOK {
				apiErr.Status = http.StatusBadRequest
			}
			return nil, nil, apiErr
		}

		if resp.StatusCode >= 400 {
			return nil, nil, &APIError{Op: op, Status: resp.StatusCode, Message: summarizeBody(data)}
		}
		return env.Result, env.ResultInfo, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("%s: 重试次数耗尽", op)
	}
	return nil, nil, lastErr
}

// backoff 返回第 attempt 次失败后的等待时长（指数退避 + 抖动）。
func backoff(attempt int) (time.Duration, bool) {
	if attempt >= maxRetryAttempts {
		return 0, false
	}
	base := retryBaseDelay << uint(attempt-1)
	if base <= 0 {
		return 0, true
	}
	jitter := time.Duration(rand.Int63n(int64(base / 2)))
	return base + jitter, true
}

func retryAfter(header string, attempt int) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		if secs > 60 {
			secs = 60
		}
		return time.Duration(secs) * time.Second
	}
	d, _ := backoff(attempt)
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func summarizeBody(data []byte) string {
	s := strings.Join(strings.Fields(string(data)), " ")
	if s == "" {
		return "空响应"
	}
	return truncate(s, 300)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
