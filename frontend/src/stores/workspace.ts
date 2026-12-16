import { defineStore } from "pinia";
import { ref, computed, watch } from "vue";
import type {
  Capability,
  ConnectionConfig,
  DatabaseInfo,
  ObjectInfo,
  ObjectRef,
} from "@/types/domain";
import * as api from "@/api/client";
import { useSettings } from "./settings";

export type TabType = "query" | "data" | "structure" | "designer" | "export" | "import" | "redis-keys" | "redis-key" | "mongo-coll" | "es-index";
export type StatusLevel = "info" | "error" | "ok" | "warn";

export interface Tab {
  id: string;
  type: TabType;
  conn: string;
  title: string;
  ref?: ObjectRef;
  sql?: string;
  dirty?: boolean;
  /** 建表/导入/导出页使用的目标库与表。 */
  database?: string;
  table?: string;
  /** designer: create = 新表，alter = 修改已有表；es-index: modify = 修改已有索引的 mapping/settings。 */
  mode?: "create" | "alter" | "modify";
  format?: string;
  /** redis-key：已存在的键默认以只读方式打开，点击「修改」进入编辑态。 */
  readOnly?: boolean;
}

export interface Toast {
  id: number;
  text: string;
  level: StatusLevel;
}

export interface ConfirmState {
  open: boolean;
  mode: "confirm" | "prompt";
  title: string;
  message: string;
  confirmText: string;
  cancelText: string;
  danger: boolean;
  requireText?: string;
  subject?: string;
  inputLabel?: string;
  inputValue: string;
  inputPlaceholder?: string;
  resolve: (v: boolean | string | null) => void;
}

export interface ConfirmOptions {
  title: string;
  message: string;
  confirmText?: string;
  cancelText?: string;
  danger?: boolean;
  requireText?: string;
  subject?: string;
}

export interface PromptOptions {
  title: string;
  message?: string;
  label?: string;
  value?: string;
  placeholder?: string;
  confirmText?: string;
}

interface Layout {
  leftWidth: number;
  rightWidth: number;
  leftCollapsed: boolean;
  rightPanel: "none" | "history" | "favorites";
}

const LAYOUT_KEY = "db-fly.layout.v1";
const METADATA_KEY = "db-fly.metadata.v1";
const defaultLayout: Layout = {
  leftWidth: 272,
  rightWidth: 320,
  leftCollapsed: false,
  rightPanel: "none",
};

function readLayout(): Layout {
  try {
    const raw = localStorage.getItem(LAYOUT_KEY);
    if (raw) return { ...defaultLayout, ...JSON.parse(raw) };
  } catch {
    /* localStorage 不可用时忽略 */
  }
  return { ...defaultLayout };
}

interface MetadataCache {
  dbCache: Record<string, DatabaseInfo[]>;
  objectsCache: Record<string, ObjectInfo[]>;
}

/** 库表元数据只在「打开连接 / 刷新对象」时从后端拉取，其余时间从本地缓存读取。 */
function readMetadata(): MetadataCache {
  try {
    const raw = localStorage.getItem(METADATA_KEY);
    if (raw) {
      const parsed = JSON.parse(raw) as Partial<MetadataCache>;
      return {
        dbCache: parsed.dbCache && typeof parsed.dbCache === "object" ? parsed.dbCache : {},
        objectsCache: parsed.objectsCache && typeof parsed.objectsCache === "object" ? parsed.objectsCache : {},
      };
    }
  } catch {
    /* localStorage 不可用时忽略 */
  }
  return { dbCache: {}, objectsCache: {} };
}

let tabSeq = 0;
let toastSeq = 0;

export const useWorkspace = defineStore("workspace", () => {
  const connections = ref<ConnectionConfig[]>([]);
  // groups 是连接分组的有序列表（顺序即资源管理器展示顺序）。
  // 连接通过 group 字段引用分组名；未引用任何分组的连接直接显示在根层级。
  const groups = ref<string[]>([]);
  const capabilities = ref<Record<string, Capability[]>>({});
  const connStatus = ref<Record<string, "on" | "err" | "">>({});
  // openConns 记录已建立会话（已打开）的连接名，供资源管理器显示可关闭状态。
  const openConns = ref<string[]>([]);
  const activeConn = ref<string>("");
  const activeDb = ref<string>("");
  const treeQuery = ref("");

  const savedMetadata = readMetadata();
  const dbCache = ref<Record<string, DatabaseInfo[]>>(savedMetadata.dbCache);
  const objectsCache = ref<Record<string, ObjectInfo[]>>(savedMetadata.objectsCache);
  const objectsLoading = ref<Record<string, boolean>>({});

  let metadataSaveTimer: number | undefined;
  watch([dbCache, objectsCache], () => {
    if (metadataSaveTimer !== undefined) window.clearTimeout(metadataSaveTimer);
    metadataSaveTimer = window.setTimeout(() => {
      metadataSaveTimer = undefined;
      try {
        localStorage.setItem(
          METADATA_KEY,
          JSON.stringify({ dbCache: dbCache.value, objectsCache: objectsCache.value }),
        );
      } catch {
        /* 超出配额等场景下静默降级为内存缓存 */
      }
    }, 150);
  }, { deep: true });

  const tabs = ref<Tab[]>([]);
  const activeTabId = ref<string>("");

  const status = ref<{ text: string; level: StatusLevel }>({ text: "就绪", level: "info" });
  const toasts = ref<Toast[]>([]);
  // 收藏数据变化计数器，供历史面板收藏成功后通知收藏面板刷新。
  const favoritesRev = ref(0);

  const savedLayout = readLayout();
  const leftWidth = ref(savedLayout.leftWidth);
  const rightWidth = ref(savedLayout.rightWidth);
  const leftCollapsed = ref(savedLayout.leftCollapsed);
  const rightPanel = ref<Layout["rightPanel"]>(savedLayout.rightPanel);

  const activeTab = computed(() => tabs.value.find((t) => t.id === activeTabId.value));
  const capabilitiesOf = computed(() => capabilities.value[activeConn.value] ?? []);

  watch([leftWidth, rightWidth, leftCollapsed, rightPanel], () => {
    try {
      localStorage.setItem(
        LAYOUT_KEY,
        JSON.stringify({
          leftWidth: leftWidth.value,
          rightWidth: rightWidth.value,
          leftCollapsed: leftCollapsed.value,
          rightPanel: rightPanel.value,
        }),
      );
    } catch {
      /* 忽略 */
    }
  });

  function notify(text: string, level: StatusLevel = "info", ms = 4000) {
    const id = ++toastSeq;
    toasts.value.push({ id, text, level });
    if (ms > 0) window.setTimeout(() => dismissToast(id), ms);
  }

  function dismissToast(id: number) {
    const i = toasts.value.findIndex((t) => t.id === id);
    if (i >= 0) toasts.value.splice(i, 1);
  }

  function setStatus(text: string, level: StatusLevel = "info") {
    status.value = { text, level };
    if (level === "error" || level === "warn") notify(text, level, 6000);
    else if (level === "ok") notify(text, "ok", 2200);
  }

  /** 统一的确认对话框，替代原生 confirm。 */
  function confirm(opts: ConfirmOptions): Promise<boolean> {
    // 设置中可关闭危险操作的二次确认（默认开启，保持安全行为）。
    if (opts.danger && !useSettings().state.confirmDangerous) return Promise.resolve(true);
    return new Promise((resolve) => {
      confirmState.value = {
        open: true,
        mode: "confirm",
        title: opts.title,
        message: opts.message,
        confirmText: opts.confirmText ?? "确认",
        cancelText: opts.cancelText ?? "取消",
        danger: opts.danger ?? false,
        requireText: opts.requireText,
        subject: opts.subject,
        inputValue: "",
        resolve: (v) => resolve(v === true),
      };
    });
  }

  /** 统一的输入对话框，替代原生 prompt。取消返回 null。 */
  function promptText(opts: PromptOptions): Promise<string | null> {
    return new Promise((resolve) => {
      confirmState.value = {
        open: true,
        mode: "prompt",
        title: opts.title,
        message: opts.message ?? "",
        confirmText: opts.confirmText ?? "确定",
        cancelText: "取消",
        danger: false,
        inputLabel: opts.label,
        inputValue: opts.value ?? "",
        inputPlaceholder: opts.placeholder,
        resolve: (v) => resolve(typeof v === "string" ? v : null),
      };
    });
  }

  const confirmState = ref<ConfirmState>({
    open: false,
    mode: "confirm",
    title: "",
    message: "",
    confirmText: "确认",
    cancelText: "取消",
    danger: false,
    inputValue: "",
    resolve: () => undefined,
  });

  function resolveConfirm(value: boolean | string | null) {
    confirmState.value.resolve(value);
    confirmState.value.open = false;
  }

  async function loadConnections() {
    // 分组与连接一次拉取：树形视图与连接对话框共用同一份分组列表，
    // 避免"对话框里没有最新分组"的错位。
    const [conns, grps] = await Promise.all([
      api.listConnections(),
      api.listConnectionGroups().catch(() => [] as string[]),
    ]);
    connections.value = conns;
    groups.value = grps;
    // 只清理已不存在连接的元数据；不以连接列表变化为由刷新或清空仍在用的缓存。
    const live = new Set(conns.map((c) => c.name));
    for (const name of Object.keys(dbCache.value)) {
      if (!live.has(name)) delete dbCache.value[name];
    }
    for (const key of Object.keys(objectsCache.value)) {
      if (!live.has(key.split("|")[0])) delete objectsCache.value[key];
    }
    if (!connections.value.find((c) => c.name === activeConn.value)) {
      activeConn.value = connections.value[0]?.name ?? "";
    }
    for (const c of connections.value) {
      if (!capabilities.value[c.name]) {
        try {
          capabilities.value[c.name] = await api.connectionCapabilities(c.name);
        } catch {
          capabilities.value[c.name] = [];
        }
      }
    }
  }

  /** 属于指定分组的连接（按配置顺序）。 */
  function connsOf(group: string): ConnectionConfig[] {
    return connections.value.filter((c) => (c.group ?? "") === group);
  }

  /** 未分组连接：直接显示在根层级，不套"未分组"节点。 */
  const ungroupedConns = computed(() =>
    connections.value.filter((c) => !c.group || !groups.value.includes(c.group)),
  );

  async function createGroup(name: string) {
    groups.value = await api.saveConnectionGroup(name);
    return groups.value;
  }

  /** 重命名分组：后端会同步迁移组内连接的引用，因此需要重载连接。 */
  async function renameGroup(oldName: string, newName: string) {
    groups.value = await api.renameConnectionGroup(oldName, newName);
    await loadConnections();
    return groups.value;
  }

  /** 删除分组：组内连接回落为未分组（连接本身保留）。 */
  async function deleteGroup(name: string) {
    groups.value = await api.deleteConnectionGroup(name);
    await loadConnections();
    return groups.value;
  }

  /** 调整分组顺序：delta<0 上移，delta>0 下移。 */
  async function moveGroup(name: string, delta: number) {
    groups.value = await api.moveConnectionGroup(name, delta);
    return groups.value;
  }

  /** 把连接移入分组；group 为空表示移出分组。局部更新连接，避免整表重载抖动树状态。 */
  async function moveConnToGroup(connName: string, group: string) {
    await api.setConnectionGroup(connName, group);
    const target = connections.value.find((c) => c.name === connName);
    if (target) target.group = group || undefined;
  }

  async function loadOpenConns() {
    try {
      openConns.value = await api.openConnections();
    } catch {
      openConns.value = [];
    }
  }

  // 后端在查询 / 浏览 / 导入导出等调用中懒建立会话；api 层在这些调用成功后
  // 触发此钩子。节流合并同一批调用，避免频繁拉取，同时保证资源管理器绿点及时更新。
  let openConnsRefreshTimer: number | undefined;
  api.setSessionTouchHook(() => {
    if (openConnsRefreshTimer !== undefined) return;
    openConnsRefreshTimer = window.setTimeout(() => {
      openConnsRefreshTimer = undefined;
      void loadOpenConns();
    }, 250);
  });

  function hasCap(conn: string, cap: Capability): boolean {
    return (capabilities.value[conn] ?? []).includes(cap);
  }

  /** 只读取本地缓存，不访问后端。搜索、补全、导入导出等场景均走这里。 */
  async function loadDatabases(conn: string): Promise<DatabaseInfo[]> {
    return dbCache.value[conn] ?? [];
  }

  /** 只读取本地缓存，不访问后端。 */
  async function loadObjects(conn: string, database: string, schema = ""): Promise<ObjectInfo[]> {
    return objectsCache.value[cacheKey(conn, database, schema)] ?? [];
  }

  function cacheKey(conn: string, database: string, schema = "") {
    return `${conn}|${database}|${schema}`;
  }

  /** 从后端拉取单个库的对象元数据并覆盖缓存；失败时保留旧缓存，避免树上的数据消失。 */
  async function refreshObjects(conn: string, database: string, schema = ""): Promise<ObjectInfo[]> {
    const key = cacheKey(conn, database, schema);
    objectsLoading.value[key] = true;
    try {
      const objs = await api.listObjects(conn, database, schema);
      objectsCache.value[key] = objs;
      connStatus.value[conn] = "on";
      return objs;
    } catch (e) {
      connStatus.value[conn] = "err";
      throw e;
    } finally {
      objectsLoading.value[key] = false;
    }
  }

  /** 打开连接后后台补齐各库对象数量；限制库数与并发，避免元数据风暴。 */
  async function refreshConnectionObjects(conn: string, dbs: DatabaseInfo[]) {
    const kind = connections.value.find((c) => c.name === conn)?.kind;
    if (kind === "redis") return; // Redis 的键不在树中加载，避免 SCAN 海量键。
    const targets = dbs.filter((d) => !d.system).slice(0, 40);
    for (let i = 0; i < targets.length; i += 4) {
      await Promise.all(
        targets.slice(i, i + 4).map((d) => refreshObjects(conn, d.name).catch(() => undefined)),
      );
    }
  }

  /**
   * 打开连接：建立会话并获取该连接的库元数据，在后台补齐各库对象元数据。
   * 这是除「刷新对象 / 刷新库表元数据」之外唯一允许更新元数据的入口。
   * 资源管理器仅在首次打开（会话未建立 / 无缓存）时调用；折叠再展开只读缓存。
   */
  async function openConnection(conn: string): Promise<DatabaseInfo[]> {
    const dbs = await api.listDatabases(conn);
    dbCache.value[conn] = dbs;
    connStatus.value[conn] = "on";
    void refreshConnectionObjects(conn, dbs);
    return dbs;
  }

  /** 手动刷新整个连接的库表元数据，等待对象补齐后再返回。 */
  async function refreshConnection(conn: string): Promise<DatabaseInfo[]> {
    const dbs = await api.listDatabases(conn);
    dbCache.value[conn] = dbs;
    connStatus.value[conn] = "on";
    await refreshConnectionObjects(conn, dbs);
    return dbs;
  }

  /** 删除连接时同步清理其缓存；其余情况（含同步、保存、DDL）都不清理元数据。 */
  function removeConnectionCache(conn: string) {
    delete dbCache.value[conn];
    for (const k of Object.keys(objectsCache.value)) {
      if (k === conn || k.startsWith(`${conn}|`)) delete objectsCache.value[k];
    }
  }

  function activate(conn: string) {
    activeConn.value = conn;
  }

  /**
   * 新建查询页签。database 非空时在查询页里预先选中该库（库节点右键 / 悬停「执行查询」），
   * 标题优先用库名，与导出 / 导入页签的命名规则一致。
   */
  function openQueryTab(conn: string, database = "") {
    const id = `q${++tabSeq}`;
    const db = database.trim();
    tabs.value.push({
      id,
      type: "query",
      conn,
      database: db || undefined,
      title: `查询 · ${db || conn}`,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    if (db) activeDb.value = db;
  }

  function openSQLTab(conn: string, sql: string, title?: string) {
    const id = `q${++tabSeq}`;
    tabs.value.push({ id, type: "query", conn, title: title ?? `查询 · ${conn}`, sql });
    activeTabId.value = id;
    activeConn.value = conn;
  }

  /** 同一对象的同名页签复用，避免重复打开。 */
  function findTab(type: TabType, conn: string, ref: ObjectRef) {
    return tabs.value.find(
      (t) =>
        t.type === type &&
        t.conn === conn &&
        t.ref?.database === ref.database &&
        t.ref?.name === ref.name &&
        (t.ref?.schema ?? "") === (ref.schema ?? ""),
    );
  }

  function openDataTab(conn: string, ref: ObjectRef) {
    const existing = findTab("data", conn, ref);
    if (existing) {
      activeTabId.value = existing.id;
      activeConn.value = conn;
      return;
    }
    const id = `d${++tabSeq}`;
    tabs.value.push({ id, type: "data", conn, ref, title: `数据 · ${ref.name}` });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = ref.database;
  }

  /** Redis 键搜索页：默认不加载全部 key，由用户在页内按模式检索（SCAN MATCH）。 */
  function openRedisKeysTab(conn: string, database: string) {
    const existing = tabs.value.find(
      (t) => t.type === "redis-keys" && t.conn === conn && t.database === database,
    );
    if (existing) {
      activeTabId.value = existing.id;
      activeConn.value = conn;
      return;
    }
    const id = `k${++tabSeq}`;
    tabs.value.push({
      id,
      type: "redis-keys",
      conn,
      database,
      ref: { database, name: "" },
      title: `键 · ${database}`,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  /** Redis 键编辑器页签：双击 key 或「新建键」打开；key 为空表示新建。 */
  // readOnly 仅对「已存在的键」生效：默认以只读（浏览）方式打开，点击「修改」进入编辑态。
  // 新建键（key 为空）始终为可编辑的创建态。
  function openRedisKeyTab(conn: string, database: string, key: string, readOnly = true) {
    if (key) {
      const existing = tabs.value.find(
        (t) =>
          t.type === "redis-key" &&
          t.conn === conn &&
          t.database === database &&
          (t.ref?.name ?? "") === key,
      );
      if (existing) {
        activeTabId.value = existing.id;
        activeConn.value = conn;
        return;
      }
    }
    const id = `rk${++tabSeq}`;
    const isCreate = !key;
    tabs.value.push({
      id,
      type: "redis-key",
      conn,
      database,
      ref: { database, name: key },
      title: key ? `键 · ${key}` : `新建键 · ${database}`,
      readOnly: isCreate ? false : readOnly,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  /** Redis「新建数据库」：把指定逻辑库下标加入树并显示，便于浏览尚未出现在 keyspace 的空库。 */
  async function createRedisDb(conn: string, dbName: string) {
    const list = dbCache.value[conn] ?? [];
    if (!list.some((d) => d.name === dbName)) {
      dbCache.value[conn] = [...list, { name: dbName } as DatabaseInfo];
    }
    try {
      await refreshObjects(conn, dbName);
    } catch {
      /* 空库或越界下标，忽略 */
    }
  }

  /** Mongo 集合编辑器页签：name 为空表示新建集合；非空表示查看/修改集合结构（校验器/索引）。 */
  function openMongoCollectionTab(conn: string, database: string, name: string) {
    if (name) {
      const existing = tabs.value.find(
        (t) =>
          t.type === "mongo-coll" &&
          t.conn === conn &&
          t.database === database &&
          (t.ref?.name ?? "") === name,
      );
      if (existing) {
        activeTabId.value = existing.id;
        activeConn.value = conn;
        return;
      }
    }
    const id = `mc${++tabSeq}`;
    tabs.value.push({
      id,
      type: "mongo-coll",
      conn,
      database,
      ref: { database, name },
      title: name ? `集合 · ${name}` : `新建集合 · ${database}`,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  /** ES 索引设计器页签：
   *  - name 为空：新建索引；
   *  - name 非空、mode 缺省：查看已有索引的 mapping/settings（只读 PUT 脚本）；
   *  - name 非空、mode="modify"：修改已有索引的 mapping/settings。 */
  function openESIndexTab(conn: string, database: string, name = "", mode?: "modify") {
    if (name) {
      const existing = tabs.value.find(
        (t) =>
          t.type === "es-index" &&
          t.conn === conn &&
          t.database === database &&
          (t.ref?.name ?? "") === name &&
          (t.mode ?? "") === (mode ?? ""),
      );
      if (existing) {
        activeTabId.value = existing.id;
        return;
      }
    }
    const id = `ei${++tabSeq}`;
    const title = !name
      ? `新建索引 · ${database}`
      : mode === "modify"
        ? `修改 Mapping · ${name}`
        : `索引 · ${name}`;
    tabs.value.push({
      id,
      type: "es-index",
      conn,
      database,
      ref: { database, name },
      mode,
      title,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  function openStructureTab(conn: string, ref: ObjectRef) {
    const existing = findTab("structure", conn, ref);
    if (existing) {
      activeTabId.value = existing.id;
      activeConn.value = conn;
      return;
    }
    const id = `s${++tabSeq}`;
    tabs.value.push({ id, type: "structure", conn, ref, title: `结构 · ${ref.name}` });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = ref.database;
  }

  /** 新建表 / 修改表结构：以页签形式打开设计器，不再使用弹窗。 */
  function openDesignerTab(conn: string, database: string, ref?: ObjectRef) {
    const mode: Tab["mode"] = ref ? "alter" : "create";
    if (ref) {
      const existing = tabs.value.find(
        (t) =>
          t.type === "designer" &&
          t.conn === conn &&
          t.mode === "alter" &&
          t.ref?.database === ref.database &&
          t.ref?.name === ref.name,
      );
      if (existing) {
        activeTabId.value = existing.id;
        return;
      }
    }
    const id = `n${++tabSeq}`;
    tabs.value.push({
      id,
      type: "designer",
      conn,
      database,
      table: ref?.name ?? "",
      ref,
      mode,
      title: ref ? `设计 · ${ref.name}` : `新建表 · ${database || conn}`,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  /** 导出向导页签：同一连接 + 库 + 表只保留一个。 */
  function openExportTab(conn: string, database: string, table = "") {
    const existing = tabs.value.find(
      (t) => t.type === "export" && t.conn === conn && t.database === database && t.table === table,
    );
    if (existing) {
      activeTabId.value = existing.id;
      return;
    }
    const id = `x${++tabSeq}`;
    tabs.value.push({
      id,
      type: "export",
      conn,
      database,
      table,
      title: table ? `导出 · ${table}` : `导出 · ${database || conn}`,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  /** 导入引导页签。 */
  function openImportTab(conn: string, database: string, table = "", format = "sql") {
    const existing = tabs.value.find(
      (t) => t.type === "import" && t.conn === conn && t.database === database && t.table === table,
    );
    if (existing) {
      activeTabId.value = existing.id;
      return;
    }
    const id = `i${++tabSeq}`;
    tabs.value.push({
      id,
      type: "import",
      conn,
      database,
      table,
      format,
      title: table ? `导入 · ${table}` : `导入 · ${database || conn}`,
    });
    activeTabId.value = id;
    activeConn.value = conn;
    activeDb.value = database;
  }

  function renameTab(id: string, title: string) {
    const t = tabs.value.find((x) => x.id === id);
    if (t) t.title = title;
  }

  function renameObjectTabs(conn: string, ref: ObjectRef, newName: string) {
    for (const t of tabs.value) {
      if (t.conn === conn && t.ref?.database === ref.database && t.ref.name === ref.name) {
        t.ref = { ...t.ref, name: newName };
        t.title = t.title.replace(ref.name, newName);
      }
    }
  }

  /** 关闭页签前若仍有未应用的修改，弹窗确认以避免误操作丢失更改。 */
  async function closeTab(id: string) {
    const t = tabs.value.find((x) => x.id === id);
    if (!t) return;
    if (t.dirty) {
      const ok = await confirm({
        title: "关闭页签",
        message: `「${t.title}」存在未应用的修改，关闭后将丢弃这些更改。`,
        confirmText: "关闭并丢弃",
        danger: true,
      });
      if (!ok) return;
    }
    const idx = tabs.value.findIndex((x) => x.id === id);
    if (idx >= 0) {
      tabs.value.splice(idx, 1);
      if (activeTabId.value === id) {
        activeTabId.value = tabs.value[Math.max(0, idx - 1)]?.id ?? "";
      }
    }
  }

  async function closeOtherTabs(id: string) {
    const others = tabs.value.filter((t) => t.id !== id);
    if (others.some((t) => t.dirty)) {
      const ok = await confirm({
        title: "关闭其他页签",
        message: "其中存在未应用的修改，关闭后将丢弃这些更改。",
        confirmText: "关闭并丢弃",
        danger: true,
      });
      if (!ok) return;
    }
    tabs.value = tabs.value.filter((t) => t.id === id);
    activeTabId.value = id;
  }

  async function closeAllTabs() {
    if (tabs.value.some((t) => t.dirty)) {
      const ok = await confirm({
        title: "关闭全部页签",
        message: "其中存在未应用的修改，关闭后将丢弃这些更改。",
        confirmText: "关闭并丢弃",
        danger: true,
      });
      if (!ok) return;
    }
    tabs.value = [];
    activeTabId.value = "";
  }

  function togglePanel(which: "history" | "favorites") {
    rightPanel.value = rightPanel.value === which ? "none" : which;
  }

  return {
    connections,
    groups,
    connsOf,
    ungroupedConns,
    createGroup,
    renameGroup,
    deleteGroup,
    moveGroup,
    moveConnToGroup,
    capabilities,
    capabilitiesOf,
    connStatus,
    openConns,
    loadOpenConns,
    activeConn,
    activeDb,
    treeQuery,
    dbCache,
    objectsCache,
    objectsLoading,
    tabs,
    activeTabId,
    activeTab,
    status,
    toasts,
    favoritesRev,
    confirmState,
    leftWidth,
    rightWidth,
    leftCollapsed,
    rightPanel,
    setStatus,
    notify,
    dismissToast,
    confirm,
    promptText,
    resolveConfirm,
    loadConnections,
    hasCap,
    loadDatabases,
    loadObjects,
    openConnection,
    refreshConnection,
    refreshObjects,
    removeConnectionCache,
    cacheKey,
    activate,
    openQueryTab,
    openSQLTab,
    openDataTab,
    openStructureTab,
    openRedisKeysTab,
    openRedisKeyTab,
    createRedisDb,
    openMongoCollectionTab,
    openESIndexTab,
    openDesignerTab,
    openExportTab,
    openImportTab,
    renameTab,
    renameObjectTabs,
    closeTab,
    closeOtherTabs,
    closeAllTabs,
    togglePanel,
  };
});
