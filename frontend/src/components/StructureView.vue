<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useWorkspace, type Tab } from "@/stores/workspace";
import * as api from "@/api/client";
import type {
  ColumnInfo,
  ColumnSpec,
  IndexInfo,
  IndexSpec,
  ObjectRef,
  SchemaChange,
  Script,
  TableSchema,
} from "@/types/domain";
import { COMMON_TYPES, CUSTOM_TYPE } from "@/config/columnTypes";
import Icon from "./ui/Icon.vue";
import ColumnPicker from "./ui/ColumnPicker.vue";
import EmptyState from "./ui/EmptyState.vue";

const props = defineProps<{ tab: Tab }>();
const store = useWorkspace();
const refObj = computed<ObjectRef>(() => props.tab.ref!);

interface ColRow {
  original: ColumnInfo;
  spec: ColumnSpec;
  state: "keep" | "modify" | "rename" | "drop";
}
/**
 * 已有索引行：spec 是可编辑副本，与原定义比较决定是否产生变更。
 * 主键索引（primary）不参与编辑 —— MySQL 的 DROP INDEX 删不掉主键，必须用 DROP PRIMARY KEY，
 * 各数据库语法差异太大，这里只做只读展示。
 */
interface IdxRow {
  original: IndexInfo;
  spec: IndexSpec;
  dropped: boolean;
}
interface NewIdx {
  name: string;
  columns: string[];
  unique: boolean;
}
type EditField = "name" | "type" | "default" | "comment";

const schema = ref<TableSchema | null>(null);
const ddl = ref("");
const loading = ref(false);
const error = ref("");
const tab = ref<"columns" | "indexes" | "fks" | "ddl">("columns");
const busy = ref(false);

const colRows = ref<ColRow[]>([]);
const newColumns = ref<ColumnSpec[]>([]);
const indexRows = ref<IdxRow[]>([]);
const newIndexes = ref<NewIdx[]>([]);
const editing = ref<{ row: number; field: EditField } | null>(null);
const previewScript = ref<Script | null>(null);
const previewText = ref("");

const vFocus = { mounted: (el: HTMLElement) => el.focus() };

function toSpec(c: ColumnInfo): ColumnSpec {
  return {
    name: c.name,
    type: c.raw_type || c.data_type || "VARCHAR(255)",
    nullable: c.nullable,
    default: c.has_default ? c.default : undefined,
    comment: c.comment,
    auto_increment: c.auto_increment,
    primary_key: c.primary_key,
  };
}
function newIdx(): NewIdx {
  return { name: "", columns: [], unique: false };
}
function toIdxSpec(i: IndexInfo): IndexSpec {
  return { name: i.name, columns: [...(i.columns ?? [])], unique: !!i.unique };
}

/** 索引列下拉的候选：现有字段（排除待删除的）+ 本次新增的字段。 */
const columnOptions = computed(() => {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const r of colRows.value) {
    if (r.state === "drop") continue;
    const name = r.spec.name.trim();
    if (name && !seen.has(name)) {
      seen.add(name);
      out.push(name);
    }
  }
  for (const c of newColumns.value) {
    const name = c.name.trim();
    if (name && !seen.has(name)) {
      seen.add(name);
      out.push(name);
    }
  }
  return out;
});

const typeOptions = computed(() => {
  const list = [...COMMON_TYPES];
  for (const r of colRows.value) {
    const t = r.spec.type;
    if (t && t !== CUSTOM_TYPE && !list.includes(t)) list.push(t);
  }
  return list;
});
// 字段类型下拉框分组：常用类型优先，其余为当前表已用的类型，便于选择。
const typeGroups = computed(() => {
  const extra = typeOptions.value.filter((t) => !COMMON_TYPES.includes(t) && t !== CUSTOM_TYPE);
  const groups = [{ label: "常用类型", options: COMMON_TYPES }];
  if (extra.length) groups.push({ label: "当前表其他类型", options: extra });
  return groups;
});

function resetChanges(s: TableSchema | null) {
  colRows.value = (s?.columns ?? []).map((c) => ({ original: c, spec: toSpec(c), state: "keep" }));
  indexRows.value = (s?.indexes ?? []).map((i) => ({ original: i, spec: toIdxSpec(i), dropped: false }));
  newColumns.value = [];
  newIndexes.value = [];
  editing.value = null;
  previewScript.value = null;
  previewText.value = "";
}

async function load(showCreate = false) {
  loading.value = true;
  error.value = "";
  try {
    const s = await api.describeObject(props.tab.conn, refObj.value);
    schema.value = s;
    resetChanges(s);
    ddl.value = showCreate ? await api.showCreateObject(props.tab.conn, refObj.value) : (s.ddl ?? "");
    store.setStatus(`${refObj.value.name} 结构已加载`, "ok");
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`结构加载失败：${error.value}`, "error");
  } finally {
    loading.value = false;
  }
}
onMounted(() => load());

// 任何结构改动都会使已生成的脚本失效，必须重新预览才能应用。
watch([colRows, newColumns, indexRows, newIndexes], () => {
  previewScript.value = null;
  previewText.value = "";
}, { deep: true });

function columnChanged(r: ColRow) {
  const o = toSpec(r.original);
  return (
    r.spec.name !== o.name ||
    r.spec.type !== o.type ||
    r.spec.nullable !== o.nullable ||
    !!r.spec.primary_key !== !!o.primary_key ||
    !!r.spec.auto_increment !== !!o.auto_increment ||
    (r.spec.default ?? "") !== (o.default ?? "") ||
    (r.spec.comment ?? "") !== (o.comment ?? "")
  );
}
function markModified(r: ColRow) {
  if (r.state === "drop") return;
  if (!columnChanged(r)) {
    r.state = "keep";
    return;
  }
  r.state = r.spec.name.trim() !== r.original.name ? "rename" : "modify";
}
function startEdit(row: number, field: EditField) {
  if (colRows.value[row]?.state === "drop") return;
  editing.value = { row, field };
}
function isEditing(row: number, field: EditField) {
  return editing.value?.row === row && editing.value.field === field;
}
function finishEdit(r: ColRow) {
  editing.value = null;
  if (!r.spec.name.trim()) r.spec.name = r.original.name;
  markModified(r);
}
async function onTypeChange(r: ColRow, e: Event) {
  const value = (e.target as HTMLSelectElement).value;
  if (value === CUSTOM_TYPE) {
    const t = await store.promptText({
      title: "自定义字段类型",
      message: "输入目标数据库的完整类型，例如 DECIMAL(12,4) 或 NVARCHAR(200)。",
      label: "类型",
      value: r.spec.type,
      confirmText: "确定",
    });
    r.spec.type = t?.trim() || r.original.raw_type || "VARCHAR(255)";
  }
  editing.value = null;
  markModified(r);
}
function toggleBool(r: ColRow, field: "nullable" | "primary_key" | "auto_increment") {
  if (r.state === "drop") return;
  r.spec[field] = !r.spec[field];
  markModified(r);
}
function toggleDropColumn(r: ColRow) {
  if (r.state === "drop") markModified(r);
  else r.state = "drop";
  editing.value = null;
}
function toggleDropIndex(r: IdxRow) {
  if (r.original.primary) return;
  r.dropped = !r.dropped;
}
function indexChanged(r: IdxRow) {
  const o = toIdxSpec(r.original);
  return (
    r.spec.name.trim() !== o.name ||
    !!r.spec.unique !== !!o.unique ||
    r.spec.columns.join(",") !== o.columns.join(",")
  );
}
function indexState(r: IdxRow): "keep" | "modify" | "rename" | "drop" {
  if (r.dropped) return "drop";
  if (!indexChanged(r)) return "keep";
  return r.spec.name.trim() !== r.original.name ? "rename" : "modify";
}
function indexStateLabel(r: IdxRow) {
  const s = indexState(r);
  return s === "keep" ? "—" : s === "drop" ? "删除" : s === "rename" ? "重命名" : "修改";
}
function stateLabel(s: ColRow["state"]) {
  return s === "keep" ? "—" : s === "drop" ? "删除" : s === "rename" ? "重命名" : "修改";
}
function nameChanged(r: ColRow) { return r.spec.name.trim() !== r.original.name; }
function otherChanged(r: ColRow) {
  const o = toSpec(r.original), s = r.spec;
  return (
    s.type !== o.type ||
    s.nullable !== o.nullable ||
    !!s.primary_key !== !!o.primary_key ||
    !!s.auto_increment !== !!o.auto_increment ||
    (s.default ?? "") !== (o.default ?? "") ||
    (s.comment ?? "") !== (o.comment ?? "")
  );
}
function addIndex() { newIndexes.value.push(newIdx()); }
function discard() { resetChanges(schema.value); }

function buildChanges(): SchemaChange[] {
  const changes: SchemaChange[] = [];
  for (const r of colRows.value) {
    if (r.state === "keep") continue;
    const spec: ColumnSpec = {
      ...r.spec,
      name: r.spec.name.trim() || r.original.name,
      type: r.spec.type.trim() || r.original.raw_type || "VARCHAR(255)",
    };
    if (r.state === "drop") {
      changes.push({ kind: "drop_column", column: { ...spec, name: r.original.name } });
      continue;
    }
    // 按修改值自动确定操作：改名生成 rename，其余属性变化生成 modify；两者同时发生时
    // 生成两条，rename 在前以保证后续 modify 使用新列名（跨 MySQL / PostgreSQL / SQL Server）。
    if (nameChanged(r)) changes.push({ kind: "rename_column", old_name: r.original.name, column: spec });
    if (otherChanged(r)) changes.push({ kind: "modify_column", column: spec });
  }
  for (const c of newColumns.value) {
    if (!c.name.trim()) continue;
    changes.push({
      kind: "add_column",
      column: { ...c, name: c.name.trim(), type: c.type.trim() || "VARCHAR(255)" },
    });
  }
  for (const r of indexRows.value) {
    if (r.original.primary) continue;
    if (r.dropped) {
      changes.push({ kind: "drop_index", index_name: r.original.name });
      continue;
    }
    if (!indexChanged(r)) continue;
    // 索引没有独立的「修改」动作：改名/改列/改唯一都表现为「先删旧索引，再按新定义建」。
    // 删除语句一定排在新增之前，PostgreSQL 等逐条执行的方言也能正确处理同名重建。
    changes.push({ kind: "drop_index", index_name: r.original.name });
    changes.push({
      kind: "add_index",
      index: {
        name: r.spec.name.trim() || r.original.name,
        columns: [...r.spec.columns],
        unique: r.spec.unique,
      },
    });
  }
  for (const i of newIndexes.value) {
    if (!i.name.trim() || !i.columns.length) continue;
    const spec: IndexSpec = { name: i.name.trim(), columns: i.columns, unique: i.unique };
    changes.push({ kind: "add_index", index: spec });
  }
  return changes;
}
const changeCount = computed(() => buildChanges().length);
// 把待应用变更标记到页签上，关闭页签时据此弹窗提示。
watch(changeCount, (n) => { if (props.tab) props.tab.dirty = n > 0; }, { immediate: true });

/**
 * 索引列是名称快照：字段被删除或改名后旧引用会失效，生成的 DDL 必然报错。
 * 在预览前统一拦截，比让用户对着数据库错误信息猜要友好得多。
 */
function staleIndexMessage(): string | null {
  const known = new Set(columnOptions.value);
  const check = (label: string, cols: string[]) => {
    const missing = cols.filter((c) => !known.has(c));
    return missing.length ? `索引「${label}」引用了不存在的字段：${missing.join("、")}，请重新选择索引列` : null;
  };
  for (const r of indexRows.value) {
    if (r.original.primary || r.dropped || !indexChanged(r)) continue;
    const msg = check(r.spec.name.trim() || r.original.name, r.spec.columns);
    if (msg) return msg;
  }
  for (const i of newIndexes.value) {
    if (!i.name.trim() || !i.columns.length) continue;
    const msg = check(i.name.trim(), i.columns);
    if (msg) return msg;
  }
  return null;
}

async function preview() {
  const stale = staleIndexMessage();
  if (stale) { error.value = stale; store.setStatus(stale, "warn"); return; }
  const changes = buildChanges();
  if (!changes.length) { store.setStatus("暂无结构变更", "warn"); return; }
  busy.value = true;
  error.value = "";
  try {
    const script = await api.previewAlterTable(props.tab.conn, refObj.value, changes);
    previewScript.value = script;
    previewText.value = script.statements.join("\n") +
      (script.warnings?.length ? `\n\n-- 注意：${script.warnings.join("；")}` : "");
    store.setStatus(`已生成 ${script.statements.length} 条变更语句`, "ok");
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`SQL 预览失败：${error.value}`, "error");
  } finally {
    busy.value = false;
  }
}

async function apply() {
  if (!changeCount.value) return;
  const stale = staleIndexMessage();
  if (stale) { error.value = stale; store.setStatus(stale, "warn"); return; }
  let script = previewScript.value;
  if (!script?.statements.length) {
    await preview();
    script = previewScript.value;
  }
  if (!script?.statements.length) return;
  const ok = await store.confirm({
    title: `应用表结构变更 · ${refObj.value.name}`,
    message: `将执行以下语句：\n${script.statements.join("\n")}${
      script.warnings?.length ? `\n\n注意：${script.warnings.join("；")}` : ""
    }`,
    danger: true,
    confirmText: "应用变更",
  });
  if (!ok) return;
  busy.value = true;
  try {
    await api.applyScript(props.tab.conn, script);
    store.setStatus("表结构已更新", "ok");
    await load();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`执行失败：${error.value}`, "error");
  } finally {
    busy.value = false;
  }
}

async function copyDDL() {
  if (!ddl.value) { store.setStatus("DDL 为空", "warn"); return; }
  try {
    await navigator.clipboard.writeText(ddl.value);
    store.notify("DDL 已复制", "ok", 1800);
  } catch {
    store.setStatus("剪贴板不可用", "warn");
  }
}
async function copyPreview() {
  if (!previewText.value) return;
  try {
    await navigator.clipboard.writeText(previewText.value);
    store.notify("变更 SQL 已复制", "ok", 1800);
  } catch {
    store.setStatus("剪贴板不可用", "warn");
  }
}

async function applyWithConfirm(title: string, warning: string, script: Script, confirmText: string, requireText?: string, subject?: string) {
  const ok = await store.confirm({
    title,
    message: `${warning}\n\n将执行以下语句：\n${script.statements.join("\n")}${
      (script.warnings?.length ?? 0) ? `\n\n注意：${script.warnings!.join("；")}` : ""
    }`,
    danger: true,
    confirmText,
    requireText,
    subject,
  });
  if (!ok) return false;
  busy.value = true;
  try {
    await api.applyScript(props.tab.conn, script);
    store.setStatus(`${title} 已执行`, "ok");
    return true;
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`执行失败：${error.value}`, "error");
    return false;
  } finally {
    busy.value = false;
  }
}

async function dropObject() {
  try {
    const script = await api.previewDropObject(props.tab.conn, refObj.value);
    const ok = await applyWithConfirm(
      "删除对象",
      `将永久删除 ${refObj.value.database}.${refObj.value.name} 及其结构，此操作不可回滚。`,
      script,
      "删除对象",
      undefined,
      refObj.value.name,
    );
    if (ok) store.closeTab(props.tab.id);
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`删除失败：${error.value}`, "error");
  }
}

async function openDesigner() {
  store.openDesignerTab(props.tab.conn, refObj.value.database, refObj.value);
}
async function rename() {
  const name = await store.promptText({
    title: "重命名对象",
    message: `当前名称：${refObj.value.name}`,
    label: "新名称",
    value: refObj.value.name,
    confirmText: "重命名",
  });
  if (!name || name === refObj.value.name) return;
  try {
    const script = await api.previewRenameTable(props.tab.conn, refObj.value, name);
    const ok = await applyWithConfirm("重命名对象", `把 ${refObj.value.name} 重命名为 ${name}。`, script, "重命名");
    if (!ok) return;
    store.renameObjectTabs(props.tab.conn, refObj.value, name);
    await load();
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`重命名失败：${error.value}`, "error");
  }
}
</script>

<template>
  <div class="sv">
    <div class="toolbar">
      <Icon name="column" :size="15" />
      <strong>{{ refObj.name }}</strong>
      <span class="badge">{{ refObj.database }}</span>
      <span v-if="refObj.schema" class="badge">{{ refObj.schema }}</span>
      <span class="divider-v"></span>
      <button class="btn" :disabled="loading || busy" @click="load()">
        <Icon name="refresh" :size="13" /> 刷新
      </button>
      <button class="btn" @click="tab = 'ddl'; load(true)">
        <Icon name="code" :size="13" /> 查看建表 SQL
      </button>
      <button class="btn" :disabled="busy" @click="openDesigner">
        <Icon name="edit" :size="13" /> 修改结构
      </button>
      <button class="btn" :disabled="busy" @click="rename">
        <Icon name="edit" :size="13" /> 重命名
      </button>
      <span class="grow"></span>
      <span v-if="changeCount" class="badge badge-warn">待应用 {{ changeCount }} 项</span>
      <button class="btn btn-danger" :disabled="busy" @click="dropObject">
        <Icon name="trash" :size="13" /> 删除对象
      </button>
    </div>

    <div v-if="error" class="alert alert-error">
      <Icon name="alert" :size="15" />
      <span class="grow" style="white-space: pre-wrap">{{ error }}</span>
      <button class="btn btn-icon" style="width: 20px; height: 20px" @click="error = ''"><Icon name="close" :size="12" /></button>
    </div>

    <div v-if="loading" class="loading-line" style="padding: 10px"><span class="spinner"></span> 正在读取结构…</div>

    <template v-else-if="schema">
      <div class="meta-row">
        <span class="badge badge-info">{{ colRows.length + newColumns.length }} 个字段</span>
        <span class="badge">{{ indexRows.length + newIndexes.length }} 个索引</span>
        <span class="badge">{{ (schema.foreign_keys || []).length }} 个外键</span>
        <span v-if="schema.engine" class="badge">引擎 {{ schema.engine }}</span>
        <span v-if="schema.charset" class="badge">{{ schema.charset }} / {{ schema.collation }}</span>
        <span v-if="schema.comment" class="dim truncate" :title="schema.comment">{{ schema.comment }}</span>
      </div>

      <div class="subtabs">
        <button class="subtab" :class="{ active: tab === 'columns' }" @click="tab = 'columns'">字段</button>
        <button class="subtab" :class="{ active: tab === 'indexes' }" @click="tab = 'indexes'">索引</button>
        <button class="subtab" :class="{ active: tab === 'fks' }" @click="tab = 'fks'">外键</button>
        <button class="subtab" :class="{ active: tab === 'ddl' }" @click="tab = 'ddl'">DDL</button>
      </div>

      <div class="sv-body scroll">
        <template v-if="tab === 'columns'">
          <div class="row sv-tools">
            <span class="faint" style="font-size: 11px">双击单元格可就地修改；字段类型用下拉框选择，布尔列双击切换</span>
          </div>
          <div class="scroll sv-table">
            <!--
              固定列宽 + 零内边距单元格：双击后就地编辑的输入框正好等于单元格大小。
              之前用 table-layout: auto，输入框自带的固有宽度（约 175px）会反过来把列撑宽，
              于是双击时整张表都跟着「变长」。
            -->
            <table class="data-table design-table sv-col-table">
              <colgroup>
                <col style="width: 44px" />
                <col style="width: 17%" />
                <col style="width: 18%" />
                <col style="width: 58px" />
                <col style="width: 58px" />
                <col style="width: 58px" />
                <col style="width: 15%" />
                <col style="width: 19%" />
                <col style="width: 96px" />
                <col style="width: 40px" />
              </colgroup>
              <thead>
                <tr><th class="cell-num">#</th><th>列名</th><th>类型</th><th class="cell-check">可空</th><th class="cell-check">主键</th><th class="cell-check">自增</th><th>默认值</th><th>注释</th><th>状态</th><th></th></tr>
              </thead>
              <tbody>
                <tr v-for="(r, i) in colRows" :key="r.original.name + i" :class="{ 'row-dropped': r.state === 'drop' }">
                  <td class="dim mono cell-pad cell-num">{{ r.original.position }}</td>
                  <td class="editable-cell" :class="isEditing(i, 'name') ? 'cell-edit' : 'cell-pad'" title="双击修改列名" @dblclick="startEdit(i, 'name')">
                    <input v-if="isEditing(i, 'name')" v-model="r.spec.name" v-focus @blur="finishEdit(r)" @keydown.enter="finishEdit(r)" />
                    <span v-else class="mono"><strong>{{ r.spec.name }}</strong></span>
                  </td>
                  <td class="editable-cell" :class="isEditing(i, 'type') ? 'cell-edit' : 'cell-pad'" title="双击选择字段类型" @dblclick="startEdit(i, 'type')">
                    <select v-if="isEditing(i, 'type')" v-model="r.spec.type" v-focus @change="onTypeChange(r, $event)" @blur="finishEdit(r)">
                      <optgroup v-for="g in typeGroups" :key="g.label" :label="g.label">
                        <option v-for="t in g.options" :key="t" :value="t">{{ t }}</option>
                      </optgroup>
                      <option :value="CUSTOM_TYPE">自定义类型…</option>
                    </select>
                    <span v-else class="mono">{{ r.spec.type }}</span>
                  </td>
                  <td class="cell-pad cell-check" title="双击切换" @dblclick="toggleBool(r, 'nullable')">
                    <span class="badge" :class="r.spec.nullable ? '' : 'badge-accent'">{{ r.spec.nullable ? "YES" : "NO" }}</span>
                  </td>
                  <td class="cell-pad cell-check" title="双击切换" @dblclick="toggleBool(r, 'primary_key')">
                    <span v-if="r.spec.primary_key" class="badge badge-accent">PK</span>
                    <span v-else class="dim">—</span>
                  </td>
                  <td class="cell-pad cell-check" title="双击切换" @dblclick="toggleBool(r, 'auto_increment')">
                    <span v-if="r.spec.auto_increment" class="badge badge-info">AUTO</span>
                    <span v-else class="dim">—</span>
                  </td>
                  <td class="editable-cell" :class="isEditing(i, 'default') ? 'cell-edit' : 'cell-pad'" title="双击修改默认值" @dblclick="startEdit(i, 'default')">
                    <input v-if="isEditing(i, 'default')" v-model="r.spec.default" v-focus placeholder="留空 / NULL" @blur="finishEdit(r)" @keydown.enter="finishEdit(r)" />
                    <span v-else class="dim mono">{{ r.spec.default || "—" }}</span>
                  </td>
                  <td class="editable-cell" :class="isEditing(i, 'comment') ? 'cell-edit' : 'cell-pad'" title="双击修改注释" @dblclick="startEdit(i, 'comment')">
                    <input v-if="isEditing(i, 'comment')" v-model="r.spec.comment" v-focus placeholder="可选" @blur="finishEdit(r)" @keydown.enter="finishEdit(r)" />
                    <span v-else class="dim">{{ r.spec.comment || "—" }}</span>
                  </td>
                  <td class="cell-pad"><span class="badge" :class="r.state === 'drop' ? 'badge-danger' : r.state === 'keep' ? '' : 'badge-warn'">{{ stateLabel(r.state) }}</span></td>
                  <td class="cell-action">
                    <button class="btn btn-icon" :title="r.state === 'drop' ? '取消删除该字段' : '删除该字段'" @click="toggleDropColumn(r)">
                      <Icon :name="r.state === 'drop' ? 'refresh' : 'trash'" :size="12" />
                    </button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <EmptyState v-if="!colRows.length && !newColumns.length" icon="column" title="没有字段信息" :compact="true" />
        </template>

        <template v-else-if="tab === 'indexes'">
          <div class="row sv-tools">
            <button class="btn btn-sm" @click="addIndex"><Icon name="plus" :size="12" /> 新增索引</button>
            <span class="faint" style="font-size: 11px">索引名 / 索引列 / 唯一 都可直接改；索引列从字段下拉选择，多选顺序即索引列顺序</span>
          </div>
          <div class="scroll sv-table">
            <table class="data-table design-table idx-table">
              <colgroup>
                <col style="width: 26%" />
                <col />
                <col style="width: 76px" />
                <col style="width: 88px" />
                <col style="width: 72px" />
                <col style="width: 76px" />
                <col style="width: 40px" />
              </colgroup>
              <thead><tr><th>索引名</th><th>列</th><th class="cell-check">唯一</th><th class="cell-check">主键</th><th>类型</th><th class="cell-check">状态</th><th></th></tr></thead>
              <tbody>
                <tr v-for="r in indexRows" :key="r.original.name" :class="{ 'row-dropped': r.dropped }">
                  <!-- 主键索引只读：DROP INDEX 删不掉主键，各数据库语法差异也大。 -->
                  <td :class="r.original.primary ? 'mono cell-pad' : 'mono'">
                    <input v-if="!r.original.primary" v-model="r.spec.name" :disabled="r.dropped" placeholder="idx_xxx" />
                    <strong v-else>{{ r.original.name }}</strong>
                  </td>
                  <td :class="r.original.primary ? 'mono cell-pad' : ''">
                    <template v-if="r.original.primary">{{ r.original.columns.join(", ") }}</template>
                    <ColumnPicker
                      v-else
                      v-model="r.spec.columns"
                      :options="columnOptions"
                      :disabled="r.dropped"
                      placeholder="选择列（可多选）"
                    />
                  </td>
                  <td class="cell-check">
                    <input v-if="!r.original.primary" type="checkbox" v-model="r.spec.unique" :disabled="r.dropped" />
                    <span v-else class="badge badge-ok">UNIQUE</span>
                  </td>
                  <td class="cell-check">
                    <span v-if="r.original.primary" class="badge badge-accent">PRIMARY</span>
                    <span v-else class="dim">—</span>
                  </td>
                  <td class="dim cell-pad">{{ r.original.index_type || "—" }}</td>
                  <td class="cell-check">
                    <span class="badge" :class="indexState(r) === 'drop' ? 'badge-danger' : indexState(r) === 'keep' ? '' : 'badge-warn'">{{ indexStateLabel(r) }}</span>
                  </td>
                  <td class="cell-action">
                    <button
                      v-if="!r.original.primary"
                      class="btn btn-icon"
                      :title="r.dropped ? '取消删除' : '删除该索引'"
                      @click="toggleDropIndex(r)"
                    >
                      <Icon :name="r.dropped ? 'refresh' : 'trash'" :size="12" />
                    </button>
                  </td>
                </tr>
                <tr v-for="(i, n) in newIndexes" :key="'ni' + n" class="row-added">
                  <td><input v-model="i.name" placeholder="idx_xxx" /></td>
                  <td>
                    <ColumnPicker v-model="i.columns" :options="columnOptions" placeholder="选择列（可多选）" />
                  </td>
                  <td class="cell-check"><input type="checkbox" v-model="i.unique" /></td>
                  <td class="cell-check dim">—</td>
                  <td class="cell-pad dim">—</td>
                  <td class="cell-check"><span class="badge badge-ok">新增</span></td>
                  <td class="cell-action"><button class="btn btn-icon" title="移除" @click="newIndexes.splice(n, 1)"><Icon name="close" :size="12" /></button></td>
                </tr>
              </tbody>
            </table>
          </div>
          <EmptyState v-if="!indexRows.length && !newIndexes.length" icon="index" title="暂无索引" description="点击「新增索引」开始设计。" :compact="true" />
        </template>

        <template v-else-if="tab === 'fks'">
          <table class="data-table" v-if="(schema.foreign_keys || []).length">
            <thead><tr><th>约束名</th><th>本表列</th><th>引用表</th><th>引用列</th></tr></thead>
            <tbody>
              <tr v-for="f in schema.foreign_keys" :key="f.name">
                <td class="mono"><strong>{{ f.name }}</strong></td>
                <td class="mono">{{ f.columns.join(", ") }}</td>
                <td class="mono">{{ f.ref_database ? f.ref_database + "." : "" }}{{ f.ref_table }}</td>
                <td class="mono">{{ f.ref_columns.join(", ") }}</td>
              </tr>
            </tbody>
          </table>
          <EmptyState v-else icon="link" title="暂无外键" description="该对象没有声明外键约束。" :compact="true" />
        </template>

        <template v-else>
          <div class="ddl-box">
            <div class="row" style="margin-bottom: 8px">
              <Icon name="code" :size="14" />
              <strong style="font-size: 12px">建表语句</strong>
              <span class="grow"></span>
              <button class="btn btn-sm" @click="copyDDL"><Icon name="copy" :size="12" /> 复制</button>
            </div>
            <pre class="code">{{ ddl || "（该数据库未提供 DDL）" }}</pre>
          </div>
        </template>
      </div>

      <div v-if="changeCount" class="change-panel">
        <div class="row wrap" style="gap: 6px">
          <Icon name="code" :size="13" />
          <strong style="font-size: 12px">待应用变更 {{ changeCount }} 项</strong>
          <span class="grow"></span>
          <button class="btn btn-sm" :disabled="busy" @click="preview"><Icon name="eye" :size="12" /> 生成 SQL 预览</button>
          <button class="btn btn-sm" :disabled="!previewText" @click="copyPreview"><Icon name="copy" :size="12" /> 复制</button>
          <button class="btn btn-sm" :disabled="busy" @click="discard"><Icon name="close" :size="12" /> 放弃修改</button>
          <button class="btn btn-sm btn-primary" :disabled="busy" @click="apply"><Icon name="save" :size="12" /> 应用变更</button>
        </div>
        <pre v-if="previewText" class="code change-preview">{{ previewText }}</pre>
        <span v-else class="field-hint">先「生成 SQL 预览」查看将要执行的 DDL，确认无误后再「应用变更」。</span>
      </div>
    </template>

    <EmptyState v-else icon="column" title="无法读取结构" description="请检查连接状态或该对象是否仍存在。" :compact="true">
      <button class="btn btn-sm" @click="load()">重试</button>
    </EmptyState>
  </div>
</template>

<style scoped>
.sv { display: flex; flex-direction: column; height: 100%; min-height: 0; min-width: 0; width: 100%; padding: 8px; gap: 8px; overflow: hidden; }
.sv > .toolbar { border: 1px solid var(--border); border-radius: var(--radius); padding: 7px 9px; flex-shrink: 0; }
.meta-row { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; flex-shrink: 0; }
.sv-body { flex: 1; min-height: 0; min-width: 0; border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface); overflow: auto; }
.sv-tools { padding: 6px 8px; gap: 8px; flex-wrap: wrap; }
.sv-table { border-top: 1px solid var(--border); min-width: 0; }
.editable-cell { cursor: text; }
.editable-cell:hover { background: var(--accent-soft); }
/* 字段表：固定列宽（colgroup）+ 就地编辑。
   列宽不再由内容决定，双击编辑时整张表不会跟着「变长」。 */
.sv-col-table { min-width: 880px; }
.sv-col-table td.cell-pad { padding: 5px 8px; line-height: 18px; }
/* 进入编辑态的单元格：输入框绝对定位铺满整个单元格。
   行高由同一行的徽标单元格撑起（约 34px），输入框若留在文档流里会矮一截，
   绝对定位后与单元格严丝合缝，且单元格尺寸不随编辑状态变化。 */
.sv-col-table td.cell-edit { position: relative; padding: 0; }
.sv-col-table td.cell-edit > input,
.sv-col-table td.cell-edit > select { position: absolute; inset: 0; width: 100%; height: 100%; }
/* 索引表：输入框铺满单元格（通用规则见 style.css 的 .design-table），
   窄面板下横向滚动而不是把列压扁。 */
.idx-table { min-width: 640px; }
/* 行高取齐：只读行（主键索引）只有徽标，编辑行有输入框/多选控件，
   不锁定最小行高时两类行会差几像素。 */
.idx-table tbody tr { height: 32px; }
.row-dropped td { opacity: .55; text-decoration: line-through; }
.row-added { background: var(--accent-soft); }
.change-panel { flex-shrink: 0; max-height: 220px; overflow: auto; border: 1px solid var(--accent); border-radius: var(--radius); padding: 8px 10px; background: var(--surface-2); }
.change-preview { margin: 8px 0 0; padding: 8px; background: var(--bg); border: 1px solid var(--border); border-radius: var(--radius-sm); font-size: 11px; line-height: 1.6; white-space: pre-wrap; max-height: 140px; overflow: auto; }
.ddl-box { padding: 12px; }
.ddl-box pre { background: var(--bg); border: 1px solid var(--border); border-radius: var(--radius-sm); padding: 12px; font-size: 11px; line-height: 1.7; overflow: auto; white-space: pre-wrap; word-break: break-word; }
</style>
