// GUI 本地模式运行时：Wails 数字 ID IPC + 原生文件对话框。
// 仅在 `npm run build` / `npm run dev` (--mode gui) 时被打进产物。
import { Browser, Dialogs, Events } from "@wailsio/runtime";
import { raw as wailsRaw } from "../api/bridge";
import type { AuthUser, ImportProgressHandler, PickedFile, RawBridge, RuntimeMode } from "./types";

export type { ImportProgressHandler } from "./types";

export const runtimeMode: RuntimeMode = "gui";
export const raw: RawBridge = wailsRaw;

const checkUpdatesEvent = "db-fly:check-updates";
const aboutEvent = "db-fly:about";
const settingsEvent = "db-fly:settings";
const updateRequestEvent = "db-fly:update:request";

/** 请求后端打开 Wails 内置更新窗口并重新检查 GitHub Release。 */
export async function checkForUpdates(): Promise<void> {
  await Events.Emit(checkUpdatesEvent, null);
}

/**
 * 订阅后端发来的「关于」请求（系统托盘右键菜单「关于 db-fly」触发）；
 * 返回取消订阅函数。Web 模式下没有托盘，实现为空。
 */
export function onShowAbout(handler: () => void): () => void {
  return Events.On(aboutEvent, () => handler());
}

/** 订阅后端发来的「设置」请求（系统托盘右键菜单「设置」触发）。 */
export function onShowSettings(handler: () => void): () => void {
  return Events.On(settingsEvent, () => handler());
}

/**
 * 订阅后端发来的「检查更新」请求（系统托盘右键菜单触发）。后端会先唤起
 * 主窗口再发事件，前端收到后展开底部更新面板并发起检查。
 */
export function onUpdateRequest(handler: () => void): () => void {
  return Events.On(updateRequestEvent, () => handler());
}

/** 订阅后端事件（Wails 事件总线）；返回取消订阅函数。 */
export function onEvent<T>(name: string, handler: (payload: T) => void): () => void {
  const off = Events.On(name, (event: any) => {
    const payload = Array.isArray(event?.data) ? event.data[0] : event?.data;
    if (payload !== undefined) handler(payload as T);
  });
  return typeof off === "function" ? (off as () => void) : () => undefined;
}

/** 在系统浏览器中打开外部链接（设备码验证页等）。 */
export async function openExternal(url: string): Promise<void> {
  try {
    await Browser.OpenURL(url);
  } catch {
    window.open(url, "_blank", "noopener,noreferrer");
  }
}

/** 订阅后端导入进度事件；返回取消订阅函数。 */
export function onImportProgress(handler: ImportProgressHandler): () => void {
  return Events.On("import:progress", (event: any) => {
    const payload = Array.isArray(event?.data) ? event.data[0] : event?.data;
    if (payload) handler(payload as Parameters<ImportProgressHandler>[0]);
  });
}

// 本地 GUI 由操作系统会话管理，不存在 Web 账号概念。
export async function currentUser(): Promise<AuthUser | null> {
  return null;
}

export async function logout(): Promise<void> {
  return;
}

/** GUI 本地模式选择导出目录；取消返回 null。 */
export async function pickExportDirectory(): Promise<string | null> {
  try {
    const result = await Dialogs.OpenFile({
      Title: "选择导出目录",
      ButtonText: "选择目录",
      CanChooseDirectories: true,
      CanChooseFiles: false,
      CanCreateDirectories: true,
    });
    if (!result) return null;
    const dir = (Array.isArray(result) ? result[0] : result) || "";
    return dir || null;
  } catch {
    return null;
  }
}

export async function pickImportFile(): Promise<PickedFile | null> {
  const filters = [
    {
      DisplayName: "支持的导入文件",
      Pattern: "*.csv;*.tsv;*.txt;*.sql;*.xlsx;*.xlsm;*.json;*.jsonl;*.ndjson",
    },
  ];
  let result: string | string[];
  try {
    result = await Dialogs.OpenFile({
      Title: "选择要导入的文件",
      Filters: filters,
      CanChooseFiles: true,
    });
  } catch {
    return null;
  }
  if (!result) return null;
  const p = (Array.isArray(result) ? result[0] : result) || "";
  if (!p) return null;
  return { path: p, name: p.split(/[\\/]/).pop() || p };
}
