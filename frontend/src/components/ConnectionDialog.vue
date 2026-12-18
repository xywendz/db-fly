<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useWorkspace } from "@/stores/workspace";
import * as api from "@/api/client";
import type { ConnectionConfig, Kind, KindInfo } from "@/types/domain";
import { KIND_FORMS, KIND_ORDER, TLS_OPTIONS, blankFor, formOf } from "@/config/kinds";
import Modal from "./ui/Modal.vue";
import Icon from "./ui/Icon.vue";

const props = defineProps<{ open: boolean; editing: ConnectionConfig | null; group?: string }>();
const emit = defineEmits<{ (e: "close"): void; (e: "saved"): void }>();
const store = useWorkspace();

const kinds = ref<KindInfo[]>([]);
const defaultSQLitePath = ref("");
const step = ref<1 | 2>(1);
const form = ref<ConnectionConfig>(blankFor("mysql"));
const password = ref("");
const showPassword = ref(false);
const passwordLoading = ref(false);
const passwordLoaded = ref(false);
let revealSeq = 0;
const testing = ref(false);
const saving = ref(false);
const testState = ref<{ level: "ok" | "error" | "info"; text: string } | null>(null);
const errors = ref<Record<string, string>>({});
const showAdvanced = ref(false);
const extraParams = ref<{ key: string; value: string }[]>([]);
// SQLite 路径说明收进「?」提示：鼠标移入即显示，浮层挂在 body 上，不受弹窗滚动区裁切。
const sqlitePathTip = computed(
  () =>
    `留空使用数据目录下的默认库${defaultSQLitePath.value ? `（${defaultSQLitePath.value}）` : "（default.db）"}，数据持久保存；` +
    `填路径则打开指定文件（不存在时自动创建）；显式填 :memory: 才使用内存库（关闭后数据不保留）。`,
);
const pathTip = ref<{ text: string; x: number; y: number } | null>(null);
function updatePathTip(e: Event) {
  const el = (e.target as HTMLElement | null)?.closest?.(".field-tip") as HTMLElement | null;
  if (!el) {
    pathTip.value = null;
    return;
  }
  const rect = el.getBoundingClientRect();
  const half = 150;
  pathTip.value = {
    text: el.dataset.tip || "",
    x: Math.min(Math.max(rect.left + rect.width / 2, half + 8), window.innerWidth - half - 8),
    y: rect.top,
  };
}
function hidePathTip() {
  pathTip.value = null;
}
// 分组：下拉选择已有分组，或就地新建一个分组名（保存连接时由后端登记，避免拼写差异产生两个分组）。
const newGroupMode = ref(false);
const newGroupName = ref("");

function toggleNewGroup() {
  newGroupMode.value = !newGroupMode.value;
  newGroupName.value = "";
  form.value.group = "";
}

function applyNewGroup() {
  const name = newGroupName.value.trim();
  if (!name) return;
  form.value.group = name;
  newGroupMode.value = false;
  newGroupName.value = "";
}

const cfg = computed(() => formOf(form.value.kind));
const isEdit = computed(() => !!props.editing?.name);
const kindInfo = computed(() => kinds.value.find((k) => k.kind === form.value.kind));
// 后端 listKinds 的顺序是 provider 的注册顺序，不代表展示顺序：
// 这里按 KIND_ORDER 排序（MySQL 优先、关系型在前、SQLite 最后），
// 后端只负责告知有哪些类型可用。
const availableKinds = computed<Kind[]>(() =>
  kinds.value.length
    ? kinds.value
        .map((k) => k.kind as Kind)
        .filter((k) => KIND_ORDER.includes(k))
        .sort((a, b) => KIND_ORDER.indexOf(a) - KIND_ORDER.indexOf(b))
    : KIND_ORDER,
);

async function ensureKinds() {
  if (!kinds.value.length) {
    try {
      kinds.value = await api.listKinds();
    } catch {
      kinds.value = [];
    }
  }
  if (!defaultSQLitePath.value) {
    try {
      defaultSQLitePath.value = (await api.info()).default_sqlite_path;
    } catch {
      defaultSQLitePath.value = "";
    }
  }
}

function syncExtraParams() {
  const params: Record<string, string> = { ...(form.value.params ?? {}) };
  for (const row of extraParams.value) {
    const key = row.key.trim();
    if (!key) continue;
    if (row.value === "") delete params[key];
    else params[key] = row.value;
  }
  form.value.params = params;
}

function loadGenericParams() {
  const fixed = new Set(cfg.value.extras.map((f) => f.key));
  extraParams.value = Object.entries(form.value.params ?? {})
    .filter(([k]) => !fixed.has(k))
    .map(([key, value]) => ({ key, value }));
}

watch(
  () => props.open,
  async (open) => {
    if (!open) return;
    await ensureKinds();
    step.value = props.editing ? 2 : 1;
    if (props.editing) {
      form.value = { ...props.editing, params: { ...(props.editing.params ?? {}) } };
    } else {
      form.value = blankFor("mysql");
      // 从分组的「新建连接」入口进来时，默认落到该分组；否则为未分组（直接显示在根层级）。
      form.value.group = props.group ?? "";
      const k = kinds.value.find((x) => x.kind === form.value.kind);
      if (k) form.value.port = k.default_port;
    }
    revealSeq++;
    password.value = "";
    showPassword.value = false;
    passwordLoading.value = false;
    passwordLoaded.value = false;
    testState.value = null;
    errors.value = {};
    showAdvanced.value = false;
    newGroupMode.value = false;
    newGroupName.value = "";
    loadGenericParams();
  },
);

function chooseKind(kind: Kind) {
  const name = form.value.name;
  // 切换类型只重建连接参数，保留已填写的名称与分组，避免用户重复输入。
  const group = form.value.group;
  const next = blankFor(kind);
  const info = kinds.value.find((k) => k.kind === kind);
  if (info?.default_port) next.port = info.default_port;
  next.name = name;
  next.group = group;
  form.value = next;
  revealSeq++;
  password.value = "";
  showPassword.value = false;
  passwordLoading.value = false;
  passwordLoaded.value = false;
  testState.value = null;
  errors.value = {};
  extraParams.value = [];
  step.value = 2;
}

function getParam(key: string) {
  return form.value.params?.[key] ?? "";
}
function setParam(key: string, value: string) {
  if (!form.value.params) form.value.params = {};
  if (value === "") delete form.value.params[key];
  else form.value.params[key] = value;
}
function onParamInput(key: string, e: Event) {
  setParam(key, (e.target as HTMLInputElement).value);
}

// 编辑已保存连接时表单里不带密码，首次点「显示密码」才从凭证库按需读取，
// 避免列表/表单阶段把凭证明文拉到前端。读取失败时保持隐藏并提示。
async function togglePassword() {
  if (showPassword.value) {
    showPassword.value = false;
    return;
  }
  if (isEdit.value && !passwordLoaded.value && props.editing) {
    const seq = ++revealSeq;
    passwordLoading.value = true;
    try {
      const saved = await api.connectionPassword(props.editing.id || props.editing.name);
      if (seq !== revealSeq) return;
      password.value = saved;
      passwordLoaded.value = true;
      showPassword.value = true;
    } catch (e: any) {
      if (seq === revealSeq) store.setStatus(`读取密码失败：${e?.message ?? e}`, "error");
    } finally {
      if (seq === revealSeq) passwordLoading.value = false;
    }
    return;
  }
  showPassword.value = true;
}

function validate(): boolean {
  const e: Record<string, string> = {};
  if (!form.value.name?.trim()) e.name = "请填写连接名称";
  if (cfg.value.fileBased) {
    // SQLite 文件路径留空表示内存库，属于合法配置，不再强制校验。
  } else {
    if (!form.value.host?.trim()) e.host = "请填写主机地址";
    if (!form.value.port || form.value.port < 1 || form.value.port > 65535) {
      e.port = "端口需在 1–65535 之间";
    }
  }
  if (form.value.kind === "oracle" && !form.value.database?.trim() && !getParam("service") && !getParam("SID")) {
    e.database = "请填写 Oracle 服务名 / SID";
  }
  errors.value = e;
  return Object.keys(e).length === 0;
}

async function test() {
  syncExtraParams();
  if (!validate()) return;
  testing.value = true;
  testState.value = { level: "info", text: "正在测试连接…" };
  try {
    // 编辑已有连接时表单不带密码，测试时用已保存凭证，但仍测试当前表单里的参数。
    let pw = password.value;
    if (isEdit.value && !pw && props.editing) {
      pw = await api.connectionPassword(props.editing.id || props.editing.name);
    }
    const info = await api.testConnection(form.value, pw);
    testState.value = { level: "ok", text: `连接成功 · ${info.kind} ${info.version}${info.host ? " · " + info.host : ""}` };
  } catch (e: any) {
    testState.value = { level: "error", text: `连接失败：${e?.message ?? e}` };
  } finally {
    testing.value = false;
  }
}

async function save() {
  syncExtraParams();
  // 就地新建分组时，以输入的名称作为分组名；保存连接时后端会自动登记该分组。
  if (newGroupMode.value && newGroupName.value.trim()) {
    form.value.group = newGroupName.value.trim();
  }
  if (!validate()) return;
  saving.value = true;
  try {
    await api.saveConnection(form.value, password.value, password.value !== "");
    store.setStatus(isEdit.value ? `已更新连接 ${form.value.name}` : `已创建连接 ${form.value.name}`, "ok");
    emit("saved");
    emit("close");
  } catch (e: any) {
    testState.value = { level: "error", text: `保存失败：${e?.message ?? e}` };
  } finally {
    saving.value = false;
  }
}
</script>

<template>
  <Modal
    :open="open"
    :title="isEdit ? `编辑连接 · ${editing?.name}` : '新建数据库连接'"
    :subtitle="step === 1 ? '第 1 步：选择数据库类型' : `第 2 步：配置 ${cfg.label} 专属参数`"
    :width="step === 1 ? '680px' : '560px'"
    :close-on-mask="false"
    @close="emit('close')"
  >
    <!-- 第 1 步：按类型选择，不同数据库进入不同表单 -->
    <div v-if="step === 1" class="kind-grid">
      <button
        v-for="k in availableKinds"
        :key="k"
        class="kind-card"
        @click="chooseKind(k)"
      >
        <span class="kind-top">
          <span class="kind-icon"><Icon :name="KIND_FORMS[k].icon" :size="19" /></span>
          <span class="badge" :class="KIND_FORMS[k].badge">{{ k }}</span>
        </span>
        <strong>{{ KIND_FORMS[k].label }}</strong>
        <small>{{ KIND_FORMS[k].summary }}</small>
        <span class="kind-tips">{{ KIND_FORMS[k].tips[0] }}</span>
      </button>
    </div>

    <!-- 第 2 步：类型专属字段 -->
    <div
      v-else
      class="col"
      style="gap: 14px"
      @mouseover="updatePathTip"
      @mouseout="updatePathTip"
      @focusin="updatePathTip"
      @focusout="hidePathTip"
    >
      <div class="kind-current">
        <span class="kind-icon"><Icon :name="cfg.icon" :size="18" /></span>
        <span class="col" style="gap: 2px">
          <strong>{{ cfg.label }}</strong>
          <small class="faint">{{ cfg.summary }}</small>
        </span>
        <span class="grow"></span>
        <button class="btn btn-sm" @click="step = 1">更换类型</button>
      </div>

      <div class="form-grid">
        <div class="field span-2">
          <label class="field-label">连接名称 *</label>
          <input v-model="form.name" placeholder="例如：本地 MySQL" :class="{ invalid: errors.name }" />
          <span v-if="errors.name" class="field-error">{{ errors.name }}</span>
        </div>
        <div class="field span-2">
          <label class="field-label">
            {{ cfg.hostLabel }}
            <span
              v-if="cfg.fileBased"
              class="field-tip"
              tabindex="0"
              :data-tip="sqlitePathTip"
              >?</span
            >
          </label>
          <input
            v-model="form.host"
            :placeholder="cfg.hostPlaceholder"
            :class="{ invalid: errors.host }"
          />
          <span v-if="errors.host" class="field-error">{{ errors.host }}</span>
        </div>
        <div v-if="cfg.showPort" class="field">
          <label class="field-label">端口 *</label>
          <input v-model.number="form.port" type="number" min="1" max="65535" :class="{ invalid: errors.port }" />
          <span v-if="errors.port" class="field-error">{{ errors.port }}</span>
        </div>
        <div v-if="cfg.showDatabase" class="field">
          <label class="field-label">{{ cfg.databaseLabel }}</label>
          <input v-model="form.database" :placeholder="cfg.databasePlaceholder" :class="{ invalid: errors.database }" />
          <span v-if="errors.database" class="field-error">{{ errors.database }}</span>
        </div>
        <div v-if="cfg.showUser" class="field">
          <label class="field-label">用户名</label>
          <input v-model="form.user" placeholder="例如 root / postgres / sa" />
        </div>
        <div v-if="cfg.showPassword" class="field">
          <label class="field-label">密码{{ form.kind === "redis" ? "（Redis 只使用密码）" : form.params?.auth === "apikey" ? "（ES API Key）" : "" }}</label>
          <div class="password-field">
            <input
              v-model="password"
              :type="showPassword ? 'text' : 'password'"
              :placeholder="isEdit ? '留空表示不修改' : '连接密码'"
              autocomplete="new-password"
            />
            <button
              type="button"
              class="password-toggle"
              :disabled="passwordLoading"
              :title="passwordLoading ? '正在读取…' : showPassword ? '隐藏密码' : '显示密码'"
              :aria-label="passwordLoading ? '正在读取…' : showPassword ? '隐藏密码' : '显示密码'"
              @click="togglePassword"
            >
              <span v-if="passwordLoading" class="spinner" style="width: 13px; height: 13px"></span>
              <Icon v-else :name="showPassword ? 'eye-off' : 'eye'" :size="15" />
            </button>
          </div>
          <span v-if="form.kind === 'elasticsearch' && form.params?.auth === 'apikey'" class="field-hint">
            填 Elasticsearch API Key（id:api_key 或 Base64 串），用户名可留空。
          </span>
          <span v-else-if="isEdit" class="field-hint">
            {{ passwordLoaded && showPassword ? "当前为已保存的密码，清空后保存仍保留原凭证" : "留空则保留原有凭证" }}
          </span>
        </div>
      </div>

      <div v-if="cfg.extras.length" class="card">
        <div class="card-head"><Icon name="sliders" :size="13" /><h4>{{ cfg.label }} 专属参数</h4></div>
        <div class="card-body form-grid">
          <div v-for="f in cfg.extras" :key="f.key" class="field">
            <label class="field-label">{{ f.label }}</label>
            <input :value="getParam(f.key)" :placeholder="f.placeholder || ''" @input="onParamInput(f.key, $event)" />
          </div>
        </div>
      </div>

      <div class="tips-box">
        <Icon name="info" :size="13" />
        <span class="row wrap" style="gap: 5px">
          <span v-for="(tip, i) in cfg.tips" :key="i" class="badge">{{ tip }}</span>
        </span>
      </div>

      <button class="btn btn-sm" style="align-self: flex-start" @click="showAdvanced = !showAdvanced">
        <Icon :name="showAdvanced ? 'chevron-down' : 'chevron-right'" :size="13" /> 高级选项
      </button>

      <div v-if="showAdvanced" class="card">
        <div class="card-body form-grid">
          <div class="field span-2">
            <label class="field-label">分组</label>
            <div class="row" style="gap: 6px">
              <select v-model="form.group" class="grow" :disabled="newGroupMode">
                <option value="">未分组（直接显示在根层级）</option>
                <option v-for="g in store.groups" :key="g" :value="g">{{ g }}</option>
              </select>
              <button class="btn btn-sm" :title="newGroupMode ? '取消新建分组' : '新建分组'" @click="toggleNewGroup">
                <Icon :name="newGroupMode ? 'close' : 'plus'" :size="12" />
              </button>
            </div>
            <div v-if="newGroupMode" class="row" style="gap: 6px; margin-top: 4px">
              <input
                v-model="newGroupName"
                class="grow"
                placeholder="新分组名称（保存连接时自动创建）"
                @keydown.enter.prevent="applyNewGroup"
              />
              <button class="btn btn-sm" :disabled="!newGroupName.trim()" @click="applyNewGroup">确定</button>
            </div>
            <span class="field-hint">分组只影响资源管理器的展示顺序，不影响连接本身。</span>
          </div>
          <div class="field"><label class="field-label">标识色</label><input v-model="form.color" placeholder="#7c6cff" /></div>
          <div v-if="cfg.showTLS" class="field">
            <label class="field-label">TLS / SSL 模式</label>
            <select v-model="form.tls_mode">
              <option v-for="o in TLS_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</option>
            </select>
          </div>
          <div class="field"><label class="field-label">超时（秒）</label><input v-model.number="form.timeout_sec" type="number" min="0" /></div>
          <label class="check-line span-2"><input type="checkbox" v-model="form.read_only" /> 只读连接（禁止任何回写与结构变更）</label>
          <div class="span-2 col" style="gap: 6px">
            <div class="row">
              <span class="dim" style="font-size: 11px">附加连接参数（原样传给驱动 DSN / URI）</span>
              <span class="grow"></span>
              <button class="btn btn-sm" @click="extraParams.push({ key: '', value: '' })"><Icon name="plus" :size="12" /> 添加</button>
            </div>
            <div v-for="(p, i) in extraParams" :key="i" class="row" style="gap: 6px">
              <input v-model="p.key" class="mono" placeholder="参数名" style="width: 150px" />
              <input v-model="p.value" class="grow mono" placeholder="参数值" />
              <button class="btn btn-icon" title="移除" @click="extraParams.splice(i, 1)"><Icon name="close" :size="12" /></button>
            </div>
          </div>
        </div>
      </div>

      <div v-if="kindInfo?.capabilities?.length" class="row wrap" style="gap: 4px">
        <span class="faint" style="font-size: 11px">支持能力：</span>
        <span v-for="cap in kindInfo.capabilities.slice(0, 10)" :key="cap" class="badge">{{ cap }}</span>
      </div>

      <div v-if="testState" class="alert" :class="`alert-${testState.level}`">
        <Icon :name="testState.level === 'ok' ? 'check' : testState.level === 'error' ? 'alert' : 'info'" :size="14" />
        <span class="grow">{{ testState.text }}</span>
      </div>
    </div>

    <template #footer>
      <template v-if="step === 2">
        <button class="btn" :disabled="testing || saving" @click="test">
          <span v-if="testing" class="spinner" style="width: 12px; height: 12px"></span>
          <Icon v-else name="bolt" :size="13" /> 测试连接
        </button>
      </template>
      <span class="grow"></span>
      <button class="btn" @click="emit('close')">取消</button>
      <button v-if="step === 2" class="btn btn-primary" :disabled="saving" @click="save">
        <Icon name="save" :size="13" /> 保存
      </button>
    </template>
  </Modal>

  <Teleport to="body">
    <div
      v-if="pathTip"
      class="field-tip-pop"
      :style="{ left: pathTip.x + 'px', top: pathTip.y + 'px' }"
    >{{ pathTip.text }}</div>
  </Teleport>
</template>

<style scoped>
.invalid { border-color: var(--danger); }
.password-field { position: relative; display: flex; align-items: center; }
.password-field input { width: 100%; padding-right: 32px; }
/* WebView2/Chromium 自带一个密码明文切换图标，与我们的眼睛按钮重复，隐藏原生那个。 */
.password-field input::-ms-reveal,
.password-field input::-ms-clear { display: none !important; }
.password-field input::-webkit-credentials-auto-fill-button { display: none !important; }
.password-toggle {
  position: absolute; right: 5px; top: 50%; transform: translateY(-50%);
  display: inline-flex; align-items: center; justify-content: center;
  width: 24px; height: 24px; padding: 0; border: 0; border-radius: var(--radius-sm);
  background: transparent; color: var(--text-faint); cursor: pointer;
}
.password-toggle:hover { color: var(--text); background: var(--surface-3); }
.field-tip {
  display: inline-flex; align-items: center; justify-content: center;
  width: 15px; height: 15px; margin-left: 5px; border-radius: 50%;
  border: 1px solid var(--border-strong); color: var(--text-faint);
  font-size: 10px; font-weight: 700; line-height: 1; cursor: help;
  vertical-align: middle; flex-shrink: 0; outline: none;
}
.field-tip:hover, .field-tip:focus { color: var(--accent-hover); border-color: var(--accent); background: var(--accent-soft); }
.field-tip-pop {
  position: fixed; z-index: 300; transform: translate(-50%, calc(-100% - 10px));
  max-width: 300px; padding: 8px 10px; border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm); background: var(--surface-2); color: var(--text);
  box-shadow: var(--shadow); font-size: var(--fs-xs); line-height: 1.55;
  white-space: normal; pointer-events: none;
}
.kind-grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 10px; }
.kind-card { display: flex; flex-direction: column; align-items: flex-start; gap: 6px; text-align: left; padding: 12px; border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface-2); color: var(--text); cursor: pointer; min-width: 0; }
.kind-card:hover { border-color: var(--accent); background: var(--accent-soft); }
.kind-card strong { font-size: 13px; }
.kind-card small { color: var(--text-dim); font-size: 11px; line-height: 1.5; }
.kind-top { display: flex; align-items: center; justify-content: space-between; width: 100%; }
.kind-icon { display: inline-flex; align-items: center; justify-content: center; width: 32px; height: 32px; border-radius: 9px; background: var(--surface-3); color: var(--accent-hover); flex-shrink: 0; }
.kind-tips { font-size: 10px; color: var(--text-faint); font-family: var(--mono); }
.kind-current { display: flex; align-items: center; gap: 10px; padding: 9px 11px; border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface-2); }
.kind-current small { font-size: 11px; }
.tips-box { display: flex; align-items: flex-start; gap: 8px; color: var(--text-dim); }
</style>
