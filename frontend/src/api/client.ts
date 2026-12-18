import type {
  AppInfo,
  Capability,
  ConnectionConfig,
  DatabaseInfo,
  DatabaseSpec,
  EditRequest,
  EditResult,
  ExecRequest,
  ImportOutcomeDTO,
  ImportRequest,
  Kind,
  KindInfo,
  ObjectInfo,
  ObjectRef,
  Query,
  QueryOutcome,
  QueryRequest,
  ResultPage,
  SchemaChange,
  Script,
  ScriptRequest,
  ServerInfo,
  TableDefinition,
  TableSchema,
  LoginSession,
  SyncStatus,
} from "@/types/domain";
// @/runtime 在编译期由 Vite alias 指向 GUI 或 Web 实现；
// 43 个业务门面与 UI 组件在两种模式下完全一致。
import { onImportProgress as runtimeOnImportProgress, raw, type ImportProgressHandler } from "@/runtime";

// 统一的错误类型，便于 UI 区分展示。
export class DbError extends Error {
  code?: string;
  constructor(message: string, code?: string) {
    super(message);
    this.name = "DbError";
    this.code = code;
  }
}

// 会话变更钩子：后端的大部分业务调用都会懒建立/复用数据库连接会话，
// 但 openConns 原本只在连接树展开/刷新时拉取，导致执行查询、浏览数据后
// 资源管理器绿点不更新。由 workspace store 注册节流刷新函数；这里用回调
// 注册而非直接 import store，避免 api ↔ store 循环依赖。
let sessionTouchHook: (() => void) | null = null;
export function setSessionTouchHook(fn: (() => void) | null) {
  sessionTouchHook = fn;
}

// touchSession=false 用于不建立会话的调用（含 openConnections 自身，避免递归）。
async function call<T>(p: Promise<T>, touchSession = true): Promise<T> {
  try {
    const result = await p;
    if (touchSession) sessionTouchHook?.();
    return result;
  } catch (e: any) {
    const msg = e?.message ?? String(e);
    const code = e?.code;
    throw new DbError(msg, code);
  }
}

/**
 * 空结果集在 Go 侧可能把 columns / rows 序列化为 null。
 * 统一规整为数组，避免界面读取 .length 时抛异常。
 */
function normalizeOutcome(res: QueryOutcome | null | undefined): QueryOutcome {
  const pages: ResultPage[] = (Array.isArray(res?.pages) ? res!.pages : []).map((p: ResultPage) => ({
    columns: Array.isArray(p?.columns) ? p.columns : [],
    rows: Array.isArray(p?.rows) ? p.rows : [],
    json_documents: Array.isArray(p?.json_documents) ? p.json_documents : [],
    truncated: !!p?.truncated,
  }));
  return {
    pages,
    summary: res?.summary ?? { rows: 0, affected: 0, duration_ms: 0, pages: 0, total_rows: 0 },
  };
}

// ===== 连接管理 =====
export const listConnections = () => call<ConnectionConfig[]>(raw.ListConnections(), false);
export const saveConnection = (
  c: ConnectionConfig,
  password: string,
  replacePassword: boolean,
) => call<ConnectionConfig>(raw.SaveConnection(c, password, replacePassword));
export const removeConnection = (id: string) => call<boolean>(raw.RemoveConnection(id));
export const closeConnection = (conn: string) => call<void>(raw.CloseConnection(conn));
export const openConnections = () => call<string[]>(raw.OpenConnections(), false);
export const testConnection = (c: ConnectionConfig, password: string) =>
  call<ServerInfo>(raw.TestConnection(c, password), false);
// 编辑表单按需读取已保存连接的密码（列表接口不会返回密码）。
export const connectionPassword = (nameOrID: string) => call<string>(raw.ConnectionPassword(nameOrID), false);
export const testSavedConnection = (id: string) => call<ServerInfo>(raw.TestSavedConnection(id), false);
export const listKinds = () => call<KindInfo[]>(raw.ListKinds(), false);
export const kindCapabilities = (kind: Kind) =>
  call<Capability[]>(raw.KindCapabilities(kind), false);
export const validateConnection = (c: ConnectionConfig) => call<boolean>(raw.ValidateConnection(c), false);

// ===== 连接分组 =====
// 分组只是连接的展示组织：列表顺序即资源管理器顺序，连接通过 group 字段引用分组名。
export const listConnectionGroups = () => call<string[]>(raw.ListConnectionGroups(), false);
export const saveConnectionGroup = (name: string) =>
  call<string[]>(raw.SaveConnectionGroup(name), false);
export const renameConnectionGroup = (oldName: string, newName: string) =>
  call<string[]>(raw.RenameConnectionGroup(oldName, newName), false);
export const deleteConnectionGroup = (name: string) =>
  call<string[]>(raw.DeleteConnectionGroup(name), false);
export const moveConnectionGroup = (name: string, delta: number) =>
  call<string[]>(raw.MoveConnectionGroup(name, delta), false);
/** 把连接移入分组；group 为空表示移出分组（直接显示在根层级）。 */
export const setConnectionGroup = (nameOrID: string, group: string) =>
  call<boolean>(raw.SetConnectionGroup(nameOrID, group), false);

// ===== 元数据浏览 =====
export const serverInfo = (conn: string) => call<ServerInfo>(raw.ServerInfo(conn));
export const connectionCapabilities = (conn: string) =>
  call<Capability[]>(raw.ConnectionCapabilities(conn));
export const listDatabases = (conn: string) => call<DatabaseInfo[]>(raw.ListDatabases(conn));
export const listSchemas = (conn: string, database: string) =>
  call<string[]>(raw.ListSchemas(conn, database));
export const listObjects = (conn: string, database: string, schema: string) =>
  call<ObjectInfo[]>(raw.ListObjects(conn, database, schema));
export const describeObject = (conn: string, ref: ObjectRef) =>
  call<TableSchema>(raw.DescribeObject({ conn, ref }));

// ===== 查询执行 =====
export const executeQuery = async (req: QueryRequest) =>
  normalizeOutcome(await call<QueryOutcome>(raw.ExecuteQuery(req)));
export const explainQuery = async (req: QueryRequest) =>
  normalizeOutcome(await call<QueryOutcome>(raw.ExplainQuery(req)));
export const execStatement = (req: ExecRequest) => call<any>(raw.ExecStatement(req));
export const executeScript = async (req: ScriptRequest) =>
  (await call<QueryOutcome[]>(raw.ExecuteScript(req))).map(normalizeOutcome);

// ===== 结构/建表 =====
export const previewCreateDatabase = (conn: string, spec: DatabaseSpec) =>
  call<Script>(raw.PreviewCreateDatabase(conn, spec));
export const previewAlterDatabase = (conn: string, name: string, spec: DatabaseSpec) =>
  call<Script>(raw.PreviewAlterDatabase(conn, name, spec));
export const previewDropDatabase = (conn: string, name: string) =>
  call<Script>(raw.PreviewDropDatabase(conn, name));
export const previewCreateTable = (conn: string, def: TableDefinition) =>
  call<Script>(raw.PreviewCreateTable(conn, def));
export const previewAlterTable = (conn: string, ref: ObjectRef, changes: SchemaChange[]) =>
  call<Script>(raw.PreviewAlterTable(conn, ref, changes));
export const previewDropObject = (conn: string, ref: ObjectRef) =>
  call<Script>(raw.PreviewDropObject(conn, ref));
export const previewRenameTable = (conn: string, ref: ObjectRef, newName: string) =>
  call<Script>(raw.PreviewRenameTable(conn, ref, newName));
export const showCreateObject = (conn: string, ref: ObjectRef) =>
  call<string>(raw.ShowCreateObject(conn, ref));
export const previewTableAction = (conn: string, ref: ObjectRef, action: string) =>
  call<Script>(raw.PreviewTableAction(conn, ref, action));
export const previewCopyTable = (conn: string, req: { ref: ObjectRef; new_name: string; with_data: boolean }) =>
  call<Script>(raw.PreviewCopyTable(conn, req));
export const applyScript = (conn: string, script: Script) =>
  call<{ outcomes: any[] }>(raw.ApplyScript(conn, script));

// ===== 数据编辑 =====
export const previewDataEdit = (conn: string, req: EditRequest) =>
  call<string[]>(raw.PreviewDataEdit(conn, req));
export const applyDataEdit = (conn: string, req: EditRequest) =>
  call<EditResult>(raw.ApplyDataEdit(conn, req));
export const tableKeyColumns = (conn: string, ref: ObjectRef) =>
  call<string[]>(raw.TableKeyColumns(conn, ref));

// ===== 导入 =====
/** 订阅导入进度事件；GUI/Web 由运行时层适配为 Wails 事件或 SSE。 */
export const onImportProgress = (handler: ImportProgressHandler) => runtimeOnImportProgress(handler);

/** 生成一次导入任务的关联 ID，避免多标签页/连续导入的事件串扰。 */
export function newImportJobID(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return crypto.randomUUID();
  }
  return `import-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

export const importFile = (req: ImportRequest) => call<ImportOutcomeDTO>(raw.ImportFile(req));
export const exportDatabase = (conn: string, db: string, structure: boolean, data: boolean, maxRows: number) =>
  call<string>(raw.ExportDatabase(conn, db, structure, data, maxRows));
/** 仅在 GUI 模式可用：把导出内容写入用户选择的本地目录。 */
export const saveExportFile = (path: string, content: string) =>
  call<boolean>(raw.SaveExportFile(path, content), false);

// ===== 历史 / 收藏 / 信息 =====
export const info = () => call<AppInfo>(raw.Info(), false);

export const listHistory = (limit = 0) => call<any[]>(raw.ListHistory(limit), false);
export const clearHistory = () => call<boolean>(raw.ClearHistory(), false);
export const listSavedQueries = () => call<any[]>(raw.ListSavedQueries(), false);
export const saveSavedQuery = (q: any) => call<any>(raw.SaveSavedQuery(q), false);
export const deleteSavedQuery = (id: string) => call<boolean>(raw.DeleteSavedQuery(id), false);
export const listSavedFolders = () => call<string[]>(raw.ListSavedFolders(), false);
export const saveSavedFolder = (name: string) => call<string[]>(raw.SaveSavedFolder(name), false);
export const renameSavedFolder = (oldName: string, newName: string) =>
  call<string[]>(raw.RenameSavedFolder(oldName, newName), false);
export const deleteSavedFolder = (name: string) => call<string[]>(raw.DeleteSavedFolder(name), false);
export const listPreferences = () => call<any>(raw.ListPreferences(), false);
export const savePreferences = (p: any) => call<boolean>(raw.SavePreferences(p), false);

// ===== GitHub 登录与同步 =====
export const syncStatus = () => call<SyncStatus>(raw.SyncStatus(), false);
export const syncLoginStart = () => call<LoginSession>(raw.SyncLoginStart(), false);
export const syncLoginPoll = () => call<LoginSession>(raw.SyncLoginPoll(), false);
export const syncLoginCancel = () => call<void>(raw.SyncLoginCancel(), false);
export const syncLogout = () => call<void>(raw.SyncLogout(), false);
export const syncNow = () => call<void>(raw.SyncNow(), false);
/** Go 方法名是 SyncSetGistID（ID 大写）。 */
export const syncSetGistID = (id: string) => call<void>(raw.SyncSetGistID(id), false);
/** 空密码表示关闭加密；密码只保存在本机凭证库，不进入同步载荷。 */
export const syncSetPassword = (password: string) => call<void>(raw.SyncSetPassword(password), false);
/** 控制是否把加密后的连接密码一并同步；连接与收藏始终明文。 */
export const syncSetPasswordSync = (enabled: boolean) => call<void>(raw.SyncSetPasswordSync(enabled), false);
/** 读取本机保存的同步口令明文，供设置页查看。 */
export const syncPassword = () => call<string>(raw.SyncPassword(), false);
/** 声明「本地同步数据已修改」；常规改动由后端在保存配置时自动触发，这里只供特殊场景补发。 */
export const syncNotifyActive = () => call<void>(raw.SyncNotifyActive(), false);
