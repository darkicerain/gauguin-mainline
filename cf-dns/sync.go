package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ActionKind 描述对单条记录执行（或本应执行）的动作。
type ActionKind string

const (
	ActionCreate    ActionKind = "create"
	ActionUpdate    ActionKind = "update"
	ActionUnchanged ActionKind = "unchanged"
	ActionFailed    ActionKind = "failed"
)

// Action 是一次同步中针对一条配置记录的处理结果。
type Action struct {
	Kind     ActionKind
	Record   Record     // 配置文件里的声明
	FQDN     string     // 补全后的完整域名
	ZoneID   string     // 实际操作的 zone
	Existing *DNSRecord // 线上已有记录（nil 表示不存在）
	Desired  RecordInput
	Changed  []string // 发生变化的字段
	Note     string
	Err      error
}

// Report 汇总一次同步。
type Report struct {
	PassAt    time.Time     `json:"pass_at"`
	Apply     bool          `json:"apply"`
	Created   int           `json:"created"`
	Updated   int           `json:"updated"`
	Unchanged int           `json:"unchanged"`
	Failed    int           `json:"failed"`
	Actions   []ActionState `json:"actions,omitempty"`
	Errors    []string      `json:"errors,omitempty"`
}

// ActionState 是 Report 中可序列化的部分。
type ActionState struct {
	Kind    ActionKind `json:"kind"`
	Name    string     `json:"name"`
	Type    string     `json:"type"`
	Content string     `json:"content"`
	Reason  string     `json:"reason,omitempty"`
	Error   string     `json:"error,omitempty"`
}

// Syncer 把配置文件里的记录列表同步到 Cloudflare。
type Syncer struct {
	cfg       *Config
	client    *CFClient
	resolver  *ipResolver
	logger    *log.Logger
	zoneNames map[string]string // zone id -> 域名，跨同步缓存
}

func newSyncer(cfg *Config, client *CFClient, logger *log.Logger) *Syncer {
	return &Syncer{
		cfg:       cfg,
		client:    client,
		resolver:  newIPResolver(cfg).WithLogger(logger),
		logger:    logger,
		zoneNames: map[string]string{},
	}
}

// SyncOnce 执行一次完整的“比对 + 修复”。apply 为 false 时只做 dry-run，
// 不产生任何写操作。单条记录失败不会中断整轮，其余记录继续处理。
func (s *Syncer) SyncOnce(ctx context.Context, apply bool) (*Report, error) {
	s.resolver.Reset()
	rep := &Report{PassAt: time.Now(), Apply: apply}

	for _, rec := range s.cfg.Records {
		if ctx.Err() != nil {
			break
		}
		act := s.planRecord(ctx, rec)
		if apply {
			s.apply(ctx, &act)
		}
		s.record(rep, act)
	}

	if err := s.writeState(rep); err != nil {
		s.logger.Printf("写入状态文件失败 (%s): %v", s.cfg.StateFile, err)
	}
	return rep, nil
}

// planRecord 计算某条记录应当执行的动作，不产生写操作。
func (s *Syncer) planRecord(ctx context.Context, rec Record) Action {
	zoneID := s.cfg.ZoneFor(rec)
	act := Action{Kind: ActionUnchanged, Record: rec, ZoneID: zoneID}

	zoneName, err := s.zoneName(ctx, zoneID)
	if err != nil {
		act.Kind = ActionFailed
		act.Err = fmt.Errorf("获取 zone %s 的域名失败: %w", zoneID, err)
		return act
	}

	fqdn := normalizeName(rec.Name, zoneName)
	act.FQDN = fqdn

	content, err := s.resolveContent(ctx, rec)
	if err != nil {
		act.Kind = ActionFailed
		act.Err = err
		return act
	}

	// 一次按名称查询拿到该主机名下的全部记录，既用来找同类型的已有记录，
	// 也用来发现同名不同类型的冲突（如 CNAME 与 A）。
	sameName, err := s.client.ListRecords(ctx, zoneID, RecordFilter{Name: fqdn})
	if err != nil {
		// 关键区分：查询失败绝不等同于“记录不存在”，否则会因为一次网络抖动
		// 而误创建重复记录。
		act.Kind = ActionFailed
		act.Err = fmt.Errorf("查询现有记录失败: %w", err)
		return act
	}
	var existing []DNSRecord
	for i, r := range sameName {
		if strings.EqualFold(r.Type, rec.Type) {
			existing = append(existing, sameName[i])
		}
	}
	// 线上没有同类型的记录，但同名记录与期望类型互斥（CNAME 与 A/AAAA）时，
	// Cloudflare 允许用 PUT 直接改类型。比新建更稳妥：记录 id 不变，也不会撞 81054。
	var converted *DNSRecord
	// apex 上 CNAME 与 A 可以共存（CNAME flattening），不该改写别人。
	if len(existing) == 0 && !strings.EqualFold(strings.TrimSuffix(fqdn, "."), strings.TrimSuffix(zoneName, ".")) {
		for i, r := range sameName {
			if exclusiveTypes(r.Type, rec.Type) {
				converted = &sameName[i]
				break
			}
		}
	}
	if len(existing) > 1 {
		act.Note = fmt.Sprintf("线上存在 %d 条同名同类型记录（%s），只更新 id=%s，其余请手动清理",
			len(existing), fqdn, existing[0].ID)
	}
	if len(existing) > 0 {
		act.Existing = &existing[0]
	}

	// 改写类型等于换了一条记录，沿用旧记录的 ttl/proxied 会得出意外结果
	// （例如把开着橙色云的 CNAME 变成橙色的 A），所以按配置里的默认值来。
	base := act.Existing
	if converted != nil {
		act.Existing = converted
		base = nil
		act.Note = fmt.Sprintf("同名记录类型不同，按配置把 id=%s 从 %s 改为 %s", converted.ID, converted.Type, rec.Type)
	}

	desired := RecordInput{
		Name:    fqdn,
		Type:    rec.Type,
		Content: content,
		TTL:     s.effectiveTTL(rec, base),
		Proxied: s.effectiveProxied(rec, base),
		Comment: s.effectiveComment(rec, base),
	}
	act.Desired = desired

	switch {
	case act.Existing == nil:
		act.Kind = ActionCreate
	case !strings.EqualFold(act.Existing.Type, rec.Type):
		act.Kind = ActionUpdate
		act.Changed = diffFields(*act.Existing, desired)
	case contentEqual(rec.Type, act.Existing.Content, desired.Content) &&
		act.Existing.TTL == desired.TTL &&
		act.Existing.Proxied == desired.Proxied &&
		strings.TrimSpace(act.Existing.Comment) == strings.TrimSpace(desired.Comment):
		act.Kind = ActionUnchanged
	default:
		act.Kind = ActionUpdate
		act.Changed = diffFields(*act.Existing, desired)
	}
	return act
}

// exclusiveTypes 判断两种记录类型能否共存于同一个主机名。
// CNAME 与 A/AAAA 互斥（同时存在会返回 81054）；其余组合（A + TXT 等）可以共存。
func exclusiveTypes(existing, desired string) bool {
	isIP := func(t string) bool { return t == "A" || t == "AAAA" }
	existing = strings.ToUpper(strings.TrimSpace(existing))
	desired = strings.ToUpper(strings.TrimSpace(desired))
	return (existing == "CNAME" && isIP(desired)) || (desired == "CNAME" && isIP(existing))
}

// apply 执行 planRecord 得到的动作。
func (s *Syncer) apply(ctx context.Context, act *Action) {
	switch act.Kind {
	case ActionUnchanged, ActionFailed:
		return
	case ActionCreate:
		created, err := s.client.CreateRecord(ctx, act.ZoneID, act.Desired)
		if err != nil {
			if IsNotFoundOrDuplicate(err) {
				// 记录可能刚被别的进程创建，下一轮会走 update/unchanged 分支。
				act.Kind = ActionFailed
				act.Err = fmt.Errorf("创建时报告已存在/未找到，稍后重试: %w", err)
				return
			}
			act.Kind = ActionFailed
			act.Err = fmt.Errorf("创建失败: %w", err)
			return
		}
		act.Existing = created
		s.logger.Printf("已创建: %s %s -> %s (id=%s)", act.Desired.Type, act.FQDN, act.Desired.Content, created.ID)
	case ActionUpdate:
		updated, err := s.client.UpdateRecord(ctx, act.ZoneID, act.Existing.ID, act.Desired)
		if err != nil {
			act.Kind = ActionFailed
			act.Err = fmt.Errorf("更新失败: %w", err)
			return
		}
		act.Existing = updated
		s.logger.Printf("已更新: %s %s -> %s (%s)", act.Desired.Type, act.FQDN, act.Desired.Content, strings.Join(act.Changed, ", "))
	}
}

func (s *Syncer) record(rep *Report, act Action) {
	state := ActionState{Kind: act.Kind, Name: act.FQDN, Type: act.Record.Type, Content: act.Desired.Content}
	switch act.Kind {
	case ActionCreate:
		rep.Created++
		if !rep.Apply {
			state.Reason = "dry-run: 记录不存在，将创建"
		}
	case ActionUpdate:
		rep.Updated++
		state.Reason = strings.Join(act.Changed, ", ")
	case ActionUnchanged:
		rep.Unchanged++
	case ActionFailed:
		rep.Failed++
		state.Error = act.Err.Error()
		state.Reason = act.Note
		msg := fmt.Sprintf("%s %s: %v", act.Record.Type, firstNonEmpty(act.FQDN, act.Record.Name), act.Err)
		if act.Note != "" {
			msg += " | " + act.Note
		}
		rep.Errors = append(rep.Errors, msg)
		s.logger.Printf("失败: %s", msg)
		return
	}
	if act.Note != "" && act.Kind != ActionFailed {
		s.logger.Printf("提示: %s", act.Note)
	}
	rep.Actions = append(rep.Actions, state)
}

// zoneName 带缓存地获取 zone 域名。
func (s *Syncer) zoneName(ctx context.Context, zoneID string) (string, error) {
	if name, ok := s.zoneNames[zoneID]; ok {
		return name, nil
	}
	name, err := s.client.ZoneName(ctx, zoneID)
	if err != nil {
		return "", err
	}
	s.zoneNames[zoneID] = name
	return name, nil
}

// resolveContent 把配置里的 content 解析成最终要写入的值。
func (s *Syncer) resolveContent(ctx context.Context, rec Record) (string, error) {
	family := recordFamily(rec)
	if family == "" {
		return rec.Content, nil
	}
	ip, err := s.resolver.Resolve(ctx, family)
	if err != nil {
		return "", fmt.Errorf("获取 %s 公网 IP 失败: %w", family, err)
	}
	return ip, nil
}

func (s *Syncer) effectiveTTL(rec Record, existing *DNSRecord) int {
	switch {
	case rec.TTL > 0:
		return rec.TTL
	case existing != nil:
		return existing.TTL
	default:
		return s.cfg.DefaultTTL
	}
}

func (s *Syncer) effectiveProxied(rec Record, existing *DNSRecord) bool {
	switch {
	case rec.Proxied != nil:
		return *rec.Proxied
	case existing != nil:
		return existing.Proxied
	default:
		return s.cfg.DefaultProxied
	}
}

func (s *Syncer) effectiveComment(rec Record, existing *DNSRecord) string {
	if rec.Comment != "" {
		return rec.Comment
	}
	if existing != nil {
		return existing.Comment
	}
	return ""
}

// normalizeName 把 "@"、"www"、"sub.example.com." 这类写法统一成完整域名。
func normalizeName(name, zoneName string) string {
	name = strings.Trim(strings.TrimSpace(name), ".")
	zoneName = strings.Trim(strings.TrimSpace(zoneName), ".")

	switch {
	case name == "" || name == "@":
		return zoneName
	case strings.EqualFold(name, zoneName):
		return zoneName
	case strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(zoneName)):
		return name
	default:
		return name + "." + zoneName
	}
}

// contentEqual 按记录类型选择合适的内容比较方式，避免“看起来不同实则相同”导致反复更新。
func contentEqual(recType, existing, desired string) bool {
	existing = strings.TrimSpace(existing)
	desired = strings.TrimSpace(desired)

	switch recType {
	case "A", "AAAA":
		a, b := parseIPOrNil(existing), parseIPOrNil(desired)
		if a != nil && b != nil {
			return a.Equal(b)
		}
		return existing == desired
	case "TXT", "CAA", "DNSKEY", "CERT", "SSHFP", "SMIMEA", "OPENPGPKEY", "DS":
		return existing == desired // 这些类型的内容区分大小写
	default:
		// CNAME/NS/MX/SRV/PTR/HTTPS/SVCB/URI 等：大小写与结尾的根点无意义
		return strings.EqualFold(strings.TrimSuffix(existing, "."), strings.TrimSuffix(desired, "."))
	}
}

// diffFields 列出线上值与期望值不一致的字段，便于日志和状态文件里说清改了什么。
func diffFields(existing DNSRecord, desired RecordInput) []string {
	var out []string
	if !strings.EqualFold(existing.Type, desired.Type) {
		out = append(out, fmt.Sprintf("type: %s -> %s", existing.Type, desired.Type))
	}
	if !contentEqual(existing.Type, existing.Content, desired.Content) {
		out = append(out, fmt.Sprintf("content: %s -> %s", existing.Content, desired.Content))
	}
	if existing.TTL != desired.TTL {
		out = append(out, fmt.Sprintf("ttl: %d -> %d", existing.TTL, desired.TTL))
	}
	if existing.Proxied != desired.Proxied {
		out = append(out, fmt.Sprintf("proxied: %v -> %v", existing.Proxied, desired.Proxied))
	}
	if strings.TrimSpace(existing.Comment) != strings.TrimSpace(desired.Comment) {
		out = append(out, fmt.Sprintf("comment: %q -> %q", existing.Comment, desired.Comment))
	}
	if len(out) == 0 {
		out = append(out, "内容")
	}
	return out
}

// summarizeIPs 从一轮同步里提取实际写入的 IP，用于日志和状态文件。
func summarizeIPs(rep *Report) string {
	var seen []string
	for _, a := range rep.Actions {
		if a.Type == "A" || a.Type == "AAAA" {
			seen = append(seen, a.Content)
		}
	}
	if len(seen) == 0 {
		return "-"
	}
	sort.Strings(seen)
	return strings.Join(dedupe(seen), ", ")
}

func dedupe(in []string) []string {
	out := in[:0]
	for i, v := range in {
		if i == 0 || v != in[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// writeState 原子地写入状态文件（供容器健康检查与人工排查使用）。
func (s *Syncer) writeState(rep *Report) error {
	if s.cfg.StateFile == "" {
		return nil
	}
	path := s.cfg.StateFile
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化状态失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// logReport 把一轮同步的结果输出成一行便于扫读的信息。
func (s *Syncer) logReport(rep *Report) {
	mode := "同步"
	if !rep.Apply {
		mode = "预演"
	}
	s.logger.Printf("%s完成: 创建 %d, 更新 %d, 未变化 %d, 失败 %d | IP: %s | 耗时 %s",
		mode, rep.Created, rep.Updated, rep.Unchanged, rep.Failed, summarizeIPs(rep),
		time.Since(rep.PassAt).Round(100*time.Millisecond))

	// 预演模式把每一条将要发生的改动列清楚，方便先看清楚再真正执行。
	if !rep.Apply {
		for _, a := range rep.Actions {
			if a.Kind == ActionUnchanged {
				continue
			}
			s.logger.Printf("  将 %s: %s %s -> %s%s", a.Kind, a.Type, a.Name, a.Content,
				whereReason(a.Reason))
		}
	}
}

func whereReason(reason string) string {
	if reason == "" {
		return ""
	}
	return " | " + reason
}

// quietUnchanged 判断本轮是否只有“未变化”的记录，用于降低日志噪音。
func quietUnchanged(rep *Report) bool {
	return rep.Created == 0 && rep.Updated == 0 && rep.Failed == 0
}
