package selfupdate

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// 更新流程不再打开独立窗口：Wails 的内置更新窗口已关闭（Config.Window =
// updater.WindowNone），检查、下载、校验、安装的每个阶段都通过事件总线推送
// 到主窗口底部。流程跑在后端 goroutine 里，界面开关（例如关闭设置页）既不
// 参与也不影响它，所以关闭页面后下载会继续。
const (
	// StatusEvent 携带 Status，是前端更新面板唯一的数据源。
	StatusEvent = "db-fly:update:status"

	// RequestEvent 由后端发出，要求前端展开更新面板并发起一次检查
	// （托盘右键「检查更新」使用；此时主窗口可能还处于隐藏状态）。
	RequestEvent = "db-fly:update:request"
)

// 更新阶段。前端按 phase 决定文案、进度条形态与可用按钮。
const (
	PhaseChecking    = "checking"    // 正在向 GitHub 查询新版本
	PhaseAvailable   = "available"   // 发现新版本（后台检查只停在这里）
	PhaseUpToDate    = "up-to-date"  // 已是最新版本
	PhaseDownloading = "downloading" // 正在下载安装包
	PhaseVerifying   = "verifying"   // 正在校验摘要/签名
	PhaseInstalling  = "installing"  // 正在解包并准备替换
	PhaseRestarting  = "restarting"  // 即将重启以完成替换
	PhaseError       = "error"       // 任一阶段失败
)

// restartDelay 是「更新已就绪」到真正重启之间的停顿，留给界面把最后一帧
// 状态画出来（进程退出后界面就消失了）。取值不宜过长：下载完成后用户已经
// 明确同意更新，久等反而像是卡住了。
const restartDelay = 1200 * time.Millisecond

// progressInterval 限制下载进度的推送频率（与 updater 内部节流保持同一量级）。
const progressInterval = 100 * time.Millisecond

// Status 是更新面板的状态快照。字段全部可选，前端按 phase 取用。
type Status struct {
	Phase   string  `json:"phase"`
	Message string  `json:"message,omitempty"`
	// Version 是目标版本（发现更新后才有）。
	Version string `json:"version,omitempty"`
	// Current 是当前运行的版本，用于「v1.0.0 → v1.1.0」这类展示。
	Current string  `json:"current,omitempty"`
	// Written / Total / Rate 只在 downloading 阶段有意义；Total 为 0 时
	// 前端显示不确定进度条。
	Written int64   `json:"written,omitempty"`
	Total   int64   `json:"total,omitempty"`
	Rate    float64 `json:"rate,omitempty"`
	// Notes 是 Release 附带的更新说明（Markdown 原文，前端按纯文本展示）。
	Notes string `json:"notes,omitempty"`
	// Error 是失败原因，phase 为 error 时非空。
	Error string `json:"error,omitempty"`
}

// Emitter 把事件推送到前端事件总线（GUI 下由 main 装配为 wails 的 Emit）。
type Emitter func(name string, data ...any)

var (
	emitMu  sync.RWMutex
	emitter Emitter

	// flowMu / flowBusy 保证同一时刻只有一个更新流程在跑：后台轮询与手动
	// 点击会共用这条通道，避免两个流程同时下载同一个安装包。
	flowMu   sync.Mutex
	flowBusy bool

	// 下载进度的节流与速率估算。
	progressMu    sync.Mutex
	progressStart time.Time
	progressLast  time.Time
	// activeVersion 是正在下载的目标版本，只用于进度事件里的展示。
	activeVersion string
)

// SetEmitter 注册把更新状态推送到前端事件总线的回调。必须在第一次更新流程
// 之前调用；未注册时所有上报都被丢弃（CLI / 测试场景）。
func SetEmitter(e Emitter) {
	emitMu.Lock()
	emitter = e
	emitMu.Unlock()
}

func publish(name string, data ...any) {
	emitMu.RLock()
	e := emitter
	emitMu.RUnlock()
	if e != nil {
		e(name, data...)
	}
}

// report 推送一次状态快照。
func report(s Status) {
	publish(StatusEvent, s)
}

// ReportUnavailable 让前端更新面板显示「自动更新不可用」的具体原因，
// 用于 updater 初始化失败（例如非 Windows 平台）时给出可读提示。
func ReportUnavailable(reason string) {
	report(Status{Phase: PhaseError, Error: reason, Current: currentVersion})
}

// UpdateNow 执行一次用户可见的更新流程：检查 → 下载 → 校验 → 安装 →
// 自动重启替换可执行文件。任何一步失败都会以 error 状态上报并返回错误。
//
// 整个流程与界面无关：调用方只需在 goroutine 里调用一次，界面即使被关闭
// （设置页、关于弹窗）也不影响下载与安装。
func UpdateNow(ctx context.Context, u *updater.Updater) error {
	if u == nil {
		report(Status{Phase: PhaseError, Error: "更新器不可用"})
		return fmt.Errorf("selfupdate: updater is nil")
	}
	// 后台检查可能正在跑（一次探测/API 往返），最多等 10s 再接手，
	// 而不是把用户的手动点击静默丢弃。
	if !beginFlow(10 * time.Second) {
		report(Status{Phase: PhaseError, Error: "已有更新任务在进行，请稍候再试", Current: currentVersion})
		return nil
	}
	defer endFlow()

	if ctx == nil {
		ctx = context.Background()
	}
	// 更新包可能数十 MB，慢网络下必须允许长时间下载。
	flowCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	report(Status{Phase: PhaseChecking, Current: currentVersion, Message: "正在检查新版本…"})
	release, err := u.Check(flowCtx)
	if err != nil {
		report(Status{Phase: PhaseError, Current: currentVersion, Error: fmt.Sprintf("检查更新失败：%v", err)})
		return err
	}
	if release == nil {
		report(Status{Phase: PhaseUpToDate, Current: currentVersion, Message: "当前已是最新版本"})
		return nil
	}

	report(Status{
		Phase:   PhaseAvailable,
		Current: currentVersion,
		Version: release.Version,
		Notes:   release.Notes,
		Message: "发现新版本 " + release.Version + "，开始下载…",
	})

	resetProgress(release.Version)
	if err := u.DownloadAndInstall(flowCtx); err != nil {
		report(Status{
			Phase:   PhaseError,
			Current: currentVersion,
			Version: release.Version,
			Error:   fmt.Sprintf("下载或安装失败：%v", err),
		})
		return err
	}

	report(Status{
		Phase:   PhaseInstalling,
		Current: currentVersion,
		Version: release.Version,
		Message: "更新已下载完成，正在应用…",
	})
	select {
	case <-time.After(restartDelay):
	case <-flowCtx.Done():
	}

	report(Status{
		Phase:   PhaseRestarting,
		Current: currentVersion,
		Version: release.Version,
		Message: "正在重启应用以完成更新…",
	})
	// Restart 会拉起替换可执行文件的 helper，然后请求应用退出；helper 等到
	// 本进程结束后覆盖 exe 并重新启动新版本。
	if err := u.Restart(flowCtx); err != nil {
		report(Status{
			Phase:   PhaseError,
			Current: currentVersion,
			Version: release.Version,
			Error:   fmt.Sprintf("重启应用失败：%v", err),
		})
		return err
	}
	return nil
}

// checkQuiet 是后台静默检查：只在发现新版本时上报 available，绝不自作主张
// 下载或重启——用户可能正在执行查询，静默重启会直接丢掉正在做的事。
func checkQuiet(ctx context.Context, u *updater.Updater) error {
	if u == nil {
		return fmt.Errorf("selfupdate: updater is nil")
	}
	if !beginFlow(0) {
		// 已有流程（手动更新或上一轮检查）在进行，本轮直接跳过。
		return nil
	}
	defer endFlow()

	if ctx == nil {
		ctx = context.Background()
	}
	checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()

	release, err := u.Check(checkCtx)
	if err != nil {
		return fmt.Errorf("selfupdate: check failed: %w", err)
	}
	if release == nil {
		return nil
	}
	report(Status{
		Phase:   PhaseAvailable,
		Current: currentVersion,
		Version: release.Version,
		Notes:   release.Notes,
		Message: "发现新版本 " + release.Version,
	})
	return nil
}

// beginFlow 尝试占用更新通道。wait > 0 时会在超时前反复重试，
// wait == 0 表示「忙就跳过」。
func beginFlow(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		flowMu.Lock()
		if !flowBusy {
			flowBusy = true
			flowMu.Unlock()
			return true
		}
		flowMu.Unlock()
		if wait <= 0 || time.Now().After(deadline) {
			return false
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func endFlow() {
	flowMu.Lock()
	flowBusy = false
	flowMu.Unlock()
}

func resetProgress(version string) {
	progressMu.Lock()
	progressStart = time.Time{}
	progressLast = time.Time{}
	activeVersion = version
	progressMu.Unlock()
}

// notifyDownloadProgress 由 fastProvider 在下载过程中回调（它看到的是真正
// 从网络读到的字节，包含续传时的前缀），节流后以 downloading 状态上报。
func notifyDownloadProgress(written, total int64) {
	now := time.Now()
	progressMu.Lock()
	if progressStart.IsZero() {
		progressStart = now
	}
	if now.Sub(progressLast) < progressInterval {
		progressMu.Unlock()
		return
	}
	progressLast = now
	elapsed := now.Sub(progressStart).Seconds()
	version := activeVersion
	progressMu.Unlock()

	var rate float64
	if elapsed > 0 {
		rate = float64(written) / elapsed
	}
	report(Status{
		Phase:   PhaseDownloading,
		Current: currentVersion,
		Version: version,
		Written: written,
		Total:   total,
		Rate:    rate,
	})
}
