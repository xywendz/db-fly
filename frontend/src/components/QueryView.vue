<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from "vue";
import { useWorkspace, type Tab } from "@/stores/workspace";
import { useSettings } from "@/stores/settings";
import * as api from "@/api/client";
import type { QueryOutcome, SavedQuery } from "@/types/domain";
import ResultGrid from "./ResultGrid.vue";
import SqlEditor from "./SqlEditor.vue";
import Icon from "./ui/Icon.vue";

const props = defineProps<{ tab: Tab }>();
const store = useWorkspace();
const settings = useSettings();

const outcome = ref<QueryOutcome | null>(null);
const loading = ref(false);
const error = ref("");
const editor = ref<InstanceType<typeof SqlEditor> | null>(null);
// 翻页沿用上一次执行真正提交的文本（可能是鼠标选中的片段），避免选中态变化后翻页查到别的语句。
const lastRunText = ref("");
// 库：从库节点打开时由 tab.database 预选，之后的选择回写到页签，
// 这样切走再切回（App.vue 按 tab.id 重建组件）仍然保持。
const database = ref(props.tab.database ?? "");
const editorHeight = ref(180);
const showSave = ref(false);
const saving = ref(false);
const saveName = ref("");

const conn = computed(() => store.connections.find((c) => c.name === props.tab.conn));
const databases = computed(() => store.dbCache[props.tab.conn] || []);
const language = computed(() => {
  switch (conn.value?.kind) {
    case "mongodb": return "mongo_filter";
    case "redis": return "redis";
    case "elasticsearch": return "es_dsl";
    default: return "sql";
  }
});
const sql = computed({
  get: () => props.tab.sql ?? "",
  set: (v: string) => { props.tab.sql = v; props.tab.dirty = true; },
});
const placeholder = computed(() => language.value === "es_dsl"
  ? '输入 JSON DSL，例如 {"index":"users","query":{"match_all":{}},"size":100}  ·  Ctrl+Enter 执行 · Ctrl+Space 提示'
  : `在此输入 ${language.value} 语句…  Ctrl+Enter 执行 · Ctrl+Space 提示`);
const rowCount = computed(() => outcome.value?.pages.reduce((n, p) => n + (p.rows?.length ?? 0), 0) ?? 0);

// 查询页分页：每页重新执行查询，由后端把 offset / max_rows 下推到数据库。
// Redis 命令没有通用分页语义，因此仅对 SQL / Mongo filter / ES DSL 开放。
const pageSize = ref(settings.state.pageSize || 200);
const page = ref(1);
const pagingSupported = computed(() => ["sql", "mongo_filter", "es_dsl"].includes(language.value));
const maxPageRows = computed(() =>
  Math.max(0, ...(outcome.value?.pages ?? []).map((p) => p.rows?.length ?? 0)),
);
const canPrev = computed(() => page.value > 1);
const canNext = computed(() => pagingSupported.value && maxPageRows.value >= pageSize.value);

// 去掉注释与字符串后按分句判断，命中 UPDATE / DELETE 时结果区展示影响行数。
function hasMutation(text: string) {
  const cleaned = text
    .replace(/\/\*[\s\S]*?\*\//g, " ")
    .replace(/--[^\n]*/g, " ")
    .replace(/'(?:\\.|''|[^'\\])*'/g, "''")
    .replace(/"(?:\\.|""|[^"\\])*"/g, '""');
  return cleaned.split(";").some((s) => /^\s*(UPDATE|DELETE)\b/i.test(s.trim()));
}
const executedMutation = ref(false);
const affectedCount = computed(() => outcome.value?.summary.affected ?? 0);

watch(database, (v) => {
  props.tab.database = v || undefined;
});

onMounted(() => {
  // 库节点直接打开查询页时，树可能还没加载过库列表（例如搜索态），补一次以便下拉能显示选中项。
  if (!store.dbCache[props.tab.conn]) store.loadDatabases(props.tab.conn).catch(() => {});
});

async function run(explain: boolean, delta = 0) {
  // 鼠标选中语句时只执行选中片段（含行号拖选），未选中则执行编辑器全文。
  // 翻页必须用执行时提交的原文，不能跟随之后的选中态变化。
  const text = delta === 0 ? (editor.value?.getRunText() ?? sql.value) : lastRunText.value;
  if (!text.trim()) {
    error.value = "请输入要执行的语句。";
    return;
  }
  // 翻页只在已有查询结果上进行；执行计划与写语句不分页。
  if (delta !== 0 && (!outcome.value || executedMutation.value)) return;
  const nextPage = delta === 0 ? 1 : page.value + delta;
  if (nextPage < 1 || (delta > 0 && !canNext.value)) return;
  const paged = !explain && pagingSupported.value;

  loading.value = true;
  error.value = "";
  if (delta === 0) {
    outcome.value = null;
    lastRunText.value = text;
  }
  executedMutation.value = hasMutation(text);
  try {
    const req = {
      conn: props.tab.conn,
      query: {
        language: language.value,
        text,
        database: database.value || undefined,
        ...(paged
          ? {
              offset: (nextPage - 1) * pageSize.value,
              max_rows: pageSize.value,
              page_text: true,
            }
          : {}),
      },
    };
    outcome.value = explain ? await api.explainQuery(req) : await api.executeQuery(req);
    page.value = nextPage;
    props.tab.dirty = false;
    const summary = explain
      ? "执行计划完成"
      : executedMutation.value
        ? `执行完成 · 影响 ${affectedCount.value} 行`
        : paged
          ? `查询完成 · 第 ${nextPage} 页 · ${rowCount.value} 行`
          : `查询完成 · ${rowCount.value} 行`;
    store.setStatus(summary, "ok");
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    store.setStatus(`查询失败：${error.value}`, "error");
  } finally {
    loading.value = false;
  }
}

function goPage(delta: number) {
  run(false, delta);
}

function onPageSizeChange(e: Event) {
  const next = Math.max(10, Math.min(5000, Number((e.target as HTMLInputElement).value) || pageSize.value));
  pageSize.value = next;
  settings.update({ pageSize: next });
  if (outcome.value) run(false);
}

function clearResult() {
  outcome.value = null;
  executedMutation.value = false;
  error.value = "";
  page.value = 1;
  lastRunText.value = "";
}

async function saveFavorite() {
  if (!saveName.value.trim()) return;
  saving.value = true;
  try {
    const q: Omit<SavedQuery, "updated_at"> = {
      id: "",
      name: saveName.value.trim(),
      connection: props.tab.conn,
      database: database.value || undefined,
      language: language.value,
      text: sql.value,
    };
    await api.saveSavedQuery(q);
    store.notify(`已收藏「${q.name}」`, "ok");
    showSave.value = false;
    saveName.value = "";
  } catch (e: any) {
    store.setStatus(e?.message ?? "收藏失败", "error");
  } finally {
    saving.value = false;
  }
}

// 编辑器 / 结果区高度拖拽
let resizeState: { startY: number; startH: number } | null = null;
function startResize(e: MouseEvent) {
  resizeState = { startY: e.clientY, startH: editorHeight.value };
  window.addEventListener("mousemove", onResize);
  window.addEventListener("mouseup", stopResize);
}
function onResize(e: MouseEvent) {
  if (!resizeState) return;
  editorHeight.value = Math.max(90, Math.min(600, resizeState.startH + e.clientY - resizeState.startY));
}
function stopResize() {
  resizeState = null;
  window.removeEventListener("mousemove", onResize);
  window.removeEventListener("mouseup", stopResize);
}
onUnmounted(stopResize);
</script>

<template>
  <div class="qv">
    <div class="toolbar qv-bar">
      <button class="btn btn-primary" :disabled="loading" title="执行选中语句（未选中则执行全部）· Ctrl+Enter" @click="run(false)">
        <span v-if="loading" class="spinner" style="width: 12px; height: 12px"></span>
        <Icon v-else name="play" :size="13" /> 执行
      </button>
      <button class="btn" :disabled="loading" title="查看执行计划（选中时仅解释选中语句）" @click="run(true)">
        <Icon name="bolt" :size="13" /> 解释
      </button>
      <span class="divider-v"></span>
      <button class="btn" title="保存当前语句为收藏" @click="showSave = !showSave">
        <Icon name="star" :size="13" /> 收藏
      </button>
      <button class="btn" :disabled="!outcome && !error" title="清空结果" @click="clearResult">
        <Icon name="close" :size="13" /> 清空
      </button>

      <span class="divider-v"></span>
      <span class="dim" style="font-size: 11px">数据库</span>
      <select v-model="database" style="min-width: 120px; max-width: 180px" :disabled="!databases.length">
        <option value="">（连接默认）</option>
        <option v-for="d in databases" :key="d.name" :value="d.name">{{ d.name }}</option>
      </select>

      <template v-if="pagingSupported && (outcome || loading) && !executedMutation">
        <span class="divider-v"></span>
        <button class="btn btn-icon" :disabled="loading || !canPrev" title="上一页（重新执行查询）" @click="goPage(-1)">
          <Icon name="chevron-left" :size="14" />
        </button>
        <span class="nowrap dim">第 {{ page }} 页</span>
        <button class="btn btn-icon" :disabled="loading || !canNext" title="下一页（重新执行查询）" @click="goPage(1)">
          <Icon name="chevron-right" :size="14" />
        </button>
        <span class="dim" style="font-size: 11px">每页</span>
        <input type="number" :value="pageSize" style="width: 70px" min="10" max="5000" title="每页行数（修改后从第 1 页重新查询）" @change="onPageSizeChange" />
      </template>

      <span class="grow"></span>
      <span class="badge badge-accent">{{ language }}</span>
      <span class="badge">{{ conn?.name || props.tab.conn }}</span>
      <span v-if="conn?.read_only" class="badge badge-warn"><Icon name="shield" :size="11" /> 只读</span>
      <span v-if="outcome" class="badge badge-ok">{{ executedMutation ? `影响 ${affectedCount} 行` : `${rowCount} 行` }} · {{ outcome.summary.duration_ms }} ms</span>
    </div>

    <div v-if="showSave" class="save-bar">
      <Icon name="star" :size="14" />
      <span class="dim nowrap">收藏名称</span>
      <input v-model="saveName" style="width: 220px" placeholder="例如：每日活跃用户统计" @keydown.enter="saveFavorite" />
      <button class="btn btn-sm btn-primary" :disabled="saving || !saveName.trim()" @click="saveFavorite">保存</button>
      <button class="btn btn-sm" @click="showSave = false">取消</button>
    </div>

    <SqlEditor
      ref="editor"
      v-model="sql"
      :language="language"
      :conn="props.tab.conn"
      :database="database"
      :height="editorHeight"
      :placeholder="placeholder"
      @run="run(false)"
    />

    <div class="h-splitter" title="拖动调整编辑器高度" @mousedown.prevent="startResize"></div>

    <div v-if="error" class="alert alert-error" style="margin: 8px 10px 0">
      <Icon name="alert" :size="15" />
      <span class="grow" style="white-space: pre-wrap; word-break: break-word">{{ error }}</span>
      <button class="btn btn-icon" style="width: 20px; height: 20px" title="关闭" @click="error = ''">
        <Icon name="close" :size="12" />
      </button>
    </div>

    <div class="result-pane">
      <ResultGrid :outcome="outcome" :loading="loading" :mutation-statement="executedMutation" />
    </div>
  </div>
</template>

<style scoped>
.qv { display: flex; flex-direction: column; height: 100%; min-height: 0; padding: 8px; gap: 0; }
.qv-bar { border: 1px solid var(--border); border-radius: var(--radius) var(--radius) 0 0; padding: 7px 9px; }
.save-bar { display: flex; align-items: center; gap: 8px; padding: 7px 10px; background: var(--surface-2); border: 1px solid var(--border); border-top: 0; flex-shrink: 0; }
.h-splitter { height: 6px; cursor: row-resize; background: var(--border); flex-shrink: 0; border-radius: 2px; margin: 2px 0; }
.h-splitter:hover { background: var(--accent); }
.result-pane { flex: 1; min-height: 0; display: flex; }
</style>
