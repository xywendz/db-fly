//go:build windows || darwin

// db-fly 桌面程序入口（wails3 + Vue）。
// wails3 v3 的 Windows 后端是纯 Go（CGO_ENABLED=0 即可），不需要 mingw-w64 gcc。
// macOS 后端需要平台工具链（CGO_ENABLED=1），由 build/gui.sh 构建为 .app/.dmg。
// 其余平台由 stub.go 提供占位入口，保证 go build ./... / go test ./... 可用。
package main

import (
	"embed"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"runtime"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/updater"

	"github.com/xywendz/db-fly/internal/bootstrap"
	"github.com/xywendz/db-fly/internal/bridge"
	"github.com/xywendz/db-fly/internal/platform/config"
	"github.com/xywendz/db-fly/internal/platform/notify"
	"github.com/xywendz/db-fly/internal/platform/singleinstance"
	"github.com/xywendz/db-fly/internal/selfupdate"
	// 注册全部数据库业务模块（各自 init() 自注册到 provider 注册中心）。
	_ "github.com/xywendz/db-fly/internal/provider/all"
)

// 前端构建产物由 build/gui.ps1 从 frontend/dist 复制到 assets/。
//
//go:embed all:assets
var assets embed.FS

// logo.png 的副本，用于 Linux/macOS 的窗口与关于对话框图标。
// Windows 下窗口图标由 rsrc_windows_*.syso 中的 exe 资源提供（见 build/gui.ps1）。
//
//go:embed icon.png
var appIcon []byte

// assetFS 剥离嵌入目录的 assets/ 前缀，使 index.html 位于 FS 根，
// 让 BundledAssetFileServer 可以直接以 "/" 提供单页应用。
func assetFS() fs.FS {
	sub, err := fs.Sub(assets, "assets")
	if err != nil {
		log.Fatalf("资源嵌入异常: %v", err)
	}
	return sub
}

// emitter 把 wails 事件总线适配成 bridge.EventEmitter。
type emitter struct{ wailsApp *application.App }

func (e emitter) Emit(name string, data ...any) { e.wailsApp.Event.Emit(name, data...) }

// noCacheAssets 禁止 WebView 缓存内嵌 index.html。
// 升级后若 WebView2 仍使用缓存的旧 index.html，会继续引用已被新构建删除的
// bundle，表现为「版本更新了但界面没变」。资源全部来自本地嵌入 FS，禁用缓存没有性能代价。
func noCacheAssets(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func main() {
	// 自动更新的 helper 模式：updater 会用同一个可执行文件加环境变量拉起一个
	// 只做二进制替换、不建窗口的子进程。它必须早于单实例校验放行，否则会被
	// 误判成"重复启动"而弹窗退出，导致"重启并应用"永远失败。
	// 非 helper 模式此调用立即返回（application.New 内部还会再调一次）。
	updater.HandleHelperMode()

	// 单实例校验：同一份数据目录只允许一个 GUI 进程。
	// 必须早于 bootstrap.New——重复启动不该打开同一份 SQLite 配置库与凭证库。
	dataDir, err := config.DefaultDir()
	if err != nil {
		log.Fatalf("初始化业务内核失败: %v", err)
	}
	lock, err := singleinstance.Acquire(dataDir)
	if err != nil {
		var running *singleinstance.RunningError
		if errors.As(err, &running) {
			notify.Message("db-fly 已在运行", running.Prompt()+
				"\n\n请在任务栏/系统托盘中切换到已打开的窗口；"+
				"如需重启，请先从托盘菜单选择「退出 db-fly」。")
			return
		}
		log.Fatalf("单实例校验失败: %v", err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			log.Printf("释放实例锁失败: %v", err)
		}
	}()

	// 与 B/S 入口共用同一套装配链（config / credential / audit / app.New）。
	rt, err := bootstrap.New(dataDir)
	if err != nil {
		log.Fatalf("初始化业务内核失败: %v", err)
	}
	core := rt.App
	svc := bridge.NewService(core, bridge.Version, rt.DataDir, rt.SecretsName)

	wailsApp := application.New(application.Options{
		Name:        "db-fly",
		Description: "模块化、多数据库、跨平台的数据库客户端",
		Icon:        appIcon,
		Services: []application.Service{
			svc,
		},
		Assets: application.AssetOptions{
			Handler:    application.BundledAssetFileServer(assetFS()),
			Middleware: noCacheAssets,
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	// 创建应用后注入事件发射器：Bridge 通过包级变量把进度/通知转发到 wails 事件总线。
	bus := emitter{wailsApp: wailsApp}
	bridge.SetDefaultEmitter(bus)
	core.SetEmitter(bus)
	// 更新状态同样走事件总线：前端底部进度面板是唯一展示位置。
	// 必须在 Init / StartBackgroundChecks 之前注册，后台检查的首个事件才不会丢。
	selfupdate.SetEmitter(bus.Emit)

	// GitHub Release 自动更新：启动后检查一次，此后每 6 小时轮询。
	// 更新过程不打开独立窗口——进度通过事件总线推送到主窗口底部面板，
	// 因此关闭设置页/关于弹窗都不会中断下载；下载校验完成后自动重启替换 exe。
	//
	// updatesReady / updateInitErr 记录自动更新是否可用：托盘「检查更新」需要据此
	// 给出可读提示——GUI 以 -H windowsgui 编译，没有控制台，log 输出用户看不到。
	var updateInitErr error
	updatesReady := false
	if runtime.GOOS != "windows" {
		// 发布资产只覆盖 Windows；其他平台跳过初始化，避免每次检查都报"无可用资产"。
		updateInitErr = errors.New("当前平台暂不支持应用内自动更新")
	} else if err := selfupdate.Init(wailsApp.Updater, bridge.Version); err != nil {
		log.Printf("自动更新初始化失败: %v", err)
		updateInitErr = err
	} else {
		updatesReady = true
		selfupdate.StartBackgroundChecks(wailsApp.Context(), wailsApp.Updater)
	}
	// 监听器必须始终注册：即使初始化失败，前端「检查更新」也能得到明确提示，
	// 而不是只显示一句无效的「已发起检查」。
	wailsApp.Event.On(selfupdate.CheckEvent, func(_ *application.CustomEvent) {
		if !updatesReady {
			selfupdate.ReportUnavailable(updateUnavailableReason(updateInitErr))
			return
		}
		go checkUpdates(wailsApp)
	})

	// 设备码登录与 Gist 同步在后台静默运行；未登录时每轮立即返回。
	core.StartSync(wailsApp.Context())

	window := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:      "main",
		Title:     "db-fly",
		Width:     1280,
		Height:    800,
		MinWidth:  960,
		MinHeight: 640,
	})

	// 点击窗口关闭按钮只隐藏到托盘；托盘菜单“退出”才真正结束进程。
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		window.Hide()
		e.Cancel()
	})

	tray := wailsApp.SystemTray.New()
	tray.SetIcon(appIcon)
	tray.SetTooltip("db-fly · 数据库客户端")
	trayMenu := wailsApp.Menu.New()
	trayMenu.Add("显示窗口").OnClick(func(_ *application.Context) { window.Show().Focus() })
	trayMenu.Add("隐藏窗口").OnClick(func(_ *application.Context) { window.Hide() })
	trayMenu.AddSeparator()
	// 检查更新：唤起主窗口，再请前端展开底部更新面板并发起检查。更新不再占用
	// 独立窗口，进度与结果都在主窗口里；自动更新不可用时同样由面板说明原因
	// （GUI 没有控制台，log 用户看不到）。
	trayMenu.Add("检查更新").OnClick(func(_ *application.Context) {
		window.Show().Focus()
		if !updatesReady {
			selfupdate.ReportUnavailable(updateUnavailableReason(updateInitErr))
			return
		}
		wailsApp.Event.Emit(selfupdate.RequestEvent)
	})
	// 设置：唤起窗口后让前端打开与工具栏入口同一个设置弹窗。
	trayMenu.Add("设置").OnClick(func(_ *application.Context) {
		window.Show().Focus()
		wailsApp.Event.Emit(settingsEvent)
	})
	// 关于：主窗口的「关于 db-fly」弹窗已包含版本、数据目录、已注册类型与更新入口，
	// 这里先唤起窗口再让前端打开该弹窗，避免两套「关于」内容各自漂移。
	trayMenu.Add("关于 db-fly").OnClick(func(_ *application.Context) {
		window.Show().Focus()
		wailsApp.Event.Emit(aboutEvent)
	})
	trayMenu.AddSeparator()
	trayMenu.Add("退出 db-fly").OnClick(func(_ *application.Context) { wailsApp.Quit() })
	tray.AttachWindow(window).SetMenu(trayMenu)

	wailsApp.OnShutdown(func() { _ = rt.Close() })

	if err := wailsApp.Run(); err != nil {
		log.Fatalf("应用运行失败: %v", err)
	}
}

// aboutEvent 由托盘「关于」发出，前端收到后在主窗口里打开「关于 db-fly」弹窗
// （与工具栏入口共用同一个 Modal，见 frontend/src/App.vue）。
const (
	aboutEvent    = "db-fly:about"
	settingsEvent = "db-fly:settings"
)

// checkUpdates 触发一次用户可见的更新流程：检查 → 下载 → 校验 → 安装 →
// 自动重启替换可执行文件。整个过程不打开新窗口，进度由 selfupdate 通过
// 事件总线推送到主窗口底部；并发请求由 selfupdate 内部合并。
func checkUpdates(app *application.App) {
	if app == nil || app.Updater == nil {
		selfupdate.ReportUnavailable("更新器不可用")
		return
	}
	if err := selfupdate.UpdateNow(app.Context(), app.Updater); err != nil {
		log.Printf("检查更新失败: %v", err)
	}
}

// updateUnavailableReason 把自动更新不可用的原因整理成一句可读文案。
func updateUnavailableReason(initErr error) string {
	if initErr == nil {
		return "当前构建未启用自动更新，可手动到 GitHub Releases 下载最新版本。"
	}
	return "自动更新不可用：" + initErr.Error() + "。可手动到 GitHub Releases 下载最新版本。"
}
