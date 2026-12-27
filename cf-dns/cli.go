package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// version 是应用版本，启动日志与 `ddns version` 都会输出。
const version = "2.0.0"

const usageText = `cf-dns-local —— Cloudflare DNS 同步与记录管理工具

用法:
  ddns [子命令] [参数...]

子命令:
  daemon               守护模式，按 check_interval 周期性同步（默认子命令）
  once [-dry-run]      只执行一次同步然后退出
  list                 列出一个 zone 的全部（或过滤后的）记录
  show <id|名称>       查看单条记录详情
  add <名称> <类型> <内容>   新增任意类型记录
  update <id|名称>     修改记录的 content/ttl/proxied/comment/name
  delete <id|名称>...  删除记录（需 -yes 确认）
  validate             校验并打印配置文件解析结果（不访问网络）
  version | help       版本 / 帮助

常用参数:
  -config <路径>       配置文件，默认 $CONFIG_FILE 或 ./config.json
  -zone <id 或域名>    覆盖配置里的 zone_id
  -type <类型>         记录类型过滤/定位
  -name <名称>         记录名称过滤
  -ttl <秒>            1 = Auto
  -proxied <true|false>
  -comment <说明>
  -dry-run             只比对不写入
  -json                以 JSON 输出（list/show/once）

示例:
  ddns validate
  ddns list -type A
  ddns add www CNAME example.com -proxied true
  ddns update home.example.com -content 203.0.113.7
  ddns delete old.example.com -type A -yes
`

// commonOptions 是所有子命令共享的参数。
type commonOptions struct {
	configPath string
	zone       string
}

func registerCommon(fs *flag.FlagSet, o *commonOptions) {
	fs.StringVar(&o.configPath, "config", "", "配置文件路径（默认 $CONFIG_FILE 或 ./config.json）")
	fs.StringVar(&o.zone, "zone", "", "覆盖 zone_id，可填 zone id 或域名")
}

// app 是已加载配置、已创建客户端的执行上下文。
type app struct {
	cfg    *Config
	client *CFClient
	syncer *Syncer
	logger *log.Logger
	zoneID string
}

func newApp(ctx context.Context, o commonOptions, logger *log.Logger) (*app, error) {
	cfg, err := LoadConfig(o.configPath)
	if err != nil {
		return nil, err
	}
	client := NewCFClient(defaultAPIBase, cfg.APIToken, cfg.APITimeout)

	a := &app{cfg: cfg, client: client, syncer: newSyncer(cfg, client, logger), logger: logger}

	zone := firstNonEmpty(o.zone, cfg.ZoneID)
	if zone == "" {
		return nil, fmt.Errorf("未指定 zone：请在配置文件的 zone_id、环境变量 CF_ZONE_ID 或 -zone 中提供")
	}
	a.zoneID, err = a.resolveZone(ctx, zone)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// resolveZone 允许用域名代替 zone id。
func (a *app) resolveZone(ctx context.Context, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, ".") {
		return raw, nil // 视为 zone id
	}
	z, err := a.client.ZoneByName(ctx, strings.TrimSuffix(raw, "."))
	if err != nil {
		return "", fmt.Errorf("按域名 %q 查找 zone 失败: %w", raw, err)
	}
	return z.ID, nil
}

// runCLI 分派子命令。
func runCLI(ctx context.Context, args []string, logger *log.Logger) error {
	if len(args) == 0 {
		return cmdDaemon(ctx, nil, logger)
	}
	switch strings.ToLower(args[0]) {
	case "daemon", "run", "serve":
		return cmdDaemon(ctx, args[1:], logger)
	case "once", "sync":
		return cmdOnce(ctx, args[1:], logger)
	case "list", "ls":
		return cmdList(ctx, args[1:], logger)
	case "show", "get", "describe":
		return cmdShow(ctx, args[1:], logger)
	case "add", "create":
		return cmdAdd(ctx, args[1:], logger)
	case "update", "set", "edit":
		return cmdUpdate(ctx, args[1:], logger)
	case "delete", "rm", "remove":
		return cmdDelete(ctx, args[1:], logger)
	case "validate":
		return cmdValidate(args[1:], logger)
	case "version", "-v":
		fmt.Printf("cf-dns-local %s\n", version)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usageText)
		return nil
	default:
		fmt.Print(usageText)
		return fmt.Errorf("未知子命令: %s", args[0])
	}
}

// parseFlags 解析子命令参数，并返回位置参数。
// Go 的 flag 包会在第一个非选项参数处停止解析，这会让
// `ddns show 名字 -json` 里的 -json 被当成普通参数，所以先把选项与位置参数分开。
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "用法: "+fs.Name()+" [参数...] （-h 查看全部参数）") }

	var options, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		name := strings.TrimLeft(arg, "-")
		options = append(options, arg)
		if name == "" || strings.Contains(name, "=") {
			continue
		}
		if f := fs.Lookup(name); f != nil && !isBoolFlag(f) && i+1 < len(args) {
			i++
			options = append(options, args[i])
		}
	}

	if err := fs.Parse(options); err != nil {
		return nil, err
	}
	return positional, nil
}

// boolFlag 是 flag 包里布尔选项的约定接口，用来判断某个选项是否需要吃掉下一个参数。
type boolFlag interface {
	flag.Value
	IsBoolFlag() bool
}

func isBoolFlag(f *flag.Flag) bool {
	_, ok := f.Value.(boolFlag)
	return ok
}

func cmdDaemon(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	var o commonOptions
	var once, dryRun bool
	registerCommon(fs, &o)
	fs.BoolVar(&once, "once", false, "只同步一次后退出")
	fs.BoolVar(&dryRun, "dry-run", false, "只比对不写入")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}

	cfg, err := LoadConfig(o.configPath)
	if err != nil {
		return err
	}
	client := NewCFClient(defaultAPIBase, cfg.APIToken, cfg.APITimeout)
	syncer := newSyncer(cfg, client, logger)

	logger.Printf("=== cf-dns-local %s 启动 ===", version)
	if cfg.ConfigPath != "" {
		logger.Printf("配置文件: %s（%d 条记录）", cfg.ConfigPath, len(cfg.Records))
	} else {
		logger.Printf("未找到配置文件，使用环境变量（兼容旧版单记录模式）")
	}
	for _, r := range cfg.Records {
		logger.Printf("  托管: %-6s %-40s content=%s", r.Type, cfg.ZoneFor(r)+"|"+r.Name, describeContent(r))
	}
	logger.Printf("检查间隔: %s | API 超时: %s | IP 探测超时: %s", cfg.CheckInterval, cfg.APITimeout, cfg.IPTimeout)
	if dryRun {
		logger.Printf("dry-run 模式：不会写入任何记录")
	}

	return runDaemonLoop(ctx, cfg, syncer, dryRun, once, logger)
}

// runDaemonLoop 是守护模式的循环：立即执行一次，之后按间隔执行，
// 收到退出信号后中断在途请求并干净退出。
func runDaemonLoop(ctx context.Context, cfg *Config, syncer *Syncer, dryRun, once bool, logger *log.Logger) error {
	running := make(chan struct{}, 1)

	pass := func() {
		select {
		case running <- struct{}{}:
		default:
			logger.Printf("上一轮同步仍未结束，跳过本轮")
			return
		}
		defer func() { <-running }()

		rep, err := syncer.SyncOnce(ctx, !dryRun)
		if err != nil {
			logger.Printf("同步出错: %v", err)
			return
		}
		if quietUnchanged(rep) {
			logger.Printf("检查完成: %d 条记录均未变化 | IP: %s", rep.Unchanged, summarizeIPs(rep))
		} else {
			syncer.logReport(rep)
		}
	}

	pass()
	if once {
		return nil
	}

	ticker := time.NewTicker(cfg.CheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			logger.Printf("收到退出信号，正在结束在途请求...")
			return nil
		case <-ticker.C:
			pass()
		}
	}
}

func cmdOnce(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	var o commonOptions
	var dryRun, asJSON bool
	registerCommon(fs, &o)
	fs.BoolVar(&dryRun, "dry-run", false, "只比对不写入")
	fs.BoolVar(&asJSON, "json", false, "以 JSON 输出结果")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}

	a, err := newApp(ctx, o, logger)
	if err != nil {
		return err
	}
	rep, err := a.syncer.SyncOnce(ctx, !dryRun)
	if err != nil {
		return err
	}
	a.syncer.logReport(rep)
	if asJSON {
		return writeJSON(os.Stdout, rep)
	}
	if rep.Failed > 0 {
		return fmt.Errorf("%d 条记录处理失败", rep.Failed)
	}
	return nil
}

func cmdList(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	var o commonOptions
	var recType, name, content string
	var recursive, asJSON bool
	registerCommon(fs, &o)
	fs.StringVar(&recType, "type", "", "按记录类型过滤")
	fs.StringVar(&name, "name", "", "按记录名称过滤")
	fs.StringVar(&content, "content", "", "按 content 过滤")
	fs.BoolVar(&recursive, "recursive", false, "名称过滤时包含子域名")
	fs.BoolVar(&asJSON, "json", false, "以 JSON 输出")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	if recType != "" {
		recType = strings.ToUpper(recType)
		if !supportedRecordTypes[recType] {
			return fmt.Errorf("不支持的记录类型 %q（可用: %s）", recType, joinMapKeys(supportedRecordTypes))
		}
	}

	a, err := newApp(ctx, o, logger)
	if err != nil {
		return err
	}
	recs, err := a.client.ListRecords(ctx, a.zoneID, RecordFilter{
		Name: name, Type: recType, Content: content, MatchRecursive: recursive,
	})
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(os.Stdout, recs)
	}
	printRecords(os.Stdout, recs)
	return nil
}

func cmdShow(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	var o commonOptions
	var recType string
	var asJSON bool
	registerCommon(fs, &o)
	fs.StringVar(&recType, "type", "", "按名称定位时指定记录类型")
	fs.BoolVar(&asJSON, "json", false, "以 JSON 输出")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	target := ""
	if len(positional) > 0 {
		target = positional[0]
	}
	if target == "" {
		fs.Usage()
		return fmt.Errorf("show 需要记录 id 或名称")
	}

	a, err := newApp(ctx, o, logger)
	if err != nil {
		return err
	}
	recs, err := a.lookupRecords(ctx, target, recType)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(os.Stdout, recs[0])
	}
	printRecords(os.Stdout, recs)
	return nil
}

func cmdAdd(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	var o commonOptions
	var ttl int
	var proxied, comment string
	registerCommon(fs, &o)
	fs.IntVar(&ttl, "ttl", 0, "TTL 秒数（0 = 使用 default_ttl，1 = Auto）")
	fs.StringVar(&proxied, "proxied", "", "true|false（仅 A/AAAA/CNAME/URL 可用）")
	fs.StringVar(&comment, "comment", "", "备注")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 3 {
		fs.Usage()
		return fmt.Errorf("add 需要 <名称> <类型> <content>")
	}
	recType := strings.ToUpper(positional[1])
	if !supportedRecordTypes[recType] {
		return fmt.Errorf("不支持的记录类型 %q（可用: %s）", recType, joinMapKeys(supportedRecordTypes))
	}

	a, err := newApp(ctx, o, logger)
	if err != nil {
		return err
	}
	zoneDomain, err := a.zoneDomain(ctx, a.zoneID)
	if err != nil {
		return err
	}

	input := RecordInput{
		Name:    normalizeName(positional[0], zoneDomain),
		Type:    recType,
		Content: positional[2],
		TTL:     ttl,
		Comment: comment,
	}
	if input.TTL <= 0 {
		input.TTL = a.cfg.DefaultTTL
	}
	if proxied != "" {
		v, err := strconv.ParseBool(proxied)
		if err != nil {
			return fmt.Errorf("-proxied 只能是 true 或 false")
		}
		input.Proxied = v
	}
	if err := validateInput(input); err != nil {
		return err
	}

	created, err := a.client.CreateRecord(ctx, a.zoneID, input)
	if err != nil {
		return fmt.Errorf("创建 %s %s 失败: %w", input.Type, input.Name, err)
	}
	fmt.Printf("已创建 %s %s -> %s (id=%s, ttl=%d, proxied=%v)\n",
		created.Type, created.Name, created.Content, created.ID, created.TTL, created.Proxied)
	return nil
}

func cmdUpdate(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	var o commonOptions
	var ttl int
	var content, name, comment, recType string
	var proxied string
	registerCommon(fs, &o)
	fs.StringVar(&content, "content", "", "新的 content")
	fs.StringVar(&name, "name", "", "新的名称")
	fs.StringVar(&comment, "comment", "", "新的备注")
	fs.StringVar(&recType, "type", "", "按名称定位时指定原记录类型")
	fs.StringVar(&proxied, "proxied", "", "true|false（留空表示不变）")
	fs.IntVar(&ttl, "ttl", 0, "新的 TTL（0 = 不变）")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	target := ""
	if len(positional) > 0 {
		target = positional[0]
	}
	if target == "" {
		fs.Usage()
		return fmt.Errorf("update 需要记录 id 或名称")
	}
	if content == "" && name == "" && comment == "" && proxied == "" && ttl == 0 {
		return fmt.Errorf("没有任何要修改的字段（可用: -content/-name/-comment/-proxied/-ttl）")
	}

	a, err := newApp(ctx, o, logger)
	if err != nil {
		return err
	}
	recs, err := a.lookupRecords(ctx, target, recType)
	if err != nil {
		return err
	}
	existing := recs[0]

	input := RecordInput{
		Name:    existing.Name,
		Type:    existing.Type,
		Content: firstNonEmpty(content, existing.Content),
		TTL:     existing.TTL,
		Proxied: existing.Proxied,
		Comment: existing.Comment,
	}
	if ttl > 0 {
		input.TTL = ttl
	}
	if comment != "" {
		input.Comment = comment
	}
	if name != "" {
		zoneDomain, err := a.zoneDomain(ctx, a.zoneID)
		if err != nil {
			return err
		}
		input.Name = normalizeName(name, zoneDomain)
	}
	if proxied != "" {
		v, err := strconv.ParseBool(proxied)
		if err != nil {
			return fmt.Errorf("-proxied 只能是 true 或 false")
		}
		input.Proxied = v
	}
	if err := validateInput(input); err != nil {
		return err
	}

	updated, err := a.client.UpdateRecord(ctx, a.zoneID, existing.ID, input)
	if err != nil {
		return fmt.Errorf("更新 %s 失败: %w", existing.ID, err)
	}
	fmt.Printf("已更新 %s: %s %s -> %s (ttl=%d, proxied=%v)\n",
		updated.ID, updated.Type, updated.Name, updated.Content, updated.TTL, updated.Proxied)
	return nil
}

func cmdDelete(ctx context.Context, args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	var o commonOptions
	var recType string
	var yes bool
	registerCommon(fs, &o)
	fs.StringVar(&recType, "type", "", "按名称定位时指定记录类型")
	fs.BoolVar(&yes, "yes", false, "跳过交互确认")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) == 0 {
		fs.Usage()
		return fmt.Errorf("delete 需要至少一个记录 id 或名称")
	}

	a, err := newApp(ctx, o, logger)
	if err != nil {
		return err
	}

	var failed int
	for _, target := range positional {
		recs, err := a.lookupRecords(ctx, target, recType)
		if err != nil {
			fmt.Fprintf(os.Stderr, "跳过 %s: %v\n", target, err)
			failed++
			continue
		}
		for _, rec := range recs {
			if !yes {
				if !confirm(os.Stdin, fmt.Sprintf("确认删除 %s %s -> %s (id=%s)? [y/N] ",
					rec.Type, rec.Name, rec.Content, rec.ID)) {
					fmt.Printf("已取消: %s\n", rec.Name)
					continue
				}
			}
			deleted, err := a.client.DeleteRecord(ctx, a.zoneID, rec.ID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "删除失败 %s (%s): %v\n", rec.Name, rec.ID, err)
				failed++
				continue
			}
			fmt.Printf("已删除 %s %s -> %s\n", deleted.Type, deleted.Name, deleted.Content)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d 条记录删除失败", failed)
	}
	return nil
}

func cmdValidate(args []string, logger *log.Logger) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	var o commonOptions
	registerCommon(fs, &o)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, "用法: ddns validate [-config 路径] [-zone id|域名]") }
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := LoadConfig(o.configPath)
	if err != nil {
		return err
	}

	zone := firstNonEmpty(o.zone, cfg.ZoneID)
	src := "环境变量"
	if cfg.ConfigPath != "" {
		src = cfg.ConfigPath
	}
	fmt.Printf("配置文件: %s\n", src)
	if cfg.LegacyEnv {
		fmt.Printf("记录来源  : 旧版环境变量 CF_RECORD_NAME/CF_RECORD_TYPE（未使用 records 列表）\n")
	}
	fmt.Printf("API Token : %s\n", maskSecret(cfg.APIToken))
	fmt.Printf("zone_id   : %s\n", firstNonEmpty(zone, "(未设置)"))
	fmt.Printf("间隔/超时 : %s / API %s / IP %s\n", cfg.CheckInterval, cfg.APITimeout, cfg.IPTimeout)
	if cfg.StateFile != "" {
		fmt.Printf("状态文件  : %s\n", cfg.StateFile)
	}
	fmt.Printf("探测源 IPv4: %s\n", strings.Join(cfg.IPv4APIs, ", "))
	fmt.Printf("探测源 IPv6: %s\n", strings.Join(cfg.IPv6APIs, ", "))
	if len(cfg.UnresolvedVars) > 0 {
		// 这些 ${VAR} 在配置里写了但环境中没有值（已被替换成空串）。
		// 能通过校验说明不影响必填项，但仍值得提醒。
		names := make([]string, len(cfg.UnresolvedVars))
		for i, n := range cfg.UnresolvedVars {
			names[i] = "${" + n + "}"
		}
		fmt.Printf("提示      : 配置中的 %s 未取到值（请在 .env 或环境变量中定义）\n", strings.Join(names, ", "))
	}
	fmt.Printf("记录 (%d 条):\n", len(cfg.Records))
	for i, r := range cfg.Records {
		proxied := "沿用线上"
		if r.Proxied != nil {
			proxied = strconv.FormatBool(*r.Proxied)
		}
		ttl := "沿用线上"
		if r.TTL > 0 {
			ttl = strconv.Itoa(r.TTL)
		}
		fmt.Printf("  %2d. %-6s %-40s content=%-20s ttl=%-8s proxied=%-8s comment=%q\n",
			i+1, r.Type, r.Name, describeContent(r), ttl, proxied, r.Comment)
	}
	fmt.Println("配置校验通过")
	return nil
}

// lookupRecords 按记录 id 或名称定位记录；名称定位时返回全部匹配项。
func (a *app) lookupRecords(ctx context.Context, target, recType string) ([]DNSRecord, error) {
	target = strings.TrimSpace(target)
	if looksLikeRecordID(target) {
		rec, err := a.client.GetRecord(ctx, a.zoneID, target)
		if err != nil {
			return nil, err
		}
		return []DNSRecord{*rec}, nil
	}

	recType = strings.ToUpper(strings.TrimSpace(recType))
	if recType != "" && !supportedRecordTypes[recType] {
		return nil, fmt.Errorf("不支持的记录类型 %q", recType)
	}
	zoneDomain, err := a.zoneDomain(ctx, a.zoneID)
	if err != nil {
		return nil, err
	}
	name := normalizeName(target, zoneDomain)

	recs, err := a.client.ListRecords(ctx, a.zoneID, RecordFilter{Name: name, Type: recType, MatchRecursive: false})
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, fmt.Errorf("在 zone %s 中找不到记录 %s（如需匹配子域名请用 list -recursive）", a.zoneID, name)
	}
	return recs, nil
}

// zoneDomain 返回当前 zone 的域名，用于把相对名称补全成 FQDN（带缓存）。
func (a *app) zoneDomain(ctx context.Context, zoneID string) (string, error) {
	if a.syncer == nil {
		return "", fmt.Errorf("内部错误: 未初始化同步器")
	}
	return a.syncer.zoneName(ctx, zoneID)
}

// validateInput 在写操作前做一次本地校验，避免把明显非法的请求发给 API。
func validateInput(in RecordInput) error {
	if in.Name == "" {
		return fmt.Errorf("记录名称不能为空")
	}
	if !supportedRecordTypes[in.Type] {
		return fmt.Errorf("不支持的记录类型 %q", in.Type)
	}
	if in.Content == "" {
		return fmt.Errorf("content 不能为空")
	}
	if in.TTL < defaultRecordTTL || in.TTL > maxRecordTTL {
		return fmt.Errorf("ttl 必须在 %d-%d 之间", defaultRecordTTL, maxRecordTTL)
	}
	if in.Proxied && !proxiableRecordTypes[in.Type] {
		return fmt.Errorf("类型 %s 不支持 proxied=true", in.Type)
	}
	if in.Type == "A" || in.Type == "AAAA" {
		ip := parseIPOrNil(in.Content)
		if ip == nil {
			return fmt.Errorf("%s 记录的 content 必须是合法 IP，当前为 %q", in.Type, in.Content)
		}
		if (in.Type == "A") != (ip.To4() != nil) {
			return fmt.Errorf("content %q 与记录类型 %s 不匹配", in.Content, in.Type)
		}
	}
	return nil
}

func looksLikeRecordID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

func describeContent(r Record) string {
	switch r.Content {
	case ContentAuto:
		return "auto(按类型自动探测公网 IP)"
	case ContentIPv4, ContentIPv6:
		return r.Content + "(自动探测公网 IP)"
	case "":
		return "(未设置)"
	default:
		return r.Content
	}
}

func printRecords(w interface{ Write([]byte) (int, error) }, recs []DNSRecord) {
	if len(recs) == 0 {
		fmt.Fprintln(w, "没有找到记录")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTYPE\tNAME\tCONTENT\tTTL\tPROXIED\tUPDATED")
	for _, r := range recs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.Type, r.Name, r.Content, strconv.Itoa(r.TTL), strconv.FormatBool(r.Proxied),
			r.ModifiedOn)
	}
	tw.Flush()
}

func writeJSON(w interface{ Write([]byte) (int, error) }, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func maskSecret(s string) string {
	if s == "" {
		return "(未设置)"
	}
	if len(s) <= 8 {
		return strings.Repeat("*", len(s))
	}
	return s[:4] + strings.Repeat("*", len(s)-8) + s[len(s)-4:]
}

func confirm(stdin *os.File, prompt string) bool {
	fmt.Fprint(os.Stderr, prompt)
	info, err := stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		fmt.Fprintln(os.Stderr, "（非交互环境，需显式加 -yes）")
		return false
	}
	var answer string
	_, _ = fmt.Fscanln(stdin, &answer)
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}
