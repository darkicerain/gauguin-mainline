package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 默认值与边界，集中定义避免散落在业务代码里。
const (
	defaultConfigFile     = "config.json"
	defaultCheckInterval  = 300
	minCheckInterval      = 10
	maxCheckInterval      = 86400
	defaultAPITimeoutSecs = 30
	defaultIPTimeoutSecs  = 10
	minTimeoutSecs        = 2
	defaultRecordTTL      = 1 // 1 = Cloudflare 的 "Auto"
	maxRecordTTL          = 604800
)

// content 为这些特殊值时，记录内容由本机公网 IP 动态解析得到。
const (
	ContentAuto = "auto" // 按记录类型自动选择 IPv4/IPv6
	ContentIPv4 = "ipv4"
	ContentIPv6 = "ipv6"
)

// 公网 IP 探测源，可在配置文件里用 ipv4_api_urls / ipv6_api_urls 覆盖。
// 默认列出的是国内可直接访问的服务：境内网络无需代理即可连通，返回的一定是
// 运营商分配的公网地址。境外服务在 Clash 等代理（尤其是 TUN 模式）下会被
// 代理节点接管，返回的是节点 IP，写进 DNS 记录就是错的。
var defaultIPv4APIs = []string{
	"http://ip.3322.net",
	"http://members.3322.org/dyndns/getip",
	"http://ddns.oray.com/checkip",
	"https://myip.ipip.net",
}

var defaultIPv6APIs = []string{
	"https://myip.ipip.net",
	"https://6.ipw.cn",
}

// Cloudflare API 支持的记录类型（大小写不敏感）。
var supportedRecordTypes = map[string]bool{
	"A": true, "AAAA": true, "CNAME": true, "TXT": true, "MX": true, "NS": true,
	"SRV": true, "SPF": true, "CAA": true, "CERT": true, "DNSKEY": true, "DS": true,
	"HTTPS": true, "SVCB": true, "TLSA": true, "URI": true, "LOC": true, "SSHFP": true,
	"SMIMEA": true, "OPENPGPKEY": true, "URL": true, "PTR": true,
}

// 只有这些类型可以开启代理（橙色云）。
var proxiableRecordTypes = map[string]bool{
	"A": true, "AAAA": true, "CNAME": true, "URL": true,
}

// Record 是配置文件中声明的一条期望存在的 DNS 记录。
type Record struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content,omitempty"`
	TTL     int    `json:"ttl,omitempty"`     // 0 = 沿用线上记录；创建时使用 default_ttl
	Proxied *bool  `json:"proxied,omitempty"` // nil = 沿用线上记录；创建时使用 default_proxied
	Comment string `json:"comment,omitempty"`
	ZoneID  string `json:"zone_id,omitempty"` // 为空则使用全局 zone_id

	// 以下字段不参与 JSON，只在解析配置文件时记录"该字段的 ${VAR} 未取到值"，
	// 用于把校验错误指向真正的原因。
	nameVars    []string
	zoneVars    []string
	contentVars []string
}

// fileConfig 对应 config.json 的原始结构。
type fileConfig struct {
	Comment        string   `json:"comment,omitempty"`
	APIToken       string   `json:"api_token,omitempty"`
	ZoneID         string   `json:"zone_id,omitempty"`
	CheckInterval  int      `json:"check_interval,omitempty"`
	APITimeout     int      `json:"api_timeout_seconds,omitempty"`
	IPTimeout      int      `json:"ip_timeout_seconds,omitempty"`
	IPv4APIs       []string `json:"ipv4_api_urls,omitempty"`
	IPv6APIs       []string `json:"ipv6_api_urls,omitempty"`
	DefaultTTL     int      `json:"default_ttl,omitempty"`
	DefaultProxied *bool    `json:"default_proxied,omitempty"`
	StateFile      string   `json:"state_file,omitempty"`
	Records        []Record `json:"records,omitempty"`

	// 不参与 JSON：记录 api_token / zone_id 字段里未取到值的 ${VAR}。
	tokenVars []string
	zoneVars  []string
}

// Config 是合并（配置文件 + 环境变量 + .env）并校验之后的最终配置。
type Config struct {
	APIToken       string
	ZoneID         string
	CheckInterval  time.Duration
	APITimeout     time.Duration
	IPTimeout      time.Duration
	IPv4APIs       []string
	IPv6APIs       []string
	DefaultTTL     int
	DefaultProxied bool
	StateFile      string
	Records        []Record

	// ConfigPath 为实际读取到的配置文件路径；为空表示完全来自环境变量。
	ConfigPath string
	// LegacyEnv 表示记录列表来自旧的单记录环境变量（CF_RECORD_NAME 等）。
	LegacyEnv bool
	// UnresolvedVars 是配置文件里写了 ${VAR} 但环境中没有定义的变量名（已排序）。
	// 这些占位符会被替换成空串，记录下来是为了把报错指向真正的原因。
	UnresolvedVars []string

	// tokenVars / zoneVars 记录 api_token、zone_id 字段里未取到值的变量名。
	tokenVars []string
	zoneVars  []string
}

// LoadConfig 读取 .env 与配置文件，环境变量优先级最高，最后做完整性校验。
// path 为空时：优先取 CONFIG_FILE 环境变量，否则尝试工作目录下的 config.json；
// 配置文件不存在不是错误（兼容只用环境变量的老用法）。
func LoadConfig(path string) (*Config, error) {
	loadEnvFile(defaultEnvFile)

	if path == "" {
		path = os.Getenv("CONFIG_FILE")
	}
	if path == "" {
		path = defaultConfigFile
	}

	cfg := &Config{
		CheckInterval:  defaultCheckInterval * time.Second,
		APITimeout:     defaultAPITimeoutSecs * time.Second,
		IPTimeout:      defaultIPTimeoutSecs * time.Second,
		DefaultTTL:     defaultRecordTTL,
		DefaultProxied: false,
		IPv4APIs:       append([]string(nil), defaultIPv4APIs...),
		IPv6APIs:       append([]string(nil), defaultIPv6APIs...),
	}

	// 用 -config 指向其他目录时，也读取该目录下的 .env，避免"密钥没被读到"。
	// loadEnvFile 不会覆盖已有环境变量，所以工作目录的 .env 仍然优先。
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		loadEnvFile(filepath.Join(dir, defaultEnvFile))
	}

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := cfg.applyFileConfig(data); err != nil {
			return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
		}
		cfg.ConfigPath = path
	case errors.Is(err, os.ErrNotExist):
		if path != defaultConfigFile && os.Getenv("CONFIG_FILE") == "" {
			return nil, fmt.Errorf("配置文件不存在: %s", path)
		}
	default:
		return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}

	cfg.applyEnvOverrides()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyFileConfig 解析 config.json。
// 注意：${VAR} 只在真正被消费的字段上做替换（注释字段除外），
// 这样"占位符没取到值"能被准确归因，也不会被注释里的示例文本误报。
func (c *Config) applyFileConfig(data []byte) error {
	var fc fileConfig
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields() // 拼错的配置项名直接报错，而不是静默忽略
	if err := dec.Decode(&fc); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err == nil {
		return errors.New("配置文件包含多个 JSON 对象")
	}

	missing := map[string]bool{}
	// expand 展开占位符，同时返回该字段里未取到值的变量名（用于精确归因）。
	expand := func(s string) (string, []string) {
		local := map[string]bool{}
		out := expandEnvTracked(s, local)
		for k := range local {
			missing[k] = true
		}
		return out, sortedKeys(local)
	}
	fc.APIToken, fc.tokenVars = expand(fc.APIToken)
	fc.ZoneID, fc.zoneVars = expand(fc.ZoneID)
	fc.StateFile, _ = expand(fc.StateFile)
	for i := range fc.IPv4APIs {
		fc.IPv4APIs[i], _ = expand(fc.IPv4APIs[i])
	}
	for i := range fc.IPv6APIs {
		fc.IPv6APIs[i], _ = expand(fc.IPv6APIs[i])
	}
	for i := range fc.Records {
		r := &fc.Records[i]
		r.Name, r.nameVars = expand(r.Name)
		r.Type, _ = expand(r.Type)
		r.Content, r.contentVars = expand(r.Content)
		r.ZoneID, r.zoneVars = expand(r.ZoneID)
		r.Comment = expandEnv(r.Comment)
	}
	c.UnresolvedVars = sortedKeys(missing)
	c.tokenVars = fc.tokenVars
	c.zoneVars = fc.zoneVars

	c.APIToken = firstNonEmpty(fc.APIToken, c.APIToken)
	c.ZoneID = firstNonEmpty(fc.ZoneID, c.ZoneID)
	if fc.CheckInterval != 0 {
		c.CheckInterval = time.Duration(fc.CheckInterval) * time.Second
	}
	if fc.APITimeout != 0 {
		c.APITimeout = time.Duration(fc.APITimeout) * time.Second
	}
	if fc.IPTimeout != 0 {
		c.IPTimeout = time.Duration(fc.IPTimeout) * time.Second
	}
	if len(fc.IPv4APIs) > 0 {
		c.IPv4APIs = fc.IPv4APIs
	}
	if len(fc.IPv6APIs) > 0 {
		c.IPv6APIs = fc.IPv6APIs
	}
	if fc.DefaultTTL != 0 {
		c.DefaultTTL = fc.DefaultTTL
	}
	if fc.DefaultProxied != nil {
		c.DefaultProxied = *fc.DefaultProxied
	}
	c.StateFile = fc.StateFile
	c.Records = fc.Records
	return nil
}

// applyEnvOverrides 让环境变量覆盖配置文件，并兼容老版本的单记录用法。
func (c *Config) applyEnvOverrides() {
	c.APIToken = firstNonEmpty(os.Getenv("CF_API_TOKEN"), c.APIToken)
	c.ZoneID = firstNonEmpty(os.Getenv("CF_ZONE_ID"), c.ZoneID)

	if v := os.Getenv("CHECK_INTERVAL"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.CheckInterval = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("API_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.APITimeout = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("IP_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.IPTimeout = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("STATE_FILE"); v != "" {
		c.StateFile = v
	}

	// 老配置：CF_RECORD_NAME / CF_RECORD_TYPE。仅当配置文件没有 records 时生效，
	// 避免与配置文件里的记录列表重复。
	if len(c.Records) == 0 {
		if name := os.Getenv("CF_RECORD_NAME"); name != "" {
			recType := strings.ToUpper(firstNonEmpty(os.Getenv("CF_RECORD_TYPE"), "A"))
			c.Records = []Record{{Name: name, Type: recType, Content: ContentAuto}}
			c.LegacyEnv = true
		}
	}
}

// Validate 校验并规范化配置，返回所有发现的问题（而不是只报第一个）。
func (c *Config) Validate() error {
	var problems []string

	if c.APIToken == "" {
		problems = append(problems, "缺少 Cloudflare API Token（api_token 或环境变量 CF_API_TOKEN）"+varsHint(c.tokenVars))
	}
	if c.CheckInterval < minCheckInterval*time.Second || c.CheckInterval > maxCheckInterval*time.Second {
		problems = append(problems, fmt.Sprintf(
			"check_interval 必须在 %d-%d 秒之间（当前 %s）",
			minCheckInterval, maxCheckInterval, c.CheckInterval))
		// 立即纠正到一个可用值，避免 time.Ticker 直接 panic。
		c.CheckInterval = clampDuration(c.CheckInterval, minCheckInterval*time.Second, maxCheckInterval*time.Second)
	}
	c.APITimeout = clampDuration(c.APITimeout, minTimeoutSecs*time.Second, 5*time.Minute)
	c.IPTimeout = clampDuration(c.IPTimeout, minTimeoutSecs*time.Second, time.Minute)
	if c.DefaultTTL < defaultRecordTTL || c.DefaultTTL > maxRecordTTL {
		problems = append(problems, fmt.Sprintf("default_ttl 必须在 %d-%d 之间", defaultRecordTTL, maxRecordTTL))
	}
	if len(c.Records) == 0 {
		problems = append(problems, "没有需要管理的数据记录：请在配置文件的 records 中至少声明一条，或设置 CF_RECORD_NAME")
	}
	if c.ZoneID == "" {
		problems = append(problems, "缺少 zone_id（全局 zone_id 或每条记录内的 zone_id）"+varsHint(c.zoneVars))
	}

	seen := map[string]bool{}
	for i := range c.Records {
		r := &c.Records[i]
		r.Name = strings.TrimSpace(r.Name)
		r.Type = strings.ToUpper(strings.TrimSpace(r.Type))
		r.Content = strings.TrimSpace(r.Content)
		r.ZoneID = strings.TrimSpace(r.ZoneID)

		where := fmt.Sprintf("records[%d]", i)
		if r.Name != "" {
			where = fmt.Sprintf("records[%d] (%s %s)", i, r.Type, r.Name)
		}

		if r.Name == "" {
			problems = append(problems, where+": name 不能为空"+varsHint(r.nameVars))
		}
		if !supportedRecordTypes[r.Type] {
			problems = append(problems, fmt.Sprintf("%s: 不支持的记录类型 %q（可用: %s）", where, r.Type, joinMapKeys(supportedRecordTypes)))
		}
		if r.TTL != 0 && (r.TTL < defaultRecordTTL || r.TTL > maxRecordTTL) {
			problems = append(problems, fmt.Sprintf("%s: ttl 必须在 %d-%d 之间（0 表示沿用线上值）", where, defaultRecordTTL, maxRecordTTL))
		}
		if r.Proxied != nil {
			switch {
			case *r.Proxied && !proxiableRecordTypes[r.Type]:
				problems = append(problems, fmt.Sprintf("%s: 类型 %s 不支持 proxied=true", where, r.Type))
			case !*r.Proxied && !proxiableRecordTypes[r.Type]:
				// 不可代理类型上 proxied 恒为 false，规范化为 nil 以免被误判成差异
				r.Proxied = nil
			}
		}
		if r.ZoneID == "" && c.ZoneID == "" {
			problems = append(problems, where+": 既没有记录级 zone_id，也没有全局 zone_id"+varsHint(r.zoneVars))
		}
		if r.Type == "A" || r.Type == "AAAA" {
			switch r.Content {
			case "":
				problems = append(problems, where+": A/AAAA 需要 content（"+ContentAuto+"/"+ContentIPv4+"/"+ContentIPv6+" 或一个具体 IP）"+varsHint(r.contentVars))
			case ContentAuto, ContentIPv4, ContentIPv6:
				fam := recordFamily(*r)
				if r.Type == "A" && fam == "ipv6" {
					problems = append(problems, where+": A 记录不能使用 content=ipv6")
				}
				if r.Type == "AAAA" && fam == "ipv4" {
					problems = append(problems, where+": AAAA 记录不能使用 content=ipv4")
				}
			default:
				ip := parseIPOrNil(r.Content)
				if ip == nil {
					problems = append(problems, fmt.Sprintf("%s: content %q 不是合法 IP，也不是 %s/%s/%s", where, r.Content, ContentAuto, ContentIPv4, ContentIPv6))
				} else if (r.Type == "A") != (ip.To4() != nil) {
					problems = append(problems, fmt.Sprintf("%s: content %q 与记录类型 %s 不匹配", where, r.Content, r.Type))
				}
			}
		} else if r.Content == "" {
			problems = append(problems, fmt.Sprintf("%s: 类型 %s 必须给出具体 content（只有 A/AAAA 支持 %s）", where, r.Type, ContentAuto))
		}

		key := strings.ToLower(r.ZoneID + "|" + r.Type + "|" + r.Name)
		if seen[key] {
			problems = append(problems, fmt.Sprintf("%s: 与前面的记录重复（同名同类型）", where))
		}
		seen[key] = true
	}

	if len(problems) > 0 {
		return fmt.Errorf("配置校验失败:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// ZoneFor 返回该记录应使用的 zone id。
func (c *Config) ZoneFor(r Record) string {
	if r.ZoneID != "" {
		return r.ZoneID
	}
	return c.ZoneID
}

// recordFamily 返回该记录需要的地址族：ipv4 / ipv6 / ""（不需要公网 IP）。
func recordFamily(r Record) string {
	switch r.Content {
	case ContentAuto, ContentIPv4, ContentIPv6:
	default:
		return "" // 写死的具体 IP 不需要探测
	}
	switch r.Content {
	case ContentIPv4:
		return "ipv4"
	case ContentIPv6:
		return "ipv6"
	}
	if r.Type == "AAAA" {
		return "ipv6"
	}
	return "ipv4"
}

const defaultEnvFile = ".env"

// loadEnvFile 从 .env 加载环境变量；文件不存在时静默跳过。
// 支持 KEY=VALUE、# 注释、引号包裹的值；已存在的环境变量不会被覆盖。
func loadEnvFile(filename string) {
	f, err := os.Open(filename)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		key, value, ok := parseEnvLine(scanner.Text())
		if !ok {
			continue
		}
		if os.Getenv(key) == "" {
			os.Setenv(key, value)
		}
	}
}

// parseEnvLine 解析一行 .env。引号内的内容保持原样，引号外遇到 " #" 视为注释。
func parseEnvLine(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	line = strings.TrimPrefix(line, "export ")

	parts := strings.SplitN(line, "=", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	key = strings.TrimSpace(parts[0])
	if key == "" || !validEnvKey(key) {
		return "", "", false
	}

	raw := strings.TrimSpace(parts[1])
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		return key, raw[1 : len(raw)-1], true
	}
	if idx := strings.Index(raw, " #"); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	return key, raw, true
}

func validEnvKey(key string) bool {
	for _, r := range key {
		switch {
		case r == '_', r == '.':
		case r >= '0' && r <= '9':
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
		default:
			return false
		}
	}
	return true
}

// expandEnv 把 ${VAR} 替换为环境变量的值（未定义时替换为空串）。
// 用 $$ 转义一个字面量 "$"。
func expandEnv(s string) string {
	return expandEnvTracked(s, nil)
}

// expandEnvTracked 与 expandEnv 相同，但会把"写了 ${VAR} 而环境里没有定义"的
// 变量名收集进 missing（包括定义为空串的情况），便于给出指向根因的报错。
func expandEnvTracked(s string, missing map[string]bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c != '$' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 < len(s) && s[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		if i+1 >= len(s) || s[i+1] != '{' {
			b.WriteByte(c)
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '}')
		if end < 0 {
			b.WriteByte(c)
			i++
			continue
		}
		name := strings.TrimSpace(s[i+2 : i+1+end])
		value, ok := os.LookupEnv(name)
		if !ok || value == "" {
			if missing != nil && name != "" {
				missing[name] = true
			}
		}
		b.WriteString(value)
		i += end + 2
	}
	return b.String()
}

// varsHint 指出某个空值来自配置文件里未解析成功的 ${VAR}，
// 把"缺少 X"这类报错指向真正的原因。
func varsHint(names []string) string {
	if len(names) == 0 {
		return ""
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = "${" + n + "}"
	}
	return fmt.Sprintf("：配置文件里的 %s 没有取到值，请在 .env 或环境变量中定义 %s",
		strings.Join(quoted, ", "), strings.Join(names, ", "))
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

func joinMapKeys(m map[string]bool) string {
	return strings.Join(sortedKeys(m), ", ")
}

// sortedKeys 把集合排序后返回，保证报错与日志的顺序稳定。
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
