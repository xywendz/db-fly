<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from "vue";
import { useWorkspace, type Tab } from "@/stores/workspace";
import { useSettings } from "@/stores/settings";
import * as api from "@/api/client";
import type {
  FilterCondition,
  ObjectRef,
  QueryOutcome,
  Row,
  RowEdit,
  SortTerm,
  TableSchema,
} from "@/types/domain";
import ResultGrid from "./ResultGrid.vue";
import Icon from "./ui/Icon.vue";
import FieldSelect from "./ui/FieldSelect.vue";
import ContextMenu from "./ui/ContextMenu.vue";
import type { MenuItem } from "@/types/ui";

const props = defineProps<{ tab: Tab }>();
const store = useWorkspace();

const refObj = computed<ObjectRef>(() => props.tab.ref!);
const outcome = ref<QueryOutcome | null>(null);
// 页面打开即进入查询中状态，避免元数据加载阶段先显示空结果。
const loading = ref(true);
const error = ref("");
const settings = useSettings();
const maxRows = ref(settings.state.pageSize);
const page = ref(1);
const showFilters = ref(false);
// 过滤 / 排序区的问号提示：用 fixed 定位，避免被 .tdv 的 overflow:hidden 裁掉。
const filterTip = ref<{ text: string; x: number; y: number } | null>(null);
function showFilterTip(e: Event) {
  const el = (e.target as HTMLElement | null)?.closest?.(".filter-tip") as HTMLElement | null;
  if (!el) {
    filterTip.value = null;
    return;
  }
  const rect = el.getBoundingClientRect();
  const half = 150;
  filterTip.value = {
    text: el.dataset.tip || "",
    x: Math.min(Math.max(rect.left + rect.width / 2, half + 8), window.innerWidth - half - 8),
    y: rect.top,
  };
}
function hideFilterTip() {
  filterTip.value = null;
}
const conditions = ref<FilterCondition[]>([]);
const sorts = ref<SortTerm[]>([]);
const schema = ref<TableSchema | null>(null);
const keyCols = ref<string[]>([]);
const originalRows = ref<Row[]>([]);

const updateBuffer = ref<Record<number, Record<string, string | null>>>({});
const deleteRows = ref<number[]>([]);
const selectedRows = ref<number[]>([]);
// 复制行：本页内存剪贴板，用于「插入复制的行」在表中新增重复记录。
const copiedRows = ref<Record<string, string | null>[]>([]);
const ctxMenu = ref<{ open: boolean; x: number; y: number; items: MenuItem[] }>({ open: false, x: 0, y: 0, items: [] });
const previewSQL = ref("");
const previewed = ref(false);

// 待新增行：直接作为表格末尾的空行就地填写，提交时转为 INSERT。
const drafts = ref<Record<string, string>[]>([]);
const applying = ref(false);

const pageCols = computed(() => outcome.value?.pages?.[0]?.columns ?? []);
const colNames = computed(() => pageCols.value.map((c) => c.name));
const activeKeys = computed(() => (schema.value?.columns ?? []).filter((c) => c.primary_key).map((c) => c.name));
const effectiveKeys = computed(() => (keyCols.value.length ? keyCols.value : activeKeys.value));
const loadedRows = computed(() => outcome.value?.pages?.[0]?.rows?.length ?? 0);
// 表数据浏览模式下后端返回的过滤后总行数；自定义 SQL 或计数失败时回退到当前页行数。
const totalRows = computed(() => {
  const value = outcome.value?.summary?.total_rows;
  return typeof value === "number" && value >= 0 ? value : null;
});
const canNext = computed(() =>
  totalRows.value !== null
    ? page.value * maxRows.value < totalRows.value
    : loadedRows.value >= maxRows.value,
);
const activeConditions = computed(() =>
  conditions.value.filter((c) => c.enabled !== false && c.column && (c.value ?? "") !== ""),
);

// 文档型数据库（MongoDB / Elasticsearch）以文档为单位编辑：JSON 输入框新增、按 _id 删除。
const isDocument = computed(() => ["mongodb", "elasticsearch"].includes(
  store.connections.find((c) => c.name === props.tab.conn)?.kind ?? "",
));
// 文档型（Elasticsearch / MongoDB）以表格下方草稿行方式新增，列头来自 mapping（含 _id）。
const connKind = computed(() => store.connections.find((c) => c.name === props.tab.conn)?.kind ?? "");
const isESDoc = computed(() => connKind.value === "elasticsearch");
const pageDocs = computed(() => outcome.value?.pages?.[0]?.json_documents ?? []);

// 草稿行转 INSERT 值：留空列不提供，输入 NULL 表示显式空值。
function draftToValues(d: Record<string, string>): Record<string, string | null> {
  const values: Record<string, string | null> = {};
  for (const [k, v] of Object.entries(d)) {
    const t = (v ?? "").trim();
    if (!t) continue;
    values[k] = t.toUpperCase() === "NULL" ? null : v;
  }
  return values;
}
function draftInserts(): Record<string, string | null>[] {
  return drafts.value.map(draftToValues).filter((v) => Object.keys(v).length > 0);
}
const pendingCount = computed(
  () => Object.keys(updateBuffer.value).length + deleteRows.value.length + draftInserts().length,
);
// 把待提交修改标记到页签上，关闭页签时据此弹窗提示。
watch(pendingCount, (n) => { if (props.tab) props.tab.dirty = n > 0; }, { immediate: true });

watch(maxRows, () => { page.value = 1; refresh(); });
watch(() => settings.state.pageSize, (v) => { maxRows.value = v; });

function clearPending() {
  updateBuffer.value = {};
  deleteRows.value = [];
  drafts.value = [];
  selectedRows.value = [];
  previewSQL.value = "";
  previewed.value = false;
}

async function refresh() {
  loading.value = true;
  error.value = "";
  clearPending();
  try {
    const req = {
      conn: props.tab.conn,
      query: {
        // 留空，由后端按连接能力自动选择原生语言（关系型→sql，Mongo→mongo_filter，Redis→redis）。
        // 显式写 "sql" 会被各模块的执行入口拒绝（如 MongoDB 只接受 JSON 查询）。
        language: "",
        ref: refObj.value,
        conditions: activeConditions.value.map((c) => ({
          column: c.column,
          operator: c.operator,
          value: c.value,
          join: c.join,
        })),
        order_terms: sorts.value.filter((s) => s.column),
        max_rows: maxRows.value,
        offset: (page.value - 1) * maxRows.value,
      },
    };
    const res = await api.executeQuery(req);
    // 空表：后端可能不返回结果集或列信息，用表结构补出列头，保证页面可展示并可直接新增行。
    if (!res.pages.length) res.pages.push({ columns: [], rows: [] });
    const first = res.pages[0];
    if (first && !first.columns.length && schema.value?.columns?.length) {
      first.columns = schema.value.columns.map((c) => ({ name: c.name, type: c.data_type || c.raw_type || "" }));
    }
    outcome.value = res;
    originalRows.value = res.pages[0]?.rows ?? [];
    if (totalRows.value !== null) {
      const scope = activeConditions.value.length ? "过滤后" : "表中";
      store.setStatus(`${refObj.value.name} ${scope}共 ${totalRows.value} 行`, "ok");
    } else {
      store.setStatus(`${refObj.value.name} 已加载 ${loadedRows.value} 行`, "ok");
    }
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`加载失败：${error.value}`, "error");
  } finally {
    loading.value = false;
  }
}

async function loadMeta() {
  try {
    schema.value = await api.describeObject(props.tab.conn, refObj.value);
  } catch { /* 结构信息非必需 */ }
  try {
    keyCols.value = await api.tableKeyColumns(props.tab.conn, refObj.value);
  } catch { keyCols.value = []; }
}

onMounted(async () => {
  await loadMeta();
  await refresh();
});

function goPage(delta: number) {
  const next = page.value + delta;
  if (next < 1 || (delta > 0 && !canNext.value)) return;
  page.value = next;
  refresh();
}
function onPageSizeChange(e: Event) {
  maxRows.value = Math.max(10, Math.min(5000, Number((e.target as HTMLInputElement).value) || settings.state.pageSize));
  settings.update({ pageSize: maxRows.value });
}

function addCond() {
  conditions.value.push({
    column: colNames.value[0] ?? "",
    operator: "=",
    value: "",
    join: conditions.value.length ? "AND" : "",
    enabled: true,
  });
}
function addSort() {
  sorts.value.push({ column: colNames.value[0] ?? "", desc: false });
}
function clearFilters() {
  conditions.value = [];
  sorts.value = [];
  page.value = 1;
  refresh();
}

function onCellEdit(p: { rowIndex: number; column: string; value: string; isNull: boolean }) {
  const next = p.isNull ? null : p.value;
  const ci = colNames.value.indexOf(p.column);
  const originalCell = ci >= 0 ? originalRows.value[p.rowIndex]?.[ci] : undefined;
  // 改回与数据库原值一致时移除缓冲项，避免产生无意义的待提交变更。
  if (originalCell && (originalCell.null ? null : originalCell.text) === next) {
    const row = updateBuffer.value[p.rowIndex];
    if (row) {
      delete row[p.column];
      if (!Object.keys(row).length) delete updateBuffer.value[p.rowIndex];
    }
    previewed.value = false;
    return;
  }
  if (!updateBuffer.value[p.rowIndex]) updateBuffer.value[p.rowIndex] = {};
  updateBuffer.value[p.rowIndex][p.column] = next;
  previewed.value = false;
}

function addDraftRow() {
  const row: Record<string, string> = {};
  for (const c of colNames.value) row[c] = "";
  drafts.value.push(row);
  previewed.value = false;
  nextTick(() => {
    const inputs = document.querySelectorAll<HTMLInputElement>(".draft-input");
    const n = colNames.value.length || 1;
    inputs[inputs.length - n]?.focus();
  });
}
function onDraftEdit(p: { rowIndex: number; column: string; value: string }) {
  const d = drafts.value[p.rowIndex];
  if (!d) return;
  d[p.column] = p.value;
  previewed.value = false;
}
function removeDraft(i: number) {
  drafts.value.splice(i, 1);
  previewed.value = false;
}
async function copyPreview() {
  try {
    await navigator.clipboard.writeText(previewSQL.value);
    store.notify("变更语句已复制", "ok", 1800);
  } catch {
    store.setStatus("剪贴板不可用", "warn");
  }
}

function markDeleted() {
  if (!selectedRows.value.length) return;
  deleteRows.value = [...new Set([...deleteRows.value, ...selectedRows.value])];
  selectedRows.value = [];
  previewed.value = false;
  store.notify(`已标记 ${deleteRows.value.length} 行待删除`, "warn");
}
function unmarkDeleted() {
  deleteRows.value = [];
  previewed.value = false;
}

// 复制选中的行到内存剪贴板（按列名记录各单元格文本 / NULL）。
function copySelectedRows() {
  if (!selectedRows.value.length) return;
  const cols = colNames.value;
  const rows: Record<string, string | null>[] = [];
  for (const ri of selectedRows.value) {
    const row = originalRows.value[ri] ?? [];
    const rec: Record<string, string | null> = {};
    for (let i = 0; i < cols.length; i++) {
      const c = row[i];
      rec[cols[i]] = c?.null ? null : (c?.text ?? null);
    }
    rows.push(rec);
  }
  copiedRows.value = rows;
  previewed.value = false;
  store.notify(`已复制 ${rows.length} 行，可右键「插入复制的行」`, "info");
}

// 插入复制的行：先按正常业务在表格下方新增一个空行，再把复制的字段值填入该空行，
// 完整保留源行各列（含主键），确认后可预览应用。
function insertCopiedRows() {
  if (!copiedRows.value.length) return;
  for (const r of copiedRows.value) {
    addDraftRow();
    const draft = drafts.value[drafts.value.length - 1];
    for (const [k, v] of Object.entries(r)) {
      draft[k] = v === null ? "NULL" : v;
    }
  }
  previewed.value = false;
  store.notify(`已在表格下方新增 ${copiedRows.value.length} 行并填入复制值，确认后预览应用`, "info");
}

type CellMenuTarget = { rowIndex: number; column: string; isNull: boolean };

function buildGridMenuItems(cell?: CellMenuTarget): MenuItem[] {
  const items: MenuItem[] = [];
  if (cell) {
    items.push({
      label: "设为 NULL",
      icon: "ban",
      disabled: cell.isNull,
      action: () =>
        onCellEdit({ rowIndex: cell.rowIndex, column: cell.column, value: "", isNull: true }),
    });
    items.push({ separator: true });
  }
  items.push(
    { label: `复制选中行${selectedRows.value.length ? ` (${selectedRows.value.length})` : ""}`, icon: "copy", disabled: !selectedRows.value.length, action: copySelectedRows },
    { label: `插入复制的行${copiedRows.value.length ? ` (${copiedRows.value.length})` : ""}`, icon: "paste", disabled: !copiedRows.value.length, action: insertCopiedRows },
  );
  return items;
}

function openGridMenu(e: MouseEvent) {
  ctxMenu.value = {
    open: true,
    x: e.clientX,
    y: e.clientY,
    items: buildGridMenuItems(),
  };
}
function openCellMenu(p: CellMenuTarget & { x: number; y: number }) {
  ctxMenu.value = {
    open: true,
    x: p.x,
    y: p.y,
    items: buildGridMenuItems(p),
  };
}

function buildEditRequest() {
  const inserts = draftInserts();
  if (!originalRows.value.length && !inserts.length) {
    store.setStatus("请先加载数据", "warn");
    return null;
  }
  const pairs = effectiveKeys.value
    .map((k) => ({ k, i: colNames.value.indexOf(k) }))
    .filter((x) => x.i >= 0);
  if (!pairs.length && (deleteRows.value.length || Object.keys(updateBuffer.value).length)) {
    store.setStatus("无法确定主键或唯一键，无法安全回写", "error");
    return null;
  }
  const keyOf = (ri: number): Record<string, string | null> => {
    const row = originalRows.value[ri] ?? [];
    const key: Record<string, string | null> = {};
    for (const { k, i } of pairs) key[k] = row[i]?.null ? null : (row[i]?.text ?? null);
    return key;
  };
  const edits: RowEdit[] = [];
  for (const [ri, values] of Object.entries(updateBuffer.value)) {
    if (deleteRows.value.includes(Number(ri))) continue;
    edits.push({ kind: "update", key: keyOf(Number(ri)), values });
  }
  for (const ri of deleteRows.value) edits.push({ kind: "delete", key: keyOf(ri) });
  for (const values of inserts) edits.push({ kind: "insert", values });
  if (!edits.length) {
    store.setStatus("没有待提交的变更", "info");
    return null;
  }
  return {
    ref: refObj.value,
    key_columns: pairs.map((x) => x.k),
    edits,
    transaction: true,
  };
}

async function preview() {
  const req = buildEditRequest();
  if (!req) return;
  try {
    const stmts = await api.previewDataEdit(props.tab.conn, req);
    previewSQL.value = stmts.join("\n");
    previewed.value = true;
    store.setStatus(`生成 ${stmts.length} 条变更语句`, "ok");
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`预览失败：${error.value}`, "error");
  }
}

async function apply() {
  const req = buildEditRequest();
  if (!req) return;
  if (!previewed.value) {
    const ok = await store.confirm({
      title: "尚未预览变更",
      message: "建议先点击「预览」检查生成的语句，确认无误后再应用到数据库。仍要直接应用吗？",
      danger: true,
      confirmText: "直接应用",
    });
    if (!ok) return;
  }
  applying.value = true;
  try {
    const res = await api.applyDataEdit(props.tab.conn, req);
    store.setStatus(`已应用 ${res.applied} 条变更`, "ok");
    await refresh();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`应用失败：${error.value}`, "error");
  } finally {
    applying.value = false;
  }
}

// ---- 文档型编辑（Elasticsearch / MongoDB）----
// 复用关系型「表格下方新增空行」机制：新增文档即追加一行可就地填写的草稿行，
// 字段来自 mapping（含 _id），提交时由统一的 buildEditRequest 转为 INSERT；
// ES 文档还可基于草稿行生成 Dev-Tools DSL 复制执行。
// ES 文档插入生成的 Dev-Tools DSL（供复制执行）。
const dslText = ref("");
// 把字段字符串尽量还原为真实类型：能解析为 JSON 标量/对象/数组则用解析值，否则当作字符串。
function parseScalarLike(raw: string): any {
  const t = (raw ?? "").trim();
  if (t === "") return undefined;
  try {
    return JSON.parse(t);
  } catch {
    return t;
  }
}
// 由「扁平字段名 → 值」构建文档；点路径（a.b.c）还原为嵌套对象。
function buildDocFromFields(values: Record<string, string>): Record<string, any> {
  const doc: Record<string, any> = {};
  for (const [name, raw] of Object.entries(values)) {
    const v = parseScalarLike(raw);
    if (v === undefined) continue;
    const parts = name.split(".");
    let cur = doc;
    for (let i = 0; i < parts.length - 1; i++) {
      const p = parts[i];
      if (typeof cur[p] !== "object" || cur[p] === null || Array.isArray(cur[p])) cur[p] = {};
      cur = cur[p] as Record<string, any>;
    }
    cur[parts[parts.length - 1]] = v;
  }
  return doc;
}
// 生成 Dev-Tools 风格 DSL（与 SchemaEditor 的 PUT /index 语句一致），可直接在 Kibana / Dev-Tools 执行。
function buildDSL(physical: string, obj: any): string {
  const o = obj as Record<string, any>;
  const id = o._id;
  let body = o;
  let suffix = "";
  if (id !== undefined && id !== null && id !== "") {
    body = { ...o };
    delete (body as Record<string, any>)._id;
    suffix = "/" + String(id);
  }
  return `POST /${physical}/_doc${suffix}\n${JSON.stringify(body, null, 2)}`;
}
// 解析物理索引名：复用 showCreateObject 返回的首行 `PUT /<physical>`。
async function resolvePhysicalIndex(): Promise<string> {
  try {
    const sc = await api.showCreateObject(props.tab.conn, refObj.value);
    const m = /^\s*PUT\s+\/(\S+)/.exec(sc);
    if (m) return m[1];
  } catch {
    /* 忽略，回退到逻辑名 */
  }
  return refObj.value.name;
}
// 根据表格下方的草稿行（新增文档行）生成 ES 插入 DSL，供复制到 Kibana / Dev-Tools 执行。
async function generateDSL() {
  if (!drafts.value.length) {
    store.setStatus("请先点击「新增文档」在表格下方填写后再生成 DSL", "warn");
    return;
  }
  try {
    const physical = await resolvePhysicalIndex();
    const blocks: string[] = [];
    for (const d of drafts.value) {
      const obj = buildDocFromFields(d);
      if (!Object.keys(obj).length) continue;
      blocks.push(buildDSL(physical, obj));
    }
    if (!blocks.length) {
      store.setStatus("草稿行为空，无可生成的 DSL", "warn");
      return;
    }
    dslText.value = blocks.join("\n\n");
    store.setStatus(`已生成 ${blocks.length} 条插入 DSL`, "ok");
  } catch (e: any) {
    store.setStatus("生成 DSL 失败：" + (e?.message ?? String(e)), "error");
  }
}
async function copyDSL() {
  if (!dslText.value) return;
  try {
    await navigator.clipboard.writeText(dslText.value);
    store.notify("DSL 已复制到剪贴板", "ok", 1800);
  } catch {
    store.setStatus("剪贴板不可用，请手动选择复制", "warn");
  }
}


// 在 JSON 文档视图中按 _id 直接删除（规避行号对齐问题）。
async function deleteDocByIndex(i: number) {
  const text = pageDocs.value[i];
  if (text === undefined) return;
  let doc: any;
  try {
    doc = JSON.parse(text);
  } catch {
    store.setStatus("无法解析该文档，无法定位删除", "error");
    return;
  }
  if (doc?._id === undefined) {
    store.setStatus("该文档缺少 _id，无法安全删除", "error");
    return;
  }
  const idStr = typeof doc._id === "object" ? JSON.stringify(doc._id) : String(doc._id);
  const ok = await store.confirm({
    title: "删除文档",
    message: `确认删除 _id = ${idStr} ？该操作不可恢复。`,
    danger: true,
    confirmText: "删除",
  });
  if (!ok) return;
  applying.value = true;
  try {
    await api.applyDataEdit(props.tab.conn, {
      ref: refObj.value,
      key_columns: ["_id"],
      edits: [{ kind: "delete", key: { _id: idStr } }],
      transaction: false,
    });
    store.setStatus("已删除 1 个文档", "ok");
    await refresh();
  } catch (e: any) {
    store.setStatus(`删除失败：${e?.message ?? e}`, "error");
  } finally {
    applying.value = false;
  }
}

</script>

<template>
  <div class="tdv">
    <div class="toolbar">
      <Icon name="table" :size="15" />
      <strong>{{ refObj.name }}</strong>
      <span class="badge">{{ props.tab.conn }}</span>
      <span v-if="refObj.database" class="badge">{{ refObj.database }}</span>
      <span class="divider-v"></span>
      <button class="btn" :disabled="loading" title="重新加载数据" @click="refresh">
        <Icon name="refresh" :size="13" /> 刷新
      </button>
      <button class="btn" :class="{ active: showFilters }" @click="showFilters = !showFilters">
        <Icon name="filter" :size="13" /> 过滤 / 排序
        <span v-if="activeConditions.length + sorts.length" class="badge badge-accent">{{ activeConditions.length + sorts.length }}</span>
      </button>
      <span class="divider-v"></span>
      <button class="btn btn-icon" :disabled="page <= 1" title="上一页" @click="goPage(-1)">
        <Icon name="chevron-left" :size="14" />
      </button>
      <span class="nowrap dim">第 {{ page }} 页</span>
      <button class="btn btn-icon" :disabled="!canNext" title="下一页" @click="goPage(1)">
        <Icon name="chevron-right" :size="14" />
      </button>
      <span class="dim" style="font-size: 11px">每页</span>
      <input type="number" :value="maxRows" style="width: 72px" min="10" max="5000" @change="onPageSizeChange" />
      <span class="grow"></span>
      <span v-if="effectiveKeys.length" class="badge badge-info" title="用于定位与回写数据的键列">
        <Icon name="key" :size="11" /> {{ effectiveKeys.join(", ") }}
      </span>
      <span v-else class="badge badge-warn">未找到主键，编辑受限</span>
      <span class="badge" :title="totalRows !== null ? '当前页 ' + loadedRows + ' 行 / 共 ' + totalRows + ' 行' : '当前页行数'">
        {{ totalRows !== null ? loadedRows + " / " + totalRows + " 行" : loadedRows + " 行" }}
      </span>
    </div>

    <div
      v-if="showFilters"
      class="filter-card card"
      @mouseover="showFilterTip"
      @mouseout="hideFilterTip"
      @focusin="showFilterTip"
      @focusout="hideFilterTip"
    >
      <div class="card-head">
        <Icon name="filter" :size="14" />
        <h4>过滤条件</h4>
        <span class="filter-tip" tabindex="0" data-tip="未添加条件、或条件未启用/未填写完整时，返回全部数据（仍受每页行数限制）。">?</span>
        <span class="grow"></span>
        <button class="btn btn-sm" @click="addCond"><Icon name="plus" :size="12" /> 添加条件</button>
      </div>
      <div class="card-body col" style="gap: 6px">
        <div v-for="(c, i) in conditions" :key="'c' + i" class="row condition-row" :class="{ 'cond-off': c.enabled === false }" style="gap: 6px">
          <select v-if="i > 0" v-model="c.join" style="width: 78px">
            <option value="AND">AND</option><option value="OR">OR</option>
          </select>
          <span v-else style="width: 78px" class="dim">WHERE</span>
          <FieldSelect v-model="c.column" :fields="colNames" placeholder="模糊搜索列…" width="160px" />
          <select v-model="c.operator" style="width: 88px">
            <option>=</option><option>!=</option><option>&gt;</option><option>&lt;</option>
            <option>&gt;=</option><option>&lt;=</option><option>LIKE</option><option>IN</option>
          </select>
          <input v-model="c.value" class="grow" placeholder="值（留空或未启用时忽略）" />
          <label class="check-line cond-toggle" title="勾选后应用该条件">
            <input type="checkbox" v-model="c.enabled" />
          </label>
          <button class="btn btn-icon" title="移除条件" @click="conditions.splice(i, 1)">
            <Icon name="close" :size="13" />
          </button>
        </div>
        <div class="divider-h"></div>
        <div class="row">
          <Icon name="sort" :size="14" />
          <h4 style="font-size: 12px">排序</h4>
          <span class="filter-tip" tabindex="0" data-tip="未添加排序时按数据库默认顺序返回；可添加多列，按从上到下的顺序依次排序。">?</span>
          <span class="grow"></span>
          <button class="btn btn-sm" @click="addSort"><Icon name="plus" :size="12" /> 添加排序</button>
        </div>
        <div v-for="(s, i) in sorts" :key="'s' + i" class="row" style="gap: 6px">
          <span class="dim" style="width: 78px">ORDER BY</span>
          <FieldSelect v-model="s.column" :fields="colNames" placeholder="模糊搜索列…" width="160px" />
          <label class="check-line"><input type="checkbox" v-model="s.desc" /> 降序 (DESC)</label>
          <button class="btn btn-icon" title="移除排序" @click="sorts.splice(i, 1)">
            <Icon name="close" :size="13" />
          </button>
        </div>
        <div class="row" style="margin-top: 4px">
          <button class="btn btn-primary btn-sm" @click="page = 1; refresh()">
            <Icon name="search" :size="12" /> 应用条件
          </button>
          <button class="btn btn-sm" @click="clearFilters">清空条件</button>
          <span class="grow"></span>
          <span class="filter-tip" tabindex="0" data-tip="列选项来自最近一次加载的结果集，支持模糊实时搜索（如输入 usr 匹配 user_name）。">?</span>
        </div>
      </div>
    </div>

    <div
      v-if="filterTip"
      class="filter-tip-pop"
      :style="{ left: filterTip.x + 'px', top: filterTip.y + 'px' }"
    >{{ filterTip.text }}</div>

    <div class="toolbar edit-bar">
      <button v-if="!isDocument" class="btn btn-sm" :disabled="!colNames.length" title="在表格下方增加一行空行" @click="addDraftRow">
        <Icon name="plus" :size="13" /> 新增行
        <span v-if="drafts.length" class="badge badge-accent">{{ drafts.length }}</span>
      </button>
      <button v-else class="btn btn-sm btn-primary" :disabled="!colNames.length" title="在表格下方新增一行文档（字段来自 mapping）" @click="addDraftRow">
        <Icon name="plus" :size="13" /> 新增文档
        <span v-if="drafts.length" class="badge badge-accent">{{ drafts.length }}</span>
      </button>
      <button v-if="isESDoc" class="btn btn-sm" :disabled="!drafts.length" title="根据下方新增行生成 Dev-Tools DSL" @click="generateDSL">
        <Icon name="code" :size="13" /> 生成 DSL
      </button>
      <button class="btn btn-sm btn-danger" :disabled="!selectedRows.length" title="删除选中的行" @click="markDeleted">
        <Icon name="trash" :size="13" /> 删除选中 ({{ selectedRows.length }})
      </button>
      <button v-if="deleteRows.length" class="btn btn-sm" @click="unmarkDeleted">撤销删除标记</button>
      <span class="divider-v"></span>
      <button v-if="!isDocument" class="btn btn-sm" :disabled="!selectedRows.length" title="将选中行复制到本页剪贴板" @click="copySelectedRows">
        <Icon name="copy" :size="13" /> 复制选中 ({{ selectedRows.length }})
      </button>
      <button v-if="!isDocument" class="btn btn-sm" :disabled="!copiedRows.length" title="把已复制的行作为新记录插入" @click="insertCopiedRows">
        <Icon name="paste" :size="13" /> 插入复制的行 ({{ copiedRows.length }})
      </button>
      <span class="divider-v"></span>
      <button class="btn btn-sm" :disabled="!pendingCount" @click="preview">
        <Icon name="eye" :size="13" /> 预览变更
      </button>
      <button class="btn btn-sm btn-primary" :disabled="!pendingCount || applying" @click="apply">
        <span v-if="applying" class="spinner" style="width: 12px; height: 12px"></span>
        <Icon v-else name="save" :size="13" /> 应用变更
      </button>
      <button class="btn btn-sm" :disabled="!pendingCount" @click="clearPending">放弃修改</button>
      <span class="grow"></span>
      <span class="badge" :class="pendingCount ? 'badge-warn' : ''">待提交 {{ pendingCount }} 项</span>
    </div>



    <div v-if="previewSQL" class="preview-box">
      <div class="row" style="margin-bottom: 6px">
        <Icon name="code" :size="14" />
        <strong style="font-size: 12px">变更预览（只读，参数化语句）</strong>
        <span class="grow"></span>
        <button class="btn btn-sm" title="复制语句" @click="copyPreview">
          <Icon name="copy" :size="12" /> 复制
        </button>
        <button class="btn btn-icon" style="width: 22px; height: 22px" @click="previewSQL = ''; previewed = false">
          <Icon name="close" :size="12" />
        </button>
      </div>
      <pre class="code">{{ previewSQL }}</pre>
    </div>

    <div v-if="error" class="alert alert-error" style="margin: 0 10px 8px">
      <Icon name="alert" :size="15" />
      <span class="grow" style="white-space: pre-wrap">{{ error }}</span>
      <button class="btn btn-icon" style="width: 20px; height: 20px" @click="error = ''"><Icon name="close" :size="12" /></button>
    </div>

    <div class="grid-pane" @contextmenu.prevent="openGridMenu($event)">
      <ResultGrid
        :outcome="outcome"
        :loading="loading"
        loading-text="数据查询中…"
        :editable="true"
        :edits="updateBuffer"
        :deleted-rows="deleteRows"
        :selected-rows="selectedRows"
        :draft-rows="drafts"
        @celledit="onCellEdit"
        @cellcontextmenu="openCellMenu"
        @rowselection="selectedRows = $event"
        @draftedit="onDraftEdit"
        @draftremove="removeDraft"
        @rowdelete="deleteDocByIndex"
      />
    </div>

    <div v-if="isESDoc && dslText" class="dsl-block">
      <div class="dsl-head">
        <span class="faint" style="font-size: 11px">Elasticsearch 插入 DSL（Dev-Tools / Kibana Console 可直接执行）</span>
        <span class="grow"></span>
        <button class="btn btn-sm" title="复制 DSL" @click="copyDSL"><Icon name="copy" :size="12" /> 复制</button>
      </div>
      <pre class="doc-input mono" style="white-space: pre">{{ dslText }}</pre>
    </div>

    <ContextMenu :open="ctxMenu.open" :x="ctxMenu.x" :y="ctxMenu.y" :items="ctxMenu.items" @close="ctxMenu.open = false" />
  </div>
</template>

<style scoped>
.tdv { display: flex; flex-direction: column; height: 100%; min-height: 0; min-width: 0; width: 100%; padding: 8px; gap: 8px; overflow: hidden; }
.tdv > .toolbar { border: 1px solid var(--border); border-radius: var(--radius); padding: 7px 9px; max-width: 100%; }
.filter-card { flex-shrink: 0; }
.filter-card .card-body { padding: 10px; }
.filter-card .condition-row > :not(.cond-toggle) { transition: opacity .15s; }
.filter-card .condition-row.cond-off > :not(.cond-toggle) { opacity: .45; }
/* 过滤 / 排序区的问号提示：样式与设置页保持一致，气泡用 fixed 避免被面板裁切 */
.filter-tip {
  display: inline-flex; align-items: center; justify-content: center;
  width: 15px; height: 15px; margin-left: 5px; border-radius: 50%;
  border: 1px solid var(--border-strong); color: var(--text-faint);
  font-size: 10px; font-weight: 700; line-height: 1; cursor: help;
  vertical-align: middle; flex-shrink: 0; outline: none;
}
.filter-tip:hover, .filter-tip:focus { color: var(--accent-hover); border-color: var(--accent); background: var(--accent-soft); }
.filter-tip-pop {
  position: fixed; z-index: 300; transform: translate(-50%, calc(-100% - 10px));
  max-width: 300px; padding: 8px 10px; border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm); background: var(--surface-2); color: var(--text);
  box-shadow: var(--shadow); font-size: var(--fs-xs); line-height: 1.55;
  white-space: normal; pointer-events: none;
}
.edit-bar { padding: 6px 9px; }
.preview-box { flex-shrink: 0; background: var(--surface); border: 1px solid var(--border); border-radius: var(--radius); padding: 9px 11px; }
.preview-box pre { max-height: 150px; overflow: auto; background: var(--bg); border: 1px solid var(--border); border-radius: var(--radius-sm); padding: 9px; font-size: 11px; line-height: 1.6; }
.grid-pane { flex: 1; min-height: 0; min-width: 0; display: flex; overflow: hidden; }
.insert-card { flex-shrink: 0; }
.field-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px 12px; }
.seg { display: inline-flex; border: 1px solid var(--border); border-radius: 7px; overflow: hidden; }
.seg-btn { background: transparent; border: 0; color: var(--text-dim); font-size: 12px; padding: 4px 10px; cursor: pointer; }
.seg-btn.active { background: #4c7dff; color: #fff; }
.seg-btn:disabled { opacity: .4; cursor: not-allowed; }
.insert-card { flex-shrink: 0; }
.dsl-block { border: 1px solid var(--border); border-radius: 8px; overflow: hidden; }
.dsl-head { display: flex; align-items: center; gap: 8px; padding: 6px 8px; background: rgba(255,255,255,.03); border-bottom: 1px solid var(--border); }
.dsl-block .doc-input { margin: 0; border: 0; border-radius: 0; max-height: 300px; overflow: auto; }
.card-foot { display: flex; align-items: center; gap: 8px; padding: 9px 11px; border-top: 1px solid var(--border); flex-shrink: 0; }
.doc-input { width: 100%; min-height: 280px; resize: vertical; font-family: var(--mono); font-size: 13px; line-height: 1.55; background: var(--bg); border-color: var(--border); }
.doc-input.invalid { border-color: var(--danger); }
</style>
