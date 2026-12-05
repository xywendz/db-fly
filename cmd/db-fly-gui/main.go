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
			Handler: application.BundledAssetFileServer(assetFS()),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	// GitHub Release 自动更新：启动后检查一次，此后每 6 小时轮询；发现新版本时
	// 由 Wails 内置更新窗口展示下载进度、校验结果和“重启并应用”按钮。
	if err := selfupdate.Init(wailsApp.Updater, bridge.Version); err != nil {
		log.Printf("自动更新初始化失败: %v", err)
	} else {
		wailsApp.Event.On(selfupdate.CheckEvent, func(_ *application.CustomEvent) {
			go func() {
				if err := selfupdate.CheckNow(wailsApp.Context(), wailsApp.Updater); err != nil {
					log.Printf("检查更新失败: %v", err)
				}
			}()
		})
		selfupdate.StartBackgroundChecks(wailsApp.Context(), wailsApp.Updater)
	}

	// 创建应用后注入事件发射器：Bridge 通过包级变量把进度/通知转发到 wails 事件总线。
	bridge.SetDefaultEmitter(emitter{wailsApp: wailsApp})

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
	trayMenu := wailsApp.Menu.New()
	trayMenu.Add("显示窗口").OnClick(func(_ *application.Context) { window.Show().Focus() })
	trayMenu.Add("隐藏窗口").OnClick(func(_ *application.Context) { window.Hide() })
	trayMenu.AddSeparator()
	trayMenu.Add("退出 db-fly").OnClick(func(_ *application.Context) { wailsApp.Quit() })
	tray.AttachWindow(window).SetMenu(trayMenu)

	wailsApp.OnShutdown(func() { _ = rt.Close() })

	if err := wailsApp.Run(); err != nil {
		log.Fatalf("应用运行失败: %v", err)
	}
}
