<script setup lang="ts">
import { computed, nextTick, ref, watch } from "vue";
import { useWorkspace, type Tab } from "@/stores/workspace";
import * as api from "@/api/client";
import type { ImportOutcomeDTO, ImportProgressEvent } from "@/types/domain";
import Icon from "./ui/Icon.vue";
import EmptyState from "./ui/EmptyState.vue";
import { pickImportFile, runtimeMode } from "@/runtime";

const props = defineProps<{ tab: Tab }>();
const store = useWorkspace();

const STEPS = ["选择目标", "选择文件", "导入选项", "执行结果"];
const FORMATS = [
  { value: "csv", label: "CSV（逗号分隔）" },
  { value: "tsv", label: "TSV（制表符分隔）" },
  { value: "sql", label: "SQL 脚本" },
  { value: "xlsx", label: "Excel (XLSX)" },
  { value: "json", label: "JSON / NDJSON" },
];

const step = ref(1);
const connName = ref(props.tab.conn);
const dbName = ref(props.tab.database ?? "");
const tableName = ref(props.tab.table ?? "");
const path = ref("");
const pickedName = ref("");
const source = ref<"file" | "text">("file"); // 导入来源：默认选择文件
const pastedText = ref("");
const format = ref(props.tab.format || "sql");
const sheet = ref("");
// 连接类型感知：关系型支持全部格式；文档/键值库没有 SQL 概念，导入不提供 SQL 脚本。
const kind = computed(() => store.connections.find((c) => c.name === connName.value)?.kind ?? "");
const isES = computed(() => kind.value === "elasticsearch");
const isRelational = computed(() => !["mongodb", "redis", "elasticsearch"].includes(kind.value));
const importFormats = computed(() => (isRelational.value ? FORMATS : FORMATS.filter((f) => f.value !== "sql")));
// 切换到非关系型连接时，若之前选了 SQL 格式则回退到 CSV，避免无效选择。
// 同时在当前连接下预加载全部数据库，供目标数据库下拉框选择。
watch(connName, () => {
  if (!isRelational.value && format.value === "sql") format.value = "csv";
  if (connName.value) store.loadDatabases(connName.value).catch(() => {});
}, { immediate: true });
// 切到不支持粘贴的文本格式（CSV/TSV/Excel）时，自动回到文件模式，避免隐藏的来源导致空导入。
watch(format, () => {
  if (!canPasteText.value) source.value = "file";
  if (!canAutoCreate.value) autoCreateTable.value = false;
});
const hasHeader = ref(true);
const batchSize = ref(500);
const transaction = ref(true);
const autoCreateTable = ref(false);
const dryRun = ref(true);
const busy = ref(false);
const result = ref<ImportOutcomeDTO | null>(null);
const error = ref("");
const importProgress = ref<ImportProgressEvent | null>(null);
let unsubscribeProgress: (() => void) | null = null;

// 执行历史：按语句顺序累积，最新一条追加在末尾，滚动条始终停在最下面。
interface SqlLogEntry {
  index: number;
  sql: string;
  truncated: boolean;
  status: "running" | "ok" | "error";
  error?: string;
}
const sqlLog = ref<SqlLogEntry[]>([]);
const logTotal = ref(0);
const logFailed = ref(false);
const logEl = ref<HTMLElement | null>(null);

function scrollLogToBottom() {
  nextTick(() => {
    const el = logEl.value;
    if (el) el.scrollTop = el.scrollHeight;
  });
}

// 把「正在执行」的条目收尾：成功则全部标记为 ok，失败则把当前条目标记为 error。
function settleLog(status: "ok" | "error", message?: string) {
  for (const entry of sqlLog.value) {
    if (entry.status !== "running") continue;
    entry.status = status;
    if (status === "error") entry.error = message;
  }
}

function applyProgress(p: ImportProgressEvent) {
  if (p.total) logTotal.value = p.total;
  if (p.stage === "executing") {
    // 上一条已执行完（事务内尚未提交），紧接着追加当前这一条。
    const prev = sqlLog.value[sqlLog.value.length - 1];
    if (prev && prev.status === "running") prev.status = "ok";
    sqlLog.value.push({
      index: p.index,
      sql: p.sql ?? "",
      truncated: !!p.truncated,
      status: "running",
    });
    scrollLogToBottom();
    return;
  }
  if (p.stage === "failed") {
    const last = sqlLog.value[sqlLog.value.length - 1];
    if (last && last.index === p.index) {
      last.status = "error";
      last.error = p.error;
    } else {
      sqlLog.value.push({
        index: p.index,
        sql: p.sql ?? "",
        truncated: !!p.truncated,
        status: "error",
        error: p.error,
      });
    }
    logFailed.value = true;
    scrollLogToBottom();
    return;
  }
  if (p.stage === "succeeded") {
    settleLog("ok");
    scrollLogToBottom();
  }
}

const progressLabel = computed(() => {
  const p = importProgress.value;
  if (!p) return "正在执行导入sql语句，请勿重复操作…";
  if (p.stage === "started") return `正在准备导入 · 共 ${p.total} 条语句`;
  if (p.stage === "executing") {
    return `正在执行第 ${p.index} / ${p.total} 条 · 已完成 ${p.applied} 条`;
  }
  if (p.stage === "succeeded") return `导入完成 · 共 ${p.total} 条语句`;
  return `导入失败于第 ${p.index} / ${p.total} 条`;
});

const databases = computed(() => store.dbCache[connName.value] || []);
// 保留页签带入的库名，避免缓存尚未加载时下拉框显示为空。
const databaseNames = computed(() => {
  const names = databases.value.map((d) => d.name);
  if (dbName.value && !names.includes(dbName.value)) names.unshift(dbName.value);
  return names;
});
const tables = computed(() =>
  dbName.value ? store.objectsCache[store.cacheKey(connName.value, dbName.value)] || [] : [],
);
const needHeader = computed(() => format.value === "csv" || format.value === "tsv" || format.value === "xlsx");
// 粘贴文本只支持 SQL / JSON；其余格式（含 Excel）仍只能选择文件。
const canPasteText = computed(() => format.value === "sql" || format.value === "json");
// 自动建表仅对结构化数据有意义，且需要关系型模块提供建表能力。
const canAutoCreate = computed(
  () => isRelational.value && format.value !== "sql",
);
// 关系型模块都声明了事务能力；文档/键值型没有事务，界面不宣称「单事务」。
const txMode = computed(() => transaction.value && isRelational.value);
const formatLabel = computed(() => FORMATS.find((f) => f.value === format.value)?.label ?? format.value);
const pastePlaceholder = computed(() => format.value === "sql"
  ? "CREATE TABLE t (...);\nINSERT INTO t VALUES (...);"
  : '[{ "id": 1, "name": "alice" },\n { "id": 2, "name": "bob" }]');

// 各步骤的说明统一收进「?」浮层提示（与设置页 / 连接对话框一致），不再占用正文。
const targetTip = computed(() => {
  if (isES.value && format.value !== "sql") {
    return "Elasticsearch 每批数据通过 _bulk NDJSON 一次写入；JSON / NDJSON 文件每行一个文档，可带 _id 指定文档 ID（不会写入 _source）。先「预览」核对将要发送的 bulk 内容再导入。";
  }
  if (format.value === "sql") {
    return "SQL 脚本可自带建库 / 建表语句（如 CREATE DATABASE、CREATE TABLE），因此目标库与表均可留空；若未选库且脚本中也没有建库 / 建表语句，导入会报错。";
  }
  return "数据文件（CSV / TSV / Excel / JSON）默认写入已存在的目标表；勾选「自动创建表」后，目标表不存在时可按文件列推断类型自动建表。请填写目标数据库与表名。";
});
const filePathTip = computed(() => runtimeMode === "web"
  ? "文件已上传到服务端临时目录，重新选择即可替换；关闭服务后自动清理。"
  : "已通过系统文件对话框选择，路径会自动填入；如需也可手动粘贴完整路径。");
const pasteTip = computed(() => format.value === "sql"
  ? "多条 SQL 按顺序执行，可自带建库 / 建表语句。"
  : "支持 JSON 对象数组或每行一个 JSON 对象（NDJSON）。");
const batchTip = "每批写入的行数。单事务模式下整份文件一次性提交，本设置不生效。";
const autoCreateTip = "目标表不存在时按采样行推断列类型：整数→INTEGER、小数→DECIMAL(18,4)、其余默认 VARCHAR(255)；已存在的表不会被覆盖，仅追加数据。勾选后目标表可直接输入新表名。";
const txTip = computed(() => {
  if (isES.value) return "Elasticsearch 没有跨文档事务：每批一次 _bulk，逐条动作各自原子；失败时会在结果中列出具体错误。";
  if (format.value === "sql") return "整篇脚本在同一个事务中顺序执行，任一条失败即回滚，不会留下半截数据；MySQL 的 DDL（CREATE / ALTER / DROP / TRUNCATE）会隐式提交，无法随事务回滚。";
  return "整个导入在一个事务内完成，任一条语句失败则整体回滚，不会留下半截数据。";
});

// 「?」提示：鼠标移入或键盘聚焦即显示，浮层挂在 body 上，不受滚动区裁切。
const tip = ref<{ text: string; x: number; y: number } | null>(null);
function updateTip(e: Event) {
  const el = (e.target as HTMLElement | null)?.closest?.(".imp-tip") as HTMLElement | null;
  if (!el) { tip.value = null; return; }
  const rect = el.getBoundingClientRect();
  const half = 150;
  tip.value = {
    text: el.dataset.tip || "",
    x: Math.min(Math.max(rect.left + rect.width / 2, half + 8), window.innerWidth - half - 8),
    y: rect.top,
  };
}
function hideTip() { tip.value = null; }

// GUI 模式走 Wails 原生文件对话框；Web 模式走浏览器选文件 + /api/upload 上传。
async function pickFile() {
  error.value = "";
  try {
    const picked = await pickImportFile();
    if (!picked) return;
    path.value = picked.path;
    pickedName.value = picked.name;
    const lower = picked.name.toLowerCase();
    const detected =
      lower.endsWith(".tsv") ? "tsv" :
      lower.endsWith(".sql") ? "sql" :
      lower.endsWith(".xlsx") || lower.endsWith(".xlsm") ? "xlsx" :
      lower.endsWith(".json") || lower.endsWith(".ndjson") ? "json" :
      lower.endsWith(".csv") ? "csv" : "";
    if (detected) format.value = detected;
  } catch (e: any) {
    error.value = e?.message ?? String(e);
  }
}

function importSourceReady(): boolean {
  if (source.value === "text") {
    if (!canPasteText.value) { error.value = "当前格式不支持粘贴文本"; return false; }
    if (!pastedText.value.trim()) { error.value = "请粘贴要导入的 SQL / JSON 文本"; return false; }
    return true;
  }
  if (!path.value.trim()) { error.value = "请先选择要导入的文件"; return false; }
  return true;
}

function next() {
  error.value = "";
  if (step.value === 1) {
    if (!connName.value) { error.value = "请选择目标连接"; return; }
    // SQL 脚本可自带建库 / 建表语句，目标库与表可留空；数据文件仍需指定目标表
    // （自动建表开启时表也不存在，但表名必须填，用于建表）。
    if (format.value !== "sql") {
      if (!dbName.value.trim()) { error.value = "请填写目标数据库"; return; }
      if (!tableName.value.trim()) { error.value = "请填写目标表"; return; }
    }
  } else if (step.value === 2) {
    if (!importSourceReady()) return;
  }
  step.value = Math.min(4, step.value + 1);
}
function prev() { error.value = ""; step.value = Math.max(1, step.value - 1); }
function goto(n: number) { if (n <= step.value) { step.value = n; error.value = ""; } }

// dry=true 进入「预览」模式（只生成预览，不写库）；dry=false 执行「导入数据」（真实写入）。
async function run(dry: boolean) {
  error.value = "";
  importProgress.value = null;
  unsubscribeProgress?.();
  unsubscribeProgress = null;
  if (!importSourceReady()) { step.value = 2; return; }
  dryRun.value = dry;
  const jobID = api.newImportJobID();
  busy.value = true;
  result.value = null;
  sqlLog.value = [];
  logTotal.value = 0;
  logFailed.value = false;
  step.value = 4;
  if (!dry) {
    unsubscribeProgress = api.onImportProgress((p) => {
      if (p.job_id !== jobID) return;
      importProgress.value = p;
      applyProgress(p);
    });
  }
  try {
    result.value = await api.importFile({
      conn: connName.value,
      ref: { database: dbName.value.trim(), name: tableName.value.trim() },
      path: source.value === "file" ? path.value.trim() : "",
      text: source.value === "text" ? pastedText.value : undefined,
      format: format.value,
      sheet: sheet.value || undefined,
      has_header: hasHeader.value,
      batch_size: batchSize.value,
      transaction: transaction.value,
      dry_run: dry,
      auto_create_table: autoCreateTable.value,
      job_id: jobID,
    });
    settleLog("ok");
    store.setStatus(dry ? "导入预览完成" : `导入完成 · ${result.value.applied} 行`, "ok");
  } catch (e: any) {
    error.value = e?.message ?? String(e);
    settleLog("error", error.value);
    store.setStatus(`导入失败：${error.value}`, "error");
  } finally {
    unsubscribeProgress?.();
    unsubscribeProgress = null;
    importProgress.value = null;
    busy.value = false;
    scrollLogToBottom();
  }
}

function restart() {
  result.value = null;
  error.value = "";
  path.value = "";
  pickedName.value = "";
  source.value = "file";
  pastedText.value = "";
  autoCreateTable.value = false;
  dryRun.value = true;
  sqlLog.value = [];
  logTotal.value = 0;
  logFailed.value = false;
  step.value = 1;
}
</script>

<template>
  <div class="import-page">
    <div class="toolbar page-head">
      <Icon name="upload" :size="15" />
      <strong>导入数据</strong>
      <span class="badge">{{ connName }}</span>
      <span v-if="dbName" class="badge">{{ dbName }}</span>
      <span v-if="tableName" class="badge badge-accent">{{ tableName }}</span>
      <span class="grow"></span>
      <span class="faint" style="font-size: 11px">按步骤配置，先预览再写入</span>
    </div>

    <div class="stepper">
      <button
        v-for="(s, i) in STEPS"
        :key="s"
        class="step"
        :class="{ active: step === i + 1, done: step > i + 1 }"
        :disabled="i + 1 > step || busy"
        @click="goto(i + 1)"
      >
        <span class="step-no">{{ step > i + 1 ? "✓" : i + 1 }}</span>
        <span>{{ s }}</span>
      </button>
    </div>

    <div
      class="page-body scroll"
      @mouseover="updateTip"
      @mouseout="updateTip"
      @focusin="updateTip"
      @focusout="hideTip"
    >
      <template v-if="step === 1">
        <div class="card">
          <div class="card-head"><Icon name="database" :size="14" /><h4>导入目标</h4></div>
          <div class="card-body form-grid">
            <div class="field">
              <label class="field-label">目标连接 *</label>
              <select v-model="connName"><option v-for="c in store.connections" :key="c.name" :value="c.name">{{ c.name }}</option></select>
            </div>
            <div class="field">
              <label class="field-label">
                文件格式
                <span class="imp-tip" tabindex="0" :data-tip="targetTip">?</span>
              </label>
              <select v-model="format"><option v-for="f in importFormats" :key="f.value" :value="f.value">{{ f.label }}</option></select>
            </div>
            <div class="field">
              <label class="field-label">目标数据库<span v-if="format !== 'sql'" class="req"> *</span></label>
              <select v-model="dbName">
                <option value="">{{ format === 'sql' ? '数据库（SQL 可留空）' : '请选择数据库' }}</option>
                <option v-for="name in databaseNames" :key="name" :value="name">{{ name }}</option>
              </select>
            </div>
            <div class="field">
              <label class="field-label">{{ isRelational ? '目标表' : isES ? '目标索引' : '目标集合' }}<span v-if="format !== 'sql'" class="req"> *</span></label>
              <select v-if="!(autoCreateTable && canAutoCreate)" v-model="tableName">
                <option value="">{{ dbName ? `选择${isRelational ? '表' : isES ? '索引' : '集合'}…` : '请先选择数据库' }}</option>
                <option v-for="t in tables" :key="t.name" :value="t.name">{{ t.name }}</option>
              </select>
              <input v-else v-model="tableName" class="mono" placeholder="输入要新建的表名" />
            </div>
            <label v-if="canAutoCreate" class="check-line span-2 auto-create-line">
              <input type="checkbox" v-model="autoCreateTable" /> 自动创建表（目标表不存在时按文件列推断类型新建）
              <span class="imp-tip" tabindex="0" :data-tip="autoCreateTip">?</span>
            </label>
          </div>
        </div>
      </template>

      <template v-else-if="step === 2">
        <div class="card">
          <div class="card-head"><Icon name="file" :size="14" /><h4>选择导入来源 · {{ formatLabel }}</h4></div>
          <div class="card-body col" style="gap: 10px">
            <div class="source-tabs">
              <button type="button" class="source-tab" :class="{ active: source === 'file' }" @click="source = 'file'">
                <Icon name="file" :size="13" /> 选择文件（默认）
              </button>
              <button
                v-if="canPasteText"
                type="button"
                class="source-tab"
                :class="{ active: source === 'text' }"
                @click="source = 'text'"
              >
                <Icon name="edit" :size="13" /> 粘贴文本
              </button>
            </div>
            <template v-if="source === 'file'">
            <button type="button" class="file-picker" @click="pickFile">
              <Icon name="upload" :size="20" />
              <span class="col" style="gap: 2px">
                <strong>{{ pickedName || "点击选择本地文件" }}</strong>
                <small class="faint">支持 CSV / TSV / SQL / XLSX / JSON，选择后按扩展名自动识别格式</small>
              </span>
            </button>
            <div class="field">
              <label class="field-label">
                {{ runtimeMode === "web" ? "服务端临时文件路径 *" : "文件绝对路径 *" }}
                <span class="imp-tip" tabindex="0" :data-tip="filePathTip">?</span>
              </label>
              <div class="row" style="gap: 6px">
                <Icon name="file" :size="15" class="dim" />
                <input
                  v-model="path"
                  class="grow mono"
                  :readonly="runtimeMode === 'web'"
                  :placeholder="runtimeMode === 'web' ? '请点击上方按钮上传文件' : 'D:\\data\\users.csv'"
                />
              </div>
            </div>
            </template>
            <div v-else class="field">
              <label class="field-label">
                粘贴 {{ format === 'sql' ? 'SQL 脚本' : 'JSON / NDJSON' }} 文本 *
                <span class="imp-tip" tabindex="0" :data-tip="pasteTip">?</span>
              </label>
              <textarea
                v-model="pastedText"
                class="mono import-textarea"
                rows="14"
                :placeholder="pastePlaceholder"
              ></textarea>
            </div>
          </div>
        </div>
      </template>

      <template v-else-if="step === 3">
        <div class="card">
          <div class="card-head"><Icon name="settings" :size="14" /><h4>导入选项</h4></div>
          <div class="card-body form-grid">
            <div v-if="format === 'xlsx'" class="field">
              <label class="field-label">工作表名</label>
              <input v-model="sheet" placeholder="留空使用第一个工作表" />
            </div>
            <div class="field">
              <label class="field-label">
                每批行数
                <span class="imp-tip" tabindex="0" :data-tip="batchTip">?</span>
              </label>
              <input v-model.number="batchSize" type="number" min="1" max="10000" :disabled="txMode && format !== 'sql'" />
            </div>
            <div class="col span-2" style="gap: 8px">
              <label v-if="needHeader" class="check-line"><input type="checkbox" v-model="hasHeader" /> 首行为表头（列名）</label>
              <label v-if="canAutoCreate" class="check-line">
                <input type="checkbox" v-model="autoCreateTable" /> 自动创建表
                <span class="imp-tip" tabindex="0" :data-tip="autoCreateTip">?</span>
              </label>
              <label v-if="!isES" class="check-line">
                <input type="checkbox" v-model="transaction" /> 使用事务
                <span class="imp-tip" tabindex="0" :data-tip="txTip">?</span>
              </label>
              <label v-else class="check-line">
                Elasticsearch 批量写入
                <span class="imp-tip" tabindex="0" :data-tip="txTip">?</span>
              </label>
            </div>
          </div>
        </div>
      </template>

      <template v-else>
        <!-- 执行历史：历史语句显示在最上面，逐条向下追加，滚动条始终停在最新一条 -->
        <div v-if="sqlLog.length" class="card log-card">
          <div class="card-head">
            <Icon name="history" :size="14" />
            <h4>执行历史</h4>
            <span class="grow"></span>
            <span v-if="txMode && !logFailed" class="badge">单事务</span>
            <span
              class="badge"
              :class="logFailed ? 'badge-danger' : busy ? 'badge-info' : 'badge-ok'"
            >
              {{ logFailed
                ? (txMode ? `已回滚 · ${sqlLog.length} 条` : `已中止 · ${sqlLog.length} 条`)
                : busy ? `执行中 ${sqlLog.length} / ${logTotal}` : `共 ${sqlLog.length} 条` }}
            </span>
          </div>
          <div v-if="busy" class="log-status">
            <span class="spinner" style="width: 12px; height: 12px"></span>
            <span class="faint">{{ progressLabel }}</span>
          </div>
          <div ref="logEl" class="sql-log scroll">
            <div
              v-for="entry in sqlLog"
              :key="entry.index"
              class="sql-log-row"
              :class="entry.status"
            >
              <span class="sql-log-no">{{ entry.index }}</span>
              <div class="sql-log-body">
                <pre class="sql-log-sql">{{ entry.sql }}</pre>
                <span v-if="entry.truncated" class="sql-log-note">SQL 摘要已截断，完整语句可在导入历史中查看</span>
                <span v-if="entry.error" class="sql-log-note error">{{ entry.error }}</span>
              </div>
              <span class="sql-log-flag">
                <span v-if="entry.status === 'running'" class="spinner" style="width: 11px; height: 11px"></span>
                <Icon v-else-if="entry.status === 'error'" name="alert" :size="12" />
                <Icon v-else name="check" :size="12" />
              </span>
            </div>
          </div>
        </div>

        <div v-if="busy && !sqlLog.length" class="empty log-empty">
          <span class="spinner" style="width: 22px; height: 22px"></span>
          <p>{{ progressLabel }}</p>
        </div>

        <template v-if="!busy">
          <EmptyState
            v-if="!result"
            :compact="true"
            :icon="error ? 'alert' : 'upload'"
            :title="error ? '导入未完成' : '准备就绪'"
            :description="error
              ? '导入过程中出现错误，请查看上方执行历史与下方提示，修正后从第 3 步重新导入。'
              : '点击「预览」核对将要写入的内容，确认无误后点「导入数据」真实写入。'"
          />
          <!-- 导入结果只保留语句条数，其余信息在「执行历史」里逐条可查 -->
          <div v-else class="card result-card">
            <div class="card-head">
              <Icon :name="dryRun ? 'eye' : 'check'" :size="14" />
              <h4>{{ dryRun ? "预览结果" : "导入结果" }}</h4>
              <span class="grow"></span>
              <span v-if="dryRun" class="badge badge-info">未写入</span>
            </div>
            <div class="card-body col" style="gap: 8px">
              <div class="result-count">
                <template v-if="dryRun">
                  共 <strong>{{ result.statements }}</strong> 条语句待执行
                </template>
                <template v-else-if="result.applied > 0">
                  已导入 <strong class="ok">{{ result.applied }}</strong> 条语句
                </template>
                <template v-else>
                  本次未写入任何语句
                </template>
              </div>
              <pre v-if="dryRun && result.preview?.length" class="code result-preview">{{ result.preview.join("\n") }}</pre>
            </div>
          </div>
        </template>
      </template>

      <div v-if="error" class="alert alert-error"><Icon name="alert" :size="14" /><span class="grow">{{ error }}</span></div>
    </div>

    <div class="toolbar page-foot">
      <button v-if="step < 4" class="btn" :disabled="step === 1" @click="prev"><Icon name="arrow-left" :size="13" /> 上一步</button>
      <button v-if="step < 3" class="btn btn-primary" @click="next">下一步 <Icon name="arrow-right" :size="13" /></button>
      <template v-else-if="step === 3">
        <span class="grow"></span>
        <button class="btn" :disabled="busy" @click="run(true)"><Icon name="eye" :size="13" /> 预览</button>
        <button class="btn btn-primary" :disabled="busy" @click="run(false)">
          <span v-if="busy" class="spinner" style="width: 12px; height: 12px"></span>
          <Icon v-else name="upload" :size="13" /> {{ busy ? "正在导入…" : "导入数据" }}
        </button>
      </template>
      <template v-else>
        <span class="grow"></span>
        <template v-if="busy">
          <span class="faint" style="font-size: 11px">{{ progressLabel }}</span>
        </template>
        <template v-else>
          <span v-if="result && !error" class="badge badge-ok"><Icon name="check" :size="11" /> {{ dryRun ? "预览完成" : "导入完成" }}</span>
          <button class="btn btn-primary" @click="restart"><Icon name="check" :size="13" /> 完成</button>
        </template>
      </template>
    </div>
  </div>

  <Teleport to="body">
    <div
      v-if="tip"
      class="imp-tip-pop"
      :style="{ left: tip.x + 'px', top: tip.y + 'px' }"
    >{{ tip.text }}</div>
  </Teleport>
</template>

<style scoped>
.import-page { display: flex; flex-direction: column; height: 100%; min-height: 0; min-width: 0; width: 100%; overflow: hidden; }
.page-head, .page-foot { flex-shrink: 0; }
.stepper { display: flex; gap: 4px; padding: 8px 10px; background: var(--surface); border-bottom: 1px solid var(--border); flex-shrink: 0; flex-wrap: wrap; }
.step { display: inline-flex; align-items: center; gap: 6px; padding: 4px 10px; border: 1px solid transparent; border-radius: 20px; background: transparent; color: var(--text-dim); font-size: 11px; cursor: pointer; }
.step:disabled { cursor: default; opacity: .6; }
.step.active { background: var(--accent-soft); border-color: var(--accent); color: var(--accent-hover); }
.step.done { color: var(--ok); }
.step-no { display: inline-flex; align-items: center; justify-content: center; width: 17px; height: 17px; border-radius: 50%; background: var(--surface-3); font-size: 10px; }
.step.active .step-no { background: var(--accent); color: #fff; }
.page-body { flex: 1; min-height: 0; display: flex; flex-direction: column; gap: 10px; padding: 10px; background: var(--bg); }
.page-body > .card { flex-shrink: 0; }
/* 执行历史铺满导入窗口的剩余高度，只有列表本身滚动 */
.page-body > .log-card { flex: 1 1 auto; min-height: 190px; overflow: hidden; }
.page-body > .log-empty { flex: 1 1 auto; min-height: 190px; }
.log-empty { height: auto; }
.source-tabs { display: flex; gap: 6px; border-bottom: 1px solid var(--border); padding-bottom: 6px; }
.source-tab { display: inline-flex; align-items: center; gap: 6px; padding: 6px 12px; border: 1px solid transparent; border-radius: var(--radius-sm); background: transparent; color: var(--text-dim); font: inherit; font-size: 12px; cursor: pointer; }
.source-tab:hover { background: var(--surface-2); }
.source-tab.active { background: var(--accent-soft); border-color: var(--accent); color: var(--accent-hover); }
.import-textarea { width: 100%; resize: vertical; min-height: 220px; padding: 9px; border: 1px solid var(--border); border-radius: var(--radius); background: var(--bg); color: var(--text); font-size: 12px; line-height: 1.6; }
.file-picker { display: flex; align-items: center; gap: 12px; width: 100%; padding: 16px; border: 1px dashed var(--border-strong); border-radius: var(--radius); background: var(--surface-2); cursor: pointer; font: inherit; color: inherit; text-align: left; }
.file-picker:hover { border-color: var(--accent); }
.file-picker:hover { border-color: var(--accent); }
.hidden-file { display: none; }
.result-card { flex-shrink: 0; }
.result-count { font-size: 12px; color: var(--text-dim); }
.result-count strong { font-family: var(--mono); font-size: 17px; font-weight: 700; color: var(--text); margin: 0 2px; }
.result-count strong.ok { color: var(--ok); }
.result-preview { background: var(--bg); border: 1px solid var(--border); border-radius: var(--radius-sm); padding: 9px; font-size: 11px; line-height: 1.6; max-height: 220px; overflow: auto; }
/* 执行历史：卡片撑满剩余高度，列表内部滚动，追加时自动滚到最下面 */
.log-card { display: flex; flex-direction: column; }
.log-status { display: flex; align-items: center; gap: 6px; padding: 0 12px 6px; font-size: 11px; }
.sql-log { flex: 1 1 auto; min-height: 0; overflow: auto; border-top: 1px solid var(--border); padding: 6px 0; }
.sql-log-row { display: flex; align-items: flex-start; gap: 8px; padding: 4px 12px; border-left: 2px solid transparent; }
.sql-log-row.running { border-left-color: var(--accent); background: var(--accent-soft); }
.sql-log-row.error { border-left-color: var(--danger); background: var(--danger-soft); }
.sql-log-no { flex-shrink: 0; min-width: 24px; padding-top: 1px; text-align: right; font-family: var(--mono); font-size: 10px; color: var(--text-faint); }
.sql-log-body { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 2px; }
.sql-log-sql { margin: 0; font-family: var(--mono); font-size: 11px; line-height: 1.55; color: var(--text); white-space: pre-wrap; word-break: break-word; }
.sql-log-note { font-size: 10px; color: var(--text-faint); }
.sql-log-note.error { color: var(--danger); }
.sql-log-flag { flex-shrink: 0; display: inline-flex; align-items: center; padding-top: 2px; color: var(--text-faint); }
.sql-log-row.ok .sql-log-flag { color: var(--ok); }
.sql-log-row.error .sql-log-flag { color: var(--danger); }
.req { color: var(--danger); margin-left: 2px; }
.auto-create-line { align-self: center; }
.imp-tip {
  display: inline-flex; align-items: center; justify-content: center;
  width: 15px; height: 15px; margin-left: 5px; border-radius: 50%;
  border: 1px solid var(--border-strong); color: var(--text-faint);
  font-size: 10px; font-weight: 700; line-height: 1; cursor: help;
  vertical-align: middle; flex-shrink: 0; outline: none;
}
.imp-tip:hover, .imp-tip:focus { color: var(--accent-hover); border-color: var(--accent); background: var(--accent-soft); }
.imp-tip-pop {
  position: fixed; z-index: 300; transform: translate(-50%, calc(-100% - 10px));
  max-width: 300px; padding: 8px 10px; border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm); background: var(--surface-2); color: var(--text);
  box-shadow: var(--shadow); font-size: var(--fs-xs); line-height: 1.55;
  white-space: normal; pointer-events: none;
}
.alert code { font-family: var(--mono); font-size: 10px; background: var(--surface-3); padding: 1px 4px; border-radius: 3px; }
</style>
