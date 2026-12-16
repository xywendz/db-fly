<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from "vue";
import { useWorkspace } from "@/stores/workspace";
import * as api from "@/api/client";
import type { ColumnSpec, ConnectionConfig, ObjectInfo, Script } from "@/types/domain";
import type { MenuItem } from "@/types/ui";
import Icon from "./ui/Icon.vue";
import EmptyState from "./ui/EmptyState.vue";
import ContextMenu from "./ui/ContextMenu.vue";

const store = useWorkspace();
const emit = defineEmits<{
  // group 非空表示「在该分组内新建连接」，仅对新建生效（编辑时忽略）。
  (e: "edit-conn", c: ConnectionConfig | null, group?: string): void;
}>();

// 连接 / 库的展开状态属于表现层偏好，与元数据一并持久化：
// 重启后树保持原样，用户看到的是上次打开连接时保存的库表数据。
const NODE_OPEN_KEY = "db-fly.tree.nodes.v1";
function readNodeOpen(): { conns: Record<string, boolean>; dbs: Record<string, boolean> } {
  try {
    const raw = localStorage.getItem(NODE_OPEN_KEY);
    if (raw) {
      const parsed = JSON.parse(raw) as Partial<{ conns: Record<string, boolean>; dbs: Record<string, boolean> }>;
      return {
        conns: parsed.conns && typeof parsed.conns === "object" ? parsed.conns : {},
        dbs: parsed.dbs && typeof parsed.dbs === "object" ? parsed.dbs : {},
      };
    }
  } catch {
    /* localStorage 不可用时忽略 */
  }
  return { conns: {}, dbs: {} };
}
const savedNodeOpen = readNodeOpen();
const expandedConns = ref<Record<string, boolean>>(savedNodeOpen.conns);
const expandedDbs = ref<Record<string, boolean>>(savedNodeOpen.dbs);
watch([expandedConns, expandedDbs], () => {
  try {
    localStorage.setItem(
      NODE_OPEN_KEY,
      JSON.stringify({ conns: expandedConns.value, dbs: expandedDbs.value }),
    );
  } catch {
    /* 忽略 */
  }
}, { deep: true });

const menu = ref({ open: false, x: 0, y: 0, items: [] as MenuItem[] });
const loadingConns = ref<Record<string, boolean>>({});
// 当前选中的树节点标识：连接 c:name / 库 d:conn|db / 对象 o:conn|db|name。
// 单击与右键都会更新它，保证「选中资源」高亮在右键菜单出现时不会消失。
const selectedKey = ref("");

const q = computed(() => store.treeQuery.trim().toLowerCase());

// 数据库节点右侧的「表名过滤」：每个库独立一个模糊过滤词，
// 与顶部全局搜索叠加生效，仅过滤该库下的对象（表 / 集合 / 索引）。
const dbFilters = ref<Record<string, string>>({});
const activeFilterKey = ref("");
function filterKey(conn: string, db: string) { return `${conn}|${db}`; }
function dbFilter(conn: string, db: string) { return (dbFilters.value[filterKey(conn, db)] || "").trim(); }
function hasDbFilter(conn: string, db: string) { return !!dbFilter(conn, db); }
function objectLabel(conn: string) {
  const k = connKind(conn);
  if (k === "mongodb") return "集合";
  if (k === "elasticsearch") return "索引";
  return "表";
}
const filterInputs: Record<string, HTMLInputElement> = {};
function bindFilterInput(key: string, el: unknown) {
  if (el) filterInputs[key] = el as HTMLInputElement;
  else delete filterInputs[key];
}

/** 模糊匹配：忽略大小写；空格分隔的多个关键词按 AND 组合；连续子串或顺序子序列均命中。 */
function fuzzyMatch(name: string, pattern: string): boolean {
  const n = name.toLowerCase();
  return pattern
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean)
    .every((term) => {
      if (n.includes(term)) return true;
      let i = 0;
      for (const ch of n) {
        if (ch === term[i]) i += 1;
        if (i === term.length) return true;
      }
      return false;
    });
}

async function toggleDbFilter(conn: string, db: string) {
  const key = filterKey(conn, db);
  if (activeFilterKey.value === key) {
    activeFilterKey.value = "";
    dbFilters.value[key] = "";
    return;
  }
  activeFilterKey.value = key;
  expandedDbs.value[key] = true;
  // Redis 的键不在树中加载，仅关系型 / 文档型 / ES 需要补齐对象缓存。
  if (connKind(conn) !== "redis" && !(store.objectsCache[store.cacheKey(conn, db)] || []).length) {
    try { await store.loadObjects(conn, db); } catch { /* 单库不可用不阻断过滤输入 */ }
  }
  await nextTick();
  filterInputs[key]?.focus();
}
function setDbFilter(conn: string, db: string, value: string) {
  dbFilters.value[filterKey(conn, db)] = value;
}
function clearDbFilter(conn: string, db: string) {
  dbFilters.value[filterKey(conn, db)] = "";
}

onMounted(() => {
  store.loadConnections().catch((e: any) => store.setStatus(e?.message ?? "加载连接失败", "error"));
  store.loadOpenConns().catch(() => {});
});

// 搜索只过滤已持久化的元数据，不触发后端请求；过滤逻辑见下方 visible* 方法。

function connOpen(name: string) {
  return q.value ? true : !!expandedConns.value[name];
}
function dbOpen(conn: string, db: string) {
  const filtered = hasDbFilter(conn, db) || activeFilterKey.value === filterKey(conn, db);
  if (!q.value) return filtered || !!expandedDbs.value[`${conn}|${db}`];
  return filtered || !!store.objectsCache[store.cacheKey(conn, db)];
}
function visibleConns() {
  if (!q.value) return store.connections;
  return store.connections.filter(
    (c) =>
      c.name.toLowerCase().includes(q.value) ||
      c.kind.includes(q.value) ||
      (store.dbCache[c.name] || []).some((d) => d.name.toLowerCase().includes(q.value)),
  );
}
function visibleDbs(conn: string) {
  const dbs = store.dbCache[conn] || [];
  if (!q.value) return dbs;
  return dbs.filter(
    (d) => d.name.toLowerCase().includes(q.value) || hasMatchingObject(conn, d.name),
  );
}
function hasMatchingObject(conn: string, db: string) {
  if (!q.value) return false;
  return (store.objectsCache[store.cacheKey(conn, db)] || []).some((o) =>
    o.name.toLowerCase().includes(q.value),
  );
}
function visibleObjs(conn: string, db: string): ObjectInfo[] {
  const objs = store.objectsCache[store.cacheKey(conn, db)] || [];
  let list = q.value ? objs.filter((o) => o.name.toLowerCase().includes(q.value)) : objs;
  const filter = dbFilter(conn, db);
  if (filter) list = list.filter((o) => fuzzyMatch(o.name, filter));
  return list;
}

/** 数据库节点显示的对象数量；缓存未加载时返回 null。 */
function objectCount(conn: string, db: string): number | null {
  const cached = store.objectsCache[store.cacheKey(conn, db)];
  return cached ? cached.length : null;
}

// ===== 连接分组 =====

// 分组折叠状态属于纯表现层偏好：存 localStorage，不写入 config.json（GUI/CLI 共享配置不应被 UI 状态污染）。
const GROUP_OPEN_KEY = "db-fly.tree.groups.v1";
const expandedGroups = ref<Record<string, boolean>>(readGroupOpen());

function readGroupOpen(): Record<string, boolean> {
  try {
    const raw = localStorage.getItem(GROUP_OPEN_KEY);
    if (raw) return JSON.parse(raw) as Record<string, boolean>;
  } catch {
    /* localStorage 不可用时忽略 */
  }
  return {};
}

function persistGroupOpen() {
  try {
    localStorage.setItem(GROUP_OPEN_KEY, JSON.stringify(expandedGroups.value));
  } catch {
    /* 忽略 */
  }
}

/** 分组默认展开；搜索时强制展开，保证命中的连接可见。 */
function groupOpen(name: string) {
  return q.value ? true : expandedGroups.value[name] !== false;
}

function toggleGroup(name: string) {
  selectedKey.value = `g:${name}`;
  expandedGroups.value[name] = !groupOpen(name);
  persistGroupOpen();
}

/**
 * 树行：分组标题 / 空分组占位 / 连接三种形态。
 * 连接与分组是平级节点：分组只是一个可折叠的组织单元，未分组的连接直接排在同一层，
 * 不额外套「未分组」标题（多一层标题反而会把平级关系画成父子关系）。
 * inGroup 决定连接是否缩进在分组内，lastInGroup 用于收束分组引导线。
 */
type TreeRowKind = "group" | "group-empty" | "conn";

interface TreeRow {
  kind: TreeRowKind;
  key: string;
  group?: string;
  conn?: ConnectionConfig;
  /** 分组标题右侧的连接数。 */
  count?: number;
  inGroup?: boolean;
  lastInGroup?: boolean;
}

/**
 * 把「分组 → 组内连接」与根层级连接摊平为一个有序行列表。
 * 单模板同时渲染分组行与连接行，避免连接子树（库/对象）在分组内外维护两份副本。
 * 分组先排，未分组连接紧随其后，全部落在根层级（与分组平级）。
 */
const rows = computed<TreeRow[]>(() => {
  const out: TreeRow[] = [];
  if (q.value) {
    // 搜索时忽略分组层级：命中的连接扁平展示（与"搜索即全展开"的既有行为一致）。
    for (const c of visibleConns()) out.push({ kind: "conn", key: `c:${c.name}`, conn: c });
    return out;
  }
  for (const g of store.groups) {
    const conns = store.connsOf(g);
    out.push({ kind: "group", key: `g:${g}`, group: g, count: conns.length });
    if (!groupOpen(g)) continue;
    // 空分组给一条虚线占位，否则折叠态与空态看起来完全一样。
    if (!conns.length) {
      out.push({ kind: "group-empty", key: `ge:${g}`, group: g });
      continue;
    }
    conns.forEach((c, i) =>
      out.push({
        kind: "conn",
        key: `c:${c.name}`,
        conn: c,
        inGroup: true,
        lastInGroup: i === conns.length - 1,
      }),
    );
  }
  for (const c of store.ungroupedConns) out.push({ kind: "conn", key: `c:${c.name}`, conn: c });
  return out;
});

async function promptNewGroup() {
  const name = await store.promptText({
    title: "新建分组",
    message: "分组只影响资源管理器的展示顺序，不会影响连接本身；未分组的连接直接显示在根层级。",
    label: "分组名称",
    confirmText: "创建",
  });
  if (!name) return;
  try {
    await store.createGroup(name);
    expandedGroups.value[name.trim()] = true;
    persistGroupOpen();
    store.notify(`已创建分组 ${name.trim()}`, "ok", 2200);
  } catch (e: any) {
    store.setStatus(e?.message ?? "创建分组失败", "error");
  }
}

async function renameGroup(name: string) {
  const next = await store.promptText({
    title: `重命名分组 ${name}`,
    message: "组内连接会跟随迁移到新名称，连接本身不受影响。",
    label: "新名称",
    value: name,
    confirmText: "重命名",
  });
  if (!next || next.trim() === name) return;
  try {
    await store.renameGroup(name, next.trim());
    store.setStatus(`分组已重命名为 ${next.trim()}`, "ok");
  } catch (e: any) {
    store.setStatus(e?.message ?? "重命名分组失败", "error");
  }
}

async function removeGroup(name: string) {
  const count = store.connsOf(name).length;
  const ok = await store.confirm({
    title: "删除分组",
    message: count
      ? `分组「${name}」中的 ${count} 个连接不会被删除，将回到根层级直接显示。`
      : `分组「${name}」为空，删除后可从"新建分组"重新创建。`,
    confirmText: "删除分组",
    danger: true,
  });
  if (!ok) return;
  try {
    await store.deleteGroup(name);
    store.setStatus(`已删除分组 ${name}`, "ok");
  } catch (e: any) {
    store.setStatus(e?.message ?? "删除分组失败", "error");
  }
}

async function moveGroupOrder(name: string, delta: number) {
  try {
    await store.moveGroup(name, delta);
  } catch (e: any) {
    store.setStatus(e?.message ?? "调整分组顺序失败", "error");
  }
}

/** 把连接移入分组；group 为空表示移出分组（回到根层级）。 */
async function moveConn(c: ConnectionConfig, group: string) {
  if ((c.group ?? "") === group) return;
  try {
    await store.moveConnToGroup(c.name, group);
    if (group) {
      // 移入后展开目标分组，让用户立刻看到连接落位。
      expandedGroups.value[group] = true;
      persistGroupOpen();
    }
    store.notify(group ? `已将 ${c.name} 移入分组 ${group}` : `已将 ${c.name} 移出分组`, "ok", 2200);
  } catch (e: any) {
    store.setStatus(e?.message ?? "移动连接失败", "error");
  }
}

// ---- 拖放：连接拖到分组节点即移入，拖到树空白区即移出分组 ----
const draggingConn = ref("");
const dropGroup = ref("");

function onConnDragStart(e: DragEvent, c: ConnectionConfig) {
  draggingConn.value = c.name;
  if (e.dataTransfer) {
    e.dataTransfer.effectAllowed = "move";
    e.dataTransfer.setData("text/plain", c.name);
  }
}
function onDragEnd() {
  draggingConn.value = "";
  dropGroup.value = "";
}
function onRootDragOver() {
  if (!draggingConn.value) return;
  // 空白区是"移出分组"的落点，因此不显示任何分组高亮。
  dropGroup.value = "";
}
function onGroupDragOver(e: DragEvent, group: string) {
  if (!draggingConn.value) return;
  e.preventDefault();
  if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
  dropGroup.value = group;
}
function onGroupDrop(e: DragEvent, group: string) {
  const name = draggingConn.value || e.dataTransfer?.getData("text/plain") || "";
  dropGroup.value = "";
  draggingConn.value = "";
  const c = store.connections.find((x) => x.name === name);
  if (c) void moveConn(c, group);
}
function onRootDrop(e: DragEvent) {
  const name = draggingConn.value || e.dataTransfer?.getData("text/plain") || "";
  dropGroup.value = "";
  draggingConn.value = "";
  // 只有"落在树空白区"才表示移出分组；落在某个节点（如另一条连接）上不改变分组。
  const el = e.target as HTMLElement | null;
  if (el?.closest?.(".tree-node")) return;
  const c = store.connections.find((x) => x.name === name);
  if (c) void moveConn(c, "");
}

/** 分组右键菜单：与连接/库菜单保持同一分组顺序（新建 → 管理 → 危险）。 */
function menuGroup(e: MouseEvent, name: string) {
  selectedKey.value = `g:${name}`;
  const idx = store.groups.indexOf(name);
  const first = store.connsOf(name)[0]?.name;
  const items: MenuItem[] = [];

  appendMenuGroup(items, [
    { label: "在此分组新建连接", icon: "plus", action: () => emit("edit-conn", null, name) },
    {
      label: "新建查询",
      icon: "terminal",
      disabled: !first,
      action: () => first && store.openQueryTab(first),
    },
  ]);

  appendMenuGroup(items, [
    { label: "重命名分组", icon: "edit", action: () => renameGroup(name) },
    { label: "上移", icon: "arrow-up", disabled: idx <= 0, action: () => moveGroupOrder(name, -1) },
    {
      label: "下移",
      icon: "arrow-down",
      disabled: idx < 0 || idx >= store.groups.length - 1,
      action: () => moveGroupOrder(name, 1),
    },
  ]);

  appendMenuGroup(items, [
    { label: "删除分组", icon: "trash", danger: true, action: () => removeGroup(name) },
  ]);

  appendMenuGroup(items, [{ label: "复制名称", icon: "copy", action: () => copyName(name) }]);
  openMenu(e, items);
}

async function toggleConn(c: ConnectionConfig) {
  selectedKey.value = `c:${c.name}`;
  if (q.value) return;
  const open = !expandedConns.value[c.name];
  expandedConns.value[c.name] = open;
  store.activate(c.name);
  if (!open) return;
  // 只有首次打开连接（建立会话 / 尚无元数据缓存）才拉取库表元数据。
  // 连接已打开且缓存就绪时，折叠再展开只读本地缓存，不再重复请求后端刷新元数据。
  const sessionOpened = store.openConns.includes(c.name);
  const metadataCached = c.name in store.dbCache;
  if (sessionOpened && metadataCached) return;
  loadingConns.value[c.name] = true;
  try {
    await store.openConnection(c.name);
  } catch (e: any) {
    store.setStatus(e?.message ?? "加载数据库失败", "error");
  } finally {
    loadingConns.value[c.name] = false;
    store.loadOpenConns().catch(() => {});
  }
}

async function toggleDb(conn: string, db: string) {
  selectedKey.value = `d:${conn}|${db}`;
  const key = `${conn}|${db}`;
  if (q.value) return;
  const open = !expandedDbs.value[key];
  expandedDbs.value[key] = open;
  store.activeDb = db;
  if (!open) return;
  // Redis 的键可能上千万，不在树中展开加载（避免阻塞服务端），改由键搜索页浏览。
  if (connKind(conn) === "redis") return;
  try {
    await store.loadObjects(conn, db);
  } catch (e: any) {
    store.setStatus(e?.message ?? "加载对象失败", "error");
  }
}

// 双击数据库：Redis 打开键搜索页；其它类型沿用展开行为。
function onDbDblClick(conn: string, db: string) {
  if (connKind(conn) === "redis") {
    store.openRedisKeysTab(conn, db);
    return;
  }
  toggleDb(conn, db);
}

function collapseAll() {
  expandedConns.value = {};
  expandedDbs.value = {};
  // 「全部折叠」同时折叠分组，避免只折叠连接而分组仍然铺开。
  const next: Record<string, boolean> = {};
  for (const g of store.groups) next[g] = false;
  expandedGroups.value = next;
  persistGroupOpen();
}
async function refreshAll() {
  // 连接列表与元数据解耦：库表元数据只在打开连接或刷新对象时更新。
  await store.loadConnections();
  store.setStatus("连接列表已刷新", "ok");
}
async function refreshConn(name: string) {
  try {
    await store.refreshConnection(name);
    store.setStatus(`已刷新 ${name} 的库表元数据`, "ok");
  } catch (e: any) {
    store.setStatus(e?.message ?? "刷新失败", "error");
  }
  store.loadOpenConns().catch(() => {});
}
async function refreshObjects(conn: string, db: string) {
  try {
    await store.refreshObjects(conn, db);
    store.setStatus(`已刷新 ${db} 的对象`, "ok");
  } catch (e: any) {
    store.setStatus(e?.message ?? "刷新失败", "error");
  }
}

function firstDb(conn: string) {
  return (store.dbCache[conn] || [])[0]?.name ?? store.activeDb;
}
function objRef(db: string, name: string) {
  return { database: db, name };
}

async function testConn(c: ConnectionConfig) {
  store.setStatus(`正在测试 ${c.name} …`);
  try {
    const info = await api.testSavedConnection(c.name);
    store.connStatus[c.name] = "on";
    store.setStatus(`${c.name} 连接正常 · ${info.kind} ${info.version}`, "ok");
  } catch (e: any) {
    store.connStatus[c.name] = "err";
    store.setStatus(`${c.name} 连接失败：${e?.message ?? e}`, "error");
  }
}

async function removeConn(c: ConnectionConfig) {
  const ok = await store.confirm({
    title: "删除连接",
    message: `将永久删除连接「${c.name}」及其保存的凭证。此操作不可撤销。`,
    danger: true,
    confirmText: "删除",
  });
  if (!ok) return;
  try {
    await api.removeConnection(c.name);
    for (const t of store.tabs.filter((x) => x.conn === c.name)) store.closeTab(t.id);
    store.removeConnectionCache(c.name);
    await store.loadConnections();
    store.setStatus(`已删除连接 ${c.name}`, "ok");
  } catch (e: any) {
    store.setStatus(e?.message ?? "删除失败", "error");
  }
}

async function copyName(name: string) {
  try {
    await navigator.clipboard.writeText(name);
    store.notify(`已复制：${name}`, "ok", 1800);
  } catch {
    store.setStatus("剪贴板不可用", "warn");
  }
}

// 复刻后端 physicalIndex 的命名空间规则，用于 reindex 目标物理索引名计算。
function physicalIndex(cfg: ConnectionConfig | undefined, database: string, name: string): string {
  const n = name.trim();
  if (!n) return n;
  let sep = ".";
  const raw = cfg?.params?.["namespaceSeparator"];
  if (raw !== undefined) {
    const v = raw.trim();
    sep = /^none$|^off$/i.test(v) ? "" : v;
  }
  const db = (database || "").trim();
  if (db === "" || db === "default" || sep === "") return n;
  const prefix = db + sep;
  return n.startsWith(prefix) ? n : prefix + n;
}

/** Elasticsearch 索引：「复制索引」= 以新名称创建一个结构（及可选数据）相同的新索引。 */
async function cloneIndex(conn: string, db: string, o: ObjectInfo, withData: boolean) {
  const newName = await store.promptText({
    title: withData ? `复制索引（含数据）· ${o.name}` : `复制索引（结构）· ${o.name}`,
    message: "将创建一个结构相同、但名称不同的新索引。请输入新索引名：",
    label: "新索引名",
    value: `${o.name}_copy`,
    confirmText: "预览脚本",
  });
  if (!newName || newName.trim() === o.name) return;
  try {
    const def = await api.showCreateObject(conn, { database: db, name: o.name });
    const nl = def.indexOf("\n");
    const jsonStr = nl >= 0 ? def.slice(nl + 1) : def;
    const obj = JSON.parse(jsonStr);
    // 复制 settings + mappings，丢弃 aliases（避免新索引与原索引别名冲突）。
    const options: Record<string, any> = {};
    if (obj.settings) options.settings = obj.settings;
    if (obj.mappings) options.mappings = obj.mappings;
    const tableDef = {
      ref: { database: db, name: newName.trim() },
      columns: [] as ColumnSpec[],
      options: JSON.stringify(options),
      if_not_exists: false,
    };
    const script = await api.previewCreateTable(conn, tableDef);
    const done = await applyScriptWithConfirm(conn, script, {
      title: `复制索引 · ${o.name}`,
      confirmText: "创建索引",
    });
    if (!done) return;
    if (withData) {
      const physicalOld = def.split("\n")[0].replace(/^PUT \//, "").trim();
      const physicalNew = physicalIndex(store.connections.find((c) => c.name === conn), db, newName.trim());
      try {
        await api.execStatement({
          conn,
          database: db,
          statement: `POST /_reindex\n${JSON.stringify({ source: { index: physicalOld }, dest: { index: physicalNew } })}`,
        });
        store.notify(`索引 ${newName.trim()} 已创建并复制数据`, "ok");
      } catch (e: any) {
        store.setStatus(`结构已创建，但数据复制失败：${e?.message ?? e}`, "warn");
      }
    } else {
      store.notify(`索引 ${newName.trim()} 已创建`, "ok");
    }
    await refreshObjects(conn, db);
  } catch (e: any) {
    store.setStatus(`复制索引失败：${e?.message ?? e}`, "error");
  }
}

function connKind(conn: string) {
  return store.connections.find((c) => c.name === conn)?.kind ?? "mysql";
}
function quoteIdent(name: string, kind: string) {
  if (kind === "sqlserver") return `[${name.replace(/]/g, "]]")}]`;
  if (kind === "postgresql" || kind === "oracle" || kind === "sqlite") {
    return `"${name.replace(/"/g, '""')}"`;
  }
  return `\`${name.replace(/`/g, "``")}\``;
}
function relational(kind: string) {
  return !["mongodb", "redis", "elasticsearch"].includes(kind);
}

async function copyTable(conn: string, db: string, o: ObjectInfo, withData: boolean) {
  const ref = objRef(db, o.name);
  const newName = await store.promptText({
    title: withData ? `复制表结构和数据 · ${o.name}` : `复制表结构 · ${o.name}`,
    message: `将创建新表于数据库 ${db}。请输入新表名：`,
    label: "新表名",
    value: `${o.name}_copy`,
    confirmText: "预览脚本",
  });
  if (!newName || newName.trim() === o.name) return;
  try {
    const script = await api.previewCopyTable(conn, { ref, new_name: newName.trim(), with_data: withData });
    const done = await applyScriptWithConfirm(conn, script, {
      title: `复制表 ${withData ? "结构与数据" : "结构"} · ${o.name}`,
      confirmText: "复制",
      // 复制数据时不展示 SQL：数据量大，机械的 INSERT...SELECT 预览无意义。
      hideSQL: withData,
    });
    if (done) await refreshObjects(conn, db);
  } catch (e: any) {
    store.setStatus(`复制表失败：${e?.message ?? e}`, "error");
  }
}

/** 统一的「脚本预览 → 二次确认 → 执行」流程。 */
async function applyScriptWithConfirm(
  conn: string,
  script: Script,
  opts: { title: string; confirmText?: string; danger?: boolean; requireText?: string; subject?: string; hideSQL?: boolean },
) {
  // hideSQL：复制「结构+数据」时数据量可能很大，机械的 INSERT...SELECT 预览无意义，
  // 仅展示注意事项而不展示 SQL 文本。
  const message = opts.hideSQL
    ? script.warnings?.length
      ? `注意：${script.warnings.join("；")}`
      : "确认执行该操作？"
    : `将在 ${conn} 执行：\n${script.statements.join("\n")}${
        script.warnings?.length ? `\n\n注意：${script.warnings.join("；")}` : ""
      }`;
  const ok = await store.confirm({
    title: opts.title,
    message,
    confirmText: opts.confirmText ?? "执行",
    danger: opts.danger,
    requireText: opts.requireText,
    subject: opts.subject,
  });
  if (!ok) return false;
  try {
    await api.applyScript(conn, script);
    store.setStatus(`${opts.title} 完成`, "ok");
    return true;
  } catch (e: any) {
    store.setStatus(`${opts.title} 失败：${e?.message ?? e}`, "error");
    return false;
  }
}

async function renameObject(conn: string, db: string, o: ObjectInfo) {
  const ref = objRef(db, o.name);
  const name = await store.promptText({
    title: `重命名 ${o.name}`,
    message: "输入新的对象名称（不含库名），会先生成脚本供确认。",
    label: "新名称",
    value: o.name,
    confirmText: "预览脚本",
  });
  if (!name || name.trim() === o.name) return;
  try {
    const script = await api.previewRenameTable(conn, ref, name.trim());
    const done = await applyScriptWithConfirm(conn, script, {
      title: `重命名 ${o.name}`, confirmText: "重命名", danger: true,
    });
    if (!done) return;
    store.renameObjectTabs(conn, ref, name.trim());
    await refreshObjects(conn, db);
  } catch (e: any) {
    store.setStatus(`重命名失败：${e?.message ?? e}`, "error");
  }
}

async function dropObject(conn: string, db: string, o: ObjectInfo) {
  const ref = objRef(db, o.name);
  try {
    const script = await api.previewDropObject(conn, ref);
    const done = await applyScriptWithConfirm(conn, script, {
      title: `删除 ${o.name}`, confirmText: "删除", danger: true, subject: o.name,
    });
    if (!done) return;
    for (const t of store.tabs.filter(
      (x) => x.conn === conn && x.ref?.database === db && x.ref.name === o.name,
    )) store.closeTab(t.id);
    await refreshObjects(conn, db);
  } catch (e: any) {
    store.setStatus(`删除失败：${e?.message ?? e}`, "error");
  }
}

async function alterDatabase(conn: string, db: string) {
  const value = await store.promptText({
    title: `修改数据库 ${db}`,
    message: "格式：字符集/排序规则，例如 utf8mb4/utf8mb4_general_ci；只填字符集也可以。",
    label: "字符集 / 排序规则",
    value: "utf8mb4",
    confirmText: "预览脚本",
  });
  if (!value) return;
  const [cs, co] = value.split("/").map((s) => s.trim());
  try {
    const script = await api.previewAlterDatabase(conn, db, {
      name: db, charset: cs || undefined, collation: co || undefined,
    });
    if (await applyScriptWithConfirm(conn, script, { title: `修改数据库 ${db}`, danger: true })) {
      await refreshConn(conn);
    }
  } catch (e: any) {
    store.setStatus(`修改失败：${e?.message ?? e}`, "error");
  }
}

async function renameDatabase(conn: string, db: string) {
  const name = await store.promptText({
    title: `重命名数据库 ${db}`,
    message: "输入新库名；部分数据库类型不支持直接重命名，会改为打开 SQL 编辑器。",
    label: "新库名",
    value: db,
    confirmText: "预览脚本",
  });
  if (!name || name.trim() === db) return;
  const kind = connKind(conn);
  let stmt = "";
  if (kind === "postgresql") {
    stmt = `ALTER DATABASE ${quoteIdent(db, kind)} RENAME TO ${quoteIdent(name.trim(), kind)};`;
  } else if (kind === "sqlserver") {
    stmt = `ALTER DATABASE ${quoteIdent(db, kind)} MODIFY NAME = ${quoteIdent(name.trim(), kind)};`;
  } else {
    store.notify(`${kind} 没有统一的重命名数据库语句，已打开 SQL 编辑器供手动处理`, "warn", 6000);
    store.openSQLTab(
      conn,
      `-- ${db} -> ${name.trim()}\n-- 该数据库类型不支持直接重命名，请按目标库语法手动执行。`,
    );
    return;
  }
  const done = await applyScriptWithConfirm(conn, { statements: [stmt] }, {
    title: `重命名数据库 ${db}`, confirmText: "重命名", danger: true, requireText: db,
  });
  if (done) await refreshConn(conn);
}

async function dropDatabase(conn: string, db: string) {
  const kind = connKind(conn);
  if (!["mysql", "postgresql", "sqlserver"].includes(kind)) {
    store.notify(`${kind} 不支持通过 SQL 删除数据库`, "warn", 6000);
    return;
  }
  try {
    // PostgreSQL 需要先断开该库的其它会话，否则 55006 会让 DROP DATABASE 失败。
    // 由后端按服务端版本生成方言脚本，避免前端直接拼接清理会话的 SQL。
    const script: Script = kind === "postgresql"
      ? await api.previewDropDatabase(conn, db)
      : {
          statements: [`DROP DATABASE ${quoteIdent(db, kind)};`],
          warnings: ["删除数据库会丢失其中全部对象与数据，不可撤销。"],
        };
    const done = await applyScriptWithConfirm(conn, script, {
      title: `删除数据库 ${db}`, confirmText: "删除", danger: true, requireText: db,
    });
    if (!done) return;
    for (const t of store.tabs.filter((x) => x.conn === conn && (x.ref?.database === db || x.database === db))) {
      store.closeTab(t.id);
    }
    await refreshConn(conn);
  } catch (e: any) {
    store.setStatus(`删除数据库 ${db} 失败：${e?.message ?? e}`, "error");
  }
}

/** 连接节点的主要“+”动作：ES 没有数据库，直接打开索引设计器；其余类型走新建数据库。 */
function connPrimaryAction(c: ConnectionConfig) {
	if (connKind(c.name) === "elasticsearch") {
		store.openESIndexTab(c.name, "default", "");
	} else {
		createDatabase(c.name);
	}
}

/** 新增数据库：名称 + 可选字符集 → 方言脚本预览 → 确认执行。 */
async function createDatabase(conn: string) {
	const name = await store.promptText({
    title: "新增数据库",
    message: "输入新数据库名称，下一步可指定字符集与排序规则。",
    label: "数据库名",
    value: "",
    confirmText: "下一步",
  });
  if (!name) return;
  const opts = await store.promptText({
    title: `新增数据库 ${name.trim()}`,
    message: "格式：字符集/排序规则，例如 utf8mb4/utf8mb4_general_ci；填「默认」表示由数据库决定。",
    label: "字符集 / 排序规则",
    value: "默认",
    confirmText: "预览脚本",
  });
  if (!opts) return;
  const [cs, co] = opts.trim() === "默认" ? [] : opts.split("/").map((s) => s.trim());
  try {
    const script = await api.previewCreateDatabase(conn, {
      name: name.trim(),
      charset: cs || undefined,
      collation: co || undefined,
      if_not_exists: true,
    });
    const done = await applyScriptWithConfirm(conn, script, {
      title: `新增数据库 ${name.trim()}`, confirmText: "创建",
    });
    if (done) await refreshConn(conn);
  } catch (e: any) {
    store.setStatus(`新增数据库失败：${e?.message ?? e}`, "error");
  }
}

/** TRUNCATE / DELETE FROM：从表右键菜单触发，先预览脚本再确认。 */
async function runTableAction(conn: string, db: string, o: ObjectInfo, action: "truncate" | "empty") {
  const ref = objRef(db, o.name);
  const label = action === "truncate" ? "截断数据 (TRUNCATE)" : "清空数据 (DELETE)";
  try {
    const preview = await api.previewTableAction(conn, ref, action);
    const script: Script = {
      ...preview,
      warnings: [
        ...(preview.warnings ?? []),
        `将移除 ${o.name} 中的全部数据，表结构保留；此操作不可回滚。`,
      ],
    };
    const done = await applyScriptWithConfirm(conn, script, {
      title: `${label} · ${o.name}`, confirmText: label, danger: true, subject: o.name,
    });
    if (done) await refreshObjects(conn, db);
  } catch (e: any) {
    store.setStatus(`${label}失败：${e?.message ?? e}`, "error");
  }
}

function openMenu(e: MouseEvent, items: MenuItem[]) {
  menu.value = { open: true, x: e.clientX, y: e.clientY, items };
}

/** 按固定分组顺序追加菜单项，保证连接/库/表右键菜单的分类区域一致。 */
function appendMenuGroup(items: MenuItem[], group: MenuItem[]) {
  if (!group.length) return;
  if (items.length) items.push({ separator: true });
  items.push(...group);
}

async function menuConn(e: MouseEvent, c: ConnectionConfig) {
  selectedKey.value = `c:${c.name}`;
  const db = firstDb(c.name);
  await store.loadOpenConns().catch(() => {});
  const kind = c.kind;
  const items: MenuItem[] = [];

  // 分组顺序：刷新 → 新建/打开 → 数据 → 管理 → 危险 → 复制。
  appendMenuGroup(items, [
    { label: "刷新库表元数据", icon: "refresh", action: () => refreshConn(c.name) },
  ]);

  const create: MenuItem[] = [
    { label: "新建查询", icon: "terminal", action: () => store.openQueryTab(c.name) },
    { label: "测试连接", icon: "bolt", action: () => testConn(c) },
  ];
  if (kind === "redis") {
    create.push({ label: "新建数据库", icon: "database", action: () => promptRedisDb(c.name) });
  } else if (kind === "elasticsearch") {
    // Elasticsearch 没有数据库概念：连接右键直接创建索引，而非新建逻辑库（索引模板）。
    create.push({ label: "新建索引", icon: "search", action: () => store.openESIndexTab(c.name, "default", "") });
  } else if (kind === "mongodb") {
    create.push({ label: "新建数据库", icon: "database", action: () => createDatabase(c.name) });
  } else {
    create.push({ label: "新增数据库", icon: "database", action: () => createDatabase(c.name) });
  }
  appendMenuGroup(items, create);

  appendMenuGroup(items, [
    { label: "导入数据", icon: "upload", action: () => store.openImportTab(c.name, db, "") },
    { label: "导出数据", icon: "download", action: () => store.openExportTab(c.name, db, "") },
  ]);

  // 分组：把连接移入/移出分组。未分组项排在最前，当前所属分组带勾选标记。
  const groupItems: MenuItem[] = [
    { label: "未分组", icon: !c.group ? "check" : undefined, action: () => moveConn(c, "") },
  ];
  for (const g of store.groups) {
    groupItems.push({ label: g, icon: c.group === g ? "check" : undefined, action: () => moveConn(c, g) });
  }
  appendMenuGroup(items, [
    { label: "移动到分组", icon: "folder", children: groupItems },
    { label: "编辑连接", icon: "edit", action: () => emit("edit-conn", c) },
  ]);

  appendMenuGroup(items, [
    { label: "关闭连接", icon: "power", danger: true, disabled: !store.openConns.includes(c.name), action: () => closeConn(c) },
    { label: "删除连接", icon: "trash", danger: true, action: () => removeConn(c) },
  ]);

  appendMenuGroup(items, [
    { label: "复制名称", icon: "copy", action: () => copyName(c.name) },
  ]);
  openMenu(e, items);
}

// 新建 Redis 逻辑库：输入下标（dbN / N）后加入树并加载其键。
async function promptRedisDb(conn: string) {
  const name = await store.promptText({
    title: "新建数据库",
    message: "输入 Redis 逻辑库下标，例如 db2 或 2（需在服务端 databases 配置范围内）。",
    label: "逻辑库",
    value: "db0",
    confirmText: "添加",
  });
  if (!name) return;
  const clean = name.trim().replace(/^db/i, "");
  if (!/^\d+$/.test(clean)) {
    store.setStatus("非法逻辑库下标", "error");
    return;
  }
  await store.createRedisDb(conn, `db${clean}`);
  store.setStatus(`已添加数据库 db${clean}`, "ok");
}

// 关闭已打开的连接，释放底层连接池等资源。
async function closeConn(c: ConnectionConfig) {
  try {
    await api.closeConnection(c.name);
    await store.loadOpenConns();
    store.setStatus(`已关闭连接 ${c.name}`, "ok");
  } catch (e: any) {
    store.setStatus(`关闭连接失败：${e?.message ?? e}`, "error");
  }
}

function menuDb(e: MouseEvent, conn: string, db: string) {
  selectedKey.value = `d:${conn}|${db}`;
  const kind = connKind(conn);
  const items: MenuItem[] = [];

  appendMenuGroup(items, [
    { label: "刷新对象", icon: "refresh", action: () => refreshObjects(conn, db) },
  ]);

  const create: MenuItem[] = [
    { label: "新建查询", icon: "terminal", action: () => store.openQueryTab(conn, db) },
  ];
  if (kind === "redis") {
    create.push({ label: "新建 key", icon: "key", action: () => store.openRedisKeyTab(conn, db, "") });
  } else if (kind === "mongodb") {
    create.push({ label: "新建集合", icon: "layers", action: () => store.openMongoCollectionTab(conn, db, "") });
  } else if (kind === "elasticsearch") {
    create.push({ label: "新建索引", icon: "search", action: () => store.openESIndexTab(conn, db, "") });
    create.push({ label: "新建查询 (DSL)", icon: "terminal", action: () => store.openQueryTab(conn, db) });
  } else {
    create.push({
      label: "新建表",
      icon: "table",
      disabled: !store.hasCap(conn, "create_table"),
      action: () => store.openDesignerTab(conn, db),
    });
  }
  appendMenuGroup(items, create);

  const data: MenuItem[] = [
    { label: "导入数据", icon: "upload", action: () => store.openImportTab(conn, db, "") },
    { label: "导出数据", icon: "download", action: () => store.openExportTab(conn, db, "") },
  ];
  if (relational(kind)) {
    data.push({ label: "导出整个数据库", icon: "download", action: () => store.openExportTab(conn, db, "") });
  }
  appendMenuGroup(items, data);

  if (relational(kind)) {
    appendMenuGroup(items, [
      { label: "修改数据库", icon: "settings", action: () => alterDatabase(conn, db) },
      { label: "重命名数据库", icon: "edit", action: () => renameDatabase(conn, db) },
    ]);
    appendMenuGroup(items, [
      { label: "删除数据库", icon: "trash", danger: true, action: () => dropDatabase(conn, db) },
    ]);
  }

  appendMenuGroup(items, [
    { label: "复制名称", icon: "copy", action: () => copyName(db) },
  ]);
  openMenu(e, items);
}

function menuObj(e: MouseEvent, conn: string, db: string, o: ObjectInfo) {
  selectedKey.value = `o:${conn}|${db}|${o.name}`;
  const ref = objRef(db, o.name);
  const kind = connKind(conn);
  const items: MenuItem[] = [];

  // 与连接/库菜单保持同一分组顺序：刷新 → 新建/打开 → 数据 → 管理 → 危险 → 复制。
  appendMenuGroup(items, [
    { label: "刷新对象", icon: "refresh", action: () => refreshObjects(conn, db) },
  ]);

  const open: MenuItem[] = [];
  if (kind === "redis") {
    // Redis 的「对象」即键：只提供键级操作，不展示表结构 / 复制表 / 截断等关系型功能。
    open.push({ label: "打开", icon: "key", action: () => store.openRedisKeyTab(conn, db, o.name) });
  } else if (kind === "mongodb") {
    open.push(
      { label: "浏览数据", icon: "table", action: () => store.openDataTab(conn, ref) },
      { label: "查看 / 修改结构", icon: "column", action: () => store.openMongoCollectionTab(conn, db, o.name) },
    );
  } else if (kind === "elasticsearch") {
    open.push(
      { label: "浏览文档", icon: "table", action: () => store.openDataTab(conn, ref) },
      { label: "索引定义 (PUT 脚本)", icon: "code", action: () => store.openESIndexTab(conn, db, o.name) },
      { label: "查看字段 / 设置", icon: "column", action: () => store.openStructureTab(conn, ref) },
    );
  } else {
    open.push(
      { label: "浏览数据", icon: "table", action: () => store.openDataTab(conn, ref) },
      { label: "查看 / 修改结构", icon: "column", action: () => store.openStructureTab(conn, ref) },
    );
  }
  appendMenuGroup(items, open);

  const data: MenuItem[] = [];
  if (kind === "elasticsearch") {
    data.push(
      { label: "复制索引（结构）", icon: "copy", action: () => cloneIndex(conn, db, o, false) },
      { label: "复制索引（含数据）", icon: "copy", action: () => cloneIndex(conn, db, o, true) },
    );
  }
  if (kind !== "redis") {
    data.push(
      { label: "导入数据", icon: "upload", action: () => store.openImportTab(conn, db, o.name) },
      { label: "导出数据", icon: "download", action: () => store.openExportTab(conn, db, o.name) },
    );
  }
  if (relational(kind)) {
    data.push(
      { label: "复制表结构", icon: "copy", action: () => copyTable(conn, db, o, false) },
      { label: "复制表结构和数据", icon: "copy", action: () => copyTable(conn, db, o, true) },
    );
  }
  appendMenuGroup(items, data);

  const manage: MenuItem[] = [];
  if (kind !== "elasticsearch") {
    manage.push({ label: "重命名", icon: "edit", action: () => renameObject(conn, db, o) });
  }
  appendMenuGroup(items, manage);

  const danger: MenuItem[] = [];
  if (relational(kind)) {
    danger.push(
      { label: "截断数据 (TRUNCATE)", icon: "bolt", danger: true, disabled: !store.hasCap(conn, "truncate_table"), action: () => runTableAction(conn, db, o, "truncate") },
      { label: "清空数据 (DELETE)", icon: "trash", danger: true, disabled: !store.hasCap(conn, "empty_table"), action: () => runTableAction(conn, db, o, "empty") },
    );
  }
  danger.push({
    label: kind === "elasticsearch" ? "删除索引" : "删除",
    icon: "trash", danger: true, action: () => dropObject(conn, db, o),
  });
  appendMenuGroup(items, danger);

  appendMenuGroup(items, [
    { label: "复制名称", icon: "copy", action: () => copyName(o.name) },
  ]);
  openMenu(e, items);
}

// 单击对象：选中该节点（高亮在右键时保持），并激活所属连接。
function selectObj(conn: string, db: string, o: ObjectInfo) {
  selectedKey.value = `o:${conn}|${db}|${o.name}`;
  store.activate(conn);
}

// 双击对象：Redis 键打开键值编辑器；其它类型打开数据浏览。
function onObjDblClick(conn: string, db: string, o: ObjectInfo) {
  if (connKind(conn) === "redis") {
    store.openRedisKeyTab(conn, db, o.name);
    return;
  }
  store.openDataTab(conn, objRef(db, o.name));
}

const kindIcon: Record<string, string> = {
  mongodb: "layers",
  redis: "key",
  sqlite: "file",
  elasticsearch: "search",
};
const kindBadge: Record<string, string> = {
  mysql: "badge-info",
  postgresql: "badge-info",
  sqlserver: "badge-danger",
  oracle: "badge-warn",
  mongodb: "badge-ok",
  redis: "badge-danger",
  elasticsearch: "badge-warn",
  sqlite: "",
};
function objIcon(o: ObjectInfo) {
  if (o.type === "view") return "view";
  if (o.type === "collection") return "layers";
  if (o.type === "key") return "key";
  return "table";
}
</script>

<template>
  <div class="tree-wrap">
    <div class="tree-head">
      <span class="row" style="gap: 6px; font-size: 11px; font-weight: 600; text-transform: uppercase; letter-spacing: .06em">
        <Icon name="layers" :size="14" /> 资源管理器
      </span>
      <span v-if="store.connections.length" class="badge badge-info" :title="`${store.openConns.length} / ${store.connections.length} 个连接已建立会话`">
        {{ store.openConns.length }}/{{ store.connections.length }}
      </span>
      <span class="grow"></span>
      <button class="btn btn-icon" title="新建分组" @click="promptNewGroup">
        <Icon name="folder" :size="14" />
      </button>
      <button class="btn btn-icon" title="新建连接" @click="$emit('edit-conn', null)">
        <Icon name="plus" :size="14" />
      </button>
      <button class="btn btn-icon" title="全部折叠" @click="collapseAll">
        <Icon name="chevrons-left" :size="14" />
      </button>
      <button class="btn btn-icon" title="刷新连接列表（库表元数据仅在首次打开连接或手动刷新时更新）" @click="refreshAll">
        <Icon name="refresh" :size="14" />
      </button>
      <button class="btn btn-icon" title="折叠资源管理器" @click="store.leftCollapsed = true">
        <Icon name="panel-left" :size="14" />
      </button>
    </div>

    <div class="tree-search">
      <Icon name="search" :size="14" />
      <input v-model="store.treeQuery" class="grow" placeholder="搜索连接 / 库 / 对象…" />
      <button v-if="store.treeQuery" class="btn btn-icon" style="width: 20px; height: 20px" title="清除" @click="store.treeQuery = ''">
        <Icon name="close" :size="12" />
      </button>
    </div>

    <div
      class="tree-list scroll"
      @dragover.prevent="onRootDragOver"
      @drop.prevent="onRootDrop"
    >
      <template
        v-for="({ kind, group, conn: c, inGroup, lastInGroup, count, key }) in rows"
        :key="key"
      >
        <!--
          分组标题：整行是一条"分组带"（底色 + 主题色文件夹 + 加粗名称 + 连接数），
          与透明底的连接行在色彩与字重上拉开层级，一眼能看出分组边界。
          把连接拖到这一行上即移入该分组。
        -->
        <div
          v-if="kind === 'group' && group"
          class="tree-node group"
          :class="{ selected: selectedKey === `g:${group}`, 'drop-target': dropGroup === group }"
          :title="`分组：${group} · 拖拽连接到此移入`"
          @click="toggleGroup(group)"
          @contextmenu.prevent="menuGroup($event, group)"
          @dragover.stop.prevent="onGroupDragOver($event, group)"
          @drop.stop.prevent="onGroupDrop($event, group)"
        >
          <span class="caret group-caret">{{ groupOpen(group) ? "▾" : "▸" }}</span>
          <Icon name="folder" :size="14" class="group-folder" />
          <span class="label group-name">{{ group }}</span>
          <span class="group-count">{{ count }}</span>
          <span class="node-actions">
            <button class="btn-icon" style="width: 20px; height: 20px" title="在此分组新建连接" @click.stop="emit('edit-conn', null, group)">
              <Icon name="plus" :size="13" />
            </button>
            <button class="btn-icon group-more" style="width: 20px; height: 20px" title="分组操作" @click.stop="menuGroup($event, group)">
              <Icon name="more" :size="13" />
            </button>
          </span>
        </div>

        <!-- 空分组：虚线占位明说"这里能放连接"，与折叠态区分开。 -->
        <div v-else-if="kind === 'group-empty'" class="tree-group-empty">
          空分组 · 拖入连接
        </div>

        <!-- 连接节点：分组内缩进一层并用引导线连回分组标题；未分组连接与分组平级，直接在根层级 -->
        <template v-else-if="c">
          <div
            class="tree-node"
            :class="{
              selected: selectedKey === `c:${c.name}` || store.activeConn === c.name,
              'in-group': inGroup,
              'last-in-group': lastInGroup,
            }"
            draggable="true"
            @click="toggleConn(c)"
            @contextmenu.prevent="menuConn($event, c)"
            @dragstart="onConnDragStart($event, c)"
            @dragend="onDragEnd"
          >
            <span class="caret">{{ connOpen(c.name) ? "▾" : "▸" }}</span>
            <span
              class="status-dot"
              :class="store.openConns.includes(c.name) ? 'on' : store.connStatus[c.name] === 'err' ? 'err' : ''"
              :title="store.openConns.includes(c.name) ? '已连接（会话已建立）' : (store.connStatus[c.name] === 'err' ? '连接异常' : '未建立会话')"
            ></span>
            <Icon :name="kindIcon[c.kind] || 'database'" :size="14" />
            <span class="label" :title="c.name">{{ c.name }}</span>
            <span class="node-actions">
              <button class="btn-icon" style="width: 20px; height: 20px"
                :title="connKind(c.name) === 'elasticsearch' ? '新建索引' : '新建数据库'"
                @click.stop="connPrimaryAction(c)">
                <Icon name="plus" :size="13" />
              </button>
              <button class="btn-icon" style="width: 20px; height: 20px" title="新建查询" @click.stop="store.openQueryTab(c.name)">
                <Icon name="terminal" :size="13" />
              </button>
              <button class="btn-icon" style="width: 20px; height: 20px" title="更多操作" @click.stop="menuConn($event, c)">
                <Icon name="more" :size="13" />
              </button>
            </span>
            <span class="badge" :class="kindBadge[c.kind]">{{ c.kind }}</span>
          </div>

          <!-- 组内连接的库/对象子树跟随连接右移，保持「分组 → 连接 → 库」层级一致。 -->
          <div v-if="connOpen(c.name)" class="tree-children" :class="{ 'in-group': inGroup }">
            <div v-if="loadingConns[c.name]" class="loading-line" style="padding: 4px 8px">
              <span class="spinner"></span> 正在读取数据库…
            </div>
            <template v-for="db in visibleDbs(c.name)" :key="db.name">
              <div
                class="tree-node"
                :class="{ selected: selectedKey === `d:${c.name}|${db.name}` }"
                @click="toggleDb(c.name, db.name)"
                @dblclick="onDbDblClick(c.name, db.name)"
                @contextmenu.prevent="menuDb($event, c.name, db.name)"
              >
                <span class="caret">{{ dbOpen(c.name, db.name) ? "▾" : "▸" }}</span>
                <Icon name="folder" :size="14" style="color: var(--warn)" />
                <span class="label" :title="db.name">{{ db.name }}</span>
                <span class="node-actions">
                  <button
                    v-if="connKind(c.name) !== 'redis'"
                    class="btn-icon"
                    :class="{ active: hasDbFilter(c.name, db.name) || activeFilterKey === filterKey(c.name, db.name) }"
                    style="width: 20px; height: 20px"
                    :title="`过滤${objectLabel(c.name)}名（模糊搜索）`"
                    @click.stop="toggleDbFilter(c.name, db.name)"
                  >
                    <Icon name="filter" :size="12" />
                  </button>
                  <button class="btn-icon" style="width: 20px; height: 20px" :title="connKind(c.name) === 'redis' ? '新建 key' : connKind(c.name) === 'mongodb' ? '新建集合' : connKind(c.name) === 'elasticsearch' ? '新建索引' : '新建表'" @click.stop="connKind(c.name) === 'redis' ? store.openRedisKeyTab(c.name, db.name, '') : connKind(c.name) === 'mongodb' ? store.openMongoCollectionTab(c.name, db.name, '') : connKind(c.name) === 'elasticsearch' ? store.openESIndexTab(c.name, db.name, '') : store.openDesignerTab(c.name, db.name)">
                    <Icon name="plus" :size="13" />
                  </button>
                  <button class="btn-icon" style="width: 20px; height: 20px" title="执行查询（打开查询页并选中此库）" @click.stop="store.openQueryTab(c.name, db.name)">
                    <Icon name="terminal" :size="12" />
                  </button>
                  <button class="btn-icon" style="width: 20px; height: 20px" title="更多操作" @click.stop="menuDb($event, c.name, db.name)">
                    <Icon name="more" :size="13" />
                  </button>
                </span>
                <span
                  v-if="objectCount(c.name, db.name) !== null && connKind(c.name) !== 'redis'"
                  class="count-badge"
                  :title="`共 ${objectCount(c.name, db.name)} 个${objectLabel(c.name)}`"
                >{{ objectCount(c.name, db.name) }}</span>
              </div>
              <div
                v-if="activeFilterKey === filterKey(c.name, db.name) || hasDbFilter(c.name, db.name)"
                class="tree-db-filter"
              >
                <Icon name="search" :size="12" />
                <input
                  :ref="(el) => bindFilterInput(filterKey(c.name, db.name), el)"
                  :value="dbFilter(c.name, db.name)"
                  :placeholder="`过滤${objectLabel(c.name)}名（模糊搜索）`"
                  @input="setDbFilter(c.name, db.name, ($event.target as HTMLInputElement).value)"
                  @keydown.esc.stop="clearDbFilter(c.name, db.name)"
                  @click.stop
                />
                <span v-if="hasDbFilter(c.name, db.name)" class="faint count">
                  {{ visibleObjs(c.name, db.name).length }}/{{ (store.objectsCache[store.cacheKey(c.name, db.name)] || []).length }}
                </span>
                <button class="btn btn-icon" style="width: 18px; height: 18px" title="清除过滤" @click.stop="clearDbFilter(c.name, db.name)">
                  <Icon name="close" :size="11" />
                </button>
              </div>
              <div v-if="dbOpen(c.name, db.name)" class="tree-children">
                <div v-if="store.objectsLoading[store.cacheKey(c.name, db.name)]" class="loading-line" style="padding: 4px 8px">
                  <span class="spinner"></span> 正在读取对象…
                </div>
                <div
                  v-for="o in visibleObjs(c.name, db.name)"
                  :key="o.name"
                  class="tree-node obj"
                  :class="{ selected: selectedKey === `o:${c.name}|${db.name}|${o.name}` }"
                  @click="selectObj(c.name, db.name, o)"
                  @dblclick="onObjDblClick(c.name, db.name, o)"
                  @contextmenu.prevent="menuObj($event, c.name, db.name, o)"
                >
                  <Icon :name="objIcon(o)" :size="13" style="color: var(--text-dim)" />
                  <span class="label" :title="o.name">{{ o.name }}</span>
                  <span class="node-actions">
                    <button v-if="connKind(c.name) === 'redis'" class="btn-icon" style="width: 20px; height: 20px" title="打开" @click.stop="store.openRedisKeyTab(c.name, db.name, o.name)">
                      <Icon name="key" :size="12" />
                    </button>
                    <button v-else-if="connKind(c.name) === 'mongodb'" class="btn-icon" style="width: 20px; height: 20px" title="浏览数据" @click.stop="store.openDataTab(c.name, objRef(db.name, o.name))">
                      <Icon name="table" :size="12" />
                    </button>
                    <button v-else class="btn-icon" style="width: 20px; height: 20px" title="浏览数据" @click.stop="store.openDataTab(c.name, objRef(db.name, o.name))">
                      <Icon name="table" :size="12" />
                    </button>
                    <button v-if="connKind(c.name) === 'elasticsearch'" class="btn-icon" style="width: 20px; height: 20px" title="索引定义" @click.stop="store.openESIndexTab(c.name, db.name, o.name)">
                      <Icon name="code" :size="12" />
                    </button>
                    <button v-if="connKind(c.name) === 'mongodb'" class="btn-icon" style="width: 20px; height: 20px" title="查看 / 修改结构" @click.stop="store.openMongoCollectionTab(c.name, db.name, o.name)">
                      <Icon name="column" :size="12" />
                    </button>
                    <button v-else-if="connKind(c.name) !== 'redis'" class="btn-icon" style="width: 20px; height: 20px" title="查看结构" @click.stop="store.openStructureTab(c.name, objRef(db.name, o.name))">
                      <Icon name="column" :size="12" />
                    </button>
                  </span>
                  <span class="badge">{{ o.type }}</span>
                </div>
                <div v-if="!visibleObjs(c.name, db.name).length && !store.objectsLoading[store.cacheKey(c.name, db.name)]" class="faint" style="padding: 4px 8px; font-size: 11px">
                  {{ connKind(c.name) === "redis" ? "双击数据库打开键搜索" : "暂无匹配对象" }}
                </div>
              </div>
            </template>
            <div v-if="!visibleDbs(c.name).length && !loadingConns[c.name]" class="faint" style="padding: 4px 8px; font-size: 11px">
              暂无数据库
            </div>
          </div>
        </template>
      </template>

      <EmptyState
        v-if="!visibleConns().length"
        :compact="true"
        :icon="q ? 'search' : 'database'"
        :title="q ? '没有匹配的连接' : '还没有连接'"
        :description="q ? '试试其他关键字，或清除搜索。' : '新建一个连接即可开始浏览数据库。'"
      >
        <button v-if="q" class="btn btn-sm" @click="store.treeQuery = ''">清除搜索</button>
        <button v-else class="btn btn-sm btn-primary" @click="$emit('edit-conn', null)">新建连接</button>
      </EmptyState>
    </div>

    <div class="tree-foot faint">右键查看更多 · 双击浏览 · 拖拽连接可移入分组</div>

    <ContextMenu :open="menu.open" :x="menu.x" :y="menu.y" :items="menu.items" @close="menu.open = false" />
  </div>
</template>

<style scoped>
.tree-wrap { display: flex; flex-direction: column; height: 100%; background: var(--surface); }
.tree-head { display: flex; align-items: center; gap: 2px; padding: 7px 8px; border-bottom: 1px solid var(--border); flex-shrink: 0; color: var(--text-dim); overflow: hidden; }
/* 头部按钮多了一个「新建分组」，收窄尺寸保证窄侧栏下不挤掉标题。 */
.tree-head .btn-icon { width: 22px; height: 22px; padding: 0; }
.tree-head > .row { white-space: nowrap; }
.tree-search { display: flex; align-items: center; gap: 6px; padding: 7px 8px; border-bottom: 1px solid var(--border); flex-shrink: 0; color: var(--text-dim); }
.tree-search input { background: transparent; border: 0; padding: 2px 0; box-shadow: none; }
.tree-search input:focus { box-shadow: none; border: 0; }
.tree-list { flex: 1; min-height: 0; padding: 5px; }
.tree-foot { padding: 5px 9px; border-top: 1px solid var(--border); font-size: 10px; flex-shrink: 0; }
.obj .label { font-size: 12px; }

/* ---------- 分组 ---------- */
/*
 * 分组标题是一条"分组带"：底色 + 主题色文件夹 + 加粗名称 + 连接数。
 * 连接行保持透明底，两者在色彩与字重上拉开层级 —— 折叠态的分组也不会
 * 和连接行长得一样，这是"分组看不出来"的主因。
 */
.tree-node.group {
  gap: 6px;
  min-height: 30px;
  margin: 8px 0 3px;
  padding: 0 4px 0 8px;
  background: var(--surface-2);
  /* 左侧 2px 主题色竖条：即使底色在深色主题里对比度有限，
     分组也有一条稳定的"这是分区标题"的标记。 */
  box-shadow: inset 2px 0 0 0 var(--accent);
  border-radius: var(--radius-sm);
}
.tree-node.group:hover { background: var(--surface-3); }
.tree-node.group.selected { background: var(--accent-soft); }
/* 第一组紧贴列表顶部，避免顶部出现一段空洞。 */
.tree-list > .tree-node.group:first-child { margin-top: 0; }

.group-caret { font-size: 10px; }
.group-folder { color: var(--accent-hover); }
/* 分组名比连接名更重（700 对 400），层级靠字重而不是字号，窄侧栏也不易截断。 */
.group-name { font-size: var(--fs-sm); font-weight: 700; letter-spacing: .01em; }
/* 连接数用纯数字而不是药丸徽标：徽标留给库/表的对象计数，避免同一视觉语言指两件事。 */
.group-count {
  flex-shrink: 0; min-width: 12px; text-align: right;
  font-size: 10.5px; font-weight: 600; color: var(--text-faint);
  font-variant-numeric: tabular-nums;
}

/* ⋯ 常显（低透明度），＋ 仍只在悬停出现：
   全靠悬停出现的话，用户不知道分组还能改名 / 排序 / 删除。 */
.tree-node.group .node-actions { visibility: visible; }
.tree-node.group .node-actions .btn-icon { opacity: 0; transition: opacity .12s; }
.tree-node.group .node-actions .group-more { opacity: .45; }
.tree-node.group:hover .node-actions .btn-icon,
.tree-node.group.selected .node-actions .btn-icon { opacity: 1; }

/* 组内连接：整体右移一层（26px 正好让子节点箭头对齐分组文件夹），
   并用一条竖直引导线从分组标题连下来，把"从属"关系画出来。 */
.tree-node.in-group { position: relative; padding-left: 26px; }
.tree-node.in-group::before {
  content: "";
  position: absolute;
  left: 14px; top: 0; bottom: 0;
  width: 1px;
  background: var(--border-strong);
  opacity: .5;
}
/* 组内最后一条连接：引导线在行尾前收住，给出"这组到此结束"的收束感。 */
.tree-node.in-group.last-in-group::before { bottom: 9px; }
/* 组内连接的库/对象子树跟随右移，避免虚线落到引导线左侧。 */
.tree-children.in-group { margin-left: 26px; }

/* 空分组占位：虚线框 + 明确文案，与折叠态区分开。 */
.tree-group-empty {
  margin: 1px 4px 2px 26px;
  padding: 5px 8px;
  border: 1px dashed var(--border-strong);
  border-radius: var(--radius-sm);
  font-size: var(--fs-xxs);
  color: var(--text-faint);
  white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
}

/* 拖放高亮：连接拖到分组节点上方时给出明确的落点反馈。 */
.tree-node.drop-target { background: var(--accent-soft); outline: 1px dashed var(--accent); outline-offset: -1px; }
</style>
