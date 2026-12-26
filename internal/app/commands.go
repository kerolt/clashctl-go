package app

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kerolt/clashctl-go/internal/assets"
	"github.com/kerolt/clashctl-go/internal/config"
	"github.com/kerolt/clashctl-go/internal/process"
	"github.com/kerolt/clashctl-go/internal/subscription"
	"gopkg.in/yaml.v3"
)

// tun 处理 TUN 状态查询与 on/off 子命令。
func (a *App) tun(ctx context.Context, args []string) error {
	if len(args) == 0 {
		enabled, err := a.tunStatus(ctx)
		if err != nil {
			return err
		}
		if enabled {
			a.Printer.OK("Tun 状态：启用")
			return nil
		}
		a.Printer.Fail("Tun 状态：关闭")
		return fmt.Errorf("tun is disabled")
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(a.Printer.Out, `
- 查看 Tun 状态
  clashctl tun

- 开启 Tun 模式
  clashctl tun on

- 关闭 Tun 模式
  clashctl tun off
`)
		return nil
	}
	switch args[0] {
	case "on":
		return a.tunOn(ctx)
	case "off":
		return a.tunOff(ctx)
	default:
		return a.tun(ctx, nil)
	}
}

// tunStatus 报告配置的 TUN 设备是否存在。
func (a *App) tunStatus(ctx context.Context) (bool, error) {
	device, err := config.Value(a.Paths.RuntimeConfig, "tun", "device")
	if err != nil {
		return false, err
	}
	return a.Service.TunStatus(ctx, device)
}

// tunOn 开启 TUN 模式，重新生成运行配置并启动服务。
func (a *App) tunOn(ctx context.Context) error {
	// 先确认提权可用，避免停掉现有服务后才发现无法启动。
	if err := a.Service.SudoCheck(ctx); err != nil {
		return err
	}
	active, err := a.tunStatus(ctx)
	if err != nil {
		return err
	}
	if active {
		return nil
	}
	if err := a.Service.Stop(ctx); err != nil {
		return err
	}
	if err := a.startTun(ctx); err != nil {
		// TUN 启动失败时回退到普通代理模式，避免整台机器失去出口。
		if rollbackErr := a.rollbackTun(ctx); rollbackErr != nil {
			return fmt.Errorf("%w；回退普通模式失败：%v", err, rollbackErr)
		}
		return err
	}
	a.Printer.OK("Tun 模式已开启")
	return nil
}

// startTun 写入 TUN 开关并启动提权内核，必要时关闭 auto-redirect 重试。
func (a *App) startTun(ctx context.Context) error {
	if err := a.setTunEnabled(ctx, true); err != nil {
		return err
	}
	if err := a.Service.SudoStart(ctx); err != nil {
		return fmt.Errorf("start tun service: %w", err)
	}
	active, err := a.waitTun(ctx)
	if err != nil || active {
		return err
	}
	if a.Kernel != "mihomo" {
		return fmt.Errorf("tun 模式开启失败，请检查代理内核日志")
	}
	// mihomo 首次启用失败时，关闭 auto-redirect 后重试。
	if err := config.SetBoolPath(a.Paths.MixinConfig, []string{"tun", "auto-redirect"}, false); err != nil {
		return err
	}
	if err := config.Merge(ctx, a.Paths, a.KernelPath); err != nil {
		return err
	}
	if err := a.Service.SudoStop(ctx); err != nil {
		return err
	}
	if err := a.Service.SudoStart(ctx); err != nil {
		return fmt.Errorf("start tun service: %w", err)
	}
	active, err = a.waitTun(ctx)
	if err != nil {
		return err
	}
	if !active {
		return fmt.Errorf("tun 模式开启失败，请检查代理内核日志")
	}
	return nil
}

// waitTun 等待内核创建 TUN 设备后返回当前 TUN 状态。
func (a *App) waitTun(ctx context.Context) (bool, error) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	<-timer.C
	return a.tunStatus(ctx)
}

// setTunEnabled 在 Mixin 中写入 TUN 开关并重新生成运行配置。
func (a *App) setTunEnabled(ctx context.Context, enabled bool) error {
	if err := config.SetBoolPath(a.Paths.MixinConfig, []string{"tun", "enable"}, enabled); err != nil {
		return err
	}
	return config.Merge(ctx, a.Paths, a.KernelPath)
}

// rollbackTun 停止提权内核并恢复到未开启 TUN 的普通代理服务。
func (a *App) rollbackTun(ctx context.Context) error {
	if err := a.Service.SudoStop(ctx); err != nil {
		return err
	}
	if err := a.setTunEnabled(ctx, false); err != nil {
		return err
	}
	return a.Service.Start(ctx)
}

// tunOff 关闭 TUN 模式，并恢复普通代理服务。
func (a *App) tunOff(ctx context.Context) error {
	active, err := a.tunStatus(ctx)
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	if err := a.Service.SudoStop(ctx); err != nil {
		return err
	}
	serviceActive, err := a.Service.IsActive(ctx)
	if err != nil {
		return err
	}
	if serviceActive {
		return fmt.Errorf("tun 模式关闭失败")
	}
	if err := a.setTunEnabled(ctx, false); err != nil {
		return err
	}
	if err := a.Service.Start(ctx); err != nil {
		return err
	}
	active, err = a.tunStatus(ctx)
	if err != nil {
		return err
	}
	if !active {
		a.Printer.OK("Tun 模式已关闭")
		return nil
	}
	return fmt.Errorf("tun 模式关闭失败")
}

// mixin 查看、编辑或重新应用 Mixin 配置。
func (a *App) mixin(ctx context.Context, args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintf(a.Printer.Out, `
- 查看 Mixin 配置：%s
  clashctl mixin

- 编辑 Mixin 配置
  clashctl mixin -e

- 查看原始订阅配置：%s
  clashctl mixin -c

- 查看运行时配置：%s
  clashctl mixin -r

`, a.Paths.MixinConfig, a.Paths.BaseConfig, a.Paths.RuntimeConfig)
		return nil
	}
	path := a.Paths.MixinConfig
	if len(args) > 0 {
		switch args[0] {
		case "-e":
			editor := os.Getenv("EDITOR")
			if editor == "" {
				editor = "vim"
			}
			if err := runInteractive(ctx, editor, path); err != nil {
				return err
			}
			if err := a.mergeAndRestart(ctx); err != nil {
				return err
			}
			a.Printer.OK("配置更新成功，已重启生效")
			return nil
		case "-r":
			path = a.Paths.RuntimeConfig
		case "-c":
			path = a.Paths.BaseConfig
		}
	}
	return runInteractive(ctx, "less", path)
}

// secret 查看或修改 Web 访问密钥。
func (a *App) secret(ctx context.Context, args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(a.Printer.Out, `
- 查看 Web 密钥
  clashctl secret

- 修改 Web 密钥
  clashctl secret <new_secret>
`)
		return nil
	}
	if len(args) == 0 {
		secret, err := config.Value(a.Paths.RuntimeConfig, "secret")
		if err != nil {
			return err
		}
		a.Printer.OK("Web 访问密钥：" + secret)
		return nil
	}
	if len(args) != 1 {
		return fmt.Errorf("参数错误，请使用 -h 查看帮助")
	}
	if err := config.SetString(a.Paths.MixinConfig, "secret", args[0]); err != nil {
		return err
	}
	if err := a.mergeAndRestart(ctx); err != nil {
		return err
	}
	a.Printer.OK("密钥更新成功，已重启生效")
	return nil
}

// mergeAndRestart 重新生成运行配置，并按 TUN 状态重启服务。
func (a *App) mergeAndRestart(ctx context.Context) error {
	// 合并前记录 TUN 状态，合并后依据配置选择启动方式。
	tunActive, err := a.tunStatus(ctx)
	if err != nil {
		return err
	}
	if err := config.Merge(ctx, a.Paths, a.KernelPath); err != nil {
		return err
	}
	tunEnabled, err := config.Bool(a.Paths.RuntimeConfig, "tun", "enable")
	if err != nil {
		tunEnabled = false
	}
	if tunActive {
		if err := a.Service.SudoStop(ctx); err != nil {
			return err
		}
		active, activeErr := a.Service.IsActive(ctx)
		if activeErr != nil {
			return activeErr
		}
		if active {
			return fmt.Errorf("请先关闭 Tun 模式")
		}
	} else if err := a.Service.Stop(ctx); err != nil {
		return err
	}
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	<-timer.C
	if tunEnabled {
		if err := a.Service.SudoStart(ctx); err != nil {
			return err
		}
		timer.Reset(time.Second)
		<-timer.C
		active, activeErr := a.tunStatus(ctx)
		if activeErr != nil {
			return activeErr
		}
		if !active {
			return fmt.Errorf("Tun 模式重启失败，请检查代理内核日志")
		}
		return nil
	}
	return a.Service.Start(ctx)
}

// ui 按需启动服务，并输出 Web 面板地址。
func (a *App) ui(ctx context.Context, _ []string) error {
	extIP, extPort, err := a.externalAddress(ctx)
	if err != nil {
		return err
	}
	active, err := a.Service.IsActive(ctx)
	if err != nil {
		return err
	}
	if !active {
		if err := a.Service.Start(ctx); err != nil {
			return err
		}
		active, err = a.Service.IsActive(ctx)
		if err != nil {
			return err
		}
		if !active {
			return fmt.Errorf("无法启动服务，请检查日志")
		}
	}
	publicIP := "公网"
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	request, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, "https://api64.ipify.org", nil)
	if requestErr == nil {
		response, responseErr := client.Do(request)
		if responseErr == nil {
			body, readErr := io.ReadAll(response.Body)
			response.Body.Close()
			if readErr == nil && response.StatusCode >= 200 && response.StatusCode < 300 && len(body) > 0 {
				publicIP = string(body)
			}
		}
	}
	localAddress := "http://" + extIP + ":" + strconv.Itoa(extPort) + "/ui"
	publicAddress := "http://" + publicIP + ":" + strconv.Itoa(extPort) + "/ui"
	fmt.Fprintf(a.Printer.Out, `
╔═══════════════════════════════════════════════╗
║                Web 控制台                     ║
║═══════════════════════════════════════════════║
║                                               ║
║     🔓 注意放行端口：%-5d                    ║
║     🏠 内网：%-31s  ║
║     🌏 公网：%-31s  ║
║     ☁️  公共：http://board.zash.run.place       ║
║                                               ║
╚═══════════════════════════════════════════════╝

`, extPort, localAddress, publicAddress)
	return nil
}

// externalAddress 读取外部控制地址，必要时修复端口冲突。
func (a *App) externalAddress(ctx context.Context) (string, int, error) {
	address, err := config.Value(a.Paths.RuntimeConfig, "external-controller")
	if err != nil {
		return "", 0, err
	}
	extIP, portText, splitErr := net.SplitHostPort(address)
	if splitErr != nil {
		parts := strings.Split(address, ":")
		if len(parts) != 2 {
			return "", 0, fmt.Errorf("invalid external controller address %q", address)
		}
		extIP, portText = parts[0], parts[1]
	}
	extPort, err := strconv.Atoi(portText)
	if err != nil {
		return "", 0, err
	}
	active, err := a.Service.IsActive(ctx)
	if err != nil {
		return "", 0, err
	}
	if !active && portUsed(extPort) {
		newPort, portErr := randomPort()
		if portErr != nil {
			return "", 0, portErr
		}
		if err := config.SetString(a.Paths.MixinConfig, "external-controller", extIP+":"+strconv.Itoa(newPort)); err != nil {
			return "", 0, err
		}
		extPort = newPort
		if err := config.Merge(ctx, a.Paths, a.KernelPath); err != nil {
			return "", 0, err
		}
	}
	if extIP == "0.0.0.0" {
		extIP = localIP()
	}
	return extIP, extPort, nil
}

// log 按服务管理器输出服务日志。
func (a *App) log(ctx context.Context, args []string) error {
	return a.Service.Log(ctx, a.Printer.Out, args...)
}

// upgradeOptions 保存内核升级命令的输入参数。
type upgradeOptions struct {
	channel string
	version string
	ghProxy string
	verbose bool
}

// upgrade 下载 mihomo 压缩包并原子替换当前内核，不依赖内核自身的升级接口。
func (a *App) upgrade(ctx context.Context, args []string) error {
	options, err := a.parseUpgradeArgs(args)
	if err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}

	client := assets.NewClient(defaultDownloadTimeout)
	arch := assets.Architecture()
	level := ""
	if arch == "amd64" {
		cpuFlags, err := assets.CPUFlags()
		if err != nil {
			return err
		}
		level = assets.Amd64Level(cpuFlags)
	}

	version := options.version
	if version == "" {
		if options.channel == assets.KernelAlphaChannel {
			latest, err := assets.LatestAlphaVersion(ctx, client, options.ghProxy)
			if err != nil {
				return fmt.Errorf("获取 mihomo alpha 版本失败: %w", err)
			}
			version = latest
		} else {
			latest, err := assets.ResolveLatestTag(ctx, client, assets.KernelRepository)
			if err != nil {
				return fmt.Errorf("获取 mihomo 版本失败，可用 --version 指定: %w", err)
			}
			version = latest
		}
	}

	address, err := assets.KernelPackageURL(arch, level, version, options.channel)
	if err != nil {
		return err
	}
	proxied := assets.WithProxy(options.ghProxy, address)

	active, err := a.Service.IsActive(ctx)
	if err != nil {
		return err
	}

	target := a.Paths.KernelPath
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("创建内核目录: %w", err)
	}
	archive, err := os.CreateTemp(filepath.Dir(target), ".mihomo-upgrade-*.gz")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	archivePath := archive.Name()
	if err := archive.Close(); err != nil {
		os.Remove(archivePath)
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	defer os.Remove(archivePath)

	a.Printer.OKWithEmoji("⏳", "正在下载 mihomo "+version+"...")
	a.Printer.OKWithEmoji("🌐", proxied)
	if err := assets.Download(ctx, client, proxied, archivePath, "clashctl"); err != nil {
		return err
	}
	if err := assets.ValidateGzip(archivePath); err != nil {
		return err
	}

	executable := archivePath + ".bin"
	defer os.Remove(executable)
	if err := assets.ExtractGzip(archivePath, executable); err != nil {
		return err
	}
	if err := os.Rename(executable, target); err != nil {
		return fmt.Errorf("替换内核 %s: %w", target, err)
	}
	a.Printer.OKWithEmoji("🎉", "mihomo 已更新到 "+version)

	if active {
		if err := a.Service.Restart(ctx); err != nil {
			return err
		}
		a.Printer.OK("服务已重启")
	}
	if options.verbose {
		return a.Service.FollowLog(ctx, a.Printer.Out)
	}
	return nil
}

// parseUpgradeArgs 解析内核升级参数。
func (a *App) parseUpgradeArgs(args []string) (upgradeOptions, error) {
	options := upgradeOptions{channel: assets.KernelReleaseChannel}

	flags := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	flags.SetOutput(a.Printer.Err)

	var release, alpha bool
	flags.BoolVar(&release, "r", false, "使用稳定版通道")
	flags.BoolVar(&release, "release", false, "使用稳定版通道")
	flags.BoolVar(&alpha, "a", false, "使用 alpha 通道")
	flags.BoolVar(&alpha, "alpha", false, "使用 alpha 通道")
	flags.StringVar(&options.version, "version", "", "mihomo 版本号")
	flags.StringVar(&options.ghProxy, "gh-proxy", "", "Github 加速前缀")
	flags.BoolVar(&options.verbose, "v", false, "升级后跟随服务日志")
	flags.BoolVar(&options.verbose, "verbose", false, "升级后跟随服务日志")

	if err := flags.Parse(args); err != nil {
		return upgradeOptions{}, err
	}
	if flags.NArg() != 0 {
		return upgradeOptions{}, fmt.Errorf("无法识别的 upgrade 参数：%s", flags.Arg(0))
	}
	if release && alpha {
		return upgradeOptions{}, fmt.Errorf("release 与 alpha 通道不能同时使用")
	}
	if alpha {
		options.channel = assets.KernelAlphaChannel
	}
	return options, nil
}

// sub 分发订阅管理子命令。
func (a *App) sub(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "ls" || args[0] == "list" {
		return a.subList()
	}
	switch args[0] {
	case "-h", "--help":
		return a.subHelp()
	case "add":
		return a.subAdd(ctx, args[1:])
	case "del", "delete":
		return a.subDelete(args[1:])
	case "use":
		return a.subUse(ctx, args[1:])
	case "update":
		return a.subUpdate(ctx, args[1:])
	case "log":
		return commandOutputTo(ctx, a.Printer.Out, "tail", append(args[1:], a.Paths.ProfilesLog)...)
	default:
		return a.subHelp()
	}
}

// subHelp 输出订阅命令用法。
func (a *App) subHelp() error {
	fmt.Fprint(a.Printer.Out, `
clashctl sub - 订阅管理工具

Usage:
  clashctl sub COMMAND [OPTIONS]

Commands:
  add <url>       添加订阅
  ls              查看订阅
  del <id>        删除订阅
  use <id>        使用订阅
  update [id]     更新订阅
  log             订阅日志
`)
	return nil
}

// subList 输出已保存的订阅元数据。
func (a *App) subList() error {
	metadata, err := a.Subscriptions.LoadMetadata()
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(metadata)
	if err != nil {
		return err
	}
	_, err = a.Printer.Out.Write(data)
	return err
}

// subAdd 下载、校验并保存一条订阅。
func (a *App) subAdd(ctx context.Context, args []string) error {
	// 解析订阅参数，缺少链接时进入交互输入。
	useAfter := false
	sourceURL := ""
	for _, arg := range args {
		switch arg {
		case "-u", "--use":
			useAfter = true
		case "-h", "--help":
			fmt.Fprintln(a.Printer.Out, "clashctl sub add [-u|--use] <url>")
			return nil
		default:
			if strings.HasPrefix(arg, "-") {
				return fmt.Errorf("未知选项：%s", arg)
			}
			if sourceURL != "" {
				return fmt.Errorf("仅支持一个订阅链接")
			}
			sourceURL = arg
		}
	}
	if sourceURL == "" {
		fmt.Fprint(a.Printer.Out, "请输入要添加的订阅链接：")
		reader := bufio.NewReader(a.In)
		value, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		sourceURL = strings.TrimSpace(value)
	}
	if sourceURL == "" {
		return fmt.Errorf("订阅链接不能为空")
	}
	profile, err := a.Subscriptions.Add(ctx, sourceURL)
	if err != nil {
		return err
	}
	a.Printer.OKWithEmoji("🎉", fmt.Sprintf("订阅已添加：[%d] %s", profile.ID, profile.URL))
	if useAfter {
		return a.useProfile(ctx, profile.ID)
	}
	return nil
}

// subDelete 按 id 删除未使用的订阅。
func (a *App) subDelete(args []string) error {
	id, err := parseID(args)
	if err != nil {
		return err
	}
	profile, err := a.Subscriptions.Delete(id)
	if err != nil {
		return err
	}
	a.Printer.OKWithEmoji("🎉", fmt.Sprintf("订阅已删除：[%d] %s", profile.ID, profile.URL))
	return nil
}

// subUse 选择并应用一条订阅。
func (a *App) subUse(ctx context.Context, args []string) error {
	id, err := a.subscriptionID(args)
	if err != nil {
		return err
	}
	return a.useProfile(ctx, id)
}

// subscriptionID 从参数或交互输入中获取订阅 id。
func (a *App) subscriptionID(args []string) (int, error) {
	if len(args) > 0 {
		return parseID(args)
	}
	metadata, err := a.Subscriptions.LoadMetadata()
	if err != nil {
		return 0, err
	}
	data, marshalErr := yaml.Marshal(metadata)
	if marshalErr != nil {
		return 0, marshalErr
	}
	a.Printer.Out.Write(data)
	fmt.Fprint(a.Printer.Out, "请输入要使用的订阅 id：")
	reader := bufio.NewReader(a.In)
	value, readErr := reader.ReadString('\n')
	if readErr != nil && readErr != io.EOF {
		return 0, readErr
	}
	return strconv.Atoi(strings.TrimSpace(value))
}

// useProfile 把订阅配置应用到基础配置并使其生效。
func (a *App) useProfile(ctx context.Context, id int) error {
	metadata, err := a.Subscriptions.LoadMetadata()
	if err != nil {
		return err
	}
	var profile subscription.Profile
	found := false
	for _, item := range metadata.Profiles {
		if item.ID == id {
			profile = item
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("订阅 id 不存在，请检查")
	}
	if err := config.Copy(profile.Path, a.Paths.BaseConfig); err != nil {
		return fmt.Errorf("apply subscription profile: %w", err)
	}
	if err := a.mergeAndRestart(ctx); err != nil {
		return err
	}
	metadata.Use = id
	if err := a.Subscriptions.SaveMetadata(metadata); err != nil {
		return err
	}
	a.Printer.OKWithEmoji("🔥", "订阅已生效")
	return nil
}

// subUpdate 下载并校验一条已存在的订阅。
func (a *App) subUpdate(ctx context.Context, args []string) error {
	// 先处理自动更新和转换选项，再确定目标订阅。
	convert := false
	idArgs := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == "--convert" {
			convert = true
			continue
		}
		if arg == "--auto" {
			return a.enableAutoUpdate(ctx)
		}
		idArgs = append(idArgs, arg)
	}
	id := 0
	var err error
	if len(idArgs) > 0 {
		id, err = parseID(idArgs)
	} else {
		metadata, loadErr := a.Subscriptions.LoadMetadata()
		if loadErr != nil {
			return loadErr
		}
		id = metadata.Use
		if id == 0 {
			id = 1
		}
	}
	if err != nil {
		return err
	}
	profile, err := a.Subscriptions.Update(ctx, id, convert)
	if err != nil {
		return err
	}
	a.Printer.OKWithEmoji("✅", fmt.Sprintf("订阅已更新：[%d] %s", profile.ID, profile.URL))
	metadata, err := a.Subscriptions.LoadMetadata()
	if err != nil {
		return err
	}
	if metadata.Use == id {
		return a.useProfile(ctx, id)
	}
	return nil
}

// enableAutoUpdate 写入定时更新订阅的 cron 任务。
func (a *App) enableAutoUpdate(ctx context.Context) error {
	if _, err := exec.LookPath("crontab"); err != nil {
		return fmt.Errorf("未检测到 crontab 命令，请先安装 cron 服务")
	}
	current, err := process.Output(ctx, "crontab", "-l")
	if err != nil {
		current = nil
	}
	if strings.Contains(string(current), "# clashctl-auto-update") {
		a.Printer.OK("已设置定时更新订阅")
		return nil
	}
	path, err := exec.LookPath("clashctl")
	if err != nil {
		path = "clashctl"
	}
	content := strings.TrimRight(string(current), "\n") + "\n0 0 */2 * * " + path + " sub update # clashctl-auto-update\n"
	command := exec.CommandContext(ctx, "crontab", "-")
	command.Stdin = strings.NewReader(content)
	if output, runErr := command.CombinedOutput(); runErr != nil {
		return fmt.Errorf("set subscription schedule: %w: %s", runErr, strings.TrimSpace(string(output)))
	}
	a.Printer.OK("已设置定时更新订阅")
	return nil
}

// parseID 解析唯一的订阅 id。
func parseID(args []string) (int, error) {
	if len(args) != 1 {
		return 0, fmt.Errorf("需要一个订阅 id")
	}
	id, err := strconv.Atoi(args[0])
	if err != nil {
		return 0, fmt.Errorf("订阅 id 无效：%w", err)
	}
	return id, nil
}

// runInteractive 用当前进程的标准流执行终端命令。
func runInteractive(ctx context.Context, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	return command.Run()
}

// commandOutputTo 执行命令并把输出写入 writer。
func commandOutputTo(ctx context.Context, writer io.Writer, name string, args ...string) error {
	command := exec.CommandContext(ctx, name, args...)
	command.Stdout = writer
	command.Stderr = writer
	return command.Run()
}

// detectProxyPort 在启动前修复被占用的代理端口。
func (a *App) detectProxyPort(ctx context.Context) error {
	// 服务未运行时检查每个代理端口，冲突端口写入 Mixin。
	active, err := a.Service.IsActive(ctx)
	if err != nil {
		return err
	}
	if active {
		return nil
	}
	values := []struct {
		key  string
		port string
	}{
		{"mixed-port", ""},
		{"port", ""},
		{"socks-port", ""},
	}
	for index := range values {
		values[index].port, err = config.Value(a.Paths.RuntimeConfig, values[index].key)
		if err != nil {
			return err
		}
	}
	for _, item := range values {
		if item.port == "" {
			continue
		}
		port, parseErr := strconv.Atoi(item.port)
		if parseErr != nil || !portUsed(port) {
			continue
		}
		newPort, portErr := randomPort()
		if portErr != nil {
			return portErr
		}
		a.Printer.FailWithEmoji("🎯", fmt.Sprintf("端口冲突：[%s] %s 🎲 随机分配 %d", item.key, item.port, newPort))
		if err := config.SetInt(a.Paths.MixinConfig, []string{item.key}, newPort); err != nil {
			return err
		}
	}
	return config.Merge(ctx, a.Paths, a.KernelPath)
}

// portUsed 判断 TCP 端口是否已被占用。
func portUsed(port int) bool {
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return true
	}
	listener.Close()
	return false
}

// randomPort 选择一个可用的非特权 TCP 端口。
func randomPort() (int, error) {
	for attempt := 0; attempt < 100; attempt++ {
		listener, err := net.Listen("tcp", ":0")
		if err != nil {
			return 0, err
		}
		port := listener.Addr().(*net.TCPAddr).Port
		listener.Close()
		if port >= 1024 {
			return port, nil
		}
	}
	return 0, fmt.Errorf("未找到可用的代理端口")
}
