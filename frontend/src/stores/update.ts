import { defineStore } from "pinia";
import { computed, ref } from "vue";
import { checkForUpdates, onEvent, onUpdateRequest, runtimeMode } from "@/runtime";

/**
 * 更新面板状态：后端（internal/selfupdate）把检查 / 下载 / 校验 / 安装 / 重启
 * 的每个阶段推到事件总线，前端只负责渲染。
 *
 * 关键约束：流程完全跑在后端 goroutine 里，因此关闭设置页、关闭关于弹窗都不会
 * 中断下载——状态存在这个 store 里，重新打开界面时接着显示当前进度。
 */
export type UpdatePhase =
  | "idle"
  | "checking"
  | "available"
  | "up-to-date"
  | "downloading"
  | "verifying"
  | "installing"
  | "restarting"
  | "error";

export interface UpdateStatus {
  phase: UpdatePhase;
  message?: string;
  /** 目标版本（发现更新后才有）。 */
  version?: string;
  /** 当前运行的版本。 */
  current?: string;
  written?: number;
  total?: number;
  rate?: number;
  notes?: string;
  error?: string;
}

/** 这些阶段表示流程正在进行中：不可关闭面板，也不会被后台事件覆盖。
 *  available 不在其中——它可能只是后台检查的提示，用户有权收起。 */
const RUNNING: UpdatePhase[] = ["checking", "downloading", "verifying", "installing", "restarting"];

/** 「已是最新」是纯提示，短暂展示后自动收起，避免长期占着底部空间。 */
const AUTO_HIDE_MS = 8000;

export const useUpdate = defineStore("update", () => {
  const status = ref<UpdateStatus>({ phase: "idle" });
  /** 用户主动关掉了面板（只对终态有效）。 */
  const dismissed = ref(false);
  /** 托盘「检查更新」请求计数：App 用它唤起设置页，设置页用它切到「更新」分组。 */
  const requestSeq = ref(0);
  let offStatus: (() => void) | null = null;
  let offRequest: (() => void) | null = null;
  let hideTimer = 0;

  const busy = computed(() => RUNNING.includes(status.value.phase));
  const downloading = computed(() => status.value.phase === "downloading");
  const visible = computed(() => status.value.phase !== "idle" && !dismissed.value);
  const percent = computed(() => {
    const written = status.value.written ?? 0;
    const total = status.value.total ?? 0;
    if (total <= 0) return 0;
    return Math.min(100, Math.max(0, (written / total) * 100));
  });

  function clearHideTimer() {
    if (hideTimer) window.clearTimeout(hideTimer);
    hideTimer = 0;
  }

  function apply(payload: UpdateStatus) {
    if (!payload?.phase) return;
    clearHideTimer();
    status.value = { ...payload };
    // 进入下载/安装或再次发现新版本时重新展开面板（用户可能刚把它收起来）；
    // 「发现新版本」这一提示本身不重置收起状态，避免后台轮询反复打扰。
    if (payload.phase !== "up-to-date" && payload.phase !== "error" && payload.phase !== "available") {
      dismissed.value = false;
    }
    if (payload.phase === "up-to-date") {
      hideTimer = window.setTimeout(() => {
        if (status.value.phase === "up-to-date") dismissed.value = true;
      }, AUTO_HIDE_MS);
    }
  }

  /** 只在 GUI 模式下订阅：Web 模式没有桌面更新流程。 */
  function listen() {
    if (runtimeMode !== "gui") return;
    if (!offStatus) offStatus = onEvent<UpdateStatus>("db-fly:update:status", apply);
    // 托盘「检查更新」：后端已唤起窗口，这里展开面板并发起检查。
    // 递增计数让主窗口打开设置页、设置页切到「更新」分组（幂等事件也能生效）。
    if (!offRequest) {
      offRequest = onUpdateRequest(() => {
        requestSeq.value += 1;
        void start();
      });
    }
  }

  /** 发起一次用户可见的更新：检查 → 下载 → 安装 → 自动重启。 */
  async function start() {
    if (runtimeMode !== "gui" || busy.value) return;
    clearHideTimer();
    dismissed.value = false;
    // 立刻切到 checking，避免点击后到后端第一个事件之间出现空白。
    status.value = { phase: "checking", current: status.value.current };
    try {
      await checkForUpdates();
    } catch (e: any) {
      status.value = { phase: "error", error: `无法发起更新检查：${e?.message ?? e}` };
    }
  }

  /** 收起面板（流程进行中不允许，避免误以为更新被取消）。 */
  function dismiss() {
    if (busy.value) return;
    clearHideTimer();
    dismissed.value = true;
  }

  return { status, busy, downloading, visible, percent, requestSeq, listen, start, dismiss };
});
