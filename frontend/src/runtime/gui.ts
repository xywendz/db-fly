// GUI 本地模式运行时：Wails 数字 ID IPC + 原生文件对话框。
// 仅在 `npm run build` / `npm run dev` (--mode gui) 时被打进产物。
import { Dialogs, Events } from "@wailsio/runtime";
import { raw as wailsRaw } from "../api/bridge";
import type { AuthUser, ImportProgressHandler, PickedFile, RawBridge, RuntimeMode } from "./types";

export type { ImportProgressHandler } from "./types";

export const runtimeMode: RuntimeMode = "gui";
export const raw: RawBridge = wailsRaw;

const checkUpdatesEvent = "db-fly:check-updates";

/** 请求后端打开 Wails 内置更新窗口并重新检查 GitHub Release。 */
export async function checkForUpdates(): Promise<void> {
  await Events.Emit(checkUpdatesEvent, null);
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
