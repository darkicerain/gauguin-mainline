package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// ipResolver 并发地从多个探测源获取本机公网 IP，并对每次同步的结果做缓存。
// 单个探测源失败不影响整体，只有全部失败才返回错误。
// logger 可以为 nil（测试里不需要日志）。
type ipResolver struct {
	cfg     *Config
	clients map[string]*http.Client
	logger  *log.Logger
	mu      sync.Mutex
	assets  map[string]ipResult
}

// logf 在没有 logger（例如单元测试）时静默丢弃日志。
func (r *ipResolver) logf(format string, v ...any) {
	if r.logger != nil {
		r.logger.Printf(format, v...)
	}
}

type ipResult struct {
	ip  string
	err error
}

func newIPResolver(cfg *Config) *ipResolver {
	return &ipResolver{
		cfg:    cfg,
		assets: map[string]ipResult{},
	}
}

// WithLogger 挂载日志输出，用于记录探测源之间结果不一致这类告警。
func (r *ipResolver) WithLogger(l *log.Logger) *ipResolver {
	r.logger = l
	return r
}

// newProbeClient 构造探测用的 HTTP 客户端。family 非空时把连接钉死在该地址族：
// IPv4 探测只走 IPv4，IPv6 探测只走 IPv6，避免“探测 IPv4 实际走 IPv6 出口”这类串味。
func newProbeClient(timeout time.Duration, family string) *http.Client {
	d := &net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
	var transport http.RoundTripper = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialPinned(d, family),
		TLSHandshakeTimeout:   timeout,
		ForceAttemptHTTP2:     family != "ipv4",
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

// dialPinned 返回按地址族固定网络（tcp4/tcp6）的拨网函数；family 为空时保持默认。
func dialPinned(d *net.Dialer, family string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if network := familyNetwork(family); network != "" {
		return func(ctx context.Context, _, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		}
	}
	return d.DialContext
}

// familyNetwork 把地址族映射为 Go 的网络名。
func familyNetwork(family string) string {
	switch family {
	case "ipv4":
		return "tcp4"
	case "ipv6":
		return "tcp6"
	}
	return ""
}

// urlsFor 返回指定地址族（ipv4/ipv6）的探测源列表。
func (r *ipResolver) urlsFor(family string) []string {
	if family == "ipv6" {
		return r.cfg.IPv6APIs
	}
	return r.cfg.IPv4APIs
}

// Resolve 返回指定地址族的公网 IP。同一次同步内重复调用只会真正探测一次。
func (r *ipResolver) Resolve(ctx context.Context, family string) (string, error) {
	if family != "ipv4" && family != "ipv6" {
		return "", fmt.Errorf("未知的地址族 %q", family)
	}

	r.mu.Lock()
	cached, ok := r.assets[family]
	r.mu.Unlock()
	if ok {
		return cached.ip, cached.err
	}

	res := r.probe(ctx, family)

	r.mu.Lock()
	r.assets[family] = res
	r.mu.Unlock()

	return res.ip, res.err
}

// Reset 清空缓存，让下一次同步重新探测公网 IP。
func (r *ipResolver) Reset() {
	r.mu.Lock()
	r.assets = map[string]ipResult{}
	r.mu.Unlock()
}

// probe 按配置里的先后顺序依次尝试探测源，第一个成功的结果即为最终结果，
// 这样同一份配置每次都会得到同一个出口 IP（可复现）。选中的结果确定之后，
// 剩下的探测源仍会在后台并发校验；若它们给出了不同 IP，就把分歧记进日志，
// 方便发现“某些源走了代理、返回的是节点 IP”这类问题。
func (r *ipResolver) probe(ctx context.Context, family string) ipResult {
	urls := r.urlsFor(family)
	if len(urls) == 0 {
		return ipResult{err: fmt.Errorf("没有配置 %s 的 IP 探测源", family)}
	}

	httpc := r.clientFor(family)

	var failures []string
	winner := ""
	winnerURL := ""
	for _, u := range urls {
		if ctx.Err() != nil {
			failures = append(failures, "已取消")
			break
		}
		// 每个源单独计时：一个源挂住不会让后面可用的源失去机会。
		sctx, scancel := context.WithTimeout(ctx, r.cfg.IPTimeout)
		ip, err := r.fetchIP(sctx, httpc, u, family)
		scancel()
		if err == nil && ip != "" {
			winner, winnerURL = ip, u
			break
		}
		if errors.Is(err, context.DeadlineExceeded) {
			failures = append(failures, fmt.Sprintf("%s: 超时（%s）", u, r.cfg.IPTimeout))
		} else if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", u, err))
		} else {
			failures = append(failures, fmt.Sprintf("%s: 返回内容不是合法的 %s 地址", u, family))
		}
	}

	if winner == "" {
		hint := "请检查本机出站网络"
		if family == "ipv6" {
			hint = "本机很可能没有可用的 IPv6 出口（国内家宽通常需先向运营商申请 IPv6/PD）"
		}
		return ipResult{err: fmt.Errorf("所有 %s 探测源均失败（%s）。%s", family, strings.Join(failures, "; "), hint)}
	}

	go r.crossCheck(family, winner, winnerURL, urls)
	return ipResult{ip: winner}
}

// crossCheck 用其余探测源核对已选定的结果，只告警，不改变结果。
func (r *ipResolver) crossCheck(family, winner, winnerURL string, urls []string) {
	var others []string
	for _, u := range urls {
		if u != winnerURL {
			others = append(others, u)
		}
	}
	if len(others) == 0 {
		return
	}

	cctx, cancel := context.WithTimeout(context.Background(), r.cfg.IPTimeout)
	defer cancel()
	httpc := r.clientFor(family)
	ch := make(chan probeOutcome, len(others))
	var wg sync.WaitGroup
	for _, u := range others {
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			ip, err := r.fetchIP(cctx, httpc, u, family)
			ch <- probeOutcome{ip: ip, url: u, err: err}
		}(u)
	}
	go func() { wg.Wait(); close(ch) }()

	var mismatched []string
	for res := range ch {
		if res.err == nil && res.ip != "" && res.ip != winner {
			mismatched = append(mismatched, fmt.Sprintf("%s -> %s", res.url, res.ip))
		}
	}
	if len(mismatched) > 0 {
		sort.Strings(mismatched)
		r.logf("警告: %s 探测源给出的地址与所用结果 %s（来自 %s）不一致: %s。"+
			"不一致通常是因为部分域名被代理（Clash TUN/系统代理）接管，返回的是代理节点地址；"+
			"请把 ipv%d_api_urls 只保留直连可用的源。",
			family, winner, winnerURL, strings.Join(mismatched, ", "), familyNum(family))
	}
}

type probeOutcome struct {
	ip  string
	url string
	err error
}

// clientFor 返回该地址族专用的 HTTP 客户端（惰性构造并按地址族缓存）。
func (r *ipResolver) clientFor(family string) *http.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients == nil {
		r.clients = map[string]*http.Client{}
	}
	if c, ok := r.clients[family]; ok {
		return c
	}
	c := newProbeClient(r.cfg.IPTimeout, family)
	r.clients[family] = c
	return c
}

// familyNum 用于日志里引用 ipv4_api_urls / ipv6_api_urls 字段名。
func familyNum(family string) int {
	if family == "ipv6" {
		return 6
	}
	return 4
}

// fetchIP 获取一个探测源的响应，并校验它确实是所请求的地址族。
func (r *ipResolver) fetchIP(ctx context.Context, httpc *http.Client, rawURL, family string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "cf-dns-local/2.0")

	resp, err := httpc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}

	ip := parseProbeIP(string(data), family)
	if ip == nil {
		return "", errors.New("响应内容无法解析为 IP")
	}
	if family == "ipv4" && ip.To4() == nil {
		return "", errors.New("返回的是 IPv6 地址")
	}
	if family == "ipv6" && ip.To4() != nil {
		return "", errors.New("返回的是 IPv4 地址")
	}
	return ip.String(), nil
}

// parseProbeIP 从探测源响应中取出属于指定地址族的第一个 IP。
// 除了按空白拆分，还按“IP 字面量里不可能出现的字符”切分，因此可以兼容
// 国内探测源把地址写在“当前 IP：”“Current IP Address:”这类前缀后面的响应。
// 若响应里只有另一个地址族，返回它，让调用方给出明确的错配提示。
func parseProbeIP(s, family string) net.IP {
	var other net.IP
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdefABCDEF.:", r)
	}) {
		ip := net.ParseIP(strings.TrimSuffix(tok, "."))
		if ip == nil {
			continue
		}
		if (family == "ipv4") == (ip.To4() != nil) {
			return ip
		}
		if other == nil {
			other = ip
		}
	}
	return other
}

// parseIPOrNil 宽松地解析 IP：按空白拆分逐个尝试，兼容带引号或结尾句点的响应。
func parseIPOrNil(s string) net.IP {
	for _, field := range strings.Fields(s) {
		field = strings.Trim(field, "\"'<>=,")
		if ip := net.ParseIP(strings.TrimSuffix(field, ".")); ip != nil {
			return ip
		}
	}
	return nil
}
